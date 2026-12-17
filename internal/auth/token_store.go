// Copyright (c) 2026 Lark Technologies Pte. Ltd.
// SPDX-License-Identifier: MIT

package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/larksuite/cli/errs"
	extcred "github.com/larksuite/cli/extension/credential"
	"github.com/larksuite/cli/internal/dpop"
	"github.com/larksuite/cli/internal/keychain"
	"github.com/larksuite/cli/internal/keysigner"
	"github.com/larksuite/cli/internal/keysigner/authhelper"
	"github.com/larksuite/cli/internal/recovery"
)

const (
	StoredTokenTypeBearer = "Bearer"
	StoredTokenTypeDPoP   = dpop.TokenType
)

// StoredUAToken represents a stored user access token.
type StoredUAToken struct {
	UserOpenId           string                        `json:"userOpenId"`
	AppId                string                        `json:"appId"`
	AccessToken          string                        `json:"accessToken"`
	RefreshToken         string                        `json:"refreshToken"`
	ExpiresAt            int64                         `json:"expiresAt"`        // Unix ms
	RefreshExpiresAt     int64                         `json:"refreshExpiresAt"` // Unix ms
	Scope                string                        `json:"scope"`
	GrantedAt            int64                         `json:"grantedAt"` // Unix ms
	TokenType            string                        `json:"tokenType,omitempty"`
	DPoPProvider         string                        `json:"dpopProvider,omitempty"`
	AuthHelperEndpoint   string                        `json:"authHelperEndpoint,omitempty"`
	AuthHelperConnectMs  int32                         `json:"authHelperConnectMs,omitempty"`
	AuthHelperRequestMs  int32                         `json:"authHelperRequestMs,omitempty"`
	DeviceCertSelector   *keysigner.DeviceCertSelector `json:"deviceCertSelector,omitempty"`
	DPoPKeyID            string                        `json:"dpopKeyId,omitempty"`
	DPoPJKT              string                        `json:"dpopJkt,omitempty"`
	DPoPKeySecurityLevel string                        `json:"dpopKeySecurityLevel,omitempty"`
	ClockOffsetMs        int64                         `json:"clockOffsetMs,omitempty"`
	ClockSyncedAtMs      int64                         `json:"clockSyncedAtMs,omitempty"`

	// The grant's signer can differ from the current profile's signer.
	ClientAssertionProvider string `json:"clientAssertionProvider,omitempty"`
}

const refreshAheadMs = 5 * 60 * 1000 // 5 minutes

// ErrStoredTokenCorrupt distinguishes a malformed token record from an unreadable store.
var ErrStoredTokenCorrupt = errors.New("stored token data is corrupt")

// accountKey generates a unique key for an account based on its AppID and UserOpenID.
func accountKey(appId, userOpenId string) string {
	return fmt.Sprintf("%s:%s", appId, userOpenId)
}

func accountKeyV2(appID, userOpenID string) string {
	return "uat:v2:" + accountKey(appID, userOpenID)
}

// MaskToken masks a token for safe logging.
func MaskToken(token string) string {
	if len(token) <= 8 {
		return "****"
	}
	return "****" + token[len(token)-4:]
}

// GetStoredToken migrates a legacy UAT on first read if v2 is absent.
func GetStoredToken(appID, userOpenID string) (*StoredUAToken, error) {
	v2 := accountKeyV2(appID, userOpenID)
	token, _, err := readStoredToken(appID, userOpenID, v2)
	if err != nil || token != nil {
		return token, err
	}
	v1 := accountKey(appID, userOpenID)
	legacy, err := keychain.Get(keychain.LarkCliService, v1)
	if err != nil {
		return nil, err
	}
	if legacy == "" {
		// Another process may have moved v1 to v2 between the two reads.
		token, _, err = readStoredToken(appID, userOpenID, v2)
		return token, err
	}

	// Recheck both entries under the account lock before moving the record.
	err = withTokenStorageLock(appID, userOpenID, func() error {
		var err error
		token, _, err = readStoredToken(appID, userOpenID, v2)
		if err != nil || token != nil {
			return err
		}
		token, legacy, err = readStoredToken(appID, userOpenID, v1)
		if err != nil || token == nil {
			return err
		}
		if err := keychain.Set(keychain.LarkCliService, v2, legacy); err != nil {
			return err
		}
		return keychain.Remove(keychain.LarkCliService, v1)
	})
	if err != nil {
		return nil, err
	}
	return token, nil
}

