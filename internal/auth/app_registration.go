// Copyright (c) 2026 Lark Technologies Pte. Ltd.
// SPDX-License-Identifier: MIT

package auth

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/larksuite/cli/errs"
	"github.com/larksuite/cli/internal/core"
	"github.com/larksuite/cli/internal/errclass"
	"github.com/larksuite/cli/internal/urlrewrite"
)

// Terminal registration outcomes, exposed for typed classification by callers.
var (
	ErrRegistrationDeniedByUser = errors.New("app registration denied by user")
	ErrRegistrationDenied       = errors.New("app registration denied")
	ErrRegistrationExpired      = errors.New("device code expired, please try again")
	ErrRegistrationTimedOut     = errors.New("app registration timed out, please try again")
)

// AppRegistrationRemoteError preserves structured registration failures that
// need command-specific recovery guidance.
type AppRegistrationRemoteError struct {
	Code        int
	Description string
}

func (e *AppRegistrationRemoteError) Error() string {
	if e == nil {
		return ""
	}
	if e.Description != "" {
		return e.Description
	}
	if e.Code != 0 {
		return fmt.Sprintf("app registration failed with code %d", e.Code)
	}
	return "app registration failed"
}

// Protocol defaults, mirroring the official SDK registration flow.
const (
	registrationBootstrapBrand = core.BrandFeishu
	defaultPollIntervalSeconds = 5
	defaultExpireInSeconds     = 600
	beginRequestTimeout        = 30 * time.Second
	maxPollIntervalSeconds     = 60
)

// normalizedInterval clamps a non-positive poll interval to the protocol default.
func normalizedInterval(v int) int {
	if v <= 0 {
		return defaultPollIntervalSeconds
	}
	return v
}

// normalizedExpireIn clamps a non-positive expiry budget to the protocol default.
func normalizedExpireIn(v int) int {
	if v <= 0 {
		return defaultExpireInSeconds
	}
	return v
}

// registrationContextError maps a done context to its terminal reason, keeping the cause.
func registrationContextError(ctx context.Context) error {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return fmt.Errorf("%w: %w", ErrRegistrationTimedOut, ctx.Err())
	}
	return fmt.Errorf("app registration cancelled: %w", ctx.Err())
}

// AppRegistrationResponse is the response from the app registration begin endpoint.
type AppRegistrationResponse struct {
	DeviceCode              string
	UserCode                string
	VerificationUri         string
	VerificationUriComplete string
	ExpiresIn               int
	Interval                int
	RequestedAuthMethod     string
}

// AppRegistrationResult is the result of a successful app registration poll.
type AppRegistrationResult struct {
	ClientID     string          `json:"client_id"`
	ClientSecret string          `json:"client_secret"`
	UserInfo     *AppRegUserInfo `json:"user_info"`
}

// AppRegUserInfo contains user info returned from app registration.
type AppRegUserInfo struct {
	OpenID      string `json:"open_id"`
	TenantBrand string `json:"tenant_brand"` // "feishu" or "lark"
}

// appRegistrationEndpoint returns the brand's accounts registration endpoint.
func appRegistrationEndpoint(brand core.LarkBrand) string {
	return core.ResolveEndpoints(brand).Accounts + PathAppRegistration
}

// AppRegistrationInit is the response from the app registration init endpoint.
type AppRegistrationInit struct {
	Nonce                string
	SupportedAuthMethods []string // e.g. ["client_secret", "private_key_jwt_local_keypair"]
}

// AppRegistrationBeginOptions parametrizes the registration begin request.
type AppRegistrationBeginOptions struct {
	AuthMethod      string // client_secret or private_key_jwt_local_keypair
	AuthAttestation string // private_key_jwt_local_keypair attestation JWT
	TargetAppID     string // existing app to update; empty creates a new app
}

func appRegistrationRemoteError(data map[string]interface{}) *AppRegistrationRemoteError {
	code := getInt(data, "code", 0)
	if code == 0 {
		return nil
	}
	description := getStr(data, "msg")
	return &AppRegistrationRemoteError{
		Code:        code,
		Description: description,
	}
}

