// Copyright (c) 2026 Lark Technologies Pte. Ltd.
// SPDX-License-Identifier: MIT

package auth

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/larksuite/cli/errs"
	extcred "github.com/larksuite/cli/extension/credential"
	"github.com/larksuite/cli/internal/auth/jwt"
	"github.com/larksuite/cli/internal/core"
	"github.com/larksuite/cli/internal/dpop"
	"github.com/larksuite/cli/internal/errclass"
	"github.com/larksuite/cli/internal/keysigner"
	"github.com/larksuite/cli/internal/keysigner/authhelper"
)

// DeviceFlow carries the app credentials and proof policy for a device login.
type DeviceFlow struct {
	HTTPClient           *http.Client
	ClientAuth           ClientAuth
	Brand                core.LarkBrand
	DPoPMode             core.DPoPMode
	ProofProviderConfigs ProofProviderConfigList
	ErrOut               io.Writer

	keyStore *dpop.KeyStore
}

// DeviceAuthResponse is the response from the device authorization endpoint.
type DeviceAuthResponse struct {
	DeviceCode              string `json:"device_code"`
	UserCode                string `json:"user_code"`
	VerificationUri         string `json:"verification_uri"`
	VerificationUriComplete string `json:"verification_uri_complete"`
	ExpiresIn               int    `json:"expires_in"`
	Interval                int    `json:"interval"`
	ProofProvider           string `json:"-"` // Selected locally for polling this device code.
	AuthHelperEndpoint      string `json:"-"`
	// Only this invocation's grant carries the policy re-queried during authorization.
	refreshedProviders ProofProviderConfigList
}

// DeviceFlowTokenData contains the token data from a successful device flow.
type DeviceFlowTokenData struct {
	AccessToken      string
	RefreshToken     string
	ExpiresIn        int
	RefreshExpiresIn int
	Scope            string
	TokenType        string
	StatusMessage    string
	DPoP             *dpop.Binding
}

const (
	deviceFlowErrorDPoPKeyUnavailable      = "dpop_key_unavailable"
	deviceFlowErrorDPoPKeyGenerationFailed = "dpop_key_generation_failed"
	deviceFlowErrorDPoPKeyCleanupFailed    = "dpop_key_cleanup_failed"
)

// DeviceFlowResult is the result of polling the token endpoint.
type DeviceFlowResult struct {
	OK      bool
	Token   *DeviceFlowTokenData
	Error   string
	Message string
	Err     error
}

// OAuthEndpoints contains the OAuth endpoint URLs.
type OAuthEndpoints struct {
	DeviceAuthorization string
	Revoke              string
	Token               string
}

// ResolveOAuthEndpoints resolves OAuth endpoint URLs based on brand.
func ResolveOAuthEndpoints(brand core.LarkBrand) OAuthEndpoints {
	ep := core.ResolveEndpoints(brand)
	return OAuthEndpoints{
		DeviceAuthorization: ep.Accounts + PathDeviceAuthorization,
		Revoke:              ep.Accounts + PathOAuthRevoke,
		Token:               ep.Accounts + core.OAuthTokenV3Path,
	}
}

// Authorize requests a device code and records the proof provider that obtained it.
func (f DeviceFlow) Authorize(ctx context.Context, scope string) (*DeviceAuthResponse, error) {
	var grant *DeviceAuthResponse
	refreshed, err := f.tryProviders(ctx, DeviceAuthResponse{}, func(p ProofProviderConfig) error {
		var err error
		grant, err = f.authorizeWithProvider(ctx, scope, p)
		return err
	})
	if grant != nil {
		grant.refreshedProviders = refreshed
	}
	return grant, err
}

// PollToken exchanges the device code using the proof policy for this login.
func (f DeviceFlow) PollToken(ctx context.Context, grant DeviceAuthResponse) (*DeviceFlowResult, error) {
	var result *DeviceFlowResult
	_, err := f.tryProviders(ctx, grant, func(p ProofProviderConfig) error {
		var err error
		result, err = f.pollWithProvider(ctx, grant, p)
		if err == nil && result != nil && errors.Is(result.Err, dpop.ErrProofUnavailable) {
			return result.Err
		}
		return err
	})
	return result, err
}