// readStoredToken reads one entry and retains the original JSON for migration.
func readStoredToken(appID, userOpenID, account string) (*StoredUAToken, string, error) {
	raw, err := keychain.Get(keychain.LarkCliService, account)
	if err != nil || raw == "" {
		return nil, "", err
	}
	var token *StoredUAToken
	if err := json.Unmarshal([]byte(raw), &token); err != nil {
		return nil, "", withCorruptTokenRecovery(errs.NewInternalError(errs.SubtypeStorage,
			"failed to decode stored token: %v", err).
			WithCause(errors.Join(ErrStoredTokenCorrupt, err)))
	}
	if token != nil || account == accountKey(appID, userOpenID) {
		if err := validateStoredToken(token, appID, userOpenID); err != nil {
			return nil, "", withCorruptTokenRecovery(err)
		}
		if token.TokenType == "" {
			token.TokenType = StoredTokenTypeBearer
		}
	}
	return token, raw, nil
}

// withCorruptTokenRecovery attaches re-authorization guidance to a read-side
// corruption error: a new login overwrites the damaged entry, so it is the
// recovery step. The write-side validator stays hint-free because a rejected
// write leaves nothing on disk to re-authorize.
func withCorruptTokenRecovery(err error) error {
	return recovery.Attach(err, recovery.UserAuthorization())
}

func (token *StoredUAToken) restoreDPoPBinding(ctx context.Context, store *dpop.KeyStore, config ProofProviderConfig) (*dpop.Binding, error) {
	if token == nil || token.TokenType == "" || token.TokenType == StoredTokenTypeBearer {
		return nil, nil
	}
	if token.TokenType != StoredTokenTypeDPoP ||
		(dpop.RequiresKeyIDAndJKT(token.DPoPProvider) && (token.DPoPKeyID == "" || token.DPoPJKT == "")) {
		return nil, recovery.Attach(errs.NewAuthenticationError(errs.SubtypeDPoPKeyMissing,
			"stored DPoP token is missing its key binding"), dpopReauthorizationHint(
			"run `lark-cli auth login` to re-authorize this profile"))
	}
	if store == nil {
		store = dpop.NewKeyStore(nil)
	}
	config.Name = token.DPoPProvider
	provider, err := resolveDPoPProvider(config, store, token.AppId, extcred.TokenTypeUAT)
	var key *dpop.Key
	if err == nil {
		key, err = provider.RestoreDPoPKey(ctx, token.DPoPKeyID)
	}
	if err != nil {
		// Enterprise providers and typed local failures carry their own guidance.
		if problem, ok := errs.ProblemOf(err); dpop.IsEnterpriseProvider(token.DPoPProvider) || (ok && problem.Hint != "") {
			return nil, err
		}
		return nil, recovery.Attach(errs.NewAuthenticationError(errs.SubtypeDPoPKeyMissing,
			"stored DPoP key is unavailable: %v", err).
			WithCause(err), dpopKeyUnavailableHint())
	}
	// The token record is the atomic owner of the clock domain used for this
	// token's expiry and proofs. Always override key metadata, including with a
	// zero state, so a partially committed metadata update cannot leak into an
	// older token generation.
	key.Clock().RestoreState(dpop.ClockState{
		OffsetMillis:   token.ClockOffsetMs,
		SyncedAtMillis: token.ClockSyncedAtMs,
	})
	binding, err := dpop.RestoreBinding(token.AccessToken, token.DPoPKeyID, token.DPoPJKT, key)
	if err != nil {
		return nil, recovery.Attach(errs.NewAuthenticationError(errs.SubtypeDPoPBindingMismatch,
			"stored DPoP token and key do not match").
			WithCause(err), dpopReauthorizationHint(
			"run `lark-cli auth login` to re-authorize this profile"))
	}

	if token.DPoPKeySecurityLevel != "" &&
		token.DPoPKeySecurityLevel != string(binding.KeyStoreSecureLevel) {
		return nil, recovery.Attach(errs.NewAuthenticationError(errs.SubtypeDPoPBindingMismatch,
			"stored DPoP token and key protection level do not match").WithCause(dpop.ErrBindingMismatch),
			dpopReauthorizationHint("run `lark-cli auth login` to re-authorize this profile"))
	}
	return binding, nil
}

