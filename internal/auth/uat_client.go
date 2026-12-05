// Copyright (c) 2026 Lark Technologies Pte. Ltd.
// SPDX-License-Identifier: MIT

package auth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/larksuite/cli/errs"
	extcred "github.com/larksuite/cli/extension/credential"
	"github.com/larksuite/cli/internal/core"
	"github.com/larksuite/cli/internal/dpop"
	"github.com/larksuite/cli/internal/errclass"
	"github.com/larksuite/cli/internal/keysigner"
	"github.com/larksuite/cli/internal/keysigner/authhelper"
	"github.com/larksuite/cli/internal/recovery"
)

// UATCallOptions contains options for UAT API calls.
type UATCallOptions struct {
	ProofProviderConfigs ProofProviderConfigList
	QueryTerminalConfig  func(context.Context, *http.Client, core.LarkBrand, ClientAuth, io.Writer) (ProofProviderConfigList, error)
	UserOpenId           string
	AppId                string
	AppSecret            string
	Domain               core.LarkBrand
	ErrOut               io.Writer // diagnostic/status output (caller injects f.IOStreams.ErrOut)
	DPoPMode             core.DPoPMode
	DPoPKeyStore         *dpop.KeyStore
	AssertionProvider    ClientAssertionProvider
}

// UATStatus represents the status of a user access token.
type UATStatus struct {
	Authorized       bool   `json:"authorized"`
	UserOpenId       string `json:"userOpenId"`
	Scope            string `json:"scope,omitempty"`
	ExpiresAt        int64  `json:"expiresAt,omitempty"`
	RefreshExpiresAt int64  `json:"refreshExpiresAt,omitempty"`
	GrantedAt        int64  `json:"grantedAt,omitempty"`
	TokenStatus      string `json:"tokenStatus,omitempty"`
}

// NewUATCallOptions creates UATCallOptions from a CLI config.
func NewUATCallOptions(cfg *core.CliConfig, errOut io.Writer, signer keysigner.Signer, candidates ProofProviderConfigList) UATCallOptions {
	if errOut == nil {
		errOut = os.Stderr
	}
	mode := cfg.DPoPMode
	if cfg.CredentialSource != "" && cfg.CredentialSource != core.CredentialSourceLocal {
		mode = core.DPoPModeDisabled
	}
	return UATCallOptions{
		UserOpenId:           cfg.UserOpenId,
		AppId:                cfg.AppID,
		AppSecret:            cfg.AppSecret,
		Domain:               cfg.Brand,
		ErrOut:               errOut,
		DPoPMode:             mode,
		DPoPKeyStore:         dpop.NewKeyStore(nil),
		ProofProviderConfigs: candidates,
		AssertionProvider:    ClientAuthFromConfig(cfg, signer).AssertionProvider,
	}
}

// AccessTokenResult carries the token together with its proof-of-possession
// binding. Binding is nil for Bearer tokens.
type AccessTokenResult struct {
	AccessToken string
	DPoP        *dpop.Binding
}

// GetValidAccessToken obtains a valid user token and restores its local DPoP binding.
func GetValidAccessToken(ctx context.Context, httpClient *http.Client, opts UATCallOptions) (*AccessTokenResult, error) {
	return getValidAccessToken(ctx, httpClient, opts, "")
}

// ReissueAccessToken refreshes a challenged UAT or uses a newer grant already stored for this account.
func ReissueAccessToken(ctx context.Context, httpClient *http.Client, opts UATCallOptions, rejectedTokenHash string) (*AccessTokenResult, error) {
	return getValidAccessToken(ctx, httpClient, opts, rejectedTokenHash)
}

func getValidAccessToken(ctx context.Context, httpClient *http.Client, opts UATCallOptions, rejectedTokenHash string) (*AccessTokenResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if opts.DPoPKeyStore == nil {
		opts.DPoPKeyStore = dpop.NewKeyStore(nil)
	}
	stored, err := GetStoredToken(opts.AppId, opts.UserOpenId)
	if err != nil {
		return nil, err
	}
	if stored == nil {
		return nil, NewNeedUserAuthorizationError(opts.UserOpenId)
	}

	var challenged *StoredUAToken
	if rejectedTokenHash != "" && rejectedTokenHash == AccessTokenHash(stored.AccessToken) {
		challenged = stored
	}
	if stored.requiresTerminalConfigForRestore() {
		if err := opts.ensureTerminalConfig(ctx, httpClient, stored, true); err != nil {
			return nil, err
		}
	}
	var binding *dpop.Binding
	if challenged != nil || opts.mustRecheckToken(stored) || TokenStatus(stored) != "valid" {
		var refreshed *StoredUAToken
		refreshed, binding, err = refreshWithLock(ctx, httpClient, &opts, challenged)
		if err == nil {
			if refreshed == nil {
				return nil, NewNeedUserAuthorizationError(opts.UserOpenId)
			}
			stored = refreshed
		}
	}

	var result *AccessTokenResult
	if err == nil {
		result, err = accessTokenResult(ctx, stored, binding, opts)
	}
	if stored.TokenType != StoredTokenTypeDPoP || stored.DPoPProvider != dpop.AuthHelperProviderName || opts.needsNewGrant(stored) {
		return result, err
	}
	if err != nil {
		return recoverAuthHelperUAT(ctx, httpClient, opts, stored, err)
	}
	result.DPoP.RecoverToken = func(ctx context.Context, err error) (string, *dpop.Binding, context.Context, error) {
		replacement, err := recoverAuthHelperUAT(ctx, httpClient, opts, stored, err)
		if err != nil {
			return "", nil, nil, err
		}
		return replacement.AccessToken, replacement.DPoP, ctx, nil
	}
	return result, nil
}