func (f DeviceFlow) tryProviders(ctx context.Context, grant DeviceAuthResponse, attempt func(ProofProviderConfig) error) (ProofProviderConfigList, error) {
	providers := f.ProofProviderConfigs
	if grant.refreshedProviders != nil {
		providers = grant.refreshedProviders
	}
	if grant.ProofProvider == dpop.AuthHelperProviderName {
		p, err := providers.boundAuthHelper(grant.AuthHelperEndpoint)
		if err != nil {
			return nil, err
		}
		return nil, attempt(p)
	}
	if grant.ProofProvider == dpop.DeviceCertProviderName {
		matched := slices.DeleteFunc(slices.Clone(providers), func(p ProofProviderConfig) bool {
			return p.Name != dpop.DeviceCertProviderName
		})
		return nil, matched.Try(ctx, dpop.DeviceCertProviderName, len(providers) > 0, f.ErrOut, nil, attempt)
	}
	if grant.DeviceCode != "" && grant.ProofProvider == "" {
		return nil, attempt(ProofProviderConfig{})
	}
	preferred, err := providers.Preferred(f.Brand, f.ClientAuth.AppID)
	if err != nil {
		return nil, err
	}
	var refreshed ProofProviderConfigList
	err = providers.Try(ctx, preferred, preferred != "", f.ErrOut, func(failure error) (ProofProviderConfigList, error) {
		var queryErr error
		refreshed, queryErr = RequeryAfterHelperFailure(ctx, f.HTTPClient, f.Brand, f.ClientAuth, failure, f.ErrOut)
		return refreshed, queryErr
	}, attempt)
	return refreshed, err
}

func (f DeviceFlow) authorizeWithProvider(ctx context.Context, scope string, p ProofProviderConfig) (*DeviceAuthResponse, error) {
	httpClient := f.HTTPClient
	if p.Name == dpop.DeviceCertProviderName {
		if _, err := dpop.NewDeviceCertProvider(p.DeviceCertSelector).RestoreDPoPKey(ctx, ""); err != nil {
			return nil, errs.NewAuthenticationError(errs.SubtypeDPoPProofFailed,
				"could not obtain the enterprise device certificate: %v", err).
				WithCause(errors.Join(dpop.ErrProofUnavailable, err)).
				WithHint("%s", dpop.DeviceCertUnavailableHint)
		}
	}
	ca := f.ClientAuth.WithProofProvider(p)
	endpoints := ResolveOAuthEndpoints(f.Brand)

	if !strings.Contains(scope, "offline_access") {
		if scope != "" {
			scope = scope + " offline_access"
		} else {
			scope = "offline_access"
		}
	}

	form := url.Values{}
	form.Set("client_id", ca.AppID)
	form.Set("scope", scope)
	if helper, ok := ca.AssertionProvider.(*AuthHelperAssertionProvider); ok {
		pair, err := helper.CreateASIAndDPoP(ctx, authhelper.TokenRequest{
			DPoPRequest:    authhelper.DPoPRequest{Identity: authhelper.Identity{ClientID: ca.AppID, CredentialType: extcred.TokenTypeUAT}, HTM: http.MethodPost, HTU: endpoints.DeviceAuthorization},
			TokenOperation: string(dpop.TokenAcquire),
		})
		if err != nil {
			proofErr := authhelper.ProofError(errs.SubtypeClientAssertionFailed, err)
			if errors.Is(err, authhelper.ErrEndpointUnavailable) {
				return nil, errors.Join(proofErr, dpop.ErrProofUnavailable)
			}
			return nil, proofErr
		}
		form.Set("client_assertion_type", jwt.ClientAssertionType)
		form.Set("client_assertion", pair.ASIToken)
	} else if ca.AssertionProvider != nil {
		if _, err := ca.ApplyTokenAuth(ctx, form, core.ClientAssertionAudience(f.Brand), extcred.TokenTypeUAT, nil); err != nil {
			return nil, err
		}
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoints.DeviceAuthorization, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if ca.AssertionProvider == nil {
		basicAuth := base64.StdEncoding.EncodeToString([]byte(ca.AppID + ":" + ca.AppSecret))
		req.Header.Set("Authorization", "Basic "+basicAuth)
	}

	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	logHTTPResponse(resp)

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("Device authorization failed: read body: %w", err)
	}

	var data map[string]interface{}
	if err := json.Unmarshal(body, &data); err != nil {
		return nil, fmt.Errorf("Device authorization failed: HTTP %d – response not JSON", resp.StatusCode)
	}

	if err := errclass.BuildPolicyError(data); err != nil {
		return nil, err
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
		return nil, fmt.Errorf("Device authorization failed: %s", msg)
	}

	expiresIn := getInt(data, "expires_in", 240)
	interval := getInt(data, "interval", 5)

	verificationUri := getStr(data, "verification_uri")
	verificationUriComplete := getStr(data, "verification_uri_complete")
	if verificationUriComplete == "" {
		verificationUriComplete = verificationUri
	}

	return &DeviceAuthResponse{
		ProofProvider:           p.Name,
		AuthHelperEndpoint:      p.AuthHelper.Endpoint,
		DeviceCode:              getStr(data, "device_code"),
		UserCode:                getStr(data, "user_code"),
		VerificationUri:         verificationUri,
		VerificationUriComplete: verificationUriComplete,
		ExpiresIn:               expiresIn,
		Interval:                interval,
	}, nil
}

