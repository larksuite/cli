// Copyright (c) 2026 Lark Technologies Pte. Ltd.
// SPDX-License-Identifier: MIT

package dpop

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/google/uuid"

	"github.com/larksuite/cli/errs"
	"github.com/larksuite/cli/internal/keychain"
	"github.com/larksuite/cli/internal/keysigner"
	"github.com/larksuite/cli/internal/keysigner/authhelper"
)

const (
	LocalKeyProviderName   = "local-key"
	DeviceCertProviderName = "device-cert"
	AuthHelperProviderName = "auth-helper"

	// DeviceCertUnavailableHint guides callers when no matching enterprise device
	// certificate can be read or used to sign from the OS certificate store.
	DeviceCertUnavailableHint = "ensure a matching enterprise device certificate is installed in the OS certificate store/Keychain and accessible to this process; if sandbox restrictions block certificate/Keychain access, retry outside the sandbox"
)

var ErrUnknownProofProvider = errors.New("unknown DPoP proof provider")

func IsEnterpriseProvider(name string) bool {
	return name == AuthHelperProviderName || name == DeviceCertProviderName
}

// ProviderConfig selects a proof provider and its operational parameters: the
// Auth-Helper IPC client or the device certificate selector. The zero value
// selects the local key store.
type ProviderConfig struct {
	Name               string
	DeviceCertSelector keysigner.DeviceCertSelector
	AuthHelper         authhelper.IPCClient
}

func (c ProviderConfig) providerName() string {
	if c.Name == "" {
		return LocalKeyProviderName
	}
	return c.Name
}

// SameBinding reports whether c and o identify the same signer binding: the
// provider and, for Auth-Helper, its IPC endpoint. Operational parameters such
// as Helper timeouts or the certificate selector may differ.
func (c ProviderConfig) SameBinding(o ProviderConfig) bool {
	return c.providerName() == o.providerName() &&
		(c.providerName() != AuthHelperProviderName || authhelper.SameEndpoint(c.AuthHelper.Endpoint, o.AuthHelper.Endpoint))
}

// NewProvider returns the proof provider selected by c. Auth-Helper proofs are
// issued for identity; the local key store uses store.
func NewProvider(c ProviderConfig, store *KeyStore, identity authhelper.Identity) (DPoPProofProvider, error) {
	switch c.Name {
	case "", LocalKeyProviderName:
		return NewLocalKeyProvider(store), nil
	case AuthHelperProviderName:
		return NewAuthHelperProvider(c.AuthHelper, identity), nil
	case DeviceCertProviderName:
		return NewDeviceCertProvider(c.DeviceCertSelector), nil
	default:
		return nil, errs.NewConfigError(errs.SubtypeInvalidConfig, "%s: %q", ErrUnknownProofProvider, c.Name).WithCause(ErrUnknownProofProvider)
	}
}

// DPoPProofProvider manages signing keys for one proof scheme. GenerateDPoPKey
// reports whether the caller must delete a new key if issuance fails.
type DPoPProofProvider interface {
	GenerateDPoPKey(ctx context.Context, reusableID string) (*Key, bool, error)
	RestoreDPoPKey(ctx context.Context, id string) (*Key, error)
	DeleteDPoPKey(ctx context.Context, id string) error
	ProbeAndRecoverForReauthorization(context.Context) (bool, error)
	Name() string
}

type localKeyProvider struct{ store *KeyStore }

func NewLocalKeyProvider(store *KeyStore) DPoPProofProvider {
	return localKeyProvider{store: store}
}

func (localKeyProvider) Name() string { return LocalKeyProviderName }

func (p localKeyProvider) GenerateDPoPKey(ctx context.Context, reusableID string) (*Key, bool, error) {
	if reusableID != "" {
		return p.store.ensureTenantKey(ctx, reusableID)
	}
	key, err := p.store.Ensure(ctx, uuid.NewString())
	return key, err == nil, err
}

func (p localKeyProvider) RestoreDPoPKey(ctx context.Context, id string) (*Key, error) {
	return p.store.Load(ctx, id)
}

func (p localKeyProvider) DeleteDPoPKey(ctx context.Context, id string) error {
	return p.store.Delete(ctx, id)
}

func (p localKeyProvider) ProbeAndRecoverForReauthorization(ctx context.Context) (bool, error) {
	return p.store.ProbeAndRecoverForReauthorization(ctx)
}

