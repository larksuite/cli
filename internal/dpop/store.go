// Copyright (c) 2026 Lark Technologies Pte. Ltd.
// SPDX-License-Identifier: MIT

package dpop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sync"

	"github.com/google/uuid"

	"github.com/larksuite/cli/errs"
	"github.com/larksuite/cli/internal/keychain"
	"github.com/larksuite/cli/internal/keysigner"
	"github.com/larksuite/cli/internal/signingstore"
	"github.com/larksuite/cli/internal/validate"
)

const (
	keyAccountPrefix           = "dpop:key:v1:"
	probeAccountPrefix         = "dpop:probe:v1:"
	probeCredentialMarker      = "writable"
	storedKeyVersion           = 1
	KeyAccessFallbackHint      = "If sandbox restrictions block key access, run future commands outside the sandbox."
	KeyReauthorizeFallbackHint = "If sandbox restrictions block key access, re-authorize outside the sandbox to bind a DPoP key."
	KeyStoreAccessHint         = "restore access to a supported platform KeyStore/Keychain; if sandbox or automation restrictions block access, retry the same command from an interactive session outside the sandbox"
	// KeyStoreUnavailableHint is safe to use before or after a Token Endpoint
	// exchange because it makes no claim about whether a request was sent.
	KeyStoreUnavailableHint = KeyStoreAccessHint + "; Bearer fallback was not attempted"
	// KeyStorePreExchangeUnavailableHint adds the stronger guarantee available
	// only when key storage fails before the Token Endpoint request.
	KeyStorePreExchangeUnavailableHint = "no OAuth token request was sent; " + KeyStoreUnavailableHint
	// KeyAccessUnavailableHint covers an already-bound token whose key cannot be
	// loaded or used to sign the protected resource request.
	KeyAccessUnavailableHint = KeyStoreAccessHint + "; the protected request was not sent and Bearer fallback was not attempted"
)

var ErrKeyNotFound = errors.New("DPoP key not found")

// withKeyStoreLockContext is not reentrant; locked callbacks use private helpers.
func withKeyStoreLockContext(ctx context.Context, fn func() error) error {
	directory, err := signerStorageDir()
	if err != nil {
		return err
	}
	return signingstore.WithStoreLock(ctx, filepath.Join(directory, "keysigner", "key_store.lock"), fn)
}

// storedKey is only a commit marker and public-key integrity record. Private
// material is owned by the selected signer and stored outside this metadata.
type storedKey struct {
	Version         int                 `json:"version"`
	Provider        string              `json:"provider"`
	SecurityLevel   string              `json:"securityLevel"`
	JWK             keysigner.PublicJWK `json:"jwk"`
	JKT             string              `json:"jkt"`
	ClockOffsetMs   int64               `json:"clockOffsetMs,omitempty"`
	ClockSyncedAtMs int64               `json:"clockSyncedAtMs,omitempty"`
}

// KeyStore coordinates ordered signing backends with the CLI secret store.
// Metadata records contain no private keys. L3 keeps its file unlock secret in
// a separate keychain entry; the signer owns its encrypted private-key files.
type KeyStore struct {
	keychain keychain.KeychainAccess
	signers  []keysigner.Signer
	pending  sync.Map
}

// NewKeyStore uses the supplied signers in order. With no arguments after kc,
// it tries platform signers first, followed by the software signer.
func NewKeyStore(kc keychain.KeychainAccess, signers ...keysigner.Signer) *KeyStore {
	if kc == nil {
		kc = keychain.Default()
	}
	store := &KeyStore{keychain: kc}
	if signers == nil {
		store.signers = append(keysigner.NewPlatformSigners(signerDirectory), newSoftwareSigner(kc))
		return store
	}
	for _, signer := range signers {
		if signer != nil {
			store.signers = append(store.signers, signer)
		}
	}
	return store
}

// signerDirectory keeps application storage policy outside the signing backends.
func signerDirectory(backend string) (string, error) {
	directory, err := signerStorageDir()
	if err != nil {
		return "", err
	}
	return validate.SafeEnvDirPath(filepath.Join(directory, "keysigner", backend), "DPoP signer directory")
}