// Each attempt owns its uncommitted key. Only preferred local DPoP can fall back to Bearer.
func (f DeviceFlow) pollWithProvider(ctx context.Context, grant DeviceAuthResponse, provider ProofProviderConfig) (*DeviceFlowResult, error) {
	mode := core.EffectiveDPoPMode(f.DPoPMode)
	if dpop.IsEnterpriseProvider(provider.Name) {
		mode = core.DPoPModeRequired
		f.ClientAuth = f.ClientAuth.WithProofProvider(provider)
	}
	if mode == core.DPoPModeDisabled {
		return f.pollTokenEndpoint(ctx, grant, nil, nil, false)
	}
	if f.keyStore == nil {
		f.keyStore = dpop.NewKeyStore(nil)
	}
	requestSent := false
	var key *dpop.Key
	proofProvider, err := provider.ResolveDPoPProvider(f.keyStore, f.ClientAuth.AppID, extcred.TokenTypeUAT)
	if err != nil {
		return nil, err
	}
	recoveredSoftwareKeys, err := proofProvider.ProbeAndRecoverForReauthorization(ctx)
	if recoveredSoftwareKeys && f.ErrOut != nil {
		fmt.Fprintln(f.ErrOut, "[lark-cli] [WARN] auth login: removed unrecoverable DPoP software keys after their unlock secret was lost")
	}
	var result *DeviceFlowResult
	if err != nil {
		result = &DeviceFlowResult{
			OK:      false,
			Error:   deviceFlowErrorDPoPKeyUnavailable,
			Message: "DPoP key storage is unavailable",
			Err:     err,
		}
	} else if key, _, err = proofProvider.GenerateDPoPKey(ctx, ""); err != nil {
		if provider.Name == dpop.AuthHelperProviderName {
			return nil, err
		}
		if provider.Name == dpop.DeviceCertProviderName {
			return nil, errs.NewAuthenticationError(errs.SubtypeDPoPProofFailed,
				"could not obtain the enterprise device certificate: %v", err).
				WithCause(errors.Join(err, dpop.ErrProofUnavailable)).
				WithHint("%s", dpop.DeviceCertUnavailableHint)
		}
		result = &DeviceFlowResult{OK: false, Error: deviceFlowErrorDPoPKeyGenerationFailed, Message: "failed to generate DPoP key", Err: errs.NewAuthenticationError(
			errs.SubtypeDPoPProofFailed, "failed to generate DPoP key: %v", err).WithCause(err)}
	} else {
		var pollErr error
		result, pollErr = f.pollTokenEndpoint(ctx, grant, key, &requestSent, mode == core.DPoPModePreferred)
		if pollErr != nil {
			if cleanupErr := key.Delete(context.WithoutCancel(ctx)); cleanupErr != nil {
				return nil, errs.NewAuthenticationError(errs.SubtypeDPoPKeyMissing,
					"failed to clean up an uncommitted DPoP key: %v", cleanupErr).
					WithCause(errors.Join(pollErr, cleanupErr)).
					WithHint("%s", dpop.KeyStoreUnavailableHint)
			}
			return nil, pollErr
		}
		if !result.OK || result.Token == nil || result.Token.DPoP == nil {
			if cleanupErr := key.Delete(context.WithoutCancel(ctx)); cleanupErr != nil {
				if result != nil && result.OK && result.Token != nil && result.Token.DPoP == nil {
					if f.ErrOut != nil {
						fmt.Fprintln(f.ErrOut, "[lark-cli] [WARN] DPoP key cleanup failed after Bearer token issuance")
					}
					return result, nil
				}
				cleanupProblem := errs.NewAuthenticationError(errs.SubtypeDPoPKeyMissing,
					"failed to clean up an uncommitted DPoP key: %v", cleanupErr).
					WithCause(errors.Join(result.Err, cleanupErr)).
					WithHint("%s", dpop.KeyStoreUnavailableHint)
				if result == nil {
					result = &DeviceFlowResult{
						OK:      false,
						Error:   deviceFlowErrorDPoPKeyCleanupFailed,
						Message: "failed to clean up uncommitted DPoP key",
						Err:     cleanupProblem,
					}
				} else {
					result.Err = errors.Join(result.Err, cleanupProblem)
				}
			}
		}
	}
	if mode == core.DPoPModePreferred && ctx.Err() == nil && ((!requestSent && deviceFlowFallbackAllowed(result)) ||
		errors.Is(result.Err, dpop.ErrRepeatedInvalidProof)) {
		if errors.Is(result.Err, dpop.ErrRepeatedInvalidProof) && f.ErrOut != nil {
			fmt.Fprintf(f.ErrOut, "[lark-cli] [WARN] three consecutive %s responses; retrying new token issuance as Bearer\n", dpop.InvalidProofOAuthError)
		}
		if errors.Is(result.Err, keysigner.ErrCleanupFailed) && f.ErrOut != nil {
			fmt.Fprintln(f.ErrOut, "[lark-cli] [WARN] DPoP key cleanup failed; retrying new token issuance as Bearer")
		}
		return f.pollTokenEndpoint(ctx, grant, nil, nil, false)
	}
	return result, nil
}