type localKeyHandle struct {
	store  *KeyStore
	signer keysigner.Signer
}

func (h localKeyHandle) signProof(ctx context.Context, key *Key, request proofRequest) (string, error) {
	if key.ID() == "" || h.signer == nil {
		return "", errors.New("DPoP key is unavailable")
	}
	payload, err := request.payload(key)
	if err != nil {
		return "", err
	}
	proof, err := keysigner.NewCompactPayload(payload)
	if err != nil {
		return "", err
	}
	jwk, err := key.PublicJWK()
	if err != nil {
		return "", err
	}
	return proof.Sign(keysigner.DPoPHeader{Typ: "dpop+jwt", Alg: keysigner.AlgES256, JWK: jwk}, func(input []byte) ([]byte, error) {
		signature, algorithm, err := h.signer.Sign(ctx, keysigner.KeyRef{Label: key.id, Algorithm: keysigner.AlgES256}, input)
		if err != nil {
			return nil, fmt.Errorf("sign DPoP proof: %w", err)
		}
		if algorithm != keysigner.AlgES256 || len(signature) != 64 {
			return nil, fmt.Errorf("sign DPoP proof: signer returned algorithm %q and %d-byte signature", algorithm, len(signature))
		}
		return signature, nil
	})
}

func (h localKeyHandle) probeWritable(ctx context.Context) error {
	if h.store == nil || h.store.keychain == nil || h.signer == nil {
		return keysigner.ErrUnavailable
	}
	return withKeyStoreLockContext(ctx, func() error {
		if err := h.store.probeMetadataWritable(); err != nil {
			return err
		}
		return probeSigner(ctx, h.signer)
	})
}

func (h localKeyHandle) save(ctx context.Context, key *Key) error {
	if h.store == nil || h.store.keychain == nil || h.signer == nil || key.ID() == "" {
		return errors.New("cannot store unavailable DPoP key")
	}
	return withKeyStoreLockContext(ctx, func() error {
		public, err := h.signer.PublicKey(ctx, keysigner.KeyRef{Label: key.ID(), Algorithm: keysigner.AlgES256})
		if err != nil {
			return fmt.Errorf("validate DPoP signer key: %w", err)
		}
		p256, err := keysigner.P256PublicKey(public)
		if err != nil {
			return err
		}
		backendJKT, err := keysigner.PublicKeyThumbprint(p256)
		if err != nil {
			return err
		}
		keyJKT, err := key.Thumbprint()
		if err != nil {
			return err
		}
		if backendJKT != keyJKT {
			return errors.New("DPoP signer public key changed before storage")
		}
		jwk, err := key.PublicJWK()
		if err != nil {
			return err
		}
		clockState := key.Clock().State()
		payload, err := json.Marshal(storedKey{
			Version:         storedKeyVersion,
			Provider:        key.Provider(),
			SecurityLevel:   string(key.SecurityLevel()),
			JWK:             jwk,
			JKT:             keyJKT,
			ClockOffsetMs:   clockState.OffsetMillis,
			ClockSyncedAtMs: clockState.SyncedAtMillis,
		})
		if err != nil {
			return fmt.Errorf("encode DPoP public key metadata: %w", err)
		}
		if err := h.store.keychain.Set(keychain.LarkCliService, keyAccountPrefix+key.ID(), string(payload)); err != nil {
			return fmt.Errorf("store DPoP public key metadata: %w", err)
		}
		h.store.pending.Delete(key.ID())
		return nil
	})
}

func (h localKeyHandle) delete(ctx context.Context, id string) error {
	if id == "" || h.signer == nil {
		return nil
	}
	if h.store == nil {
		return keysigner.ErrUnavailable
	}
	return withKeyStoreLockContext(ctx, func() error {
		if err := h.store.deleteLocked(ctx, id, []keysigner.Signer{h.signer}); err != nil {
			return errors.Join(keysigner.ErrCleanupFailed, err)
		}
		return nil
	})
}

type deviceCertProvider struct {
	selector keysigner.DeviceCertSelector
	read     func(context.Context, keysigner.DeviceCertSelector) ([]*x509.Certificate, error)
	sign     func(context.Context, keysigner.DeviceCertSelector, json.RawMessage) (string, error)
}

