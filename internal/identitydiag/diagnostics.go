// Copyright (c) 2026 Lark Technologies Pte. Ltd.
// SPDX-License-Identifier: MIT

package identitydiag

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/larksuite/cli/errs"
	extcred "github.com/larksuite/cli/extension/credential"
	larkauth "github.com/larksuite/cli/internal/auth"
	"github.com/larksuite/cli/internal/client"
	"github.com/larksuite/cli/internal/cmdutil"
	"github.com/larksuite/cli/internal/core"
	"github.com/larksuite/cli/internal/credential"
	"github.com/larksuite/cli/internal/dpop"
	"github.com/larksuite/cli/internal/keysigner/authhelper"
	"github.com/larksuite/cli/internal/recovery"
)

const (
	StatusReady         = "ready"
	StatusNotConfigured = "not_configured"
	StatusMissing       = "missing"
	StatusNeedsRefresh  = "needs_refresh"
	StatusVerifyFailed  = "verify_failed"
	StatusError         = "error"
)

// verifyTimeout bounds each network call made during --verify so that a
// hanging server cannot wedge `auth status --verify` or `doctor`. Mirrors
// the 10s timeout used by the doctor endpoint probe.
const verifyTimeout = 10 * time.Second

// Result describes the independently usable bot and user identities.
type Result struct {
	Bot  Identity `json:"bot"`
	User Identity `json:"user"`
}

// Identity is a single identity diagnostic result.
type Identity struct {
	Status           string          `json:"status"`
	Available        bool            `json:"available"`
	Verified         *bool           `json:"verified,omitempty"`
	Message          string          `json:"message,omitempty"`
	Hint             string          `json:"hint,omitempty"`
	Error            errs.TypedError `json:"error,omitempty"`
	OpenID           string          `json:"openId,omitempty"`
	AppName          string          `json:"appName,omitempty"`
	UserName         string          `json:"userName,omitempty"`
	TokenStatus      string          `json:"tokenStatus,omitempty"`
	Scope            string          `json:"scope,omitempty"`
	ExpiresAt        string          `json:"expiresAt,omitempty"`
	RefreshExpiresAt string          `json:"refreshExpiresAt,omitempty"`
	GrantedAt        string          `json:"grantedAt,omitempty"`
	// The verified token's DPoP binding and the grant signer are independent.
	DPoPProofProvider       string `json:"dpopProofProvider,omitempty"`
	ClientAssertionProvider string `json:"clientAssertionProvider,omitempty"`
	// Local token metadata is projected by auth status without loading the key
	// a second time and potentially disagreeing with this readiness result.
	TokenType            string `json:"-"`
	DPoPKeyStatus        string `json:"-"`
	DPoPKeyProvider      string `json:"-"` // Key backend, e.g. macos-keychain for a local-key proof.
	DPoPKeySecurityLevel string `json:"-"`
	recoveryTarget       recovery.Target
	recoveryError        error
}

// withCommandRecovery binds user-facing recovery text to the command it
// requires. Keeping the pair behind one constructor prevents a new diagnostic
// from emitting a command hint without the build-local filtering metadata.
func withCommandRecovery(identity Identity, target recovery.Target, hint string) Identity {
	identity.Hint = hint
	identity.recoveryTarget = target
	return identity
}

// FilterRecovery projects both diagnostic hint fields onto the command surface.
func FilterRecovery(result Result, projector *recovery.Projector) Result {
	filter := func(identity Identity) Identity {
		if identity.recoveryError != nil {
			rendered := projector.Render(identity.recoveryError)
			if errors.As(rendered, &identity.Error) {
				identity.Hint = identity.Error.ProblemDetail().Hint
			}
		}
		if identity.recoveryTarget != "" && !projector.CanReference(identity.recoveryTarget) {
			identity.Hint = ""
			if cloned, ok := recovery.CloneTyped(identity.Error); ok && errors.As(cloned, &identity.Error) {
				identity.Error.ProblemDetail().Hint = ""
			}
		}
		return identity
	}
	result.Bot = filter(result.Bot)
	result.User = filter(result.User)
	return result
}

