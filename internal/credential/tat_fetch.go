// Copyright (c) 2026 Lark Technologies Pte. Ltd.
// SPDX-License-Identifier: MIT

package credential

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/larksuite/cli/errs"
	extcred "github.com/larksuite/cli/extension/credential"
	"github.com/larksuite/cli/internal/auth"
	"github.com/larksuite/cli/internal/auth/jwt"
	"github.com/larksuite/cli/internal/core"
	"github.com/larksuite/cli/internal/dpop"
	"github.com/larksuite/cli/internal/errclass"
)

type tatResponse struct {
	Code             int    `json:"code"`
	AccessToken      string `json:"access_token"`
	ExpiresIn        int64  `json:"expires_in"`
	Error            string `json:"error"`
	ErrorDescription string `json:"error_description"`
	Msg              string `json:"msg"`
	StatusMessage    string `json:"status_message"`
	TokenType        string `json:"token_type"`
}

type FetchedToken struct {
	AccessToken             string
	ExpiresIn               int64
	StatusMessage           string
	DPoP                    *dpop.Binding
	clientAssertionProvider string
	proofFallback           bool  // New issuance fell back after explicit proof rejections.
	localDPoPFallbackErr    error // Local DPoP setup failed before a Bearer fallback.
	clockSyncErr            error // Initial synchronization is best-effort; the caller may warn.
}

// tatDPoPAttempt records fallback provenance at the DPoP failure site. Application
// authentication can return the same error types and must never trigger fallback.
type tatDPoPAttempt struct {
	requestSent            bool
	localFailure           bool
	repeatedProofRejection bool
}

// FetchTAT selects a proof provider and serializes each issuance attempt per app.
// An empty preferred provider uses the app's saved preference.
// Without an enterprise provider, disabled mode skips DPoP key storage so
// config init can probe the application credentials alone.
// A non-empty status message is advisory and does not change the
// successful token result.
//
// A deterministic client-side rejection (e.g. invalid_client) returns the
// canonical typed error from classifyTATResponseCode — the SAME classification
// doResolveTAT (and thus every token-resolving command) produces, so callers
// see one consistent envelope. Transport failures, unreadable/unparseable
// bodies, and transient server-side failures (5xx / server_error) are returned
// raw (untyped), leaving them ambiguous. HTTP 429 is the exception: it carries
// typed retry metadata so callers can back off instead of treating it as a
// credential rejection.
//
// The caller owns the context timeout.
func FetchTAT(ctx context.Context, httpClient *http.Client, brand core.LarkBrand, ca auth.ClientAuth, mode core.DPoPMode, candidates auth.ProofProviderConfigList, preferred string, warnings io.Writer) (*FetchedToken, error) {
	if preferred == "" {
		var err error
		preferred, err = candidates.Preferred(brand, ca.AppID)
		if err != nil {
			return nil, err
		}
	}
	var token *FetchedToken
	err := candidates.Try(ctx, preferred, preferred != "", warnings, func(err error) (auth.ProofProviderConfigList, error) {
		return auth.RequeryAfterHelperFailure(ctx, httpClient, brand, ca, err, warnings)
	}, func(provider auth.ProofProviderConfig) error {
		return auth.WithTATIssuanceLock(ctx, ca.AppID, func() error {
			var issueErr error
			token, issueErr = fetchTAT(ctx, httpClient, brand, ca, mode, provider, nil)
			return issueErr
		})
	})
	return token, err
}