// NewDeviceCertProvider selects system identities using the Terminal policy.
func NewDeviceCertProvider(selector keysigner.DeviceCertSelector) DPoPProofProvider {
	selector.CommonNames = slices.Clone(selector.CommonNames)
	return deviceCertProvider{
		selector: selector,
		read:     keysigner.ReadDeviceCertificates,
		sign:     keysigner.SignDeviceCertificate,
	}
}

func (deviceCertProvider) Name() string { return DeviceCertProviderName }

func (p deviceCertProvider) GenerateDPoPKey(ctx context.Context, _ string) (*Key, bool, error) {
	key, err := p.RestoreDPoPKey(ctx, "")
	return key, false, err
}

// Signing repeats the policy lookup so certificates can change between requests.
func (p deviceCertProvider) RestoreDPoPKey(ctx context.Context, _ string) (*Key, error) {
	if err := p.probeWritable(ctx); err != nil {
		return nil, deviceCertUnavailable(err)
	}
	return &Key{
		handle:            p,
		proofProviderName: p.Name(),
		backendName:       DeviceCertProviderName,
		securityLevel:     keysigner.SecurityLevelL1,
		clock:             NewClock(nil),
	}, nil
}

func (p deviceCertProvider) signProof(ctx context.Context, key *Key, request proofRequest) (string, error) {
	payload, err := request.payload(key)
	if err != nil {
		return "", err
	}
	return p.sign(ctx, p.selector, payload)
}

// deviceCertUnavailable is the single classification of a device certificate
// that cannot be read or used: another enterprise provider may be tried.
func deviceCertUnavailable(err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if errors.Is(err, keysigner.ErrDeviceCertSelector) {
		return ProviderUnavailable(errs.NewAuthenticationError(errs.SubtypeDeviceCertUnavailable,
			"device certificate signing requires a Terminal certificate selection policy").
			WithCause(err).WithHint("supply the current Terminal issuer CN or SAN policy for this profile"))
	}
	return ProviderUnavailable(errs.NewAuthenticationError(errs.SubtypeDPoPKeyMissing,
		"could not obtain the enterprise device certificate: %v", err).
		WithCause(err).WithHint("%s", DeviceCertUnavailableHint))
}

func (p deviceCertProvider) probeWritable(ctx context.Context) error {
	certs, err := p.read(ctx, p.selector)
	if len(certs) > 0 {
		return nil
	}
	if err != nil {
		return err
	}
	return keysigner.ErrDeviceCertNotFound
}

// The OS owns the certificate and its private key; the CLI only selects them.
func (deviceCertProvider) DeleteDPoPKey(context.Context, string) error { return nil }
func (deviceCertProvider) save(context.Context, *Key) error            { return nil }
func (deviceCertProvider) delete(context.Context, string) error        { return nil }

// Device certificates have no CLI-managed unlock secret to recover.
func (deviceCertProvider) ProbeAndRecoverForReauthorization(context.Context) (bool, error) {
	return false, nil
}

type authHelperProvider struct {
	client   authhelper.IPCClient
	identity authhelper.Identity
}

func NewAuthHelperProvider(client authhelper.IPCClient, identity authhelper.Identity) DPoPProofProvider {
	return authHelperProvider{client: client, identity: identity}
}

// Each handle owns the binding learned from a proof or restored from a token.
type authHelperKeyHandle struct {
	provider authHelperProvider
	mu       sync.RWMutex
	kid      string
	jkt      string
}

func (authHelperProvider) Name() string { return AuthHelperProviderName }

func (p authHelperProvider) key(id string) (*Key, error) {
	if p.client.Endpoint == "" {
		return nil, errs.NewConfigError(errs.SubtypeInvalidConfig, "auth-helper requires a configured IPC endpoint").
			WithHint("supply the Auth-Helper endpoint for this profile")
	}
	return &Key{
		handle:            &authHelperKeyHandle{provider: p, kid: id},
		proofProviderName: p.Name(),
		backendName:       p.Name(),
		securityLevel:     keysigner.SecurityLevelL1,
		clock:             NewClock(nil),
	}, nil
}

func (p authHelperProvider) GenerateDPoPKey(_ context.Context, _ string) (*Key, bool, error) {
	// The first token proof selects the helper's KID; the local TAT slot is unrelated.
	key, err := p.key("")
	return key, false, err
}

func (p authHelperProvider) RestoreDPoPKey(_ context.Context, id string) (*Key, error) {
	if id == "" {
		return nil, ErrBindingMismatch
	}
	return p.key(id)
}