const verifyNetworkHint = "check network connectivity or proxy settings; if running inside a network-isolated sandbox, retry outside the sandbox"

func withVerificationError(identity Identity, label string, err error) Identity {
	var typed errs.TypedError
	if !errors.As(err, &typed) {
		var urlErr *url.Error
		var netErr net.Error
		if !errors.As(err, &urlErr) && !errors.As(err, &netErr) {
			return identity
		}
		if !errors.As(client.WrapDoAPIError(err), &typed) {
			return identity
		}
	}
	problem := typed.ProblemDetail()
	if problem == nil {
		return identity
	}
	switch problem.Category {
	case errs.CategoryPolicy:
		if problem.Hint != "" {
			identity.Hint = problem.Hint
			identity.recoveryTarget = ""
			identity.recoveryError = err
		}
	case errs.CategoryNetwork:
		identity.Message = label + " identity: verify failed: " + problem.Message
		hint := problem.Hint
		if hint == "" {
			hint = verifyNetworkHint
			if cloned, ok := recovery.CloneTyped(typed); ok && errors.As(cloned, &typed) {
				typed.ProblemDetail().Hint = hint
			}
		}
		identity.Hint = hint
		identity.recoveryTarget = ""
		identity.recoveryError = nil
	case errs.CategoryAuthentication, errs.CategoryConfig:
		identity.Message = label + " identity: verify failed: " + problem.Message
		if problem.Hint != "" || errors.Is(err, authhelper.ErrProofFailed) {
			identity.Hint = problem.Hint
			identity.recoveryTarget = ""
			identity.recoveryError = err
		}
	default:
		return identity
	}
	// Keep the concrete typed value: reducing it to Problem would discard
	// policy-specific wire fields such as challenge_url or rules.
	identity.Error = typed
	return identity
}

// Diagnose checks bot and user identities separately. When verify is false,
// it only reports local readiness and skips server calls.
func Diagnose(ctx context.Context, f *cmdutil.Factory, cfg *core.CliConfig, verify bool) Result {
	if ctx == nil {
		ctx = context.Background()
	}
	// An external provider mints tokens on demand and blocks interactive auth,
	// so the built-in keychain heuristics and "auth login" hints don't apply.
	if provider := activeExternalProvider(ctx, f); provider != "" {
		return diagnoseExternal(ctx, f, cfg, provider, verify)
	}
	return Result{
		Bot:  diagnoseBot(ctx, f, cfg, verify),
		User: diagnoseUser(ctx, f, cfg, verify),
	}
}

// activeExternalProvider returns the active extension provider name, or "".
// An error degrades to the built-in path: an unreachable provider would already
// have failed the f.Config() that produced cfg.
func activeExternalProvider(ctx context.Context, f *cmdutil.Factory) string {
	if f == nil || f.Credential == nil {
		return ""
	}
	name, err := f.Credential.ActiveExtensionProviderName(ctx)
	if err != nil {
		return ""
	}
	return name
}

func diagnoseExternal(ctx context.Context, f *cmdutil.Factory, cfg *core.CliConfig, provider string, verify bool) Result {
	if cfg == nil || cfg.AppID == "" {
		notConfigured := Identity{
			Status:  StatusNotConfigured,
			Message: "not configured (missing app config)",
			Hint:    externalCredentialHint(provider),
		}
		return Result{Bot: notConfigured, User: notConfigured}
	}
	// SupportedIdentities == 0 is "unspecified" — treat as both, per CanBot.
	ids := extcred.IdentitySupport(cfg.SupportedIdentities)
	supportsBot := cfg.SupportedIdentities == 0 || ids.Has(extcred.SupportsBot)
	supportsUser := cfg.SupportedIdentities == 0 || ids.Has(extcred.SupportsUser)
	return Result{
		Bot:  diagnoseExternalBot(ctx, f, cfg, provider, supportsBot, verify),
		User: diagnoseExternalUser(ctx, f, cfg, provider, supportsUser, verify),
	}
}

