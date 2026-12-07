// Copyright (c) 2026 Lark Technologies Pte. Ltd.
// SPDX-License-Identifier: MIT

package credential

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/larksuite/cli/errs"
	"github.com/larksuite/cli/internal/auth"
	"github.com/larksuite/cli/internal/core"
	"github.com/larksuite/cli/internal/dpop"
	"github.com/larksuite/cli/internal/errclass"
	"github.com/larksuite/cli/internal/keychain"

	extcred "github.com/larksuite/cli/extension/credential"
)

// classifyTATResponseCode wraps a deterministic (non-transient) failure from the
// Token Endpoint into the canonical typed errs.* error for both client-secret
// and private-key JWT authentication. OAuth failures may carry an `error` string
// and an optional numeric `code`, while gateway failures may still use `{code, msg}`.
//
// Specific numeric classifications take precedence over OAuth error names.
// Unrecognized rejections stay typed so probe callers cannot swallow them.
// Transient failures are handled by the token response handler before this call.
func classifyTATResponseCode(code int, oauthErr, errDesc, brand, appID string) error {
	msg := errDesc
	if msg == "" {
		msg = oauthErr
	}
	codeErr := errclass.BuildAPIError(map[string]any{
		"code": code,
		"msg":  msg,
	}, errclass.ClassifyContext{
		Brand: brand,
		AppID: appID,
	})
	if problem, ok := errs.ProblemOf(codeErr); ok && (problem.Category != errs.CategoryAPI || problem.Subtype != errs.SubtypeUnknown) {
		return codeErr
	}
	switch oauthErr {
	case "invalid_client":
		typed := errs.NewConfigError(errs.SubtypeInvalidClient, "%s", msg).
			WithCode(code).
			WithHint("%s", errclass.ConfigHint(errs.SubtypeInvalidClient))
		return errclass.AnnotateConfigRecovery(typed, errs.SubtypeInvalidClient)
	case "unauthorized_client":
		return errs.NewPermissionError(errs.SubtypeUnauthorizedClient, "%s", msg).WithCode(code)
	case "invalid_grant":
		return errs.NewAuthenticationError(errs.SubtypeInvalidGrant, "%s", msg).WithCode(code)
	case "invalid_request":
		return errs.NewAPIError(errs.SubtypeInvalidParameters, "%s", msg).WithCode(code)
	case "unsupported_grant_type":
		return errs.NewAPIError(errs.SubtypeUnsupportedGrantType, "%s", msg).WithCode(code)
	case "invalid_scope":
		return errs.NewAPIError(errs.SubtypeInvalidScope, "%s", msg).WithCode(code)
	}
	if codeErr != nil {
		return codeErr
	}
	// OAuth failures without a numeric code must not become a nil success.
	return errs.NewAPIError(errs.SubtypeUnknown, "%s", msg).WithCode(code)
}

// DefaultAccountProvider resolves account from config.json via keychain.
type DefaultAccountProvider struct {
	keychain      func() keychain.KeychainAccess
	profile       string
	profileSource core.ProfileSource
}

func NewDefaultAccountProvider(kc func() keychain.KeychainAccess, profile string, source core.ProfileSource) *DefaultAccountProvider {
	if kc == nil {
		kc = keychain.Default
	}
	return &DefaultAccountProvider{keychain: kc, profile: profile, profileSource: source}
}

func (p *DefaultAccountProvider) ResolveAccount(ctx context.Context) (*Account, error) {
	// Load config once — used for both credentials and strict mode.
	multi, err := core.LoadMultiAppConfig()
	if err != nil {
		return nil, core.NotConfiguredError()
	}

	cfg, err := core.ResolveConfigFromMulti(multi, p.keychain(), p.profile, p.profileSource)
	if err != nil {
		return nil, err
	}
	cfg.SupportedIdentities = strictModeToIdentitySupport(multi, p.profile)
	return AccountFromCliConfig(cfg), nil
}

// ResolveLocalDPoPMode reads the selected profile's non-secret local issuance
// policy. Credential source checks decide whether the policy applies.
func (p *DefaultAccountProvider) ResolveLocalDPoPMode(appID string) core.DPoPMode {
	multi, err := core.LoadMultiAppConfig()
	if err != nil {
		return core.DPoPModePreferred
	}
	app := multi.CurrentAppConfig(p.profile)
	if app == nil || app.AppId != appID {
		return core.DPoPModePreferred
	}
	mode, err := app.EffectiveDPoPMode()
	if err != nil {
		return core.DPoPModePreferred
	}
	return mode
}

