// Copyright (c) 2026 Lark Technologies Pte. Ltd.
// SPDX-License-Identifier: MIT

package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"path"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/larksuite/cli/errs"
	"github.com/larksuite/cli/internal/core"
	"github.com/larksuite/cli/internal/dpop"
	"github.com/larksuite/cli/internal/errclass"
	"github.com/larksuite/cli/internal/keysigner"
	"github.com/larksuite/cli/internal/keysigner/authhelper"
	"github.com/larksuite/cli/internal/ratelimit"
)

const PathDeviceFlowConfiguration = "/oauth/v1/device_flow_configuration"

type terminalCandidate struct {
	AssertionType              string `json:"assertion_type"`
	ApplicationAssertionConfig string `json:"application_assertion_config"`
	DeviceCertConfig           struct {
		CommonNames []string `json:"common_names"`
		CertSAN     string   `json:"cert_san"`
	} `json:"device_cert_config"`
}

type terminalConfigResponseBody struct {
	Code             int                 `json:"code"`
	Error            string              `json:"error"`
	Message          string              `json:"msg"`
	ErrorDescription string              `json:"error_description"`
	LogID            string              `json:"log_id"`
	Data             map[string]any      `json:"data"`
	Candidates       []terminalCandidate `json:"client_assertion_config_list"`
}

type terminalPolicyState uint8

const (
	// policyNotQueried: no lookup was made for this operation. The zero value.
	policyNotQueried terminalPolicyState = iota
	// policyUnavailable: the lookup gave no server decision and ordinary
	// authentication was allowed once (see ContinueAfterTerminalLookupFailure).
	policyUnavailable
	// policyDisabled: Terminal explicitly returned no candidates.
	policyDisabled
	// policyEnforced: Terminal returned candidates in priority order.
	policyEnforced
)

// TerminalPolicy is the app's Terminal proof policy for one operation. The
// state is explicit so an empty candidate list never means "not queried": only
// a policy built from a Terminal answer can be Disabled.
type TerminalPolicy struct {
	state      terminalPolicyState
	candidates ProofProviderConfigList
}

// NewTerminalPolicy records a Terminal answer. No candidates means disabled.
func NewTerminalPolicy(candidates ...ProofProviderConfig) TerminalPolicy {
	if len(candidates) == 0 {
		return TerminalPolicy{state: policyDisabled}
	}
	return TerminalPolicy{state: policyEnforced, candidates: slices.Clone(candidates)}
}

// Known reports whether Terminal decided this policy.
func (p TerminalPolicy) Known() bool { return p.state >= policyDisabled }

// Disabled reports whether Terminal explicitly turned enterprise proof off.
func (p TerminalPolicy) Disabled() bool { return p.state == policyDisabled }

// Candidates returns the enterprise providers in Terminal priority order.
func (p TerminalPolicy) Candidates() ProofProviderConfigList { return slices.Clone(p.candidates) }

// TerminalConfigQuery looks up the app's Terminal proof policy.
type TerminalConfigQuery func(context.Context, *http.Client, core.LarkBrand, ClientAuth) (TerminalPolicy, error)

