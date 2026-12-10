// Copyright (c) 2026 Lark Technologies Pte. Ltd.
// SPDX-License-Identifier: MIT

// Package dpop implements the DPoP protocol primitives used by OAuth token
// requests and Lark OpenAPI requests.
package dpop

import (
	"context"
	"crypto/ecdsa"
	"encoding/json"
	"errors"
	"math/big"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/larksuite/cli/errs"
	extcred "github.com/larksuite/cli/extension/credential"
	"github.com/larksuite/cli/internal/keysigner"
	"github.com/larksuite/cli/internal/keysigner/authhelper"
	"github.com/larksuite/cli/internal/recovery"
)

const (
	ProofHeader            = "DPoP"
	Scheme                 = "DPoP"
	TokenType              = "DPoP"
	ClockSkewErrorCode     = 20153
	InvalidProofOAuthError = "invalid_dpop_proof"
)

// ErrInvalidProofResponse is a safe cause for typed errors derived from an
// InvalidProofOAuthError Token Endpoint response. It intentionally excludes the
// response description, token, proof, and key material.
var ErrInvalidProofResponse = errors.New("token endpoint returned " + InvalidProofOAuthError)

// ErrRepeatedInvalidProof marks three consecutive explicit proof rejections during
// new token issuance. Callers own the preferred-mode fallback and key rollback.
var ErrRepeatedInvalidProof = errors.New("token endpoint rejected three consecutive DPoP proofs")

// IsClockRecoverySignal reports whether a Token Endpoint response carries the
// complete server signal that permits a one-time DPoP clock correction. The
// OAuth error comparison is deliberately exact.
func IsClockRecoverySignal(code int, oauthError string) bool {
	return code == ClockSkewErrorCode && oauthError == InvalidProofOAuthError
}

// Clock supplies timestamps for DPoP proofs and DPoP-bound token lifetimes.
type Clock interface {
	Now() time.Time
}

type systemClock struct{}

func (systemClock) Now() time.Time { return time.Now() }

// AdjustableClock is safe for concurrent proof generation and clock recovery.
type AdjustableClock struct {
	base     Clock
	mu       sync.RWMutex
	offset   time.Duration
	syncedAt time.Time
}

// ClockState is the non-secret persistent state needed to restore a calibrated
// clock with its platform key.
type ClockState struct {
	OffsetMillis   int64
	SyncedAtMillis int64
}

func NewClock(base Clock) *AdjustableClock {
	return NewClockWithState(base, ClockState{})
}

func NewClockWithState(base Clock, state ClockState) *AdjustableClock {
	if base == nil {
		base = systemClock{}
	}
	clock := &AdjustableClock{
		base:   base,
		offset: time.Duration(state.OffsetMillis) * time.Millisecond,
	}
	if state.SyncedAtMillis > 0 {
		clock.syncedAt = time.UnixMilli(state.SyncedAtMillis)
	}
	return clock
}

// RestoreState replaces the persisted calibration without reading the system
// clock. Token records can use this to remain the atomic source of truth for a
// UAT and its proof clock.
func (c *AdjustableClock) RestoreState(state ClockState) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.offset = time.Duration(state.OffsetMillis) * time.Millisecond
	c.syncedAt = time.Time{}
	if state.SyncedAtMillis > 0 {
		c.syncedAt = time.UnixMilli(state.SyncedAtMillis)
	}
	c.mu.Unlock()
}

func (c *AdjustableClock) Now() time.Time {
	if c == nil {
		return time.Now()
	}
	c.mu.RLock()
	offset := c.offset
	c.mu.RUnlock()
	return c.base.Now().Add(offset)
}

// SetServerTime records serverTime-localReceiveTime as the shared DPoP clock
// offset used by proofs and DPoP-bound token lifetime calculations.
func (c *AdjustableClock) SetServerTime(serverTime, localReceiveTime time.Time) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.offset = serverTime.Sub(localReceiveTime)
	c.syncedAt = localReceiveTime
	c.mu.Unlock()
}