// UsesAuthHelper reports whether the key and assertion can share one IPC request.
func (k *Key) UsesAuthHelper(endpoint string, identity authhelper.Identity) bool {
	h := k.authHelper()
	return h != nil && authhelper.SameEndpoint(h.provider.client.Endpoint, endpoint) && h.provider.identity == identity
}

// ProviderConfig returns the provider configuration this key signs with.
func (k *Key) ProviderConfig() ProviderConfig {
	if k == nil {
		return ProviderConfig{}
	}
	switch h := k.handle.(type) {
	case *authHelperKeyHandle:
		return ProviderConfig{Name: AuthHelperProviderName, AuthHelper: h.provider.client}
	case deviceCertProvider:
		return ProviderConfig{Name: DeviceCertProviderName, DeviceCertSelector: keysigner.DeviceCertSelector{
			CommonNames: slices.Clone(h.selector.CommonNames), CertSAN: h.selector.CertSAN,
		}}
	default:
		return ProviderConfig{Name: k.ProofProviderName()}
	}
}

func (k *Key) authHelper() *authHelperKeyHandle {
	if k == nil {
		return nil
	}
	h, _ := k.handle.(*authHelperKeyHandle)
	return h
}

func (h *authHelperKeyHandle) tokenProofs(ctx context.Context, method, url string, operation TokenOperation) (*authhelper.TokenProofs, error) {
	pair, err := h.provider.client.CreateClientAssertionAndDPoP(ctx, authhelper.TokenRequest{
		Identity:       h.provider.identity,
		HTM:            strings.ToUpper(method),
		HTU:            url,
		TokenOperation: string(operation),
	})
	if err != nil {
		return nil, err
	}
	if operation == TokenAcquire {
		if err := h.setBinding(pair.Binding.KID, pair.Binding.JKT); err != nil {
			return nil, err
		}
	} else if err := h.bind(pair.Binding.KID, pair.Binding.JKT); err != nil {
		return nil, err
	}
	return pair, nil
}

func (h *authHelperKeyHandle) signProof(ctx context.Context, _ *Key, request proofRequest) (string, error) {
	if request.accessToken == "" {
		pair, err := h.tokenProofs(ctx, request.method, request.url, request.tokenOperation)
		if err != nil {
			return "", err
		}
		return pair.Proof, nil
	}
	kid, _ := h.binding()
	proof, err := h.provider.client.CreateDPoPProof(ctx, authhelper.ResourceRequest{
		Identity:    h.provider.identity,
		HTM:         strings.ToUpper(request.method),
		HTU:         request.url,
		KID:         kid,
		AccessToken: request.accessToken,
	})
	if err != nil {
		return "", err
	}
	if err := h.bind(proof.Binding.KID, proof.Binding.JKT); err != nil {
		return "", err
	}
	return proof.Proof, nil
}

func (h *authHelperKeyHandle) binding() (kid, jkt string) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.kid, h.jkt
}

// setBinding records the latest uncommitted binding returned by a TokenAcquire
// call (for example across device-flow polling attempts where Auth-Helper
// allocates a fresh key per acquire request and rejects kid on acquire).
func (h *authHelperKeyHandle) setBinding(kid, jkt string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if kid == "" || jkt == "" {
		return ErrBindingMismatch
	}
	h.kid, h.jkt = kid, jkt
	return nil
}

// Pin the first reply (or stored binding) so refresh and resource proofs use the same key.
func (h *authHelperKeyHandle) bind(kid, jkt string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if kid == "" || jkt == "" || (h.kid != "" && h.kid != kid) || (h.jkt != "" && h.jkt != jkt) {
		return ErrBindingMismatch
	}
	h.kid, h.jkt = kid, jkt
	return nil
}

// Auth-Helper owns the signing key and probes via heartbeat before each proof IPC call.
func (*authHelperKeyHandle) probeWritable(context.Context) error       { return nil }
func (*authHelperKeyHandle) save(context.Context, *Key) error          { return nil }
func (*authHelperKeyHandle) delete(context.Context, string) error      { return nil }
func (authHelperProvider) DeleteDPoPKey(context.Context, string) error { return nil }
func (authHelperProvider) ProbeAndRecoverForReauthorization(context.Context) (bool, error) {
	return false, nil
}