// RequestAppRegistrationInit performs the init step of the registration flow,
// returning a server nonce (to be embedded in a TEE-signed attestation JWT) and
// the auth methods the server supports for this archetype.
func RequestAppRegistrationInit(ctx context.Context, httpClient *http.Client) (*AppRegistrationInit, error) {
	// Registration always begins against the feishu accounts host (mirrors begin).
	endpoint := appRegistrationEndpoint(registrationBootstrapBrand)
	ctx, cancel := context.WithTimeout(ctx, beginRequestTimeout)
	defer cancel()

	form := url.Values{}
	form.Set("action", "init")
	form.Set("archetype", "PersonalAgent")

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	logHTTPResponse(resp)

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("app registration init failed: read body: %w", err)
	}

	var data map[string]interface{}
	if err := json.Unmarshal(body, &data); err != nil {
		return nil, fmt.Errorf("app registration init failed: HTTP %d – response not JSON", resp.StatusCode)
	}
	if remoteErr := appRegistrationRemoteError(data); remoteErr != nil {
		return nil, remoteErr
	}

	if _, hasError := data["error"]; resp.StatusCode >= 400 || hasError {
		msg := getStr(data, "error_description")
		if msg == "" {
			msg = getStr(data, "error")
		}
		if msg == "" {
			msg = "Unknown error"
		}
		return nil, fmt.Errorf("app registration init failed: %s", msg)
	}

	out := &AppRegistrationInit{Nonce: getStr(data, "nonce")}
	if methods, ok := data["supported_auth_methods"].([]interface{}); ok {
		for _, m := range methods {
			if s, ok := m.(string); ok {
				out.SupportedAuthMethods = append(out.SupportedAuthMethods, s)
			}
		}
	}
	if out.Nonce == "" {
		return nil, fmt.Errorf("app registration init failed: server returned no nonce")
	}
	return out, nil
}

// RequestAppRegistration initiates the app registration device flow (begin step).
// The registration protocol always bootstraps on Feishu; brand selects the
// user-facing verification host. The request is bounded by ctx and a timeout.
func RequestAppRegistration(ctx context.Context, httpClient *http.Client, brand core.LarkBrand, opts AppRegistrationBeginOptions, errOut io.Writer) (*AppRegistrationResponse, error) {
	if errOut == nil {
		errOut = io.Discard
	}

	ctx, cancel := context.WithTimeout(ctx, beginRequestTimeout)
	defer cancel()

	ep := core.ResolveEndpoints(brand)
	endpoint := appRegistrationEndpoint(registrationBootstrapBrand)

	form := url.Values{}
	form.Set("action", "begin")
	form.Set("archetype", "PersonalAgent")
	form.Set("auth_method", opts.AuthMethod)
	form.Set("request_user_info", "open_id tenant_brand")
	if opts.AuthAttestation != "" {
		form.Set("auth_attestation", opts.AuthAttestation)
	}
	if opts.TargetAppID != "" {
		form.Set("client_id", opts.TargetAppID)
	}

	req, err := http.NewRequestWithContext(ctx, "POST", endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	logHTTPResponse(resp)

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("app registration failed: read body: %w", err)
	}

	var data map[string]interface{}
	if err := json.Unmarshal(body, &data); err != nil {
		return nil, fmt.Errorf("app registration failed: HTTP %d – response not JSON", resp.StatusCode)
	}
	if remoteErr := appRegistrationRemoteError(data); remoteErr != nil {
		return nil, remoteErr
	}

	_, hasError := data["error"]
	if resp.StatusCode >= 400 || hasError {
		msg := getStr(data, "error_description")
		if msg == "" {
			msg = getStr(data, "error")
		}
		if msg == "" {
			msg = "Unknown error"
		}
		return nil, fmt.Errorf("app registration failed: %s", msg)
	}

	// The protocol field is expire_in; accept the legacy expires_in spelling,
	// then normalize to protocol defaults.
	expiresIn := getInt(data, "expire_in", 0)
	if expiresIn <= 0 {
		expiresIn = getInt(data, "expires_in", 0)
	}
	expiresIn = normalizedExpireIn(expiresIn)
	interval := normalizedInterval(getInt(data, "interval", 0))

	deviceCode := getStr(data, "device_code")
	if deviceCode == "" {
		return nil, fmt.Errorf("app registration failed: response missing device_code")
	}

	userCode := getStr(data, "user_code")
	// The confirmation page is CLI-owned presentation (shown as a link/QR code,
	// never fetched), so it passes through the URL rewrite extension.
	verificationUriComplete := urlrewrite.Rewrite(fmt.Sprintf("%s/page/cli?user_code=%s", ep.Open, userCode))

	return &AppRegistrationResponse{
		DeviceCode:              deviceCode,
		UserCode:                userCode,
		VerificationUri:         getStr(data, "verification_uri"),
		VerificationUriComplete: verificationUriComplete,
		ExpiresIn:               expiresIn,
		Interval:                interval,
		RequestedAuthMethod:     opts.AuthMethod,
	}, nil
}