func recoverAuthHelperUAT(ctx context.Context, httpClient *http.Client, opts UATCallOptions, failedToken *StoredUAToken, failure error) (*AccessTokenResult, error) {
	ca := ClientAuth{AppID: opts.AppId, AppSecret: opts.AppSecret, AssertionProvider: opts.AssertionProvider}
	providers, err := RequeryAfterHelperFailure(ctx, httpClient, opts.Domain, ca, failure, opts.ErrOut)
	if err != nil {
		return nil, err
	}
	opts.ProofProviderConfigs = providers
	current, binding, err := refreshWithLock(ctx, httpClient, &opts, failedToken)
	if err != nil {
		return nil, err
	}
	if current == nil {
		return nil, NewNeedUserAuthorizationError(opts.UserOpenId)
	}
	return accessTokenResult(ctx, current, binding, opts)
}

// Re-evaluate the current token under the storage lock if another process refreshed it.
func (opts UATCallOptions) needsNewGrant(stored *StoredUAToken) bool {
	if opts.ProofProviderConfigs == nil {
		return false
	}
	if len(opts.ProofProviderConfigs) == 0 {
		return stored.TokenType == StoredTokenTypeDPoP && dpop.IsEnterpriseProvider(stored.DPoPProvider)
	}
	if stored.TokenType != StoredTokenTypeDPoP {
		return true
	}
	return !slices.ContainsFunc(opts.ProofProviderConfigs, func(p ProofProviderConfig) bool {
		return stored.matchesProofProvider(p.Name, p.AuthHelper.Endpoint)
	})
}

func (opts UATCallOptions) hasHigherPriorityCandidate(stored *StoredUAToken) bool {
	if stored == nil || stored.RefreshToken == "" || opts.ProofProviderConfigs == nil {
		return false
	}
	for _, p := range opts.ProofProviderConfigs {
		if stored.matchesProofProvider(p.Name, p.AuthHelper.Endpoint) {
			return false
		}
		if dpop.IsEnterpriseProvider(p.Name) {
			return true
		}
	}
	return false
}

func (opts UATCallOptions) mustRecheckToken(stored *StoredUAToken) bool {
	return opts.needsNewGrant(stored) || opts.hasHigherPriorityCandidate(stored) || needsDPoPClockSync(stored)
}

func (opts *UATCallOptions) ensureTerminalConfig(ctx context.Context, httpClient *http.Client, stored *StoredUAToken, requireSuccess bool) error {
	if opts.ProofProviderConfigs != nil || opts.QueryTerminalConfig == nil {
		return nil
	}
	ca := ClientAuth{AppID: opts.AppId, AppSecret: opts.AppSecret, AssertionProvider: opts.AssertionProvider}
	providers, err := opts.QueryTerminalConfig(ctx, httpClient, opts.Domain, ca, opts.ErrOut)
	if err == nil {
		opts.ProofProviderConfigs = providers
		return nil
	}
	if requireSuccess || ctx.Err() != nil || (stored != nil && dpop.IsEnterpriseProvider(stored.DPoPProvider)) {
		return err
	}
	if p, ok := errs.ProblemOf(err); ok && p.Category != errs.CategoryNetwork && !(p.Category == errs.CategoryAPI && p.Code == http.StatusNotFound) {
		return err
	}
	if config, loadErr := core.LoadMultiAppConfig(); (loadErr != nil && !errors.Is(loadErr, fs.ErrNotExist) && !errors.Is(loadErr, core.ErrEmptyAppList)) || config.PreferredProofProvider(opts.Domain, opts.AppId) != "" {
		return err
	}
	if opts.ErrOut != nil {
		fmt.Fprintf(opts.ErrOut, "[lark-cli] [WARN] Terminal configuration lookup failed (%v); continuing with ordinary authentication\n", err)
	}
	return nil
}

func needsDPoPClockSync(stored *StoredUAToken) bool {
	if stored == nil || stored.TokenType != StoredTokenTypeDPoP || stored.DPoPProvider == dpop.AuthHelperProviderName {
		return false
	}
	now := time.Now().UnixMilli()
	return stored.ClockSyncedAtMs <= 0 || now < stored.ClockSyncedAtMs ||
		now-stored.ClockSyncedAtMs >= uatClockSyncTTL.Milliseconds() ||
		(stored.RefreshToken == "" && tokenNow(stored).UnixMilli() >= stored.ExpiresAt-refreshAheadMs)
}

func logExpiredStoredTokenCleared(errOut io.Writer, stored *StoredUAToken, userOpenID string) {
	if stored != nil && stored.RefreshToken == "" {
		fmt.Fprintf(errOut, "[lark-cli] uat-client: access_token expired and no refresh_token available for %s, clearing\n", userOpenID)
		return
	}
	fmt.Fprintf(errOut, "[lark-cli] uat-client: refresh_token expired for %s, clearing\n", userOpenID)
}

func accessTokenResult(ctx context.Context, stored *StoredUAToken, binding *dpop.Binding, opts UATCallOptions) (*AccessTokenResult, error) {
	if policyErr := rejectBearerTokenWhenDPoPRequired(stored, opts); policyErr != nil {
		return nil, policyErr
	}
	if binding == nil && stored.TokenType == StoredTokenTypeDPoP {
		var err error
		binding, err = opts.ProofProviderConfigs.RestoreBinding(ctx, stored, opts.DPoPKeyStore)
		if err != nil {
			return nil, err
		}
	}
	if !dpop.IsEnterpriseProvider(stored.DPoPProvider) && opts.ProofProviderConfigs != nil && len(opts.ProofProviderConfigs) == 0 {
		if err := ClearProofMethod(opts.Domain, opts.AppId); err != nil {
			return nil, err
		}
	}
	return &AccessTokenResult{AccessToken: stored.AccessToken, DPoP: binding}, nil
}

func rejectBearerTokenWhenDPoPRequired(stored *StoredUAToken, opts UATCallOptions) error {
	if !opts.DPoPMode.Required() || stored == nil ||
		(stored.TokenType != "" && !strings.EqualFold(stored.TokenType, StoredTokenTypeBearer)) {
		return nil
	}
	return recovery.Attach(errs.NewAuthenticationError(errs.SubtypeDPoPRequired,
		"this profile requires DPoP but the stored access token is Bearer"),
		dpopReauthorizationHint("run `lark-cli auth login` to issue a DPoP-bound token"))
}