func diagnoseExternalBot(ctx context.Context, f *cmdutil.Factory, cfg *core.CliConfig, provider string, supported, verify bool) Identity {
	if !supported {
		return notProvidedExternally("Bot", provider)
	}
	id := Identity{Status: StatusReady, Available: true, Message: "Bot identity: ready (provided by " + provider + ")"}
	if !verify {
		return id
	}
	token, err := resolveBotToken(ctx, f, cfg)
	if err != nil {
		return externalVerifyFailed(id, "Bot", provider, err)
	}
	info, err := fetchBotInfo(ctx, f, cfg, token)
	if err != nil {
		return externalVerifyFailed(id, "Bot", provider, err)
	}
	id.Verified = boolPtr(true)
	id.OpenID = info.OpenID
	id.AppName = info.AppName
	return id
}

func diagnoseExternalUser(ctx context.Context, f *cmdutil.Factory, cfg *core.CliConfig, provider string, supported, verify bool) Identity {
	if !supported {
		return notProvidedExternally("User", provider)
	}
	// enrichUserInfo populates UserOpenId only after the provider returns and
	// verifies a UAT (and clears it on failure), so a resolved open id is the
	// external analogue of a keychain token being present.
	if cfg.UserOpenId == "" {
		return Identity{
			Status:  StatusMissing,
			Message: "User identity: not signed in via credential source " + provider,
			Hint:    externalCredentialHint(provider),
		}
	}
	id := Identity{
		Status:      StatusReady,
		Available:   true,
		TokenStatus: StatusReady,
		UserName:    cfg.UserName,
		OpenID:      cfg.UserOpenId,
		Message:     "User identity: ready (provided by " + provider + ")",
	}
	if !verify {
		return id
	}
	if _, err := f.Credential.ResolveToken(ctx, credential.NewTokenSpec(core.AsUser, cfg.AppID)); err != nil {
		return externalVerifyFailed(id, "User", provider, err)
	}
	id.Verified = boolPtr(true)
	return id
}

func notProvidedExternally(label, provider string) Identity {
	return Identity{
		Status:  StatusNotConfigured,
		Message: label + " identity: not provided by credential source " + provider,
		Hint:    externalCredentialHint(provider),
	}
}

// externalVerifyFailed flips id to verify-failed, keeping any identity fields
// (open id, user name) already resolved before the probe.
func externalVerifyFailed(id Identity, label, provider string, err error) Identity {
	id.Available = false
	id.Verified = boolPtr(false)
	id.Status = StatusVerifyFailed
	id.TokenStatus = ""
	id.Message = label + " identity: verify failed: " + err.Error()
	id.Hint = externalCredentialHint(provider)
	var typed errs.TypedError
	if errors.As(err, &typed) && typed.ProblemDetail() != nil && typed.ProblemDetail().Category == errs.CategoryPolicy {
		id.Error = typed
	}
	return id
}

// externalCredentialHint reports the constraint, not a remediation: the
// identity is the provider's to manage, not lark-cli's to fix. What to do about
// it is the caller's call — there may be no user to ask.
func externalCredentialHint(provider string) string {
	return fmt.Sprintf("managed by the external credential provider %q and cannot be configured via lark-cli", provider)
}