func registrationResultComplete(result *AppRegistrationResult, requestedAuthMethod string) bool {
	if result.ClientID == "" {
		return false
	}
	return result.ClientSecret != "" || requestedAuthMethod == core.AuthMethodPrivateKeyJWTLocalKeyPair
}

// BuildVerificationURL appends CLI tracking parameters to the verification URL.
// When targetAppID is non-empty, it is also included so the launcher can lock
// authorization to that existing app.
func BuildVerificationURL(baseURL, cliVersion, targetAppID string) string {
	u, err := url.Parse(baseURL)
	if err != nil {
		return appendVerificationURLFallback(baseURL, cliVersion, targetAppID)
	}
	q := u.Query()
	if q.Get("lpv") == "" {
		q.Set("lpv", cliVersion)
	}
	if q.Get("ocv") == "" {
		q.Set("ocv", cliVersion)
	}
	if q.Get("from") == "" {
		q.Set("from", "cli")
	}
	if targetAppID != "" && q.Get("clientID") == "" {
		q.Set("clientID", targetAppID)
	}
	u.RawQuery = q.Encode()
	return u.String()
}

func appendVerificationURLFallback(baseURL, cliVersion, targetAppID string) string {
	sep := "&"
	if !strings.Contains(baseURL, "?") {
		sep = "?"
	}
	out := baseURL + sep + "lpv=" + url.QueryEscape(cliVersion) +
		"&ocv=" + url.QueryEscape(cliVersion) +
		"&from=cli"
	if targetAppID != "" && !strings.Contains(baseURL, "clientID=") {
		out += "&clientID=" + url.QueryEscape(targetAppID)
	}
	return out
}

type registrationPollResponse struct {
	AppRegistrationResult
	httpStatus       int
	Code             *int   `json:"code"`
	Message          string `json:"msg"`
	OAuthError       string `json:"error"`
	ErrorDescription string `json:"error_description"`
	StatusMessage    string `json:"status_message"`
}