func dpopReauthorizationHint(text string) recovery.Hint {
	return recovery.Join("", recovery.Command(recovery.TargetAuthLogin, text)).
		WithFallback("re-authorize this profile through the distribution's supported authorization flow")
}

func dpopKeyUnavailableHint() recovery.Hint {
	return recovery.Join("; ",
		recovery.Text(dpop.KeyAccessUnavailableHint),
		recovery.Command(recovery.TargetAuthLogin,
			"if the key remains unavailable outside the sandbox, run `lark-cli auth login` to re-authorize"),
	).WithFallback("restore access to the platform key store outside the sandbox; if the key is lost, re-authorize this profile through the distribution's supported authorization flow")
}

// SetStoredToken persists a newly authorized UAT in v2.
func SetStoredToken(token *StoredUAToken) error {
	if token == nil {
		return errs.NewInternalError(errs.SubtypeStorage,
			"cannot store a nil token")
	}
	return withTokenStorageLock(token.AppId, token.UserOpenId, func() error {
		return writeStoredToken(token.AppId, token.UserOpenId, token)
	})
}

// writeStoredToken persists token in v2. The caller must hold the account lock.
func writeStoredToken(appID, userOpenID string, token *StoredUAToken) error {
	if token == nil {
		return errs.NewInternalError(errs.SubtypeStorage,
			"cannot store a nil token")
	}
	if err := validateStoredToken(token, appID, userOpenID); err != nil {
		return err
	}
	// A new authorization can replace an unreadable credential at its destination.
	account := accountKeyV2(appID, userOpenID)
	previous, _, _ := readStoredToken(appID, userOpenID, account)
	data, err := json.Marshal(token)
	if err != nil {
		return errs.NewInternalError(errs.SubtypeStorage, "failed to encode stored token").WithCause(err)
	}
	if err := keychain.Set(keychain.LarkCliService, account, string(data)); err != nil {
		return err
	}
	// The token now owns its new key. Best-effort cleanup of the superseded key
	// happens only after the token write, so a cleanup failure cannot roll back
	// into a token record whose new key was deleted by the caller.
	if previous != nil && !previous.isSameDPoPKey(token) {
		cleanupStoredTokenKey(previous)
	}
	return nil
}

func validateStoredToken(token *StoredUAToken, appID, userOpenID string) error {
	var reason error
	switch {
	case token == nil:
		reason = errors.New("stored token is nil")
	case token.AppId == "" || token.UserOpenId == "":
		reason = errors.New("stored token account binding is incomplete")
	case token.AppId != appID || token.UserOpenId != userOpenID:
		reason = errors.New("stored token account binding does not match its storage key")
	case token.AccessToken == "":
		reason = errors.New("stored token has no access token")
	default:
		return nil
	}
	return errs.NewInternalError(errs.SubtypeStorage,
		"stored token data failed semantic validation").
		WithCause(errors.Join(ErrStoredTokenCorrupt, reason))
}