func (c *AdjustableClock) State() ClockState {
	if c == nil {
		return ClockState{}
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	state := ClockState{OffsetMillis: c.offset.Milliseconds()}
	if !c.syncedAt.IsZero() {
		state.SyncedAtMillis = c.syncedAt.UnixMilli()
	}
	return state
}

// keyHandle implements operations on an already selected signing identity.
type keyHandle interface {
	signProof(context.Context, *Key, proofRequest) (string, error)
	probeWritable(context.Context) error
	save(context.Context, *Key) error
	delete(context.Context, string) error
}

// Key carries the signing capability and clock for DPoP requests.
type Key struct {
	id                string
	public            *ecdsa.PublicKey
	handle            keyHandle
	proofProviderName string
	backendName       string
	securityLevel     keysigner.SecurityLevel
	clock             *AdjustableClock
}

func newLocalKey(store *KeyStore, id string, public *ecdsa.PublicKey, signer keysigner.Signer, clock *AdjustableClock) *Key {
	return &Key{
		handle:            localKeyHandle{store: store, signer: signer},
		proofProviderName: LocalKeyProviderName,
		id:                id,
		public:            clonePublicKey(public),
		backendName:       signer.Name(),
		securityLevel:     signer.SecurityLevel(),
		clock:             clock,
	}
}

// ProbeWritable checks the signing identity used by this key before token refresh.
func (k *Key) ProbeWritable(ctx context.Context) error {
	if k == nil || k.handle == nil {
		return wrapKeyStoreProbeError(keysigner.ErrUnavailable)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	err := k.handle.probeWritable(ctx)
	if k.ProofProviderName() == AuthHelperProviderName {
		return err
	}
	return wrapKeyStoreProbeError(err)
}

// Save commits the key metadata, including its current clock state.
func (k *Key) Save(ctx context.Context) error {
	if k == nil || k.handle == nil {
		return errors.New("cannot store unavailable DPoP key")
	}
	return k.handle.save(ctx, k)
}

// Delete removes a CLI-managed key and its metadata.
func (k *Key) Delete(ctx context.Context) error {
	if k == nil || k.handle == nil {
		return nil
	}
	return k.handle.delete(ctx, k.ID())
}

func (k *Key) ID() string {
	if k == nil {
		return ""
	}
	if h := k.authHelper(); h != nil {
		kid, _ := h.binding()
		return kid
	}
	return k.id
}

// Only CLI-managed local keys retain a fixed key ID across UAT refreshes.
func (k *Key) MatchesKeyID(id string) bool {
	if k == nil {
		return false
	}
	return k.ProofProviderName() != LocalKeyProviderName || (id != "" && k.ID() == id)
}

func (k *Key) Clock() *AdjustableClock {
	if k == nil {
		return nil
	}
	return k.clock
}

// Provider returns the signing backend name used in key metadata.
func (k *Key) Provider() string {
	if k == nil {
		return ""
	}
	return k.backendName
}

func (k *Key) SecurityLevel() keysigner.SecurityLevel {
	if k == nil {
		return ""
	}
	return k.securityLevel
}

func (k *Key) PublicJWK() (keysigner.PublicJWK, error) {
	if k == nil || k.public == nil {
		return keysigner.PublicJWK{}, errors.New("DPoP key is unavailable")
	}
	return keysigner.PublicKeyJWK(k.public)
}

func clonePublicKey(public *ecdsa.PublicKey) *ecdsa.PublicKey {
	if public == nil || public.X == nil || public.Y == nil {
		return nil
	}
	return &ecdsa.PublicKey{
		Curve: public.Curve,
		X:     new(big.Int).Set(public.X),
		Y:     new(big.Int).Set(public.Y),
	}
}

// Thumbprint computes the RFC 7638 SHA-256 JWK thumbprint.
func (k *Key) Thumbprint() (string, error) {
	if h := k.authHelper(); h != nil {
		_, jkt := h.binding()
		if jkt == "" {
			return "", ErrBindingMismatch
		}
		return jkt, nil
	}
	if k == nil || k.public == nil {
		return "", errors.New("DPoP key is unavailable")
	}
	return keysigner.PublicKeyThumbprint(k.public)
}

type proofClaims struct {
	JTI string `json:"jti"`
	HTM string `json:"htm"`
	HTU string `json:"htu"`
	IAT int64  `json:"iat"`
}

type proofRequest struct {
	method         string
	url            string
	accessToken    string
	tokenOperation TokenOperation
}

func (r proofRequest) payload(key *Key) (json.RawMessage, error) {
	htu, err := keysigner.NormalizeHTU(r.url)
	if err != nil {
		return nil, err
	}
	return json.Marshal(proofClaims{JTI: uuid.NewString(), HTM: strings.ToUpper(r.method), HTU: htu, IAT: key.clock.Now().Unix()})
}

func (k *Key) signProof(ctx context.Context, request proofRequest) (string, error) {
	if k == nil || k.handle == nil {
		return "", errors.New("DPoP key is unavailable")
	}
	proof, err := k.handle.signProof(ctx, k, request)
	if err != nil && k.ProofProviderName() == AuthHelperProviderName {
		return "", authHelperProofError(k, errs.SubtypeDPoPProofFailed, err)
	}
	return proof, err
}

func authHelperProofError(key *Key, subtype errs.Subtype, err error) error {
	proofErr := authhelper.ProofError(subtype, err)
	if authhelper.IsBindingInvalid(err) {
		if h := key.authHelper(); h != nil && h.provider.identity.CredentialType == extcred.TokenTypeUAT {
			return recovery.Attach(proofErr, recovery.JoinHints("; ",
				recovery.Join("", recovery.Text("the Auth-Helper DPoP binding for this user token is no longer valid")),
				recovery.UserAuthorization(),
			))
		}
	}
	return proofErr
}

// ProofProviderName identifies the binding scheme independently of its native backend.
func (k *Key) ProofProviderName() string {
	if k == nil {
		return ""
	}
	return k.proofProviderName
}

var ErrBindingMismatch = errors.New("DPoP key binding does not match stored token metadata")

// Binding associates a token with its proof provider.
type Binding struct {
	Token               string
	KeyID               string
	JKT                 string
	KeyStoreSecureLevel keysigner.SecurityLevel
	key                 *Key
}

func NewBinding(token string, key *Key) (*Binding, error) {
	if token == "" || key == nil {
		return nil, errors.New("DPoP binding requires a token and key")
	}
	binding := &Binding{Token: token, KeyID: key.ID(), KeyStoreSecureLevel: key.SecurityLevel(), key: key}
	if key.ProofProviderName() != DeviceCertProviderName {
		if binding.KeyID == "" {
			return nil, ErrBindingMismatch
		}
		jkt, err := key.Thumbprint()
		if err != nil {
			return nil, err
		}
		binding.JKT = jkt
	}
	return binding, nil
}

func RestoreBinding(token, keyID, expectedJKT string, key *Key) (*Binding, error) {
	if h := key.authHelper(); h != nil {
		if token == "" || key.ID() != keyID {
			return nil, ErrBindingMismatch
		}
		if err := h.bind(keyID, expectedJKT); err != nil {
			return nil, err
		}
	}
	binding, err := NewBinding(token, key)
	if err != nil {
		return nil, err
	}
	if key.ProofProviderName() != DeviceCertProviderName && (keyID == "" || key.ID() != keyID || expectedJKT == "" || binding.JKT != expectedJKT) {
		return nil, ErrBindingMismatch
	}
	return binding, nil
}

func (b *Binding) SignProof(ctx context.Context, method, rawURL string) (string, error) {
	if b == nil || b.key == nil || b.key.handle == nil || b.Token == "" {
		return "", errors.New("DPoP binding key is unavailable")
	}
	return b.key.signProof(ctx, proofRequest{method: method, url: rawURL, accessToken: b.Token})
}

func (b *Binding) Key() *Key {
	if b == nil {
		return nil
	}
	return b.key
}

type bindingContextKey struct{}

func WithBinding(ctx context.Context, binding *Binding) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, bindingContextKey{}, binding)
}

func BindingFromContext(ctx context.Context) *Binding {
	if ctx == nil {
		return nil
	}
	binding, _ := ctx.Value(bindingContextKey{}).(*Binding)
	return binding
}