// fetchTAT runs under the issuance lock and reuses a stable per-app key handle.
// The resulting binding stays in memory with the cached TAT.
func fetchTAT(ctx context.Context, httpClient *http.Client, brand core.LarkBrand, ca auth.ClientAuth, mode core.DPoPMode, provider auth.ProofProviderConfig, keyStore *dpop.KeyStore) (result *FetchedToken, retErr error) {
	if dpop.IsEnterpriseProvider(provider.Name) {
		mode = core.DPoPModeRequired
		ca = ca.WithProofProvider(provider)
	}
	mode = core.EffectiveDPoPMode(mode)
	var proofKey *dpop.Key
	createdKey := false
	keepKey := false
	attempt := tatDPoPAttempt{}
	var clockSyncErr error
	defer func() {
		if createdKey && !keepKey {
			cleanupCtx := ctx
			if cleanupCtx == nil {
				cleanupCtx = context.Background()
			} else {
				cleanupCtx = context.WithoutCancel(cleanupCtx)
			}
			if cleanupErr := proofKey.Delete(cleanupCtx); cleanupErr != nil {
				if mode == core.DPoPModePreferred && result != nil && result.DPoP == nil && ctx.Err() == nil {
					return
				}
				result = nil
				retErr = errs.NewAuthenticationError(errs.SubtypeDPoPKeyMissing,
					"failed to clean up an uncommitted DPoP key: %v", cleanupErr).
					WithCause(errors.Join(retErr, cleanupErr)).
					WithHint("%s", dpop.KeyStoreUnavailableHint)
			}
		}
		// Preferred permits fallback after local DPoP failures before a Token
		// Endpoint request is sent, or after three explicit proof rejections.
		if mode == core.DPoPModePreferred && ((!attempt.requestSent && attempt.localFailure) || attempt.repeatedProofRejection) && retErr != nil && ctx.Err() == nil &&
			!errors.Is(retErr, context.Canceled) && !errors.Is(retErr, context.DeadlineExceeded) {
			fallbackErr := retErr
			result, retErr = requestTAT(ctx, httpClient, brand, ca, nil, nil, false, 0)
			if retErr == nil && result != nil {
				result.proofFallback = attempt.repeatedProofRejection
				if !attempt.repeatedProofRejection {
					result.localDPoPFallbackErr = fallbackErr
				}
			}
		}
	}()
	if mode.Enabled() {
		if keyStore == nil {
			keyStore = dpop.NewKeyStore(nil)
		}
		proofProvider, err := provider.ResolveDPoPProvider(keyStore, ca.AppID, extcred.TokenTypeTAT)
		if err != nil {
			return nil, err
		}
		proofKey, createdKey, err = proofProvider.GenerateDPoPKey(ctx, tatDPoPKeyID(brand, ca.AppID))
		if err != nil {
			attempt.localFailure = true
			if provider.Name == dpop.AuthHelperProviderName {
				return nil, err
			}
			if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return nil, err
			}
			if provider.Name == dpop.DeviceCertProviderName {
				return nil, errs.NewAuthenticationError(errs.SubtypeDPoPKeyMissing,
					"could not obtain the enterprise device certificate: %v", err).
					WithCause(errors.Join(err, dpop.ErrProofUnavailable)).
					WithHint("%s", dpop.DeviceCertUnavailableHint)
			}
			return nil, errs.NewAuthenticationError(errs.SubtypeDPoPKeyMissing,
				"failed to prepare replaceable DPoP key: %v", err).
				WithCause(err).
				WithHint("%s", dpop.KeyStorePreExchangeUnavailableHint)
		}
		if err := proofKey.Save(ctx); err != nil {
			attempt.localFailure = true
			return nil, errs.NewAuthenticationError(errs.SubtypeDPoPKeyMissing,
				"failed to persist DPoP key reference: %v", err).
				WithCause(err).
				WithHint("%s", dpop.KeyStorePreExchangeUnavailableHint)
		}
		clockSyncErr = dpop.SynchronizeClock(ctx, httpClient, brand, proofKey)
		if clockSyncErr != nil && ctx.Err() != nil {
			return nil, clockSyncErr
		}
		if clockSyncErr == nil {
			if err := proofKey.Save(ctx); err != nil {
				attempt.localFailure = true
				return nil, errs.NewAuthenticationError(errs.SubtypeDPoPKeyMissing,
					"failed to persist synchronized DPoP clock: %v", err).
					WithCause(err).
					WithHint("%s", dpop.KeyStorePreExchangeUnavailableHint)
			}
		}
	}
	invalidProofsLeft := 0
	if mode == core.DPoPModePreferred {
		invalidProofsLeft = 3
	}
	result, retErr = requestTAT(ctx, httpClient, brand, ca, proofKey, &attempt, false, invalidProofsLeft)
	if attempt.requestSent && errors.Is(retErr, dpop.ErrProofUnavailable) {
		// The Token Endpoint has already seen this grant, including during clock recovery.
		return nil, errors.Join(retErr, auth.ErrGrantAttempted)
	}
	if retErr == nil && result != nil {
		result.clockSyncErr = clockSyncErr
		keepKey = result.DPoP != nil
	}
	return result, retErr
}

func tatDPoPKeyID(brand core.LarkBrand, appID string) string {
	digest := sha256.Sum256([]byte(string(brand) + "\x00" + appID))
	return "tat-" + base64.RawURLEncoding.EncodeToString(digest[:])
}