// RemoveStoredToken removes a stored UAT.
func RemoveStoredToken(appId, userOpenId string) error {
	return withTokenStorageLock(appId, userOpenId, func() error {
		return deleteStoredToken(appId, userOpenId)
	})
}

// deleteStoredToken clears both entries. The caller must hold the account lock.
func deleteStoredToken(appID, userOpenID string) error {
	current, _, _ := readStoredToken(appID, userOpenID, accountKeyV2(appID, userOpenID))
	legacy, _, _ := readStoredToken(appID, userOpenID, accountKey(appID, userOpenID))
	// Remove the fallback first so a partial failure cannot revive it through v2.
	if err := keychain.Remove(keychain.LarkCliService, accountKey(appID, userOpenID)); err != nil {
		return err
	}
	defer cleanupStoredTokenKey(legacy)
	if err := keychain.Remove(keychain.LarkCliService, accountKeyV2(appID, userOpenID)); err != nil {
		return err
	}
	cleanupStoredTokenKey(current)
	return nil
}

func (token *StoredUAToken) proofProviderName() string {
	if token.DPoPProvider == "" {
		return dpop.LocalKeyProviderName
	}
	return token.DPoPProvider
}

// bindingIdentity is the signer binding recorded on the token: its provider and,
// for Auth-Helper, the IPC endpoint.
func (token *StoredUAToken) bindingIdentity() ProofProviderConfig {
	return ProofProviderConfig{Name: token.proofProviderName(), AuthHelper: authhelper.IPCClient{Endpoint: token.AuthHelperEndpoint}}
}

func (token *StoredUAToken) matchesProofProvider(p ProofProviderConfig) bool {
	return token.bindingIdentity().SameBinding(p)
}

// setProofProviderConfig records a signer binding and its operational
// parameters. With storedProofProviderConfig it is the only codec for the
// provider-specific token fields.
func (token *StoredUAToken) setProofProviderConfig(p ProofProviderConfig) {
	token.DPoPProvider = p.Name
	token.AuthHelperEndpoint, token.AuthHelperConnectMs, token.AuthHelperRequestMs = "", 0, 0
	token.DeviceCertSelector = nil
	switch p.Name {
	case dpop.AuthHelperProviderName:
		token.AuthHelperEndpoint = p.AuthHelper.Endpoint
		token.AuthHelperConnectMs = int32(p.AuthHelper.ConnectTimeout / time.Millisecond)
		token.AuthHelperRequestMs = int32(p.AuthHelper.RequestTimeout / time.Millisecond)
	case dpop.DeviceCertProviderName:
		selector := p.DeviceCertSelector
		selector.CommonNames = slices.Clone(selector.CommonNames)
		token.DeviceCertSelector = &selector
	}
}

func (token *StoredUAToken) storedProofProviderConfig() (ProofProviderConfig, bool) {
	if token == nil {
		return ProofProviderConfig{}, false
	}
	switch token.DPoPProvider {
	case dpop.AuthHelperProviderName:
		if token.AuthHelperEndpoint == "" {
			return ProofProviderConfig{}, false
		}
		return ProofProviderConfig{
			Name: dpop.AuthHelperProviderName,
			AuthHelper: authhelper.IPCClient{
				Endpoint:       token.AuthHelperEndpoint,
				ConnectTimeout: time.Duration(token.AuthHelperConnectMs) * time.Millisecond,
				RequestTimeout: time.Duration(token.AuthHelperRequestMs) * time.Millisecond,
			},
		}, true
	case dpop.DeviceCertProviderName:
		if token.DeviceCertSelector == nil {
			return ProofProviderConfig{}, false
		}
		return ProofProviderConfig{
			Name: dpop.DeviceCertProviderName,
			DeviceCertSelector: keysigner.DeviceCertSelector{
				CommonNames: slices.Clone(token.DeviceCertSelector.CommonNames),
				CertSAN:     token.DeviceCertSelector.CertSAN,
			},
		}, true
	default:
		return ProofProviderConfig{Name: token.DPoPProvider}, true
	}
}