func pollOnce(ctx context.Context, httpClient *http.Client, brand core.LarkBrand, deviceCode string) (registrationPollResponse, error) {
	var poll registrationPollResponse
	form := url.Values{}
	form.Set("action", "poll")
	form.Set("device_code", deviceCode)

	req, err := http.NewRequestWithContext(ctx, "POST", appRegistrationEndpoint(brand), strings.NewReader(form.Encode()))
	if err != nil {
		return poll, fmt.Errorf("poll request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := httpClient.Do(req)
	if err != nil {
		return poll, fmt.Errorf("poll network error: %w", err)
	}
	defer resp.Body.Close()
	logHTTPResponse(resp)
	poll.httpStatus = resp.StatusCode

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return poll, fmt.Errorf("poll read error: %w", err)
	}
	poll.Code = new(int)
	err = json.Unmarshal(body, &poll)
	if err != nil || (poll.Code != nil && *poll.Code != 0) {
		var envelope map[string]any
		if json.Unmarshal(body, &envelope) == nil {
			if detail, ok := envelope["error"].(map[string]any); ok && getInt(envelope, "code", 0) == 0 {
				envelope["code"] = detail["code"]
			}
			policyErr := errclass.BuildAPIError(envelope, errclass.ClassifyContext{})
			if problem, ok := errs.ProblemOf(policyErr); ok && problem.Category == errs.CategoryPolicy && problem.Subtype == errs.SubtypeAccessDenied {
				if poll.ErrorDescription != "" {
					problem.Message = poll.ErrorDescription
				} else if poll.StatusMessage != "" && poll.Message == "" {
					problem.Message = poll.StatusMessage
				}
				problem.Hint = cmp.Or(problem.Hint, getStr(envelope, "hint"), getStr(envelope, "cli_hint"))
				return poll, policyErr
			}
		}
	}
	if err != nil {
		return poll, fmt.Errorf("poll parse error: %w", err)
	}
	if poll.Code == nil {
		return poll, errors.New("poll parse error: null code")
	}
	return poll, nil
}

// RegisterAppWithDiscovery polls for credentials, mirroring the official SDK
// flow: the first poll and the (at most one) cross-brand switch are immediate,
// non-error responses without complete credentials keep polling, and one
// deadline from the begin expiry bounds all waits and in-flight requests.
// The returned brand is the one the credentials were issued on.
func RegisterAppWithDiscovery(ctx context.Context, httpClient *http.Client, resp *AppRegistrationResponse, errOut io.Writer) (*AppRegistrationResult, core.LarkBrand, error) {
	if errOut == nil {
		errOut = io.Discard
	}

	// Interval and expiry arrive normalized from begin-response parsing
	// (normalizedInterval floors them there); the loop trusts them as-is.
	interval := resp.Interval
	ctx, cancel := context.WithDeadline(ctx,
		time.Now().Add(time.Duration(resp.ExpiresIn)*time.Second))
	defer cancel()

	currentBrand := registrationBootstrapBrand
	effectiveBrand := currentBrand
	switched := false
	waitBeforePoll := false

	for {
		if waitBeforePoll {
			select {
			case <-time.After(time.Duration(interval) * time.Second):
			case <-ctx.Done():
				return nil, effectiveBrand, registrationContextError(ctx)
			}
		}
		waitBeforePoll = true
		if ctx.Err() != nil {
			return nil, effectiveBrand, registrationContextError(ctx)
		}

		poll, err := pollOnce(ctx, httpClient, currentBrand, resp.DeviceCode)
		status := poll.httpStatus
		httpDenied := status == http.StatusForbidden || status == http.StatusUnauthorized
		if err != nil {
			if errs.IsSecurityPolicy(err) {
				return nil, effectiveBrand, err
			}
			if httpDenied {
				return nil, effectiveBrand, errs.NewAPIError(errs.SubtypeUnknown, "app registration failed: HTTP %d", status).WithCause(err)
			}
			fmt.Fprintf(errOut, "[lark-cli] [WARN] app-registration: %v\n", err)
			interval = minInt(interval+1, maxPollIntervalSeconds)
			continue
		}
		code := *poll.Code
		if errclass.IsClientAssertionPublicKeyError(code) {
			return nil, effectiveBrand, &AppRegistrationRemoteError{Code: code, Description: cmp.Or(poll.Message, poll.ErrorDescription)}
		}
		switch poll.OAuthError {
		case "access_denied":
			if reason := cmp.Or(poll.StatusMessage, poll.ErrorDescription, poll.Message); reason != "" {
				return nil, effectiveBrand, errs.NewAuthenticationError(errs.SubtypeUnknown, "%v: %s", ErrRegistrationDenied, reason).
					WithCode(code).WithCause(ErrRegistrationDenied)
			}
			return nil, effectiveBrand, errs.NewAuthenticationError(errs.SubtypeUnknown, "%v", ErrRegistrationDeniedByUser).
				WithCode(code).WithCause(ErrRegistrationDeniedByUser)
		case "expired_token", "invalid_grant":
			return nil, effectiveBrand, ErrRegistrationExpired
		case "":
			if httpDenied {
				return nil, effectiveBrand, errs.NewAPIError(errs.SubtypeUnknown, "app registration failed: HTTP %d: %s", status,
					cmp.Or(poll.StatusMessage, poll.ErrorDescription, poll.Message, http.StatusText(status))).WithCode(code)
			}
		case "authorization_pending", "slow_down":
		default:
			return nil, effectiveBrand, errs.NewAuthenticationError(errs.SubtypeUnknown, "app registration failed: %s",
				cmp.Or(poll.ErrorDescription, poll.Message, poll.OAuthError)).WithCode(code)
		}

		if !switched && poll.UserInfo != nil && poll.UserInfo.TenantBrand != "" {
			if actual := core.ParseBrand(poll.UserInfo.TenantBrand); actual != currentBrand {
				currentBrand = actual
				effectiveBrand = actual
				switched = true
				waitBeforePoll = false
				continue
			}
		}
		if poll.OAuthError == "slow_down" {
			interval = minInt(interval+5, maxPollIntervalSeconds)
			fmt.Fprintf(errOut, "[lark-cli] app-registration: slow_down, interval increased to %ds\n", interval)
		}
		if poll.OAuthError != "" || status < 200 || status >= 300 || code != 0 || !registrationResultComplete(&poll.AppRegistrationResult, resp.RequestedAuthMethod) {
			continue
		}
		if poll.UserInfo != nil && poll.UserInfo.TenantBrand != "" && core.ParseBrand(poll.UserInfo.TenantBrand) != effectiveBrand {
			return nil, effectiveBrand, fmt.Errorf("app registration returned credentials with a contradictory tenant brand %q", poll.UserInfo.TenantBrand)
		}
		return &poll.AppRegistrationResult, effectiveBrand, nil
	}
}