func diagnoseBot(ctx context.Context, f *cmdutil.Factory, cfg *core.CliConfig, verify bool) Identity {
	if cfg == nil || cfg.AppID == "" {
		return withCommandRecovery(Identity{
			Status:  StatusNotConfigured,
			Message: "Bot identity: not configured (missing app config)",
		}, recovery.TargetConfig, "run: lark-cli config --help")
	}
	if !cfg.CanBot() {
		return Identity{
			Status:  StatusNotConfigured,
			Message: "Bot identity: not configured (bot identity is not available in current credential context)",
			Hint:    "check strict mode or the active credential provider",
		}
	}
	// Private-key JWT apps have no app secret, so absence of a secret is not
	// enough to classify the bot identity as unconfigured.
	if cfg.SupportedIdentities == 0 && !credential.HasRealAppSecret(cfg.AppSecret) &&
		cfg.AuthMethod != core.AuthMethodPrivateKeyJWTLocalKeyPair {
		return withCommandRecovery(Identity{
			Status:  StatusNotConfigured,
			Message: "Bot identity: not configured (missing app secret or bot token)",
		}, recovery.TargetConfig, "run: lark-cli config --help")
	}

	id := Identity{
		Status:    StatusReady,
		Available: true,
		Message:   "Bot identity: ready",
	}
	if !verify {
		return id
	}

	token, err := resolveBotToken(ctx, f, cfg)
	if err != nil {
		status := StatusVerifyFailed
		var unavailable *credential.TokenUnavailableError
		if errors.As(err, &unavailable) {
			status = StatusNotConfigured
		}
		return withVerificationError(Identity{
			Status:   status,
			Verified: boolPtr(false),
			Message:  "Bot identity: " + StatusMessage(status) + ": " + err.Error(),
			Hint:     "check app credentials or the active credential provider",
		}, "Bot", err)
	}

	info, err := fetchBotInfo(ctx, f, cfg, token)
	if err != nil {
		return withVerificationError(Identity{
			Status:   StatusVerifyFailed,
			Verified: boolPtr(false),
			Message:  "Bot identity: verify failed: " + err.Error(),
			Hint:     "check app credentials, scopes, network, or tenant access token configuration",
		}, "Bot", err)
	}

	id.Verified = boolPtr(true)
	id.OpenID = info.OpenID
	id.AppName = info.AppName
	id.DPoPProofProvider = info.DPoPProofProvider
	id.ClientAssertionProvider = info.ClientAssertionProvider
	return id
}