func sameDeviceCertSelector(a, b *keysigner.DeviceCertSelector) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.CertSAN == b.CertSAN && slices.Equal(a.CommonNames, b.CommonNames)
}

// Reusing a valid token can change its selector without a grant or clock
// sync. Compare the binding under the account lock and preserve any newer clock.
func (token *StoredUAToken) syncDeviceCertSelector(ctx context.Context, binding *dpop.Binding) error {
	if token.DPoPProvider != dpop.DeviceCertProviderName || binding == nil {
		return nil
	}
	config := binding.Key().ProviderConfig()
	next := &config.DeviceCertSelector
	if !token.matchesProofProvider(config) || sameDeviceCertSelector(token.DeviceCertSelector, next) {
		return nil
	}
	return withTokenStorageLockContext(ctx, token.AppId, token.UserOpenId, func() error {
		current, _, err := readStoredToken(token.AppId, token.UserOpenId, accountKeyV2(token.AppId, token.UserOpenId))
		if err != nil {
			return err
		}
		if isSameStoredTokenGeneration(current, token) && current.AccessToken == token.AccessToken &&
			current.TokenType == StoredTokenTypeDPoP && current.matchesProofProvider(config) {
			if sameDeviceCertSelector(current.DeviceCertSelector, next) {
				return nil
			}
			if sameDeviceCertSelector(current.DeviceCertSelector, token.DeviceCertSelector) {
				current.DeviceCertSelector = next
				return writeStoredToken(token.AppId, token.UserOpenId, current)
			}
		}
		return errs.NewInternalError(errs.SubtypeStorage, "stored token changed during certificate policy update").
			WithRetryable().WithHint("retry the command")
	})
}

func (token *StoredUAToken) requiresTerminalConfigForRestore() bool {
	if token == nil || token.TokenType != StoredTokenTypeDPoP || !dpop.IsEnterpriseProvider(token.DPoPProvider) {
		return false
	}
	_, ok := token.storedProofProviderConfig()
	return !ok
}

func (token *StoredUAToken) isSameDPoPKey(other *StoredUAToken) bool {
	return other != nil && token.DPoPKeyID == other.DPoPKeyID &&
		token.matchesProofProvider(other.bindingIdentity())
}

func cleanupStoredTokenKey(token *StoredUAToken) {
	if token == nil || token.DPoPKeyID == "" {
		return
	}
	// A retained legacy session may still own the key being replaced in v2.
	for _, account := range []string{accountKeyV2(token.AppId, token.UserOpenId), accountKey(token.AppId, token.UserOpenId)} {
		current, _, err := readStoredToken(token.AppId, token.UserOpenId, account)
		if err != nil {
			keychain.LogAuthError("dpop", "cleanup-token-key", err)
			return
		}
		if token.isSameDPoPKey(current) {
			return
		}
	}
	config := ProofProviderConfig{Name: token.DPoPProvider}
	provider, err := resolveDPoPProvider(config, dpop.NewKeyStore(nil), token.AppId, extcred.TokenTypeUAT)
	if err == nil {
		err = provider.DeleteDPoPKey(context.Background(), token.DPoPKeyID)
	}
	if err != nil {
		keychain.LogAuthError("dpop", "cleanup-token-key", err)
	}
}

// isSameStoredTokenGeneration reports whether two snapshots represent the same
// refresh-token generation. Access tokens are used only for case that does not
// contain a refresh token.
func isSameStoredTokenGeneration(current, expected *StoredUAToken) bool {
	if current == nil || expected == nil ||
		current.AppId != expected.AppId ||
		current.UserOpenId != expected.UserOpenId {
		return false
	}
	if current.RefreshToken != "" || expected.RefreshToken != "" {
		return current.RefreshToken == expected.RefreshToken
	}
	return current.AccessToken == expected.AccessToken
}