// strictModeToIdentitySupport maps the config-level strict mode to
// the SupportedIdentities bitflag using an already-loaded MultiAppConfig.
func strictModeToIdentitySupport(multi *core.MultiAppConfig, profileOverride string) uint8 {
	app := multi.CurrentAppConfig(profileOverride)
	var mode core.StrictMode
	if app != nil && app.StrictMode != nil {
		mode = *app.StrictMode
	} else {
		mode = multi.StrictMode
	}
	switch mode {
	case core.StrictModeBot:
		return uint8(extcred.SupportsBot)
	case core.StrictModeUser:
		return uint8(extcred.SupportsUser)
	default:
		return 0
	}
}

// DefaultTokenProvider resolves UAT/TAT using keychain + direct HTTP calls.
// No SDK/LarkClient dependency — eliminates circular dependency with Factory.
type DefaultTokenProvider struct {
	defaultAcct *DefaultAccountProvider
	httpClient  func() (*http.Client, error)
	errOut      io.Writer

	tatMu        sync.Mutex
	tatResult    *TokenResult
	tatRefreshAt time.Time
	tatExpiresAt time.Time
	tatRefresh   *tatRefreshCall
	timeNow      func() time.Time
}

type tatRefreshCall struct {
	done   chan struct{}
	result *TokenResult
	err    error
}

const (
	tatMaxRefreshAhead = 5 * time.Minute
	tatRefreshTimeout  = 30 * time.Second
)

func NewDefaultTokenProvider(defaultAcct *DefaultAccountProvider, httpClient func() (*http.Client, error), errOut io.Writer) *DefaultTokenProvider {
	return &DefaultTokenProvider{
		defaultAcct: defaultAcct,
		httpClient:  httpClient,
		errOut:      errOut,
		timeNow:     time.Now,
	}
}

func (p *DefaultTokenProvider) ResolveToken(ctx context.Context, req TokenSpec) (*TokenResult, error) {
	switch req.Type {
	case TokenTypeUAT:
		return p.resolveUAT(ctx, nil, "")
	case TokenTypeTAT:
		return p.resolveTAT(ctx, tatReissue{})
	default:
		return nil, fmt.Errorf("unsupported token type: %s", req.Type)
	}
}

// ReissueToken renews a grant after OpenAPI challenged the token sent on the wire.
func (p *DefaultTokenProvider) ReissueToken(ctx context.Context, original *TokenResult, rejectedTokenHash string) (*TokenResult, error) {
	if original == nil || original.Source != core.CredentialSourceLocal || rejectedTokenHash == "" {
		return nil, errs.NewAuthenticationError(errs.SubtypeDPoPBindingMismatch, "a local grant and its challenged token are required").WithCause(dpop.ErrBindingMismatch)
	}
	switch original.spec.Type {
	case TokenTypeUAT:
		return p.resolveUAT(ctx, original, rejectedTokenHash)
	case TokenTypeTAT:
		return p.resolveTAT(ctx, tatReissue{original: original, rejectedTokenHash: rejectedTokenHash})
	default:
		return nil, errs.NewAuthenticationError(errs.SubtypeDPoPBindingMismatch, "unknown token type for local grant").WithCause(dpop.ErrBindingMismatch)
	}
}

// resolveUAT resolves a user access token. Not cached (unlike TAT) because UAT
// may be refreshed between calls and GetValidAccessToken handles its own caching.
func (p *DefaultTokenProvider) resolveUAT(ctx context.Context, original *TokenResult, rejectedTokenHash string) (*TokenResult, error) {
	acct, err := p.defaultAcct.ResolveAccount(ctx)
	if err != nil {
		return nil, err
	}
	if original != nil && (acct.AppID != original.spec.AppID || acct.Brand != original.brand || acct.UserOpenId != original.userOpenID) {
		return nil, errs.NewAuthenticationError(errs.SubtypeDPoPBindingMismatch, "identity changed during user token reissue").WithCause(dpop.ErrBindingMismatch)
	}
	httpClient, err := p.httpClient()
	if err != nil {
		return nil, err
	}
	cfg := acct.ToCliConfig()
	signer, err := auth.ResolveConfigSigner(cfg, p.defaultAcct.keychain())
	if err != nil {
		return nil, err
	}
	opts := auth.NewUATCallOptions(cfg, p.errOut, signer, nil)
	if cfg.CredentialSource == "" || cfg.CredentialSource == core.CredentialSourceLocal {
		opts.QueryTerminalConfig = auth.FetchTerminalConfig
	}
	var resolved *auth.AccessTokenResult
	if original == nil {
		resolved, err = auth.GetValidAccessToken(ctx, httpClient, opts)
	} else {
		resolved, err = auth.ReissueAccessToken(ctx, httpClient, opts, rejectedTokenHash)
	}
	if err != nil {
		return nil, err
	}
	stored, _ := auth.GetStoredToken(acct.AppID, acct.UserOpenId)
	scopes := ""
	if stored != nil {
		scopes = stored.Scope
	}
	return &TokenResult{
		Token: resolved.AccessToken, Scopes: scopes, Source: core.CredentialSourceLocal, DPoP: resolved.DPoP,
		spec: TokenSpec{Type: TokenTypeUAT, AppID: acct.AppID}, brand: acct.Brand, userOpenID: acct.UserOpenId,
	}, nil
}