// FetchTerminalConfig discovers the ordered proof providers for the current application.
// Every failure, including a malformed success response, is returned; callers apply
// ContinueAfterTerminalLookupFailure. Both client_secret and local private_key_jwt
// authentication are supported.
func FetchTerminalConfig(ctx context.Context, httpClient *http.Client, brand core.LarkBrand, ca ClientAuth) (TerminalPolicy, error) {
	if ca.AppID == "" {
		return TerminalPolicy{}, errs.NewConfigError(errs.SubtypeInvalidConfig, "Terminal configuration lookup requires an app ID")
	}
	if ca.AssertionProvider != nil {
		if ca.AssertionProvider.Name() != dpop.LocalKeyProviderName {
			return TerminalPolicy{}, errs.NewConfigError(errs.SubtypeInvalidConfig, "Terminal configuration lookup requires client_secret or private_key_jwt_local_keypair authentication")
		}
	} else if ca.AppSecret == "" {
		return TerminalPolicy{}, errs.NewConfigError(errs.SubtypeInvalidConfig, "Terminal configuration lookup requires an app ID and app secret")
	}
	form := url.Values{"client_id": {ca.AppID}}
	if _, err := ca.ApplyTokenAuth(ctx, form, core.ClientAssertionAudience(brand), "", nil); err != nil {
		return TerminalPolicy{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, core.ResolveEndpoints(brand).Accounts+PathDeviceFlowConfiguration, strings.NewReader(form.Encode()))
	if err != nil {
		return TerminalPolicy{}, errs.NewInternalError(errs.SubtypeSDKError, "could not create Terminal configuration request").WithCause(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	// Client credentials and the returned signing policy are bound to this Accounts endpoint.
	client := &http.Client{Transport: httpClient.Transport, Timeout: httpClient.Timeout, Jar: httpClient.Jar,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		if errs.IsTyped(err) {
			return TerminalPolicy{}, err
		}
		return TerminalPolicy{}, errs.NewNetworkError(errs.SubtypeNetworkTransport, "Terminal configuration request failed").WithCause(err)
	}
	defer resp.Body.Close()
	candidates, err := readTerminalConfig(resp, brand, ca)
	if err != nil {
		return TerminalPolicy{}, err
	}
	return NewTerminalPolicy(candidates...), nil
}

// ContinueAfterTerminalLookupFailure applies the Terminal lookup failure rules.
// An app without an enterprise record (no saved proof preference and no
// enterpriseBound credential) may continue once with ordinary authentication
// after a network failure, HTTP 404, or malformed success response; the caller
// must neither store nor clear the proof preference. Any other failure, and any
// failure for an enterprise-bound app, returns lookupErr unchanged. On success
// the returned policy is neither Known nor Disabled.
func ContinueAfterTerminalLookupFailure(ctx context.Context, lookupErr error, brand core.LarkBrand, appID string, enterpriseBound bool, warnings io.Writer) (TerminalPolicy, error) {
	if ctx.Err() != nil || enterpriseBound || !terminalLookupUnavailable(lookupErr) {
		return TerminalPolicy{}, lookupErr
	}
	config, err := core.LoadMultiAppConfig()
	if err != nil && !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, core.ErrEmptyAppList) {
		return TerminalPolicy{}, lookupErr
	}
	if config.PreferredProofProvider(brand, appID) != "" {
		return TerminalPolicy{}, lookupErr
	}
	if warnings != nil {
		fmt.Fprintf(warnings, "[lark-cli] [WARN] Terminal configuration lookup failed (%v); continuing with ordinary application authentication\n", lookupErr)
	}
	return TerminalPolicy{state: policyUnavailable}, nil
}

// terminalLookupUnavailable reports failures that do not express a server
// decision: transport failures and timeouts, server errors, HTTP 404, and a
// malformed success response. Credential, policy, and rate-limit rejections do.
func terminalLookupUnavailable(err error) bool {
	p, ok := errs.ProblemOf(err)
	if !ok {
		return false
	}
	return p.Category == errs.CategoryNetwork ||
		(p.Category == errs.CategoryAPI && p.Code == http.StatusNotFound) ||
		(p.Category == errs.CategoryInternal && p.Subtype == errs.SubtypeInvalidResponse)
}

// readTerminalConfig reports SubtypeInvalidResponse only for a 2xx response, so
// an unreadable error body keeps its HTTP status classification.
func readTerminalConfig(resp *http.Response, brand core.LarkBrand, ca ClientAuth) (ProofProviderConfigList, error) {
	const maxResponse = 1 << 20
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
	var result terminalConfigResponseBody
	var decodeErr error
	if readErr == nil && len(body) <= maxResponse {
		decodeErr = json.Unmarshal(body, &result)
	}
	if resp.StatusCode/100 != 2 || result.Code != 0 || result.Error != "" {
		return nil, result.responseError(resp, brand, ca)
	}
	if readErr != nil {
		return nil, errs.NewInternalError(errs.SubtypeInvalidResponse, "could not read Terminal configuration response").WithCause(readErr)
	}
	if len(body) > maxResponse {
		return nil, errs.NewInternalError(errs.SubtypeInvalidResponse, "Terminal configuration response exceeds the size limit")
	}
	if decodeErr != nil || result.Candidates == nil {
		return nil, errs.NewInternalError(errs.SubtypeInvalidResponse, "Terminal configuration response requires client_assertion_config_list").WithCause(decodeErr)
	}

	providers := make(ProofProviderConfigList, 0, len(result.Candidates))
	for _, c := range result.Candidates {
		switch c.AssertionType {
		case "application":
			client, err := terminalHelperClient(c.ApplicationAssertionConfig, runtime.GOOS)
			if err != nil {
				return nil, err
			}
			// Keep the candidate even when its helper is unavailable on this platform.
			providers = append(providers, ProofProviderConfig{Name: dpop.AuthHelperProviderName, AuthHelper: client})
		case "device_cert":
			cfg := c.DeviceCertConfig
			if (len(cfg.CommonNames) == 0 && cfg.CertSAN == "") || (cfg.CertSAN != "" && strings.TrimSpace(cfg.CertSAN) == "") ||
				slices.ContainsFunc(cfg.CommonNames, func(s string) bool { return strings.TrimSpace(s) == "" }) {
				return nil, errs.NewInternalError(errs.SubtypeInvalidResponse, "invalid Terminal device certificate selector").WithCause(keysigner.ErrDeviceCertSelector)
			}
			providers = append(providers, ProofProviderConfig{Name: dpop.DeviceCertProviderName,
				DeviceCertSelector: keysigner.DeviceCertSelector{CommonNames: cfg.CommonNames, CertSAN: cfg.CertSAN}})
		default:
			return nil, errs.NewInternalError(errs.SubtypeInvalidResponse, "unknown Terminal assertion_type")
		}
	}
	return providers, nil
}

func (r terminalConfigResponseBody) responseError(resp *http.Response, brand core.LarkBrand, ca ClientAuth) error {
	msg := r.ErrorDescription
	if msg == "" {
		msg = r.Message
	}
	if msg == "" {
		msg = r.Error
	}
	if msg == "" {
		msg = "Terminal configuration lookup failed"
	}
	if ca.AppSecret != "" {
		msg = strings.ReplaceAll(msg, ca.AppSecret, "[redacted]")
	}
	if r.Code != 0 {
		return errclass.BuildAPIError(map[string]any{"code": r.Code, "msg": msg, "log_id": r.LogID, "data": r.Data}, errclass.ClassifyContext{Brand: string(brand), AppID: ca.AppID})
	}
	if r.Error == "invalid_client" {
		return errs.NewConfigError(errs.SubtypeInvalidClient, "%s", msg).WithHint("%s", errclass.ConfigHint(errs.SubtypeInvalidClient))
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		return errs.NewAPIError(errs.SubtypeRateLimit, "%s", msg).WithCode(resp.StatusCode).WithRetryable().
			WithRetryAfterSeconds(ratelimit.ParseStandardHeaders(resp.Header, time.Now()).RetryAfterSeconds())
	}
	if resp.StatusCode >= http.StatusInternalServerError {
		return errs.NewNetworkError(errs.SubtypeNetworkServer, "%s (HTTP %d)", msg, resp.StatusCode).WithCode(resp.StatusCode).WithRetryable()
	}
	if resp.StatusCode/100 != 2 {
		return errs.NewAPIError(errs.SubtypeUnknown, "%s (HTTP %d)", msg, resp.StatusCode).WithCode(resp.StatusCode)
	}
	return errs.NewAPIError(errs.SubtypeUnknown, "%s", msg)
}

func terminalHelperClient(encoded, platform string) (authhelper.IPCClient, error) {
	var cfg struct {
		SchemaVersion    int    `json:"schemaVersion"`
		CredentialSource string `json:"credentialSource"`
		Helper           struct {
			AuthMethod      string `json:"authMethod"`
			ProtocolVersion int    `json:"protocolVersion"`
			PlatformConfigs []struct {
				Platforms []string `json:"platforms"`
				Transport string   `json:"transport"`
				Endpoint  string   `json:"endpoint"`
			} `json:"platformConfigs"`
		} `json:"helper"`
		Timeouts struct {
			ConnectMS int32 `json:"connectMs"`
			RequestMS int32 `json:"requestMs"`
		} `json:"timeouts"`
	}
	if err := json.Unmarshal([]byte(encoded), &cfg); err != nil {
		return authhelper.IPCClient{}, errs.NewInternalError(errs.SubtypeInvalidResponse, "invalid Terminal application_assertion_config").WithCause(err)
	}
	if cfg.SchemaVersion != 1 || cfg.CredentialSource != dpop.AuthHelperProviderName || cfg.Helper.AuthMethod != dpop.AuthHelperProviderName ||
		cfg.Helper.ProtocolVersion != 1 || len(cfg.Helper.PlatformConfigs) == 0 || cfg.Timeouts.ConnectMS < 0 || cfg.Timeouts.RequestMS < 0 {
		return authhelper.IPCClient{}, errs.NewInternalError(errs.SubtypeInvalidResponse, "invalid Terminal Auth-Helper configuration")
	}
	if platform == "darwin" {
		platform = "macos"
	}
	for _, p := range cfg.Helper.PlatformConfigs {
		if len(p.Platforms) == 0 {
			return authhelper.IPCClient{}, errs.NewInternalError(errs.SubtypeInvalidResponse, "Terminal Auth-Helper configuration requires a platform")
		}
		if !slices.Contains(p.Platforms, platform) {
			continue
		}
		validEndpoint := p.Transport == "unix" && path.IsAbs(p.Endpoint)
		if platform == "windows" {
			const prefix = `\\.\pipe\`
			validEndpoint = p.Transport == "named-pipe" && len(p.Endpoint) > len(prefix) &&
				strings.EqualFold(p.Endpoint[:len(prefix)], prefix) && !strings.ContainsAny(p.Endpoint[len(prefix):], `\/`)
		}
		if !validEndpoint || strings.ContainsRune(p.Endpoint, 0) {
			return authhelper.IPCClient{}, errs.NewInternalError(errs.SubtypeInvalidResponse, "invalid Terminal Auth-Helper transport or endpoint")
		}
		return authhelper.IPCClient{Endpoint: p.Endpoint,
			ConnectTimeout: time.Duration(cfg.Timeouts.ConnectMS) * time.Millisecond,
			RequestTimeout: time.Duration(cfg.Timeouts.RequestMS) * time.Millisecond}, nil
	}
	return authhelper.IPCClient{}, nil
}