func requestTAT(ctx context.Context, httpClient *http.Client, brand core.LarkBrand, ca auth.ClientAuth, proofKey *dpop.Key, attempt *tatDPoPAttempt, clockRetried bool, invalidProofsLeft int) (*FetchedToken, error) {
	ep := core.ResolveEndpoints(brand)
	endpoint := ep.Accounts + core.OAuthTokenV3Path

	form := url.Values{}
	form.Set("grant_type", "client_credentials")
	form.Set("client_id", ca.AppID)
	paired, err := ca.ApplyTokenAuth(ctx, form, core.ClientAssertionAudience(brand), extcred.TokenTypeTAT, proofKey)
	if err != nil {
		return nil, err
	}
	if form.Has("client_assertion_type") {
		form.Set("grant_type", jwt.GrantTypeJWTBearer)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if proofKey != nil {
		var proofErr error
		req, proofErr = auth.PrepareFormTokenRequest(req, proofKey, form, paired)
		if proofErr != nil {
			if paired {
				return nil, proofErr
			}
			if attempt != nil {
				attempt.localFailure = true
			}
			return nil, errs.NewAuthenticationError(errs.SubtypeDPoPProofFailed,
				"failed to generate TAT DPoP proof: %v", proofErr).WithCause(proofErr)
		}
	}

	if proofKey != nil && attempt != nil {
		attempt.requestSent = true
	}
	resp, err := httpClient.Do(req)
	localReceiveTime := time.Now()
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("failed to read TAT response: %w", err)
	}
	var result tatResponse
	decodeErr := json.Unmarshal(body, &result)
	if result.Code != 0 || decodeErr != nil {
		if err := errclass.DecodePolicyError(body); err != nil {
			return nil, err
		}
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		var rateLimitErr *errs.APIError
		if decodeErr == nil {
			desc := result.ErrorDescription
			if desc == "" {
				desc = result.Msg
			}
			classified := classifyTATResponseCode(result.Code, result.Error, desc, string(brand), ca.AppID)
			var apiErr *errs.APIError
			if errors.As(classified, &apiErr) &&
				apiErr.Subtype == errs.SubtypeRateLimit && apiErr.Retryable {
				rateLimitErr = apiErr
			}
		}

		if rateLimitErr == nil {
			rateLimitErr = errs.NewAPIError(errs.SubtypeRateLimit, "TAT endpoint rate limited (HTTP 429)").
				WithCode(http.StatusTooManyRequests).
				WithRetryable()
		}
		if retryAfter := tatRetryAfterSeconds(resp.Header); retryAfter > 0 {
			rateLimitErr.RetryAfterSeconds = retryAfter
			rateLimitErr.Hint = fmt.Sprintf("wait at least %d seconds before retrying; if throttling continues, use exponential backoff with jitter", retryAfter)
		} else {
			rateLimitErr.Hint = "use exponential backoff with jitter when retrying"
		}
		return nil, rateLimitErr
	}

	if decodeErr != nil {
		// An unparseable body is ambiguous (covers non-JSON error pages and
		// truncated payloads); stay untyped so probe callers treat it as noise.
		return nil, fmt.Errorf("failed to parse TAT response (HTTP %d): %w", resp.StatusCode, decodeErr)
	}
	if proofKey != nil && invalidProofsLeft > 0 && result.Error == dpop.InvalidProofOAuthError {
		invalidProofsLeft--
		if invalidProofsLeft == 0 {
			if attempt != nil {
				attempt.repeatedProofRejection = true
			}
			return nil, errs.NewAuthenticationError(errs.SubtypeDPoPTokenRejected,
				"Token Endpoint rejected three consecutive DPoP proofs").
				WithCode(result.Code).WithCause(dpop.ErrRepeatedInvalidProof)
		}
		if !clockRetried {
			if serverTime, dateErr := http.ParseTime(resp.Header.Get("Date")); dateErr == nil {
				proofKey.Clock().SetServerTime(serverTime, localReceiveTime)
				if err := proofKey.Save(ctx); err != nil {
					return nil, errs.NewAuthenticationError(errs.SubtypeDPoPKeyMissing,
						"failed to persist recovered DPoP clock: %v", err).WithCause(err)
				}
				clockRetried = true
			}
		}
		return requestTAT(ctx, httpClient, brand, ca, proofKey, attempt, clockRetried, invalidProofsLeft)
	}
	if dpop.IsClockRecoverySignal(result.Code, result.Error) && proofKey != nil {
		if clockRetried {
			return nil, errs.NewAuthenticationError(errs.SubtypeDPoPTokenRejected,
				"Token Endpoint rejected DPoP proof after clock recovery").
				WithCode(result.Code).
				WithCause(dpop.ErrInvalidProofResponse).
				WithHint("correct the system clock and retry")
		}
		serverTime, dateErr := http.ParseTime(resp.Header.Get("Date"))
		if dateErr != nil {
			return nil, errs.NewAuthenticationError(errs.SubtypeDPoPClockSyncFailed,
				"Token Endpoint rejected DPoP proof and did not provide a valid server time").
				WithCode(result.Code).WithCause(errors.Join(dpop.ErrInvalidProofResponse, dateErr)).
				WithHint("correct the system clock and retry")
		}
		proofKey.Clock().SetServerTime(serverTime, localReceiveTime)
		if err := proofKey.Save(ctx); err != nil {
			return nil, errs.NewAuthenticationError(errs.SubtypeDPoPKeyMissing,
				"failed to persist recovered DPoP clock: %v", err).
				WithCause(err).
				WithHint("%s", dpop.KeyStoreUnavailableHint)
		}
		return requestTAT(ctx, httpClient, brand, ca, proofKey, attempt, true, invalidProofsLeft)
	}

	if resp.StatusCode >= 200 && resp.StatusCode < 300 && result.Error == "" && result.Code == 0 && result.AccessToken != "" {
		if result.ExpiresIn <= 0 {
			return nil, fmt.Errorf("TAT response has invalid expires_in %d", result.ExpiresIn)
		}
		fetched := &FetchedToken{
			AccessToken:   result.AccessToken,
			ExpiresIn:     result.ExpiresIn,
			StatusMessage: result.StatusMessage,
		}
		if ca.AssertionProvider != nil {
			fetched.clientAssertionProvider = ca.AssertionProvider.Name()
		}
		if proofKey != nil {
			if strings.EqualFold(result.TokenType, auth.StoredTokenTypeBearer) && invalidProofsLeft > 0 {
				return fetched, nil
			}
			if !strings.EqualFold(result.TokenType, dpop.TokenType) {
				return nil, errs.NewAuthenticationError(errs.SubtypeDPoPRequired,
					"Token Endpoint returned %q token_type for a DPoP request", result.TokenType).
					WithHint("run `lark-cli config set dpop disabled`, then retry")
			}
			binding, bindErr := dpop.NewBinding(result.AccessToken, proofKey)
			if bindErr != nil {
				return nil, errs.NewAuthenticationError(errs.SubtypeDPoPProofFailed,
					"failed to bind tenant token: %v", bindErr).WithCause(bindErr)
			}

			fetched.DPoP = binding
		} else if strings.EqualFold(result.TokenType, dpop.TokenType) {
			return nil, errs.NewAuthenticationError(errs.SubtypeDPoPKeyMissing,
				"Token Endpoint returned a DPoP token for a request that had no proof key").
				WithHint("enable DPoP and retry so the CLI can bind a key")
		}
		return fetched, nil
	}

	// Transient/server-side failures stay untyped so probe callers stay silent and
	// retryers can back off; only deterministic client rejections are typed. Covers
	// 5xx and the OAuth transient error strings (server_error,
	// temporarily_unavailable, slow_down). HTTP 429 was already returned above
	// as a typed rate-limit error with retry guidance and an upstream delay when available.
	if resp.StatusCode >= 500 ||
		result.Error == "server_error" || result.Error == "temporarily_unavailable" ||
		result.Error == "slow_down" {
		return nil, fmt.Errorf("TAT endpoint transient failure (HTTP %d, code=%d, error=%q): %s",
			resp.StatusCode, result.Code, result.Error, result.ErrorDescription)
	}

	// A 2xx with neither token nor error is a malformed success — ambiguous, untyped.
	if result.Code == 0 && result.Error == "" {
		return nil, fmt.Errorf("TAT response missing access_token (HTTP %d)", resp.StatusCode)
	}

	// Prefer the OAuth error_description; fall back to the legacy Lark `msg` so a
	// gateway-level {code, msg} response (carrying no OAuth fields) still yields a
	// non-empty typed message instead of a bare "API error: [code]".
	desc := result.ErrorDescription
	if desc == "" {
		desc = result.Msg
	}
	return nil, classifyTATResponseCode(result.Code, result.Error, desc, string(brand), ca.AppID)
}

func tatRetryAfterSeconds(header http.Header) int {
	for _, name := range []string{"X-Ogw-Ratelimit-Reset", "Retry-After"} {
		seconds, err := strconv.Atoi(strings.TrimSpace(header.Get(name)))
		if err == nil && seconds > 0 {
			return seconds
		}
	}
	return 0
}
