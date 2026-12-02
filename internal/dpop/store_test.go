// Copyright (c) 2026 Lark Technologies Pte. Ltd.
// SPDX-License-Identifier: MIT

package dpop

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/larksuite/cli/errs"
	"github.com/larksuite/cli/internal/keysigner"
)

type testMetadataStore struct {
	mu                        sync.Mutex
	values                    map[string]string
	getErr, setErr, removeErr error
}

func (s *testMetadataStore) Get(_, account string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.values[account], s.getErr
}
func (s *testMetadataStore) Set(_, account, value string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.setErr != nil {
		return s.setErr
	}
	s.values[account] = value
	return nil
}
func (s *testMetadataStore) Remove(_, account string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.removeErr != nil {
		return s.removeErr
	}
	delete(s.values, account)
	return nil
}

type testStoreSigner struct {
	name                                     string
	level                                    keysigner.SecurityLevel
	keys                                     map[string]*ecdsa.PrivateKey
	calls                                    []string
	ensureErr, publicErr, signErr, deleteErr error
	onSign                                   func()
}

func newTestStoreSigner(name string, level keysigner.SecurityLevel) *testStoreSigner {
	return &testStoreSigner{name: name, level: level, keys: map[string]*ecdsa.PrivateKey{}}
}
func (s *testStoreSigner) Name() string                           { return s.name }
func (s *testStoreSigner) SecurityLevel() keysigner.SecurityLevel { return s.level }
func (s *testStoreSigner) EnsureKey(ctx context.Context, ref keysigner.KeyRef) (crypto.PublicKey, error) {
	s.calls = append(s.calls, "ensure:"+ref.Label)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.ensureErr != nil {
		return nil, s.ensureErr
	}
	if s.keys[ref.Label] == nil {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			return nil, err
		}
		s.keys[ref.Label] = key
	}
	return &s.keys[ref.Label].PublicKey, nil
}
func (s *testStoreSigner) PublicKey(ctx context.Context, ref keysigner.KeyRef) (crypto.PublicKey, error) {
	s.calls = append(s.calls, "public:"+ref.Label)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.publicErr != nil {
		return nil, s.publicErr
	}
	if s.keys[ref.Label] == nil {
		return nil, keysigner.ErrKeyNotFound
	}
	return &s.keys[ref.Label].PublicKey, nil
}
func (s *testStoreSigner) Sign(ctx context.Context, ref keysigner.KeyRef, input []byte) ([]byte, string, error) {
	s.calls = append(s.calls, "sign:"+ref.Label)
	if s.onSign != nil {
		s.onSign()
	}
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	if s.signErr != nil {
		return nil, "", s.signErr
	}
	if s.keys[ref.Label] == nil {
		return nil, "", keysigner.ErrKeyNotFound
	}
	return (&transportTestSigner{key: s.keys[ref.Label]}).Sign(ctx, ref, input)
}
func (s *testStoreSigner) DeleteKey(ctx context.Context, ref keysigner.KeyRef) error {
	s.calls = append(s.calls, "delete:"+ref.Label)
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.deleteErr != nil {
		return s.deleteErr
	}
	delete(s.keys, ref.Label)
	return nil
}

func TestNewKeyStoreWithExplicitNilSigner(t *testing.T) {
	store := NewKeyStore(&testMetadataStore{}, nil)
	if len(store.signers) != 0 {
		t.Fatal("explicit nil signer enabled default backends")
	}
}