func diagnoseUser(ctx context.Context, f *cmdutil.Factory, cfg *core.CliConfig, verify bool) Identity {
	if cfg == nil || cfg.AppID == "" {
		return withCommandRecovery(Identity{
			Status:  StatusNotConfigured,
			Message: "User identity: not configured (missing app config)",
		}, recovery.TargetConfig, "run: lark-cli config --help")
	}
	if cfg.UserOpenId == "" {
		return withCommandRecovery(Identity{
			Status:  StatusMissing,
			Message: "User identity: missing (no user logged in)",
		}, recovery.TargetAuthLogin, "run: lark-cli auth login --help")
	}

	id := Identity{
		UserName: cfg.UserName,
		OpenID:   cfg.UserOpenId,
	}
	stored, err := larkauth.GetStoredToken(cfg.AppID, cfg.UserOpenId)
	if err != nil {
		id.Status = StatusError
		id.Message = "User identity: error (" + err.Error() + ")"
		if problem, ok := errs.ProblemOf(err); ok {
			id.Hint = problem.Hint
			id.Error = problem
			id.recoveryError = err
		}
		return id
	}
	if stored == nil {
		id.Status = StatusMissing
		id.Message = "User identity: missing (no token in keychain for " + cfg.UserOpenId + ")"
		return withCommandRecovery(id, recovery.TargetAuthLogin, "run: lark-cli auth login --help")
	}

	id = userTokenIdentity(cfg, stored.Status())
	id.TokenType = stored.TokenType
	var policy larkauth.TerminalPolicy
	if stored.TokenType == larkauth.StoredTokenTypeDPoP {
		id.DPoPKeyStatus = "unverified"
		id.DPoPKeyProvider = stored.DPoPProvider
		if id.DPoPKeyProvider == "" {
			id.DPoPKeyProvider = dpop.LocalKeyProviderName
		}
		id.DPoPKeySecurityLevel = stored.DPoPKeySecurityLevel
		if !verify && !dpop.IsEnterpriseProvider(stored.DPoPProvider) {
			binding, bindingErr := policy.RestoreBinding(ctx, stored, nil)
			if bindingErr != nil {
				id.Status = StatusMissing
				id.Available = false
				id.DPoPKeyStatus = "missing"
				id.Message = "User identity: missing (DPoP key unavailable or inconsistent)"
				if problem, ok := errs.ProblemOf(bindingErr); ok {
					id.Hint = problem.Hint
					var typed errs.TypedError
					if errors.As(bindingErr, &typed) {
						id.Error = typed
					}
					id.recoveryError = bindingErr
					return id
				}
				return withCommandRecovery(id, recovery.TargetAuthLogin, "run: lark-cli auth login --help")
			}
			if binding != nil {
				id.DPoPKeyStatus = "available"
				id.DPoPKeyProvider = binding.Key().Provider()
				id.DPoPKeySecurityLevel = string(binding.KeyStoreSecureLevel)
			}
		}
	}
	if !verify || !id.Available {
		return id
	}

	markVerifyFailed := func(reason, hint string, target recovery.Target) Identity {
		id.Status = StatusVerifyFailed
		id.Available = false
		id.Verified = boolPtr(false)
		id.Message = "User identity: verify failed: " + reason
		if hint != "" {
			id = withCommandRecovery(id, target, hint)
		}
		return id
	}

	httpClient, err := f.HttpClient()
	if err != nil {
		return markVerifyFailed("create HTTP client: "+err.Error(), "", "")
	}
	signer, err := larkauth.ResolveConfigSigner(cfg, f.Keychain)
	if err != nil {
		return markVerifyFailed("resolve key signer: "+err.Error(), "run: lark-cli doctor", "")
	}
	localCredentials := cfg.CredentialSource == "" || cfg.CredentialSource == core.CredentialSourceLocal
	if f.QueryTerminalConfig != nil && localCredentials {
		queryCtx, cancel := context.WithTimeout(ctx, verifyTimeout)
		policy, err = f.QueryTerminalConfig(queryCtx, httpClient, cfg.Brand, larkauth.ClientAuthFromConfig(cfg, signer))
		cancel()
		if err != nil {
			// Verify the same downgrade decision a real UAT refresh makes.
			policy, err = larkauth.ContinueAfterTerminalLookupFailure(ctx, err, f.IOStreams.ErrOut)
		}
		if err != nil {
			return withVerificationError(markVerifyFailed(err.Error(), "", ""), "User", err)
		}
	}
	opts := larkauth.NewUATCallOptions(cfg, f.IOStreams.ErrOut, signer, policy)
	token, err := larkauth.GetValidAccessToken(ctx, httpClient, opts)
	if err != nil {
		if problem, ok := errs.ProblemOf(err); ok && (problem.Subtype == errs.SubtypeDPoPKeyMissing || problem.Subtype == errs.SubtypeDPoPBindingMismatch || problem.Subtype == errs.SubtypeDeviceCertUnavailable) {
			id.DPoPKeyStatus = "missing"
			id.Status = StatusMissing
			id.Available = false
			id.Message = "User identity: missing (DPoP key unavailable or inconsistent)"
			id.Hint = problem.Hint
			var typed errs.TypedError
			if errors.As(err, &typed) {
				id.Error = typed
			}
			id.recoveryError = err
			return id
		}
		return withVerificationError(
			markVerifyFailed("token unusable: "+err.Error(), "run: lark-cli auth login --help", recovery.TargetAuthLogin),
			"User", err,
		)
	}
	describe := func(token *larkauth.AccessTokenResult) {
		id = userTokenIdentity(cfg, token.Status)
		if token.DPoP != nil {
			id.TokenType = larkauth.StoredTokenTypeDPoP
			id.DPoPKeyProvider = token.DPoP.Key().Provider()
			id.DPoPKeySecurityLevel = string(token.DPoP.KeyStoreSecureLevel)
			id.DPoPKeyStatus = "unverified"
		} else {
			id.TokenType = larkauth.StoredTokenTypeBearer
		}
	}
	describe(token)
	sdk, err := f.LarkClient()
	if err != nil {
		return markVerifyFailed("SDK init failed: "+err.Error(), "", "")
	}
	verifyCtx, cancel := context.WithTimeout(ctx, verifyTimeout)
	defer cancel()
	source := cfg.CredentialSource
	if localCredentials {
		source = core.CredentialSourceLocal
	}
	verifyCtx = core.WithCredentialSource(verifyCtx, source)
	err = larkauth.VerifyUserToken(verifyCtx, sdk, token.AccessToken, token.DPoP)
	if err != nil && localCredentials && f.Credential != nil {
		original := credential.NewLocalUserTokenResult(cfg, token)
		next, recoverErr := f.Credential.RecoverResourceToken(dpop.WithBinding(verifyCtx, nil), original, err)
		if recoverErr != nil {
			err = recoverErr
		} else if next != nil {
			token = &larkauth.AccessTokenResult{
				AccessToken:             next.Token,
				DPoP:                    next.DPoP,
				ClientAssertionProvider: next.ClientAssertionProvider,
				Status:                  next.UATStatus,
			}
			describe(token)
			err = larkauth.VerifyUserToken(verifyCtx, sdk, token.AccessToken, token.DPoP)
		}
	}
	if err != nil {
		if problem, ok := errs.ProblemOf(err); ok {
			switch problem.Subtype {
			case errs.SubtypeDPoPKeyMissing, errs.SubtypeDPoPBindingMismatch, errs.SubtypeDeviceCertUnavailable:
				id.DPoPKeyStatus = "missing"
			case errs.SubtypeDPoPProofFailed:
				id.DPoPKeyStatus = "unverified"
			}
		}
		return withVerificationError(
			markVerifyFailed("server rejected token: "+err.Error(), "run: lark-cli auth login --help", recovery.TargetAuthLogin),
			"User", err,
		)
	}
	id.Verified = boolPtr(true)
	id.DPoPProofProvider = token.DPoP.Key().ProofProviderName()
	if id.DPoPProofProvider == dpop.LocalKeyProviderName {
		id.DPoPKeyStatus = "available"
	}
	id.ClientAssertionProvider = token.ClientAssertionProvider
	return id
}