// A TAT can need reissuing after a resource challenge or an unavailable Helper.
type tatReissue struct {
	original          *TokenResult
	rejectedTokenHash string
	helperFailure     error
}

// resolveTAT caches minted tenant tokens in memory and renews them before their
// server-provided expiry. Each provider shares one in-flight mint while independent
// waiters retain their own cancellation.
func (p *DefaultTokenProvider) resolveTAT(ctx context.Context, reissue tatReissue) (*TokenResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	p.tatMu.Lock()
	now := p.currentTimeForToken(p.tatResult)
	if p.tatResult != nil && now.Before(p.tatRefreshAt) && now.Before(p.tatExpiresAt) &&
		(reissue.rejectedTokenHash == "" || auth.AccessTokenHash(p.tatResult.Token) != reissue.rejectedTokenHash) {
		result := p.tatResult
		p.tatMu.Unlock()
		return result.copyForTATRequest(reissue)
	}
	call := p.tatRefresh
	if call == nil {
		call = &tatRefreshCall{done: make(chan struct{})}
		p.tatRefresh = call
		previous := p.tatResult
		go func() {
			// Shared work belongs to the provider, not the first caller. Bound
			// its lifetime even when every caller stops waiting.
			mintCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), tatRefreshTimeout)
			defer cancel()
			result, lifetime, err := p.doResolveTAT(mintCtx, previous, reissue)
			p.tatMu.Lock()
			defer p.tatMu.Unlock()
			if err == nil {
				now := p.currentTimeForToken(result)
				refreshAhead := tatMaxRefreshAhead
				if proportional := lifetime / 10; proportional < refreshAhead {
					refreshAhead = proportional
				}
				p.tatResult = result
				p.tatExpiresAt = now.Add(lifetime)
				p.tatRefreshAt = p.tatExpiresAt.Add(-refreshAhead)
			}
			call.result = result
			call.err = err
			p.tatRefresh = nil
			close(call.done)
		}()
	}
	p.tatMu.Unlock()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-call.done:
		if call.err != nil {
			return nil, call.err
		}
		return call.result.copyForTATRequest(reissue)
	}
}

func (p *DefaultTokenProvider) currentTime() time.Time {
	if p.timeNow == nil {
		return time.Now()
	}
	return p.timeNow()
}

func (p *DefaultTokenProvider) currentTimeForToken(result *TokenResult) time.Time {
	if result != nil && result.DPoP != nil && result.DPoP.Key() != nil {
		return result.DPoP.Key().Clock().Now()
	}
	return p.currentTime()
}

func (result *TokenResult) copyForTATRequest(reissue tatReissue) (*TokenResult, error) {
	if reissue.original != nil && (result.spec != reissue.original.spec || result.brand != reissue.original.brand || !result.replaces(reissue.rejectedTokenHash)) {
		return nil, errs.NewAuthenticationError(errs.SubtypeDPoPBindingMismatch, "tenant token recovery requires a new grant for the original application").WithCause(dpop.ErrBindingMismatch)
	}
	cloned := *result
	return &cloned, nil
}