// compareAndSwapStoredToken replaces expected with updated in v2
// when the stored token generation still matches expected. The caller must
// hold the storage lock for appID and userOpenID.
func compareAndSwapStoredToken(appID, userOpenID string, expected, updated *StoredUAToken) (*StoredUAToken, bool, error) {
	if expected == nil || updated == nil {
		return nil, false, errs.NewInternalError(errs.SubtypeStorage,
			"cannot compare and swap a nil stored token")
	}
	if expected.AppId != appID || expected.UserOpenId != userOpenID ||
		updated.AppId != appID || updated.UserOpenId != userOpenID {
		return nil, false, errs.NewInternalError(errs.SubtypeStorage,
			"cannot compare and swap stored tokens for different accounts")
	}

	current, _, err := readStoredToken(appID, userOpenID, accountKeyV2(appID, userOpenID))
	if err != nil {
		return nil, false, err
	}
	if !isSameStoredTokenGeneration(current, expected) {
		return current, false, nil
	}
	if err := writeStoredToken(appID, userOpenID, updated); err != nil {
		return current, false, err
	}
	return updated, true, nil
}

// compareAndDeleteStoredToken removes expected when the stored token generation
// still matches it. The caller must hold the storage lock for appID and
// userOpenID.
func compareAndDeleteStoredToken(appID, userOpenID string, expected *StoredUAToken) (*StoredUAToken, bool, error) {
	if expected == nil {
		return nil, false, errs.NewInternalError(errs.SubtypeStorage,
			"cannot compare and delete a nil stored token")
	}
	if expected.AppId != appID || expected.UserOpenId != userOpenID {
		return nil, false, errs.NewInternalError(errs.SubtypeStorage,
			"cannot compare and delete a stored token for a different account")
	}

	current, _, err := readStoredToken(appID, userOpenID, accountKeyV2(appID, userOpenID))
	if err != nil {
		return nil, false, err
	}
	if !isSameStoredTokenGeneration(current, expected) {
		return current, false, nil
	}
	if err := deleteStoredToken(appID, userOpenID); err != nil {
		return current, false, err
	}
	return nil, true, nil
}

// TokenStatus determines the freshness of a stored token.
func TokenStatus(token *StoredUAToken) string {
	now := tokenNow(token).UnixMilli()
	if token.RefreshToken == "" {
		if now < token.ExpiresAt {
			return "valid"
		}
		return "expired"
	}
	if now < token.ExpiresAt-refreshAheadMs {
		return "valid"
	}
	if now < token.RefreshExpiresAt {
		return "needs_refresh"
	}
	return "expired"
}

// AccessTokenExpired checks the issued access token against its saved clock offset.
func (token *StoredUAToken) AccessTokenExpired() bool {
	return tokenNow(token).UnixMilli() >= token.ExpiresAt
}

func tokenNow(token *StoredUAToken) time.Time {
	now := time.Now()
	if token == nil || token.ClockSyncedAtMs <= 0 {
		return now
	}
	return now.Add(time.Duration(token.ClockOffsetMs) * time.Millisecond)
}

func applyClockState(token *StoredUAToken, clock *dpop.AdjustableClock) {
	if token == nil || clock == nil {
		return
	}
	state := clock.State()
	token.ClockOffsetMs = state.OffsetMillis
	token.ClockSyncedAtMs = state.SyncedAtMillis
}

// SetDPoPBinding records the signer and its clock in the token transaction.
func (token *StoredUAToken) SetDPoPBinding(binding *dpop.Binding) {
	token.TokenType = StoredTokenTypeDPoP
	token.setProofProviderConfig(binding.Key().ProviderConfig())
	token.DPoPKeyID = binding.KeyID
	token.DPoPJKT = binding.JKT
	token.DPoPKeySecurityLevel = string(binding.KeyStoreSecureLevel)
	applyClockState(token, binding.Key().Clock())
}