func resolveBotToken(ctx context.Context, f *cmdutil.Factory, cfg *core.CliConfig) (*credential.TokenResult, error) {
	if f == nil || f.Credential == nil {
		return nil, &credential.TokenUnavailableError{Type: credential.TokenTypeTAT}
	}
	result, err := f.Credential.ResolveToken(ctx, credential.NewTokenSpec(core.AsBot, cfg.AppID))
	if err != nil {
		return nil, err
	}
	if err := validateBotToken(cfg, result); err != nil {
		return nil, err
	}
	return result, nil
}

func validateBotToken(cfg *core.CliConfig, result *credential.TokenResult) error {
	if result == nil || result.Token == "" {
		return &credential.TokenUnavailableError{Type: credential.TokenTypeTAT}
	}
	if cfg != nil && cfg.DPoPMode.Required() &&
		result.Source == core.CredentialSourceLocal && result.DPoP == nil {
		return errs.NewAuthenticationError(errs.SubtypeDPoPRequired,
			"this profile requires DPoP but the local bot credential is Bearer")
	}
	return nil
}

type botInfo struct {
	OpenID                  string
	AppName                 string
	DPoPProofProvider       string
	ClientAssertionProvider string
}

func fetchBotInfo(ctx context.Context, f *cmdutil.Factory, cfg *core.CliConfig, token *credential.TokenResult) (*botInfo, error) {
	httpClient, err := f.HttpClient()
	if err != nil {
		return nil, fmt.Errorf("create HTTP client: %w", err)
	}
	ctx, cancel := context.WithTimeout(core.WithCredentialSource(ctx, token.Source), verifyTimeout)
	defer cancel()
	url := strings.TrimRight(core.ResolveEndpoints(cfg.Brand).Open, "/") + "/open-apis/bot/v3/info"
	resp, err := sendBotInfoRequest(ctx, httpClient, url, token)
	if err != nil && f.Credential != nil {
		// Verify the same single recovery a real bot request makes.
		next, recoverErr := f.Credential.RecoverResourceToken(dpop.WithBinding(ctx, nil), token, err)
		if recoverErr != nil {
			return nil, recoverErr
		}
		if next != nil {
			if err := validateBotToken(cfg, next); err != nil {
				return nil, err
			}
			token = next
			resp, err = sendBotInfoRequest(ctx, httpClient, url, token)
		}
	}
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(resp.Body)
	// /open-apis/bot/v3/info returns `{code, msg, bot: {...}}` — the bot
	// payload is under "bot", not "data" as the newer Lark API convention.
	var envelope struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
		Data struct {
			OpenID  string `json:"open_id"`
			AppName string `json:"app_name"`
		} `json:"bot"`
	}
	parseErr := json.Unmarshal(body, &envelope)

	if resp.StatusCode >= 400 {
		// Lark error responses are usually `{code, msg}` envelopes even on
		// non-2xx — surface them when present so callers see why bot auth
		// was rejected, not just the bare HTTP code.
		if parseErr == nil && envelope.Code != 0 {
			return nil, fmt.Errorf("HTTP %d: [%d] %s", resp.StatusCode, envelope.Code, envelope.Msg)
		}
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	if parseErr != nil {
		return nil, fmt.Errorf("parse response: %w", parseErr)
	}
	if envelope.Code != 0 {
		return nil, fmt.Errorf("[%d] %s", envelope.Code, envelope.Msg)
	}
	if envelope.Data.OpenID == "" {
		return nil, errors.New("open_id is empty")
	}
	return &botInfo{
		OpenID: envelope.Data.OpenID, AppName: envelope.Data.AppName,
		DPoPProofProvider:       token.DPoP.Key().ProofProviderName(),
		ClientAssertionProvider: token.ClientAssertionProvider,
	}, nil
}