// refreshWithLock serializes clock synchronization and refresh with every
// stored-token writer and remover for this account.
func refreshWithLock(ctx context.Context, httpClient *http.Client, opts *UATCallOptions, failedToken *StoredUAToken) (*StoredUAToken, *dpop.Binding, error) {
	var refreshed *StoredUAToken
	var binding *dpop.Binding
	err := withTokenStorageLockContext(ctx, opts.AppId, opts.UserOpenId, func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		freshStored, _, err := readStoredToken(opts.AppId, opts.UserOpenId)
		if err != nil {
			return err
		}
		if freshStored == nil {
			return nil
		}
		if failedToken != nil && (failedToken.AccessToken != freshStored.AccessToken || !isSameStoredTokenGeneration(freshStored, failedToken)) {
			// A concurrent login or refresh owns this token and its current refresh token.
			if freshStored.AccessToken == failedToken.AccessToken || opts.needsNewGrant(freshStored) {
				return errs.NewInternalError(errs.SubtypeStorage, "stored token changed during proof provider switch").WithRetryable().WithHint("retry the command")
			}
			refreshed, err = resolveStoredTokenGenerationConflict(freshStored, opts.UserOpenId)
			return err
		}
		if policyErr := rejectBearerTokenWhenDPoPRequired(freshStored, *opts); policyErr != nil && len(opts.ProofProviderConfigs) == 0 && opts.QueryTerminalConfig == nil {
			return policyErr
		}

		switch TokenStatus(freshStored) {
		case "valid":
			if failedToken != nil || opts.mustRecheckToken(freshStored) {
				break
			}
			if opts.ErrOut != nil {
				fmt.Fprintf(opts.ErrOut, "[lark-cli] uat-client: token already refreshed by another process\n")
			}
			refreshed = freshStored
			return nil
		case "expired":
			// A persisted DPoP offset may be stale if the local clock changed.
			// Re-synchronize before making the destructive RT expiry decision.
			if freshStored.TokenType == StoredTokenTypeDPoP {
				break
			}
			refreshed, err = clearExpiredStoredToken(*opts, opts.ErrOut, freshStored)
			return err
		}

		// Calibrating a valid (or non-refreshable) DPoP token's clock uses its
		// persisted binding directly; consult Terminal only when refreshing or reissuing.
		if failedToken != nil || (TokenStatus(freshStored) != "valid" && freshStored.RefreshToken != "") {
			if err := opts.ensureTerminalConfig(ctx, httpClient, freshStored, failedToken != nil); err != nil {
				return err
			}
		}
		refreshed, binding, err = doRefreshToken(ctx, httpClient, opts, freshStored, failedToken != nil)
		return err
	})
	return refreshed, binding, err
}

func clearExpiredStoredToken(opts UATCallOptions, errOut io.Writer, stored *StoredUAToken) (*StoredUAToken, error) {
	retained, deleted, err := compareAndDeleteStoredToken(opts.AppId, opts.UserOpenId, stored)
	if err != nil {
		if errOut != nil {
			fmt.Fprintf(errOut, "[lark-cli] [WARN] uat-client: failed to remove expired token: %v\n", err)
		}
		return nil, err
	}
	if !deleted {
		return resolveStoredTokenGenerationConflict(retained, opts.UserOpenId)
	}
	if errOut != nil {
		logExpiredStoredTokenCleared(errOut, stored, opts.UserOpenId)
	}
	if stored.RefreshToken == "" {
		return nil, newExpiredWithoutRefreshTokenError(opts)
	}
	return nil, nil
}

const (
	refreshMaxAttempts  = 2
	uatRefreshTimeout   = 60 * time.Second
	uatClockSyncTTL     = 5 * time.Minute
	uatClockSyncTimeout = 5 * time.Second
)

type refreshRequest struct {
	GrantType           string `json:"grant_type"`
	RefreshToken        string `json:"refresh_token"`
	ClientID            string `json:"client_id"`
	ClientSecret        string `json:"client_secret,omitempty"`
	ClientAssertionType string `json:"client_assertion_type,omitempty"`
	ClientAssertion     string `json:"client_assertion,omitempty"`
}

// refreshResponse contains the OAuth token fields consumed by the refresh
// flow. OAuth errors may omit code.
type refreshResponse struct {
	Code                  int    `json:"code"`
	AccessToken           string `json:"access_token"`
	ExpiresIn             *int64 `json:"expires_in"`
	RefreshToken          string `json:"refresh_token"`
	RefreshTokenExpiresIn *int64 `json:"refresh_token_expires_in"`
	TokenType             string `json:"token_type"`
	Scope                 string `json:"scope"`
	StatusMessage         string `json:"status_message"`
	Error                 string `json:"error"`
	ErrorDescription      string `json:"error_description"`
}

// refreshAction describes both retry behavior and local token disposition.
type refreshAction uint8

const (
	// refreshSaveResponse saves a successful response.
	refreshSaveResponse refreshAction = iota
	// refreshRetryAndPreserve retries, preserving the stored token if retry fails.
	refreshRetryAndPreserve
	// refreshRetryAndClear retries, clearing the stored token if retry fails.
	refreshRetryAndClear
	// refreshRetryAfterClockSync performs the one recovery request permitted
	// after a trusted dpop.InvalidProofOAuthError clock-skew response. It does not consume
	// the ordinary transient retry budget.
	refreshRetryAfterClockSync
	// refreshStopAndPreserve stops without clearing the stored token.
	refreshStopAndPreserve
	// refreshStopAndClear stops and clears the stored token.
	refreshStopAndClear
)

type refreshResult struct {
	action   refreshAction
	response refreshResponse
	err      error
}