func TestKeysFromSameProviderSignWithTheirOwnIDs(t *testing.T) {
	isolateSoftwareStorage(t)
	ctx := context.Background()
	signer := newTestStoreSigner("local", keysigner.SecurityLevelL2)
	store := NewKeyStore(&testMetadataStore{values: map[string]string{}}, signer)
	provider := NewLocalKeyProvider(store)
	if provider.Name() != LocalKeyProviderName {
		t.Fatalf("provider = %q, want %q", provider.Name(), LocalKeyProviderName)
	}
	first, _, err := provider.GenerateDPoPKey(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	second, _, err := provider.GenerateDPoPKey(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if first.ID() == second.ID() {
		t.Fatal("independent grants got the same key ID")
	}
	for _, key := range []*Key{second, first} {
		if _, err := key.signProof(ctx, proofRequest{method: "GET", url: "https://example.test/", tokenOperation: TokenAcquire}); err != nil {
			t.Fatal(err)
		}
		if got := signer.calls[len(signer.calls)-1]; got != "sign:"+key.ID() {
			t.Fatalf("signing key %s called %s", key.ID(), got)
		}
	}
}

func TestKeyStoreCommitsRestoresAndDeletesExactBinding(t *testing.T) {
	isolateSoftwareStorage(t)
	ctx := context.Background()
	kc := &testMetadataStore{values: map[string]string{}}
	signer := newTestStoreSigner("original", keysigner.SecurityLevelL2)
	store := NewKeyStore(kc, signer)
	provider := NewLocalKeyProvider(store)
	key, created, err := provider.GenerateDPoPKey(ctx, "stable-id")
	if err != nil || !created {
		t.Fatalf("prepare = %v, %v", created, err)
	}
	if len(kc.values) != 0 {
		t.Fatal("uncommitted key was published")
	}
	if _, err := provider.RestoreDPoPKey(ctx, key.ID()); !errors.Is(err, ErrKeyNotFound) {
		t.Fatalf("uncommitted key loaded: %v", err)
	}
	state := ClockState{OffsetMillis: -3600000, SyncedAtMillis: time.Now().UnixMilli()}
	key.Clock().RestoreState(state)
	if err := key.Save(ctx); err != nil {
		t.Fatal(err)
	}
	if _, pending := store.pending.Load(key.ID()); pending {
		t.Fatal("saved key is still pending in its issuing store")
	}
	stronger := newTestStoreSigner("new-stronger", keysigner.SecurityLevelL1)
	reopened := NewLocalKeyProvider(NewKeyStore(kc, stronger, signer))
	loaded, err := reopened.RestoreDPoPKey(ctx, key.ID())
	if err != nil {
		t.Fatalf("reopen = %v", err)
	}
	if loaded.Provider() != "original" || loaded.SecurityLevel() != keysigner.SecurityLevelL2 || loaded.Clock().State() != state {
		t.Fatal("reopen changed persisted binding or clock")
	}
	originalJKT, _ := key.Thumbprint()
	if _, err := RestoreBinding("fixture-token", key.ID(), originalJKT, loaded); err != nil {
		t.Fatal(err)
	}
	if len(stronger.calls) != 0 {
		t.Fatal("existing binding selected a different signer")
	}
	if err := reopened.DeleteDPoPKey(ctx, key.ID()); err != nil {
		t.Fatal(err)
	}
	if len(signer.keys) != 0 || len(kc.values) != 0 || len(stronger.calls) != 0 {
		t.Fatal("delete did not remove exactly the committed key and metadata")
	}
}

func TestKeyStoreFallbackOnlyForUnavailableNewKeys(t *testing.T) {
	isolateSoftwareStorage(t)
	denied := errors.New("injected access denied")
	for _, cause := range []error{keysigner.ErrUnavailable, denied, keysigner.ErrCorrupt} {
		t.Run(cause.Error(), func(t *testing.T) {
			kc := &testMetadataStore{values: map[string]string{}}
			first := newTestStoreSigner("L1", keysigner.SecurityLevelL1)
			first.ensureErr = cause
			second := newTestStoreSigner("L2", keysigner.SecurityLevelL2)
			provider := localKeyProvider{store: NewKeyStore(kc, first, second)}
			key, _, err := provider.GenerateDPoPKey(context.Background(), "")
			if errors.Is(cause, keysigner.ErrUnavailable) {
				if err != nil || key.Provider() != "L2" {
					t.Fatalf("fallback = %v, %v", key, err)
				}
			} else if !errors.Is(err, cause) || len(second.calls) != 0 {
				t.Fatalf("unsafe fallback or lost cause: %v", err)
			}
		})
	}
}

func TestKeyStoreRejectsTamperingAndNeverRecreatesBoundKey(t *testing.T) {
	isolateSoftwareStorage(t)
	for _, change := range []string{"provider", "security_level", "jwk", "jkt", "version", "missing_private_key", "backend_replaced_key"} {
		t.Run(change, func(t *testing.T) {
			kc := &testMetadataStore{values: map[string]string{}}
			signer := newTestStoreSigner("original", keysigner.SecurityLevelL2)
			store := NewKeyStore(kc, signer)
			provider := localKeyProvider{store: store}
			key, _, err := provider.GenerateDPoPKey(context.Background(), "")
			if err != nil {
				t.Fatal(err)
			}
			if err := key.Save(context.Background()); err != nil {
				t.Fatal(err)
			}
			var md storedKey
			if err := json.Unmarshal([]byte(kc.values[keyAccountPrefix+key.ID()]), &md); err != nil {
				t.Fatal(err)
			}
			switch change {
			case "provider":
				md.Provider = "unregistered"
			case "security_level":
				md.SecurityLevel = "L1"
			case "jwk":
				md.JWK.X = "different-coordinate"
			case "jkt":
				md.JKT = "different-thumbprint"
			case "version":
				md.Version++
			case "missing_private_key":
				delete(signer.keys, key.ID())
			case "backend_replaced_key":
				replacement, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
				if err != nil {
					t.Fatal(err)
				}
				signer.keys[key.ID()] = replacement
			}
			data, err := json.Marshal(md)
			if err != nil {
				t.Fatal(err)
			}
			kc.values[keyAccountPrefix+key.ID()] = string(data)
			signer.calls = nil
			if _, err := store.Load(context.Background(), key.ID()); err == nil {
				t.Fatal("accepted broken binding")
			}
			for _, call := range signer.calls {
				if strings.HasPrefix(call, "ensure:") || strings.HasPrefix(call, "delete:") {
					t.Fatal("load mutated key storage")
				}
			}
			if kc.values[keyAccountPrefix+key.ID()] != string(data) {
				t.Fatal("load rewrote rejected metadata")
			}
		})
	}
}

func TestKeyStoreFailedCommitKeepsRollbackOwnership(t *testing.T) {
	isolateSoftwareStorage(t)
	kc := &testMetadataStore{values: map[string]string{}}
	signer := newTestStoreSigner("selected", keysigner.SecurityLevelL2)
	other := newTestStoreSigner("other", keysigner.SecurityLevelL1)
	store := NewKeyStore(kc, signer, other)
	provider := localKeyProvider{store: store}
	key, _, err := provider.GenerateDPoPKey(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	storeErr := errors.New("injected metadata write failure")
	kc.setErr = storeErr
	if err := key.Save(context.Background()); !errors.Is(err, storeErr) {
		t.Fatalf("save error = %v", err)
	}
	if len(kc.values) != 0 || len(signer.keys) != 1 {
		t.Fatal("failed save corrupted transaction ownership")
	}
	deleteErr := errors.New("injected signer deletion failure")
	signer.deleteErr = deleteErr
	if err := store.Delete(context.Background(), key.ID()); !errors.Is(err, deleteErr) {
		t.Fatalf("rollback error = %v", err)
	}
	signer.deleteErr = nil
	if err := store.Delete(context.Background(), key.ID()); err != nil {
		t.Fatal(err)
	}
	if len(signer.keys) != 0 || len(other.calls) != 0 {
		t.Fatal("pending rollback touched the wrong signer")
	}
}

func TestKeyStoreProbeCleansUpAfterCancellationAndPreservesErrors(t *testing.T) {
	isolateSoftwareStorage(t)
	kc := &testMetadataStore{values: map[string]string{}}
	signer := newTestStoreSigner("selected", keysigner.SecurityLevelL2)
	store := NewKeyStore(kc, signer)
	ctx, cancel := context.WithCancel(context.Background())
	signer.onSign = cancel
	removed, err := store.ProbeAndRecoverForReauthorization(ctx)
	if removed {
		t.Fatal("canceled probe reported key removal")
	}
	problem, ok := errs.ProblemOf(err)
	if !ok || problem.Subtype != errs.SubtypeDPoPKeyMissing || !errors.Is(err, context.Canceled) || problem.Hint == "" {
		t.Fatalf("probe failure = %v", err)
	}
	if len(signer.keys) != 0 || len(kc.values) != 0 {
		t.Fatal("cancellation prevented probe cleanup")
	}
	signer.onSign = nil
	signErr, deleteErr := errors.New("sign denied"), errors.New("delete denied")
	signer.signErr, signer.deleteErr = signErr, deleteErr
	err = store.ProbeWritable(context.Background())
	if !errors.Is(err, signErr) || !errors.Is(err, deleteErr) {
		t.Fatalf("probe lost operation or cleanup failure: %v", err)
	}
	directory, err := signerStorageDir()
	if err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(filepath.Join(directory, "keysigner"))
	if err != nil || len(entries) != 1 || entries[0].Name() != "key_store.lock" {
		t.Fatalf("probes must reuse one store lock: entries = %v, err = %v", entries, err)
	}
}

func TestKeyStoreOnlyReplaceableKeysRecoverFromUnreadablePrivateKey(t *testing.T) {
	isolateSoftwareStorage(t)
	ctx := context.Background()
	kc := &testMetadataStore{values: map[string]string{}}
	signer := newTestStoreSigner("selected", keysigner.SecurityLevelL2)
	store := NewKeyStore(kc, signer)
	provider := localKeyProvider{store: store}
	key, _, err := provider.GenerateDPoPKey(ctx, "tenant-key")
	if err != nil {
		t.Fatal(err)
	}
	if err := key.Save(context.Background()); err != nil {
		t.Fatal(err)
	}
	oldJKT, _ := key.Thumbprint()
	signer.publicErr = keysigner.ErrUnlock
	if _, err := store.Ensure(ctx, key.ID()); !errors.Is(err, keysigner.ErrUnlock) {
		t.Fatalf("ordinary ensure replaced an unreadable existing key: %v", err)
	}

	replaced, created, err := provider.GenerateDPoPKey(ctx, "tenant-key")
	if err != nil || !created {
		t.Fatalf("replace unreadable tenant key: %v, %v", created, err)
	}
	newJKT, _ := replaced.Thumbprint()
	if newJKT == oldJKT || len(kc.values) != 0 {
		t.Fatal("replacement reused stale metadata or committed prematurely")
	}
}

func TestTenantKeyReplacesUnreadableMetadata(t *testing.T) {
	isolateSoftwareStorage(t)
	ctx := context.Background()
	kc := &testMetadataStore{values: map[string]string{keyAccountPrefix + "tenant-first": "{"}}
	first := newTestStoreSigner("first", keysigner.SecurityLevelL1)
	second := newTestStoreSigner("second", keysigner.SecurityLevelL2)
	provider := localKeyProvider{store: NewKeyStore(kc, first, second)}

	key, created, err := provider.GenerateDPoPKey(ctx, "tenant")
	if err != nil || !created || key.ID() != "tenant-first" {
		t.Fatalf("prepare with unreadable metadata = %v, %v, %v", key, created, err)
	}
	if strings.Join(first.calls, ",") != "delete:tenant-first,ensure:tenant-first" || len(second.calls) != 0 || len(kc.values) != 0 {
		t.Fatalf("unexpected recovery: first=%v, second=%v, metadata=%v", first.calls, second.calls, kc.values)
	}
}

func TestReplaceableKeysAreIsolatedByBackend(t *testing.T) {
	isolateSoftwareStorage(t)
	ctx := context.Background()
	kc := &testMetadataStore{values: map[string]string{}}
	first := newTestStoreSigner("hardware", keysigner.SecurityLevelL1)
	second := newTestStoreSigner("software", keysigner.SecurityLevelL2)
	softwareProvider := localKeyProvider{store: NewKeyStore(kc, second)}
	softwareKey, created, err := softwareProvider.GenerateDPoPKey(ctx, "tenant")
	if err != nil || !created || softwareKey.ID() != "tenant-software" {
		t.Fatalf("software prepare = %v, %v, %v", softwareKey, created, err)
	}
	if err := softwareKey.Save(context.Background()); err != nil {
		t.Fatal(err)
	}
	provider := localKeyProvider{store: NewKeyStore(kc, first, second)}
	hardwareKey, created, err := provider.GenerateDPoPKey(ctx, "tenant")
	if err != nil || !created || hardwareKey.ID() != "tenant-hardware" || hardwareKey.Provider() != first.Name() {
		t.Fatalf("hardware prepare = %v, %v, %v", hardwareKey, created, err)
	}
	if err := hardwareKey.Save(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, key := range []*Key{hardwareKey, softwareKey} {
		if _, err := key.signProof(ctx, proofRequest{method: "GET", url: "https://example.test/resource", tokenOperation: TokenAcquire}); err != nil {
			t.Fatalf("backend switch broke existing token key: %v", err)
		}
	}
	loadErr := errors.New("access denied")
	deleteErr := errors.New("delete denied")
	first.publicErr = loadErr
	first.deleteErr = deleteErr
	key, created, err := provider.GenerateDPoPKey(ctx, "tenant")
	if err != nil || created || key.ID() != softwareKey.ID() {
		t.Fatalf("backend fallback = %v, %v, %v", key, created, err)
	}
	want, _ := softwareKey.Thumbprint()
	got, _ := key.Thumbprint()
	if want != got {
		t.Fatal("backend fallback replaced its stored key")
	}
	if _, found := kc.values[keyAccountPrefix+hardwareKey.ID()]; !found {
		t.Fatal("failed cleanup removed the original backend metadata")
	}
	first.publicErr, first.deleteErr = nil, nil
	key, created, err = provider.GenerateDPoPKey(ctx, "tenant")
	if err != nil || created || key.ID() != hardwareKey.ID() || len(kc.values) != 2 {
		t.Fatalf("return to hardware = %v, %v, %v", key, created, err)
	}
}

func TestKeyStoreMetadataProbeFailsBeforeNativeKeyCreation(t *testing.T) {
	isolateSoftwareStorage(t)
	cause := errors.New("metadata backend failed")
	for _, operation := range []string{"read", "write", "remove"} {
		t.Run(operation, func(t *testing.T) {
			kc := &testMetadataStore{values: map[string]string{}}
			switch operation {
			case "read":
				kc.getErr = cause
			case "write":
				kc.setErr = cause
			case "remove":
				kc.removeErr = cause
			}
			signer := newTestStoreSigner("selected", keysigner.SecurityLevelL2)
			removed, err := NewKeyStore(kc, signer).ProbeAndRecoverForReauthorization(context.Background())
			if removed {
				t.Fatal("metadata probe failure reported key removal")
			}
			problem, ok := errs.ProblemOf(err)
			if !ok || problem.Subtype != errs.SubtypeDPoPKeyMissing || !errors.Is(err, cause) || problem.Hint == "" {
				t.Fatalf("probe failure = %v", err)
			}
			if !strings.Contains(problem.Hint, "no OAuth token request was sent") {
				t.Fatalf("probe hint = %q, want pre-exchange guarantee", problem.Hint)
			}
			if len(signer.calls) != 0 {
				t.Fatal("native key creation preceded metadata preflight")
			}
			if operation != "remove" && len(kc.values) != 0 {
				t.Fatal("failed read/write left probe metadata")
			}
		})
	}
}

func TestKeyStoreBoundProbeAndDeletionCannotSwitchProvider(t *testing.T) {
	isolateSoftwareStorage(t)
	kc := &testMetadataStore{values: map[string]string{}}
	signer := newTestStoreSigner("original", keysigner.SecurityLevelL2)
	provider := localKeyProvider{store: NewKeyStore(kc, signer)}
	key, _, err := provider.GenerateDPoPKey(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if err := key.Save(context.Background()); err != nil {
		t.Fatal(err)
	}
	metadata := kc.values[keyAccountPrefix+key.ID()]
	other := newTestStoreSigner("new-stronger", keysigner.SecurityLevelL1)
	reopened := NewKeyStore(kc, other, signer)
	signer.ensureErr = keysigner.ErrUnavailable
	restored, err := reopened.Load(context.Background(), key.ID())
	if err != nil {
		t.Fatal(err)
	}
	err = restored.ProbeWritable(context.Background())
	problem, ok := errs.ProblemOf(err)
	if !ok || problem.Subtype != errs.SubtypeDPoPKeyMissing || !errors.Is(err, keysigner.ErrUnavailable) {
		t.Fatalf("bound probe = %v", err)
	}
	for _, failure := range []error{keysigner.ErrUnavailable, errors.New("access denied")} {
		signer.deleteErr = failure
		if err := reopened.Delete(context.Background(), key.ID()); !errors.Is(err, failure) {
			t.Fatalf("delete = %v", err)
		}
		if len(signer.keys) != 1 || kc.values[keyAccountPrefix+key.ID()] != metadata {
			t.Fatal("failed deletion lost binding needed for retry")
		}
	}
	signer.deleteErr = nil
	if err := reopened.Delete(context.Background(), key.ID()); err != nil {
		t.Fatal(err)
	}
	if len(signer.keys) != 0 || len(kc.values) != 0 || len(other.calls) != 0 {
		t.Fatal("bound probe/deletion touched wrong provider or did not clean up")
	}
}

func TestKeyStoreCommitRejectsKeyChangedAfterIssuance(t *testing.T) {
	isolateSoftwareStorage(t)
	kc := &testMetadataStore{values: map[string]string{}}
	signer := newTestStoreSigner("selected", keysigner.SecurityLevelL2)
	provider := localKeyProvider{store: NewKeyStore(kc, signer)}
	key, _, err := provider.GenerateDPoPKey(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	replacement, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer.keys[key.ID()] = replacement
	if err := key.Save(context.Background()); err == nil {
		t.Fatal("committed token binding with a different private key")
	}
	if len(kc.values) != 0 {
		t.Fatal("published mismatched binding")
	}
	if err := key.Delete(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(signer.keys) != 0 {
		t.Fatal("uncommitted key could not be rolled back")
	}
}

func TestKeyStoreOperationsWaitForSharedLock(t *testing.T) {
	isolateSoftwareStorage(t)
	kc := &testMetadataStore{values: map[string]string{}}
	signer := newTestStoreSigner("selected", keysigner.SecurityLevelL2)
	store := NewKeyStore(kc, signer)
	provider := localKeyProvider{store: store}
	key, _, err := provider.GenerateDPoPKey(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if err := key.Save(context.Background()); err != nil {
		t.Fatal(err)
	}
	waiting := NewKeyStore(kc, signer)
	waitingProvider := localKeyProvider{store: waiting}
	waitingKey, err := waiting.Load(context.Background(), key.ID())
	if err != nil {
		t.Fatal(err)
	}
	// Hold the lock inside a real probe while another store instance waits.
	entered, release := make(chan struct{}), make(chan struct{})
	signer.onSign = func() { close(entered); <-release }
	done := make(chan error, 1)
	go func() { done <- store.ProbeWritable(context.Background()) }()
	t.Cleanup(func() {
		close(release)
		if err := <-done; err != nil {
			t.Errorf("probe after release: %v", err)
		}
	})
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("probe did not acquire the store lock")
	}
	calls := len(signer.calls)
	for _, tc := range []struct {
		name string
		run  func(context.Context) error
	}{
		{"probe", waiting.ProbeWritable},
		{"bound_probe", waitingKey.ProbeWritable},
		{"ensure", func(ctx context.Context) error { _, err := waiting.Ensure(ctx, key.ID()); return err }},
		{"prepare", func(ctx context.Context) error {
			_, _, err := waitingProvider.GenerateDPoPKey(ctx, key.ID())
			return err
		}},
		{"save", waitingKey.Save},
		{"load", func(ctx context.Context) error { _, err := waiting.Load(ctx, key.ID()); return err }},
		{"delete_key", waitingKey.Delete},
		{"delete", func(ctx context.Context) error { return waiting.Delete(ctx, key.ID()) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
			defer cancel()
			if err := tc.run(ctx); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("operation did not wait for the store lock: %v", err)
			}
			if len(signer.calls) != calls || len(kc.values) != 1 {
				t.Fatal("waiting operation accessed the signer or changed metadata")
			}
		})
	}
}

func TestKeyStoreLockDirectoryFailure(t *testing.T) {
	isolateSoftwareStorage(t)
	directory, err := signerStorageDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(directory, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "keysigner"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	signer := newTestStoreSigner("selected", keysigner.SecurityLevelL2)
	provider := localKeyProvider{store: NewKeyStore(&testMetadataStore{values: map[string]string{}}, signer)}
	_, _, err = provider.GenerateDPoPKey(context.Background(), "")
	problem, ok := errs.ProblemOf(err)
	var pathErr *os.PathError
	if !ok || problem.Category != errs.CategoryInternal || problem.Subtype != errs.SubtypeFileIO ||
		!errors.As(err, &pathErr) || len(signer.calls) != 0 {
		t.Fatalf("lock directory failure = %v, signer calls = %v", err, signer.calls)
	}
}