func (p *DefaultTokenProvider) doResolveTAT(ctx context.Context, previous *TokenResult, reissue tatReissue) (*TokenResult, time.Duration, error) {
	acct, err := p.defaultAcct.ResolveAccount(ctx)
	if err != nil {
		return nil, 0, err
	}
	if reissue.original != nil && (acct.AppID != reissue.original.spec.AppID || acct.Brand != reissue.original.brand) {
		return nil, 0, errs.NewAuthenticationError(errs.SubtypeDPoPBindingMismatch, "application changed during tenant token recovery").WithCause(dpop.ErrBindingMismatch)
	}
	httpClient, err := p.httpClient()
	if err != nil {
		return nil, 0, err
	}
	cfg := acct.ToCliConfig()
	signer, err := auth.ResolveConfigSigner(cfg, p.defaultAcct.keychain())
	if err != nil {
		return nil, 0, err
	}
	ca := auth.ClientAuthFromConfig(cfg, signer)
	var providers auth.ProofProviderConfigList
	if reissue.helperFailure != nil {
		providers, err = auth.RequeryAfterHelperFailure(ctx, httpClient, acct.Brand, ca, reissue.helperFailure, p.errOut)
	} else {
		providers, err = auth.FetchTerminalConfig(ctx, httpClient, acct.Brand, ca)
		if err != nil {
			// An unavailable lookup leaves providers nil: ordinary issuance that neither stores nor clears the preference.
			previousBound := previous != nil && dpop.IsEnterpriseProvider(previous.DPoP.Key().ProofProviderName())
			err = auth.ContinueAfterTerminalLookupFailure(ctx, err, acct.Brand, acct.AppID, previousBound, p.errOut)
		}
	}
	if err != nil {
		return nil, 0, err
	}
	var preferred string
	if len(providers) > 0 {
		if reissue.helperFailure != nil {
			preferred = dpop.DeviceCertProviderName
		} else if previous != nil && previous.spec.AppID == acct.AppID && previous.brand == acct.Brand && dpop.IsEnterpriseProvider(previous.DPoP.Key().ProofProviderName()) {
			preferred = previous.DPoP.Key().ProofProviderName()
		}
	}
	token, err := FetchTAT(ctx, httpClient, acct.Brand, ca, acct.DPoPMode, providers, preferred, p.errOut)
	if err != nil {
		return nil, 0, err
	}
	if previous != nil && previous.Token == token.AccessToken &&
		previous.DPoP.Key().ProofProviderName() != token.DPoP.Key().ProofProviderName() {
		return nil, 0, errs.NewAuthenticationError(errs.SubtypeDPoPBindingMismatch, "Token Endpoint returned the previous tenant access token when changing its binding").WithCause(dpop.ErrBindingMismatch)
	}
	grant := &TokenResult{
		Token: token.AccessToken, DPoP: token.DPoP, Source: core.CredentialSourceLocal,
		ClientAssertionProvider: token.clientAssertionProvider,
		spec:                    TokenSpec{Type: TokenTypeTAT, AppID: acct.AppID}, brand: acct.Brand,
	}
	if reissue.original != nil && !grant.replaces(reissue.rejectedTokenHash) {
		return nil, 0, errs.NewAuthenticationError(errs.SubtypeDPoPBindingMismatch, "tenant token reissue requires a new access token with its matching binding").WithCause(dpop.ErrBindingMismatch)
	}
	if token.DPoP.Key().ProofProviderName() == dpop.AuthHelperProviderName {
		token.DPoP.RecoverToken = func(ctx context.Context, failure error) (string, *dpop.Binding, context.Context, error) {
			result, err := p.resolveTAT(ctx, tatReissue{
				original: grant, rejectedTokenHash: auth.AccessTokenHash(grant.Token), helperFailure: failure,
			})
			if err != nil {
				return "", nil, nil, err
			}
			return result.Token, result.DPoP, WithClientAssertionProvider(ctx, result.ClientAssertionProvider), nil
		}
	}
	if token.DPoP != nil && dpop.IsEnterpriseProvider(token.DPoP.Key().ProofProviderName()) {
		if err := auth.RememberProofMethod(acct.Brand, acct.AppID, token.DPoP.Key().ProofProviderName()); err != nil {
			return nil, 0, err
		}
	} else if providers != nil && len(providers) == 0 {
		if err := auth.ClearProofMethod(acct.Brand, acct.AppID); err != nil {
			return nil, 0, err
		}
	}
	if token.StatusMessage != "" && p.errOut != nil {
		fmt.Fprintf(p.errOut, "[lark-cli] tat-client: %s\n", token.StatusMessage)
	}
	if token.clockSyncErr != nil && p.errOut != nil {
		fmt.Fprintf(p.errOut, "[lark-cli] [WARN] TAT clock synchronization failed; continued with the existing clock: %v\n", token.clockSyncErr)
	}
	if token.proofFallback && p.errOut != nil {
		fmt.Fprintf(p.errOut, "[lark-cli] [WARN] three consecutive %s responses; new tenant token issued as Bearer\n", dpop.InvalidProofOAuthError)
	}
	if token.localDPoPFallbackErr != nil && p.errOut != nil {
		fmt.Fprintf(p.errOut, "[lark-cli] [WARN] local DPoP setup failed; new tenant token issued as Bearer: %v\n",
			token.localDPoPFallbackErr)
	}
	lifetime := time.Duration(token.ExpiresIn) * time.Second
	if lifetime <= 0 {
		return nil, 0, fmt.Errorf("TAT response has invalid expires_in %d", token.ExpiresIn)
	}
	return grant, lifetime, nil
}