func deviceFlowFallbackAllowed(result *DeviceFlowResult) bool {
	if result == nil || result.Err == nil {
		return false
	}
	if errors.Is(result.Err, context.Canceled) || errors.Is(result.Err, context.DeadlineExceeded) {
		return false
	}
	if errors.Is(result.Err, keysigner.ErrCleanupFailed) {
		return true
	}
	switch result.Error {
	case deviceFlowErrorDPoPKeyUnavailable, deviceFlowErrorDPoPKeyGenerationFailed:
		return true
	}
	if keysigner.CanFallback(result.Err) {
		return true
	}
	problem, ok := errs.ProblemOf(result.Err)
	return ok && (problem.Subtype == errs.SubtypeDPoPProofFailed || problem.Subtype == errs.SubtypeDPoPClockSyncFailed)
}

func (f DeviceFlow) pollTokenEndpoint(ctx context.Context, grant DeviceAuthResponse, proofKey *dpop.Key, requestSent *bool, allowProofFallback bool) (*DeviceFlowResult, error) {
	httpClient := f.HTTPClient
	errOut := f.ErrOut
	if errOut == nil {
		errOut = io.Discard
	}
	currentInterval := grant.Interval
	if currentInterval < 1 {
		currentInterval = 5
	}

	const maxPollInterval = 60
	const maxPollAttempts = 600

	endpoints := ResolveOAuthEndpoints(f.Brand)
	deadline := time.Now().Add(time.Duration(grant.ExpiresIn) * time.Second)
	attempts := 0
	invalidProofs := 0
	clockRecoveryUsed := false

	for time.Now().Before(deadline) && attempts < maxPollAttempts {
		attempts++

		select {
		case <-time.After(time.Duration(currentInterval) * time.Second):
		case <-ctx.Done():
			return &DeviceFlowResult{OK: false, Error: "expired_token", Message: "Polling was cancelled"}, nil
		}

		if proofKey != nil && attempts == 1 {
			if err := dpop.SynchronizeClock(ctx, httpClient, f.Brand, proofKey); err != nil {
				if ctx.Err() != nil {
					return &DeviceFlowResult{Error: string(errs.SubtypeDPoPClockSyncFailed), Err: err, Message: "Polling was cancelled"}, nil //nolint:nilerr // DPoP failures stay in DeviceFlowResult.Err for centralized key cleanup and fallback.
				}
				fmt.Fprintf(errOut, "[lark-cli] [WARN] device-flow: clock synchronization failed; continuing with the existing clock: %v\n", err)
			}
		}

		form := url.Values{}
		form.Set("grant_type", "urn:ietf:params:oauth:grant-type:device_code")
		form.Set("device_code", grant.DeviceCode)
		form.Set("client_id", f.ClientAuth.AppID)
		paired, err := f.ClientAuth.ApplyTokenAuth(ctx, form, core.ClientAssertionAudience(f.Brand), extcred.TokenTypeUAT, proofKey)
		if err != nil {
			return nil, err
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoints.Token, strings.NewReader(form.Encode()))
		if err != nil {
			continue
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if proofKey != nil {
			var proofErr error
			req, proofErr = PrepareFormTokenRequest(req, proofKey, form, paired)
			if proofErr != nil {
				if requestSent != nil && *requestSent {
					proofErr = errors.Join(proofErr, ErrGrantAttempted)
				}
				if paired {
					return nil, proofErr
				}
				return &DeviceFlowResult{OK: false, Error: string(errs.SubtypeDPoPProofFailed), Message: "failed to generate DPoP proof", Err: errs.NewAuthenticationError(
					errs.SubtypeDPoPProofFailed, "failed to generate Device Flow DPoP proof: %v", proofErr).WithCause(proofErr)}, nil
			}
		}

		if proofKey != nil && requestSent != nil {
			*requestSent = true
		}
		resp, err := httpClient.Do(req)
		localReceiveTime := time.Now()
		if err != nil {
			invalidProofs = 0
			if errors.Is(err, authhelper.ErrProofFailed) {
				return nil, errors.Join(err, ErrGrantAttempted)
			}
			if problem, ok := errs.ProblemOf(err); ok && problem.Category == errs.CategoryPolicy {
				return nil, err
			}
			if ctx.Err() != nil {
				return &DeviceFlowResult{OK: false, Error: "expired_token", Message: "Polling was cancelled"}, nil //nolint:nilerr // Cancellation is a device-flow result so callers preserve polling cleanup and output semantics.
			}
			fmt.Fprintf(errOut, "[lark-cli] [WARN] device-flow: poll network error: %v\n", err)
			currentInterval = minInt(currentInterval+1, maxPollInterval)
			continue
		}
		logHTTPResponse(resp)

		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			invalidProofs = 0
			fmt.Fprintf(errOut, "[lark-cli] [WARN] device-flow: poll read error: %v\n", err)
			currentInterval = minInt(currentInterval+1, maxPollInterval)
			continue
		}

		var data map[string]interface{}
		if err := json.Unmarshal(body, &data); err != nil {
			invalidProofs = 0
			fmt.Fprintf(errOut, "[lark-cli] [WARN] device-flow: poll parse error: %v\n", err)
			currentInterval = minInt(currentInterval+1, maxPollInterval)
			continue
		}
		if err := errclass.BuildPolicyError(data); err != nil {
			return nil, err
		}

		// Project the response fields used by the issuance fallback policy.
		var rejection struct {
			Error string `json:"error"`
			Code  int    `json:"code"`
		}
		if proofKey != nil && allowProofFallback && json.Unmarshal(body, &rejection) == nil &&
			rejection.Error == dpop.InvalidProofOAuthError {
			invalidProofs++
			if invalidProofs == 3 {
				return &DeviceFlowResult{Error: dpop.InvalidProofOAuthError, Err: errs.NewAuthenticationError(
					errs.SubtypeDPoPTokenRejected, "Token Endpoint rejected three consecutive DPoP proofs").
					WithCode(rejection.Code).WithCause(dpop.ErrRepeatedInvalidProof)}, nil
			}
			if !clockRecoveryUsed {
				if serverTime, dateErr := http.ParseTime(resp.Header.Get("Date")); dateErr == nil {
					proofKey.Clock().SetServerTime(serverTime, localReceiveTime)
					clockRecoveryUsed = true
				}
			}
			continue
		}
		invalidProofs = 0
		errStr := getStr(data, "error")
		code := getInt(data, "code", 0)
		if proofKey != nil && dpop.IsClockRecoverySignal(code, errStr) {
			if clockRecoveryUsed {
				return &DeviceFlowResult{OK: false, Error: dpop.InvalidProofOAuthError, Message: "Token Endpoint rejected DPoP proof after clock recovery", Err: errs.NewAuthenticationError(
					errs.SubtypeDPoPTokenRejected, "Token Endpoint rejected DPoP proof after clock recovery").
					WithCode(code).
					WithCause(dpop.ErrInvalidProofResponse).
					WithHint("correct the system clock and retry authorization")}, nil
			}
			serverTime, dateErr := http.ParseTime(resp.Header.Get("Date"))
			if dateErr != nil {
				return &DeviceFlowResult{OK: false, Error: dpop.InvalidProofOAuthError, Message: "Token Endpoint did not provide a valid server time", Err: errs.NewAuthenticationError(
					errs.SubtypeDPoPClockSyncFailed, "Token Endpoint rejected DPoP proof and did not provide a valid server time").
					WithCode(code).WithCause(errors.Join(dpop.ErrInvalidProofResponse, dateErr)).WithHint("correct the system clock and retry authorization")}, nil
			}
			proofKey.Clock().SetServerTime(serverTime, localReceiveTime)
			clockRecoveryUsed = true
			continue
		}

		if errStr == "" && getStr(data, "access_token") != "" {
			tokenType := getStr(data, "token_type")
			if proofKey != nil && !strings.EqualFold(tokenType, dpop.TokenType) {
				if !allowProofFallback || !strings.EqualFold(tokenType, StoredTokenTypeBearer) {
					return &DeviceFlowResult{OK: false, Error: string(errs.SubtypeDPoPRequired), Message: "Token Endpoint returned a Bearer token for a DPoP request", Err: errs.NewAuthenticationError(
						errs.SubtypeDPoPRequired, "Token Endpoint returned %q token_type for a DPoP request", tokenType).
						WithHint("run `lark-cli config set dpop disabled`, then restart authorization")}, nil
				}
			}
			if proofKey == nil && strings.EqualFold(tokenType, dpop.TokenType) {
				return &DeviceFlowResult{OK: false, Error: string(errs.SubtypeDPoPKeyMissing), Message: "Token Endpoint returned a DPoP token without a local key", Err: errs.NewAuthenticationError(
					errs.SubtypeDPoPKeyMissing, "Token Endpoint returned a DPoP token for a request that had no proof key").
					WithHint("enable DPoP and restart authorization so the CLI can bind a key")}, nil
			}
			fmt.Fprintf(errOut, "[lark-cli] device-flow: token response received\n")
			accessToken := getStr(data, "access_token")
			var binding *dpop.Binding
			if proofKey != nil && strings.EqualFold(tokenType, dpop.TokenType) {
				binding, err = dpop.NewBinding(accessToken, proofKey)
				if err != nil {
					return &DeviceFlowResult{OK: false, Error: "dpop_binding_failed", Message: "failed to bind DPoP token", Err: errs.NewAuthenticationError(
						errs.SubtypeDPoPProofFailed, "failed to bind Device Flow token: %v", err).WithCause(err)}, nil
				}
			}
			refreshToken := getStr(data, "refresh_token")
			tokenExpiresIn := getInt(data, "expires_in", 7200)
			refreshExpiresIn := getInt(data, "refresh_token_expires_in", 604800)
			if refreshToken == "" {
				fmt.Fprintf(errOut, "[lark-cli] [WARN] device-flow: no refresh_token in response\n")
				refreshExpiresIn = tokenExpiresIn
			}
			return &DeviceFlowResult{
				OK: true,
				Token: &DeviceFlowTokenData{
					AccessToken:      accessToken,
					RefreshToken:     refreshToken,
					ExpiresIn:        tokenExpiresIn,
					RefreshExpiresIn: refreshExpiresIn,
					Scope:            getStr(data, "scope"),
					StatusMessage:    getStr(data, "status_message"),
					TokenType:        tokenType,
					DPoP:             binding,
				},
			}, nil
		}

		switch errStr {
		case "authorization_pending":
			continue
		case "slow_down":
			currentInterval = minInt(currentInterval+5, maxPollInterval)
			fmt.Fprintf(errOut, "[lark-cli] device-flow: slow_down, interval increased to %ds\n", currentInterval)
			continue
		case "access_denied":
			msg := getStr(data, "error_description")
			if msg == "" {
				msg = "Authorization denied by user"
			}
			return &DeviceFlowResult{OK: false, Error: "access_denied", Message: msg}, nil
		case "expired_token", "invalid_grant":
			msg := getStr(data, "error_description")
			if msg == "" {
				msg = "Device code expired, please try again"
			}
			return &DeviceFlowResult{OK: false, Error: "expired_token", Message: msg}, nil
		}

		desc := getStr(data, "error_description")
		if desc == "" {
			desc = errStr
		}
		if desc == "" {
			desc = "Unknown error"
		}
		fmt.Fprintf(errOut, "[lark-cli] [WARN] device-flow: unexpected error: error=%s, desc=%s\n", errStr, desc)
		return &DeviceFlowResult{OK: false, Error: "expired_token", Message: desc}, nil
	}

	if attempts >= maxPollAttempts {
		fmt.Fprintf(errOut, "[lark-cli] [WARN] device-flow: max poll attempts (%d) reached\n", maxPollAttempts)
	}
	return &DeviceFlowResult{OK: false, Error: "expired_token", Message: "Authorization timed out, please try again"}, nil
}

// helpers

// minInt returns the smaller of a or b.
func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// getStr retrieves a string value from a map, returning an empty string if not found or not a string.
func getStr(m map[string]interface{}, key string) string {
	if v, ok := m[key]; ok {
		if s, ok := v.(string); ok {
			return s
		}
	}
	return ""
}

// getInt retrieves an integer value from a map, returning a fallback value if not found or not a number.
func getInt(m map[string]interface{}, key string, fallback int) int {
	if v, ok := m[key]; ok {
		switch n := v.(type) {
		case float64:
			return int(n)
		case int:
			return n
		}
	}
	return fallback
}