// ProbeWritable verifies both public-metadata persistence and the exact
// generate/sign/delete capability needed by a DPoP flow. It must run before a
// Token Endpoint request when DPoP is required.
func (s *KeyStore) ProbeWritable(ctx context.Context) error {
	if s == nil || s.keychain == nil || len(s.signers) == 0 {
		return keysigner.ErrUnavailable
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return withKeyStoreLockContext(ctx, func() error {
		if err := s.probeMetadataWritable(); err != nil {
			return err
		}
		return keysigner.ProbeSigners(ctx, s.signers, func(signer keysigner.Signer) error {
			return probeSigner(ctx, signer)
		})
	})
}

// ProbeAndRecoverForReauthorization probes the store before explicit
// reauthorization and reports whether it deleted keys whose unlock secret was lost.
func (s *KeyStore) ProbeAndRecoverForReauthorization(ctx context.Context) (bool, error) {
	err := wrapKeyStoreProbeError(s.ProbeWritable(ctx))
	if !errors.Is(err, keysigner.ErrUnlockRequired) {
		return false, err
	}
	var found, removed bool
	recoveryErr := withKeyStoreLockContext(ctx, func() error {
		for _, signer := range s.signers {
			software, ok := signer.(softwareSigner)
			if !ok {
				continue
			}
			found = true
			var resetErr error
			removed, resetErr = software.resetUnrecoverableKeys(ctx)
			return resetErr
		}
		return nil
	})
	if recoveryErr != nil {
		return removed, wrapKeyStoreProbeError(fmt.Errorf(
			"remove unrecoverable DPoP software keys: %w",
			errors.Join(keysigner.ErrUnlockRequired, recoveryErr),
		))
	}
	if !found {
		return false, err
	}
	return removed, wrapKeyStoreProbeError(s.ProbeWritable(ctx))
}

// WrapKeyGenerationError classifies a local DPoP key generation failure before
// any Token Endpoint request is sent while preserving cancellations, timeouts,
// and already-typed storage diagnostics.
func WrapKeyGenerationError(err error) error {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if errs.IsTyped(err) {
		return err
	}
	return errs.NewAuthenticationError(errs.SubtypeDPoPProofFailed,
		"failed to generate DPoP key: %v", err).
		WithCause(err).
		WithHint("%s", KeyStorePreExchangeUnavailableHint)
}

func wrapKeyStoreProbeError(err error) error {
	if err == nil {
		return nil
	}
	hint := KeyStorePreExchangeUnavailableHint
	if problem, ok := errs.ProblemOf(err); ok && problem.Hint != "" {
		hint = problem.Hint
	}
	return errs.NewAuthenticationError(errs.SubtypeDPoPKeyMissing,
		"DPoP key storage is unavailable: %v", err).
		WithCause(err).
		WithHint("%s", hint)
}

func (s *KeyStore) probeMetadataWritable() error {
	account := probeAccountPrefix + uuid.NewString()
	if err := s.keychain.Set(keychain.LarkCliService, account, probeCredentialMarker); err != nil {
		return fmt.Errorf("probe DPoP metadata storage: %w", err)
	}
	marker, err := s.keychain.Get(keychain.LarkCliService, account)
	if err != nil {
		cleanupErr := s.keychain.Remove(keychain.LarkCliService, account)
		return fmt.Errorf("read DPoP metadata storage probe: %w", errors.Join(err, cleanupErr))
	}
	if marker != probeCredentialMarker {
		cleanupErr := s.keychain.Remove(keychain.LarkCliService, account)
		return errors.Join(errors.New("DPoP metadata storage probe returned unexpected data"), cleanupErr)
	}
	if err := s.keychain.Remove(keychain.LarkCliService, account); err != nil {
		return fmt.Errorf("clean up DPoP metadata storage probe: %w", err)
	}
	return nil
}

func probeSigner(ctx context.Context, signer keysigner.Signer) error {
	ref := keysigner.KeyRef{Label: "probe-" + uuid.NewString(), Algorithm: keysigner.AlgES256}
	if err := keysigner.ProbeSigner(ctx, signer, ref, []byte("lark-cli DPoP key storage probe")); err != nil {
		return fmt.Errorf("probe DPoP signer %q: %w", signer.Name(), err)
	}
	return nil
}

// Ensure opens or creates the key for a stable non-secret identifier.
func (s *KeyStore) Ensure(ctx context.Context, id string) (*Key, error) {
	if s == nil || s.keychain == nil || len(s.signers) == 0 {
		return nil, keysigner.ErrUnavailable
	}
	if id == "" {
		return nil, errors.New("cannot create DPoP key with an empty identifier")
	}
	var key *Key
	err := withKeyStoreLockContext(ctx, func() error {
		var err error
		key, err = s.loadLocked(ctx, id)
		if err == nil && key == nil {
			key, err = s.generateLocked(ctx, id, s.signers)
		}
		return err
	})
	return key, err
}

func (s *KeyStore) generateLocked(ctx context.Context, id string, signers []keysigner.Signer) (*Key, error) {
	ref := keysigner.KeyRef{Label: id, Algorithm: keysigner.AlgES256}
	signer, public, err := keysigner.EnsureKeyWithFallback(ctx, signers, ref)
	if err != nil {
		return nil, fmt.Errorf("create DPoP key: %w", err)
	}
	p256, err := keysigner.P256PublicKey(public)
	if err != nil {
		cleanupCtx := ctx
		if cleanupCtx == nil {
			cleanupCtx = context.Background()
		} else {
			cleanupCtx = context.WithoutCancel(cleanupCtx)
		}
		cleanupErr := signer.DeleteKey(cleanupCtx, ref)
		return nil, errors.Join(err, cleanupErr)
	}
	s.pending.Store(id, signer)
	return newLocalKey(s, id, p256, signer, NewClock(nil)), nil
}

// ensureTenantKey reuses a stable key per signer, replacing an unreadable key when issuing a fresh TAT.
func (s *KeyStore) ensureTenantKey(ctx context.Context, reusableID string) (*Key, bool, error) {
	if s == nil || s.keychain == nil || len(s.signers) == 0 {
		return nil, false, keysigner.ErrUnavailable
	}
	if ctx == nil {
		ctx = context.Background()
	}
	var key *Key
	var created bool
	err := withKeyStoreLockContext(ctx, func() error {
		var unavailable []error
		for _, signer := range s.signers {
			keyID := reusableID + "-" + signer.Name()
			backends := []keysigner.Signer{signer}
			var err error
			key, err = s.loadLocked(ctx, keyID)
			loadErr := err
			if loadErr != nil {
				if ctx.Err() != nil {
					return errors.Join(ctx.Err(), loadErr)
				}
				if errors.Is(loadErr, context.Canceled) || errors.Is(loadErr, context.DeadlineExceeded) {
					return loadErr
				}
				if err := s.deleteLocked(context.WithoutCancel(ctx), keyID, backends); err != nil {
					unavailable = append(unavailable, errors.Join(loadErr, keysigner.ErrCleanupFailed, err))
					continue
				}
				// Confirm metadata is readable again before creating a replacement.
				key, err = s.loadLocked(ctx, keyID)
			}
			if err == nil && key == nil {
				key, err = s.generateLocked(ctx, keyID, backends)
				created = err == nil
			}
			if err == nil {
				return nil
			}
			if ctx.Err() != nil {
				return errors.Join(ctx.Err(), loadErr, err)
			}
			if !keysigner.CanFallback(err) {
				return errors.Join(loadErr, err)
			}
			unavailable = append(unavailable, errors.Join(loadErr, err))
		}
		return errors.Join(append([]error{keysigner.ErrUnavailable}, unavailable...)...)
	})
	return key, created, err
}

func (s *KeyStore) Load(ctx context.Context, id string) (*Key, error) {
	if s == nil || s.keychain == nil || len(s.signers) == 0 || id == "" {
		return nil, ErrKeyNotFound
	}
	var key *Key
	err := withKeyStoreLockContext(ctx, func() error {
		var err error
		key, err = s.loadLocked(ctx, id)
		if key == nil && err == nil {
			return ErrKeyNotFound
		}
		return err
	})
	return key, err
}

func (s *KeyStore) readMetadata(id string) (storedKey, bool, error) {
	payload, err := s.keychain.Get(keychain.LarkCliService, keyAccountPrefix+id)
	if err != nil {
		if errors.Is(err, keychain.ErrNotFound) {
			return storedKey{}, false, nil
		}
		return storedKey{}, false, fmt.Errorf("read DPoP public key metadata: %w", err)
	}
	if payload == "" {
		return storedKey{}, false, nil
	}
	var metadata storedKey
	if err := json.Unmarshal([]byte(payload), &metadata); err != nil {
		return storedKey{}, false, fmt.Errorf("decode DPoP public key metadata: %w", err)
	}
	if metadata.Version != storedKeyVersion || metadata.JKT == "" {
		return storedKey{}, false, errors.New("unsupported DPoP key metadata; re-authorization is required")
	}
	return metadata, true, nil
}

// loadLocked returns (nil, nil) when no metadata has been committed for id.
func (s *KeyStore) loadLocked(ctx context.Context, id string) (*Key, error) {
	metadata, found, err := s.readMetadata(id)
	if err != nil || !found {
		return nil, err
	}
	signer := s.signerByName(metadata.Provider)
	if signer == nil {
		return nil, fmt.Errorf("%w: DPoP signer %q is not registered", keysigner.ErrUnavailable, metadata.Provider)
	}
	public, err := signer.PublicKey(ctx, keysigner.KeyRef{Label: id, Algorithm: keysigner.AlgES256})
	if err != nil {
		if errors.Is(err, keysigner.ErrKeyNotFound) {
			return nil, fmt.Errorf("%w: %w", ErrKeyNotFound, err)
		}
		return nil, fmt.Errorf("open DPoP key with signer %q: %w", signer.Name(), err)
	}
	p256, err := keysigner.P256PublicKey(public)
	if err != nil {
		return nil, err
	}
	key := newLocalKey(s, id, p256, signer, NewClockWithState(nil, ClockState{
		OffsetMillis:   metadata.ClockOffsetMs,
		SyncedAtMillis: metadata.ClockSyncedAtMs,
	}))
	if metadata.SecurityLevel != string(key.SecurityLevel()) {
		return nil, errors.New("DPoP signer protection level does not match stored metadata")
	}
	jwk, err := key.PublicJWK()
	if err != nil {
		return nil, err
	}
	jkt, err := key.Thumbprint()
	if err != nil {
		return nil, err
	}
	if jwk != metadata.JWK || jkt != metadata.JKT {
		return nil, errors.New("DPoP signer key does not match stored public metadata")
	}
	return key, nil
}

func (s *KeyStore) signerByName(name string) keysigner.Signer {
	for _, signer := range s.signers {
		if signer.Name() == name {
			return signer
		}
	}
	return nil
}

func (s *KeyStore) Delete(ctx context.Context, id string) error {
	if id == "" {
		return nil
	}
	if s == nil || s.keychain == nil {
		return keysigner.ErrUnavailable
	}
	return withKeyStoreLockContext(ctx, func() error {
		signers := s.signers
		if pending, ok := s.pending.Load(id); ok {
			signers = []keysigner.Signer{pending.(keysigner.Signer)}
		} else if metadata, found, err := s.readMetadata(id); err != nil {
			return err
		} else if found {
			signer := s.signerByName(metadata.Provider)
			if signer == nil {
				return fmt.Errorf("%w: DPoP signer %q is not registered", keysigner.ErrUnavailable, metadata.Provider)
			}
			signers = []keysigner.Signer{signer}
		}
		return s.deleteLocked(ctx, id, signers)
	})
}

func (s *KeyStore) deleteLocked(ctx context.Context, id string, signers []keysigner.Signer) error {
	if len(signers) == 0 {
		return keysigner.ErrUnavailable
	}
	var unavailable error
	for _, signer := range signers {
		err := signer.DeleteKey(ctx, keysigner.KeyRef{Label: id, Algorithm: keysigner.AlgES256})
		if err == nil || errors.Is(err, keysigner.ErrKeyNotFound) {
			continue
		}
		if keysigner.CanFallback(err) {
			unavailable = errors.Join(unavailable, err)
			continue
		}
		return fmt.Errorf("delete DPoP key with signer %q: %w", signer.Name(), err)
	}
	if unavailable != nil {
		return fmt.Errorf("delete DPoP key: %w", unavailable)
	}
	if s.keychain != nil {
		if err := s.keychain.Remove(keychain.LarkCliService, keyAccountPrefix+id); err != nil && !errors.Is(err, keychain.ErrNotFound) {
			return fmt.Errorf("delete DPoP public key metadata: %w", err)
		}
	}
	s.pending.Delete(id)
	return nil
}