func sendBotInfoRequest(ctx context.Context, httpClient *http.Client, url string, token *credential.TokenResult) (*http.Response, error) {
	req, err := http.NewRequestWithContext(dpop.WithBinding(ctx, token.DPoP), http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token.Token)
	return httpClient.Do(req)
}

func userTokenIdentity(cfg *core.CliConfig, status larkauth.UATStatus) Identity {
	id := Identity{
		UserName: cfg.UserName, OpenID: cfg.UserOpenId,
		TokenStatus: status.TokenStatus, Scope: status.Scope,
		ExpiresAt: formatMillis(status.ExpiresAt), GrantedAt: formatMillis(status.GrantedAt),
	}
	// Device flow copies the access expiry when no refresh token was issued.
	if status.HasRefreshToken {
		id.RefreshExpiresAt = formatMillis(status.RefreshExpiresAt)
	}
	switch status.TokenStatus {
	case "valid":
		id.Status = StatusReady
		id.Available = true
		id.Message = "User identity: ready"
		if !status.HasRefreshToken {
			id.Message = fmt.Sprintf("User identity: ready until %s, then a new login is required (this login received no refresh token, so it cannot be renewed automatically)", id.ExpiresAt)
			id = withCommandRecovery(id, recovery.TargetAuthLogin, fmt.Sprintf(
				"no refresh token because %s; to stop re-authorizing every 2 hours, %s",
				larkauth.NoRefreshTokenCause, larkauth.NoRefreshTokenFix(cfg.Brand, cfg.AppID)))
		}
	case "needs_refresh":
		id.Status = StatusNeedsRefresh
		id.Available = true
		id.Message = "User identity: needs refresh (will auto-refresh on next user API call)"
	default:
		id.Status = StatusMissing
		if !status.HasRefreshToken {
			id.Message = "User identity: missing (access token expired; this login received no refresh token, so it could not be renewed)"
			return withCommandRecovery(id, recovery.TargetAuthLogin, fmt.Sprintf(
				"no refresh token because %s; to stop re-authorizing every 2 hours, %s; run: lark-cli auth login --help",
				larkauth.NoRefreshTokenCause, larkauth.NoRefreshTokenFix(cfg.Brand, cfg.AppID)))
		}
		id.Message = "User identity: missing (refresh token expired)"
		return withCommandRecovery(id, recovery.TargetAuthLogin, "run: lark-cli auth login --help")
	}
	return id
}

func formatMillis(ms int64) string {
	if ms <= 0 {
		return ""
	}
	return time.UnixMilli(ms).Format(time.RFC3339)
}

func StatusMessage(status string) string {
	switch status {
	case StatusNotConfigured:
		return "not configured"
	case StatusVerifyFailed:
		return "verify failed"
	case StatusError:
		return "error"
	case StatusNeedsRefresh:
		return "needs refresh"
	case StatusMissing:
		return "missing"
	default:
		return status
	}
}

func boolPtr(v bool) *bool {
	return &v
}