// doRefreshToken calibrates DPoP time, then refreshes only if still needed.
// The caller must hold the account's token storage lock.
func doRefreshToken(ctx context.Context, httpClient *http.Client, opts *UATCallOptions, stored *StoredUAToken, forceRefresh bool) (*StoredUAToken, *dpop.Binding, error) {
	errOut := opts.ErrOut
	if errOut == nil {
		errOut = os.Stderr
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if stored.TokenType == StoredTokenTypeDPoP && stored.DPoPProvider == dpop.AuthHelperProviderName &&
		!opts.needsNewGrant(stored) && !opts.hasHigherPriorityCandidate(stored) {
		provider, err := opts.ProofProviderConfigs.boundAuthHelper(stored.AuthHelperEndpoint)
		if err != nil {
			return nil, nil, err
		}
		return refreshWithProvider(ctx, httpClient, *opts, stored, errOut, provider, forceRefresh)
	}
	if len(opts.ProofProviderConfigs) == 0 {
		var p ProofProviderConfig
		if opts.ProofProviderConfigs == nil {
			p, _ = stored.storedProofProviderConfig()
		}
		return refreshWithProvider(ctx, httpClient, *opts, stored, errOut, p, forceRefresh)
	}
	if stored.RefreshToken == "" && stored.TokenType == StoredTokenTypeDPoP && !opts.needsNewGrant(stored) {
		for _, p := range opts.ProofProviderConfigs {
			if stored.matchesProofProvider(p.Name, p.AuthHelper.Endpoint) {
				return refreshWithProvider(ctx, httpClient, *opts, stored, errOut, p, forceRefresh)
			}
		}
	}
	preferred := stored.DPoPProvider
	if preferred == "" || preferred == dpop.LocalKeyProviderName {
		var err error
		preferred, err = opts.ProofProviderConfigs.Preferred(opts.Domain, opts.AppId)
		if err != nil {
			return nil, nil, err
		}
	}
	var saved *StoredUAToken
	var binding *dpop.Binding
	requireEnterprise := preferred != "" || stored.TokenType == StoredTokenTypeDPoP || opts.DPoPMode.Required()
	err := opts.ProofProviderConfigs.Try(ctx, preferred, requireEnterprise, errOut, func(failure error) (ProofProviderConfigList, error) {
		ca := ClientAuth{AppID: opts.AppId, AppSecret: opts.AppSecret, AssertionProvider: opts.AssertionProvider}
		providers, err := RequeryAfterHelperFailure(ctx, httpClient, opts.Domain, ca, failure, errOut)
		if err == nil {
			opts.ProofProviderConfigs = providers
		}
		return providers, err
	}, func(p ProofProviderConfig) error {
		var err error
		saved, binding, err = refreshWithProvider(ctx, httpClient, *opts, stored, errOut, p, forceRefresh)
		return err
	})
	return saved, binding, err
}

func refreshWithProvider(ctx context.Context, httpClient *http.Client, opts UATCallOptions, stored *StoredUAToken, errOut io.Writer, provider ProofProviderConfig, forceRefresh bool) (*StoredUAToken, *dpop.Binding, error) {
	endpoint := ResolveOAuthEndpoints(opts.Domain).Token
	var proofKey *dpop.Key
	var binding *dpop.Binding
	wasBound := stored.TokenType == StoredTokenTypeDPoP
	if err := rejectBearerTokenWhenDPoPRequired(stored, opts); err != nil && !dpop.IsEnterpriseProvider(provider.Name) {
		return nil, nil, err
	}
	enterprise := dpop.IsEnterpriseProvider(provider.Name)
	// An ordinary fallback can keep a valid Bearer without rotating its refresh token.
	changeBinding := (wasBound && opts.needsNewGrant(stored)) ||
		(enterprise && (!wasBound || !stored.matchesProofProvider(provider.Name, provider.AuthHelper.Endpoint)))
	replacement := changeBinding || forceRefresh
	if replacement && stored.RefreshToken == "" {
		return nil, nil, newNeedUserAuthorizationError(opts.UserOpenId, nil, recovery.JoinHints("; ",
			recovery.Join("", recovery.Text("issuing a replacement access token requires a new grant and this login has no refresh token")),
			recovery.UserAuthorization()))
	}
	createdLocalKey := false
	if changeBinding && (enterprise || opts.DPoPMode.Enabled()) {
		p, err := provider.ResolveDPoPProvider(opts.DPoPKeyStore, opts.AppId, extcred.TokenTypeUAT)
		if err != nil {
			return nil, nil, err
		}
		proofKey, createdLocalKey, err = p.GenerateDPoPKey(ctx, "")
		if err != nil {
			if provider.Name == dpop.AuthHelperProviderName {
				return nil, nil, err
			}
			if enterprise {
				return nil, nil, errs.NewAuthenticationError(errs.SubtypeDPoPKeyMissing,
					"could not obtain the enterprise device certificate: %v", err).
					WithCause(errors.Join(dpop.ErrProofUnavailable, err)).
					WithHint("%s", dpop.DeviceCertUnavailableHint)
			}
			if opts.DPoPMode.Required() || ctx.Err() != nil {
				return nil, nil, errs.NewAuthenticationError(errs.SubtypeDPoPKeyMissing, "could not create a local DPoP key for refresh").WithCause(err).WithHint("%s", dpop.KeyStoreUnavailableHint)
			}
			fmt.Fprintf(errOut, "[lark-cli] [WARN] local DPoP key unavailable for refresh; trying application authentication: %v\n", err)
		}
		if createdLocalKey {
			// Ownership transfers only once the token store references this key.
			defer func() {
				if createdLocalKey {
					if err := proofKey.Delete(context.WithoutCancel(ctx)); err != nil {
						fmt.Fprintf(errOut, "[lark-cli] [WARN] failed to delete an uncommitted DPoP key: %v\n", err)
					}
				}
			}()
		}
	} else if wasBound && !changeBinding {
		var err error
		binding, err = stored.restoreDPoPBinding(ctx, opts.DPoPKeyStore, provider)
		if err != nil {
			if provider.Name == dpop.DeviceCertProviderName && !errors.Is(err, dpop.ErrBindingMismatch) {
				return nil, nil, errors.Join(err, dpop.ErrProofUnavailable)
			}
			return nil, nil, err
		}
		proofKey = binding.Key()
	}
	if changeBinding && wasBound && proofKey != nil {
		proofKey.Clock().RestoreState(dpop.ClockState{OffsetMillis: stored.ClockOffsetMs, SyncedAtMillis: stored.ClockSyncedAtMs})
	}
	clockSyncFailed := false
	if proofKey != nil {
		if err := synchronizeStoredTokenClock(ctx, httpClient, opts, stored, proofKey); err != nil {
			problem, ok := errs.ProblemOf(err)
			if ctx.Err() != nil || !ok || problem.Subtype != errs.SubtypeDPoPClockSyncFailed {
				return nil, nil, err
			}
			clockSyncFailed = true
			fmt.Fprintf(errOut, "[lark-cli] [WARN] uat-client: clock synchronization failed; continuing with the existing clock: %v\n", err)
			if createdLocalKey {
				// The unsuccessful clock sync did not persist the new local key.
				if err := proofKey.Save(ctx); err != nil {
					return nil, nil, errs.NewAuthenticationError(errs.SubtypeDPoPKeyMissing, "failed to persist the new DPoP key").WithCause(err).WithHint("%s", dpop.KeyStoreUnavailableHint)
				}
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if !replacement && TokenStatus(stored) == "valid" {
		return stored, binding, nil
	}
	if TokenStatus(stored) == "expired" && !clockSyncFailed && !changeBinding {
		resolved, err := clearExpiredStoredToken(opts, errOut, stored)
		return resolved, nil, err
	}
	if stored.RefreshToken == "" {
		return nil, nil, newExpiredWithoutRefreshTokenError(opts)
	}
	if proofKey != nil && !dpop.IsEnterpriseProvider(proofKey.ProofProviderName()) {
		if err := proofKey.ProbeWritable(ctx); err != nil {
			return nil, nil, err
		}
	}
	if err := ensureTokenStorageWritable(opts.AppId, opts.UserOpenId); err != nil {
		fmt.Fprintf(errOut, "[lark-cli] [WARN] uat-client: token storage is not writable while refreshing: %v\n", err)
		return nil, nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	clientAuth := ClientAuth{
		AppID:             opts.AppId,
		AppSecret:         opts.AppSecret,
		AssertionProvider: opts.AssertionProvider,
	}
	clientAuth = clientAuth.WithProofProvider(provider)
	// Once token rotation starts, finish it even if the caller disconnects.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), uatRefreshTimeout)
	defer cancel()

	uncertain := false
	clockRecoveryUsed := false
	ordinaryAttempts := 0
	for {
		result := refreshOnce(ctx, httpClient, endpoint, clientAuth, opts, stored, proofKey, !clockRecoveryUsed)
		if (ordinaryAttempts > 0 || clockRecoveryUsed) && (errors.Is(result.err, dpop.ErrProofUnavailable) || errors.Is(result.err, authhelper.ErrEndpointUnavailable)) {
			// Never restart a rotating grant with another provider after a network attempt.
			return nil, nil, errors.Join(result.err, ErrGrantAttempted)
		}
		if result.action == refreshSaveResponse {
			saved, savedBinding, saveErr := saveRefreshResponse(opts, stored, result.response, proofKey, changeBinding)
			if saveErr != nil || saved == nil {
				return nil, nil, saveErr
			}
			if createdLocalKey && saved.proofProviderName() == proofKey.ProofProviderName() && saved.DPoPKeyID == proofKey.ID() {
				createdLocalKey = false
			}
			if result.response.StatusMessage != "" {
				fmt.Fprintf(errOut, "[lark-cli] uat-client: %s\n", result.response.StatusMessage)
			}
			if dpop.IsEnterpriseProvider(saved.DPoPProvider) {
				if err := RememberProofMethod(opts.Domain, opts.AppId, saved.DPoPProvider); err != nil {
					return nil, nil, err
				}
			} else if opts.ProofProviderConfigs != nil && len(opts.ProofProviderConfigs) == 0 {
				if err := ClearProofMethod(opts.Domain, opts.AppId); err != nil {
					return nil, nil, err
				}
			}
			return saved, savedBinding, nil
		}
		if result.action == refreshRetryAfterClockSync {
			clockRecoveryUsed = true
			fmt.Fprintf(errOut,
				"[lark-cli] [WARN] uat-client: Token Endpoint rejected the DPoP proof because iat was invalid; retrying once with synchronized time\n")
			continue
		}

		switch result.action {
		case refreshRetryAndPreserve, refreshRetryAndClear:
			ordinaryAttempts++
			if result.action == refreshRetryAndClear {
				uncertain = true
			}
			if ordinaryAttempts < refreshMaxAttempts {
				fmt.Fprintf(errOut,
					"[lark-cli] [WARN] uat-client: refresh attempt %d/%d failed for %s: %v; retrying\n",
					ordinaryAttempts, refreshMaxAttempts, opts.UserOpenId, result.err)
				continue
			}
		case refreshStopAndPreserve, refreshStopAndClear:
		default:
			return nil, nil, errs.NewInternalError(errs.SubtypeUnknown,
				"unrecognized token refresh action %d", result.action)
		}

		clearAfterUncertainResult := result.action == refreshRetryAndClear ||
			(result.action == refreshRetryAndPreserve && uncertain)
		clearToken := result.action == refreshStopAndClear || clearAfterUncertainResult
		if !clearToken || changeBinding {
			fmt.Fprintf(errOut,
				"[lark-cli] [WARN] uat-client: refresh failed for %s, preserving token: %v\n",
				opts.UserOpenId, result.err)
			return nil, nil, result.err
		}

		retained, deleted, err := compareAndDeleteStoredToken(opts.AppId, opts.UserOpenId, stored)
		if err != nil {
			fmt.Fprintf(errOut, "[lark-cli] [WARN] uat-client: failed to remove token: %v\n", err)
			return nil, nil, err
		}
		if !deleted {
			fmt.Fprintf(errOut,
				"[lark-cli] [WARN] uat-client: stored token changed during refresh for %s, preserving current token\n",
				opts.UserOpenId)
			resolved, err := resolveStoredTokenGenerationConflict(retained, opts.UserOpenId)
			return resolved, nil, err
		}
		fmt.Fprintf(errOut,
			"[lark-cli] [WARN] uat-client: refresh failed for %s, token cleared: %v\n",
			opts.UserOpenId, result.err)
		// Preserve a precise, terminal refresh-token classification after
		// deletion. Other failures surface the resulting missing-token state and
		// retain the refresh failure as a cause.
		if problem, ok := errs.ProblemOf(result.err); ok &&
			problem.Category == errs.CategoryAuthentication && !problem.Retryable {
			return nil, nil, result.err
		}
		return nil, nil, newNeedUserAuthorizationError(
			opts.UserOpenId,
			result.err,
			recovery.Join("", recovery.Command(
				recovery.TargetAuthLogin,
				"refresh state is unrecoverable because the stored token was cleared; run `lark-cli auth login` to re-authorize",
			)).WithFallback(
				"refresh state is unrecoverable because the stored token was cleared; re-authorize through this distribution's supported authorization flow",
			),
		)
	}
}

func synchronizeStoredTokenClock(ctx context.Context, httpClient *http.Client, opts UATCallOptions, stored *StoredUAToken, key *dpop.Key) error {
	syncCtx, cancel := context.WithTimeout(ctx, uatClockSyncTimeout)
	err := dpop.SynchronizeClock(syncCtx, httpClient, opts.Domain, key)
	defer cancel()
	if err != nil {
		return err
	}
	if err := key.Save(ctx); err != nil {
		return errs.NewAuthenticationError(errs.SubtypeDPoPKeyMissing,
			"failed to persist synchronized DPoP clock: %v", err).
			WithCause(err).
			WithHint("%s", dpop.KeyStoreUnavailableHint)
	}
	return persistBoundTokenClock(opts, stored, key)
}

func persistBoundTokenClock(opts UATCallOptions, stored *StoredUAToken, key *dpop.Key) error {
	// A new provider's clock belongs to its grant and is committed with the new token.
	if stored.TokenType != StoredTokenTypeDPoP || !stored.matchesProofProvider(key.ProofProviderName(), key.AuthHelperEndpoint()) {
		return nil
	}
	if hc, ok := key.AuthHelperClient(); ok {
		stored.AuthHelperConnectMs = int32(hc.ConnectTimeout / time.Millisecond)
		stored.AuthHelperRequestMs = int32(hc.RequestTimeout / time.Millisecond)
	}
	if sel, ok := key.DeviceCertSelector(); ok {
		stored.DeviceCertSelector = &sel
	}
	applyClockState(stored, key.Clock())
	_, swapped, err := compareAndSwapStoredToken(opts.AppId, opts.UserOpenId, stored, stored)
	if err != nil {
		return errs.NewInternalError(errs.SubtypeStorage,
			"failed to persist synchronized token clock: %v", err).WithCause(err)
	}
	if !swapped {
		return errs.NewInternalError(errs.SubtypeStorage, "stored token changed during clock synchronization").
			WithRetryable().WithHint("retry the command")
	}
	return nil
}

func refreshOnce(ctx context.Context, httpClient *http.Client, endpoint string, clientAuth ClientAuth, opts UATCallOptions, stored *StoredUAToken, proofKey *dpop.Key, allowClockRecovery bool) refreshResult {
	request := refreshRequest{
		GrantType:    "refresh_token",
		RefreshToken: stored.RefreshToken,
		ClientID:     opts.AppId,
	}
	form := url.Values{}
	paired, err := clientAuth.ApplyTokenAuth(ctx, form, core.ClientAssertionAudience(opts.Domain), extcred.TokenTypeUAT, proofKey)
	if err != nil {
		return refreshResult{action: refreshStopAndPreserve, err: err}
	}
	request.ClientAssertionType = form.Get("client_assertion_type")
	request.ClientAssertion = form.Get("client_assertion")
	request.ClientSecret = form.Get("client_secret")
	payload, err := json.Marshal(request)
	if err != nil {
		return refreshResult{
			action: refreshStopAndPreserve,
			err: errs.NewInternalError(errs.SubtypeSDKError,
				"failed to encode token refresh request: %v", err).
				WithCause(err),
		}
	}

	var wroteRequest atomic.Bool
	trace := &httptrace.ClientTrace{
		WroteRequest: func(httptrace.WroteRequestInfo) {
			wroteRequest.Store(true)
		},
	}
	requestCtx := httptrace.WithClientTrace(ctx, trace)
	req, err := http.NewRequestWithContext(requestCtx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return refreshResult{
			action: refreshStopAndPreserve,
			err: errs.NewInternalError(errs.SubtypeSDKError,
				"failed to create token refresh request: %v", err).
				WithCause(err),
		}
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	if proofKey != nil {
		var proofErr error
		var body dpop.AssertionBody
		if paired {
			body = func(assertion string) ([]byte, error) {
				grant := request
				grant.ClientAssertion = assertion
				return json.Marshal(grant)
			}
		}
		req, proofErr = dpop.PrepareTokenRequest(req, proofKey, dpop.TokenRefresh, body)
		if proofErr != nil {
			if paired {
				return refreshResult{action: refreshStopAndPreserve, err: proofErr}
			}
			return refreshResult{action: refreshStopAndPreserve, err: errs.NewAuthenticationError(
				errs.SubtypeDPoPProofFailed, "failed to generate token refresh DPoP proof: %v", proofErr).
				WithCause(proofErr)}
		}
	}

	resp, err := httpClient.Do(req)
	localReceiveTime := time.Now()
	if err != nil {
		if errors.Is(err, authhelper.ErrProofFailed) {
			if wroteRequest.Load() {
				err = errors.Join(err, ErrGrantAttempted)
			}
			return refreshResult{action: refreshStopAndPreserve, err: err}
		}
		if ctx.Err() != nil {
			action := refreshStopAndPreserve
			if wroteRequest.Load() {
				action = refreshStopAndClear
			}
			return refreshResult{action: action, err: ctx.Err()}
		}
		action := refreshRetryAndPreserve
		problem, typed := errs.ProblemOf(err)
		if typed && problem.Category == errs.CategoryPolicy {
			action = refreshStopAndPreserve
		} else if wroteRequest.Load() {
			action = refreshRetryAndClear
		}
		if !typed {
			err = errs.NewNetworkError(errs.SubtypeNetworkTransport,
				"token refresh request failed: %v", err).
				WithRetryable().
				WithCause(err)
		}
		return refreshResult{
			action: action,
			err:    err,
		}
	}
	defer resp.Body.Close()
	logHTTPResponse(resp)

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return refreshResult{
			action: refreshRetryAndClear,
			err: errs.NewNetworkError(errs.SubtypeNetworkTransport,
				"token refresh response read failed: %v", err).
				WithRetryable().
				WithCause(err),
		}
	}

	var parsed refreshResponse
	decodeErr := json.Unmarshal(body, &parsed)
	if parsed.Code != 0 || decodeErr != nil {
		if err := errclass.DecodePolicyError(body); err != nil {
			return refreshResult{action: refreshStopAndPreserve, err: err}
		}
	}
	if decodeErr != nil {
		return refreshResult{
			action: refreshRetryAndClear,
			err: errs.NewInternalError(errs.SubtypeInvalidResponse,
				"token refresh returned invalid JSON: %v", decodeErr).
				WithRetryable().
				WithCause(decodeErr),
		}
	}
	code := parsed.Code
	if code != 0 || parsed.Error != "" {
		if dpop.IsClockRecoverySignal(code, parsed.Error) && proofKey != nil {
			if !allowClockRecovery {
				return refreshResult{action: refreshStopAndPreserve, err: errs.NewAuthenticationError(
					errs.SubtypeDPoPTokenRejected, "Token Endpoint rejected DPoP proof after clock recovery").
					WithCode(code).
					WithCause(dpop.ErrInvalidProofResponse).
					WithHint("correct the system clock and retry; the refresh token was preserved")}
			}
			serverTime, dateErr := http.ParseTime(resp.Header.Get("Date"))
			if dateErr != nil {
				clockErr := errs.NewAuthenticationError(errs.SubtypeDPoPClockSyncFailed,
					"Token Endpoint rejected DPoP proof and did not provide a valid server time").
					WithCode(code).
					WithCause(errors.Join(dpop.ErrInvalidProofResponse, dateErr)).
					WithHint("correct the system clock and retry; the refresh token was preserved")
				return refreshResult{action: refreshStopAndPreserve, err: clockErr}
			}
			proofKey.Clock().SetServerTime(serverTime, localReceiveTime)
			if err := proofKey.Save(ctx); err != nil {
				return refreshResult{action: refreshStopAndPreserve, err: errs.NewAuthenticationError(
					errs.SubtypeDPoPKeyMissing, "failed to persist recovered DPoP clock: %v", err).
					WithCause(err).
					WithHint("%s", dpop.KeyStoreUnavailableHint)}
			}
			if err := persistBoundTokenClock(opts, stored, proofKey); err != nil {
				return refreshResult{action: refreshStopAndPreserve, err: err}
			}
			return refreshResult{action: refreshRetryAfterClockSync, err: errs.NewAuthenticationError(
				errs.SubtypeDPoPTokenRejected, "Token Endpoint rejected DPoP proof because iat was invalid").
				WithCode(code).WithRetryable()}
		}
		meta, knownCode := errclass.LookupCodeMeta(code)

		message := parsed.ErrorDescription
		if message == "" {
			message = parsed.Error
		}
		if message == "" {
			message = fmt.Sprintf("token refresh failed with code %d", code)
		}
		action := refreshActionForCode(code)
		if knownCode && meta.Category == errs.CategoryAuthentication {
			authErr := errs.NewAuthenticationError(meta.Subtype, "%s", message).
				WithCode(code).
				WithUserOpenID(opts.UserOpenId)
			if meta.Retryable {
				authErr.WithRetryable()
			}
			return refreshResult{action: action, err: authErr}
		}
		apiErr := errs.NewAPIError(errs.SubtypeUnknown, "%s", message).
			WithCode(code)
		if action == refreshRetryAndPreserve || action == refreshRetryAndClear {
			apiErr.WithRetryable()
		}
		return refreshResult{action: action, err: apiErr}
	}

	if parsed.RefreshToken == "" {
		parsed.RefreshToken = stored.RefreshToken
	}

	if parsed.AccessToken == "" {
		return refreshResult{
			action: refreshStopAndPreserve,
			err: errs.NewInternalError(errs.SubtypeInvalidResponse,
				"token refresh response is missing required field access_token").
				WithRetryable(),
		}
	}
	// An ordinary grant may have a new Bearer binding under preferred mode.
	// A refresh that retains its existing key must receive another DPoP token.
	ordinarySwitch := len(opts.ProofProviderConfigs) == 0 && opts.needsNewGrant(stored)
	allowNewBearer := ordinarySwitch && !opts.DPoPMode.Required() && strings.EqualFold(parsed.TokenType, StoredTokenTypeBearer)
	if ordinarySwitch && parsed.TokenType != "" && !strings.EqualFold(parsed.TokenType, StoredTokenTypeBearer) &&
		!strings.EqualFold(parsed.TokenType, dpop.TokenType) {
		return refreshResult{action: refreshStopAndPreserve, err: errs.NewInternalError(errs.SubtypeInvalidResponse,
			"Token Endpoint returned an unsupported token_type for an ordinary grant")}
	}
	if proofKey != nil && !strings.EqualFold(parsed.TokenType, dpop.TokenType) && !allowNewBearer {
		hint := recovery.Join("", recovery.Command(
			recovery.TargetAuthLogin,
			"run `lark-cli config set dpop disabled`, then `lark-cli auth login` to replace the DPoP credential with a Bearer credential",
		)).WithFallback(
			"configure this profile to use Bearer credentials by running `lark-cli config set dpop disabled`",
		)
		return refreshResult{
			action: refreshStopAndPreserve,
			err: recovery.Attach(errs.NewAuthenticationError(errs.SubtypeDPoPRequired,
				"Token Endpoint returned %q token_type for a DPoP request", parsed.TokenType), hint),
		}
	}
	if proofKey == nil && strings.EqualFold(parsed.TokenType, dpop.TokenType) {
		return refreshResult{
			action: refreshStopAndPreserve,
			err: errs.NewAuthenticationError(errs.SubtypeDPoPKeyMissing,
				"Token Endpoint returned a DPoP token for a refresh request that had no proof key").
				WithHint("enable DPoP and re-authorize so the CLI can bind a key; the refresh token was preserved"),
		}
	}

	if parsed.ExpiresIn == nil || *parsed.ExpiresIn <= 0 {
		parsed.ExpiresIn = new(int64)
		*parsed.ExpiresIn = 7200 // 2 hours
	}

	if parsed.RefreshTokenExpiresIn == nil || *parsed.RefreshTokenExpiresIn <= 0 {
		parsed.RefreshTokenExpiresIn = new(int64)
		if stored.RefreshExpiresAt <= 0 {
			*parsed.RefreshTokenExpiresIn = 2592000 // 30 days
		} else {
			now := tokenNow(stored).UnixMilli()
			*parsed.RefreshTokenExpiresIn = (stored.RefreshExpiresAt - now) / 1000
		}
	}

	return refreshResult{action: refreshSaveResponse, response: parsed}
}

func refreshActionForCode(code int) refreshAction {
	meta, ok := errclass.LookupCodeMeta(code)
	if ok && meta.Retryable {
		return refreshRetryAndPreserve
	}
	// Retryability is opt-in. Unknown and known non-retryable codes
	// deliberately stop and clear; doRefreshToken then reports the resulting
	// missing-credential state while retaining the API error as a cause.
	return refreshStopAndClear
}

// saveRefreshResponse persists a successful refresh response. The caller must
// hold the account's token storage lock.
func saveRefreshResponse(opts UATCallOptions, stored *StoredUAToken, response refreshResponse, proofKey *dpop.Key, changeBinding bool) (*StoredUAToken, *dpop.Binding, error) {
	if changeBinding && response.AccessToken == stored.AccessToken {
		return nil, nil, errs.NewInternalError(errs.SubtypeInvalidResponse, "Token Endpoint returned the previous access token for a new proof provider")
	}
	if changeBinding && strings.EqualFold(response.TokenType, StoredTokenTypeBearer) {
		proofKey = nil
	}
	now := time.Now().UnixMilli()
	if proofKey != nil {
		now = proofKey.Clock().Now().UnixMilli()
	}
	scope := response.Scope
	if scope == "" {
		scope = stored.Scope
	}

	updated := &StoredUAToken{
		UserOpenId:       stored.UserOpenId,
		AppId:            opts.AppId,
		AccessToken:      response.AccessToken,
		RefreshToken:     response.RefreshToken,
		ExpiresAt:        now + *response.ExpiresIn*1000,
		RefreshExpiresAt: now + *response.RefreshTokenExpiresIn*1000,
		Scope:            scope,
		GrantedAt:        stored.GrantedAt,
		TokenType:        StoredTokenTypeBearer,
	}
	var binding *dpop.Binding
	if proofKey != nil {
		var err error
		if changeBinding {
			binding, err = dpop.NewBinding(response.AccessToken, proofKey)
		} else if stored.TokenType != StoredTokenTypeDPoP || !proofKey.MatchesKeyID(stored.DPoPKeyID) ||
			!stored.matchesProofProvider(proofKey.ProofProviderName(), proofKey.AuthHelperEndpoint()) {
			return nil, nil, recovery.Attach(errs.NewAuthenticationError(errs.SubtypeDPoPBindingMismatch,
				"refresh cannot replace the DPoP key bound to the stored access token"),
				dpopReauthorizationHint("run `lark-cli auth login` to issue a new DPoP-bound token"))
		} else {
			binding, err = dpop.RestoreBinding(response.AccessToken, stored.DPoPKeyID, stored.DPoPJKT, proofKey)
		}
		if err != nil {
			return nil, nil, errs.NewAuthenticationError(errs.SubtypeDPoPProofFailed,
				"failed to bind refreshed access token: %v", err).WithCause(err)
		}
		updated.SetDPoPBinding(binding)
	}
	current, swapped, err := compareAndSwapStoredToken(opts.AppId, opts.UserOpenId, stored, updated)
	if err != nil {
		return nil, nil, err
	}
	if !swapped {
		if opts.ErrOut != nil {
			fmt.Fprintf(opts.ErrOut,
				"[lark-cli] [WARN] uat-client: stored token changed during refresh for %s, preserving current token\n",
				opts.UserOpenId)
		}
		if current != nil && opts.needsNewGrant(current) {
			return nil, nil, errs.NewInternalError(errs.SubtypeStorage, "stored token changed during proof provider switch").WithRetryable().WithHint("retry the command")
		}
		resolved, err := resolveStoredTokenGenerationConflict(current, opts.UserOpenId)
		return resolved, nil, err
	}
	return updated, binding, nil
}

func resolveStoredTokenGenerationConflict(current *StoredUAToken, userOpenId string) (*StoredUAToken, error) {
	if current == nil {
		return nil, nil
	}
	if TokenStatus(current) == "valid" {
		return current, nil
	}
	return nil, errs.NewInternalError(errs.SubtypeStorage,
		"stored refresh token changed while refreshing user %q", userOpenId).
		WithRetryable().
		WithHint("retry the command")
}

func ensureTokenStorageWritable(appID, userOpenID string) error {
	if appID == "" || userOpenID == "" {
		return errs.NewValidationError(errs.SubtypeInvalidArgument,
			"cannot validate refresh token storage without user identity").
			WithParam("app-id/user-open-id")
	}

	probeUserOpenID := fmt.Sprintf("%s:%s:refresh-storage-probe", appID, userOpenID)
	probeToken := &StoredUAToken{
		AppId:       appID,
		UserOpenId:  probeUserOpenID,
		AccessToken: "refresh-storage-probe",
		Scope:       "",
	}

	if err := SetStoredToken(probeToken); err != nil {
		return err
	}
	return RemoveStoredToken(appID, probeUserOpenID)
}
