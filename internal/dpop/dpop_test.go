// Copyright (c) 2026 Lark Technologies Pte. Ltd.
// SPDX-License-Identifier: MIT

package dpop

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math/big"
	"strings"
	"testing"
	"time"

	extcred "github.com/larksuite/cli/extension/credential"
	"github.com/larksuite/cli/internal/keysigner"
	"github.com/larksuite/cli/internal/keysigner/authhelper"
)

type fixedClock struct{ now time.Time }

func (c fixedClock) Now() time.Time { return c.now }

func TestDeviceKeyKeepsPolicyAcrossCertificateRotation(t *testing.T) {
	ctx := context.Background()
	activeCert := "first"
	provider := deviceCertProvider{
		selector: keysigner.DeviceCertSelector{CertSAN: "device.test"},
		read: func(_ context.Context, selector keysigner.DeviceCertSelector) ([]*x509.Certificate, error) {
			if selector.CertSAN != "device.test" || activeCert == "" {
				return nil, keysigner.ErrDeviceCertNotFound
			}
			return []*x509.Certificate{{}}, nil
		},
		sign: func(_ context.Context, selector keysigner.DeviceCertSelector, _ json.RawMessage) (string, error) {
			if selector.CertSAN != "device.test" {
				t.Fatalf("unexpected signing policy: %+v", selector)
			}
			return activeCert, nil
		},
	}
	key, created, err := provider.GenerateDPoPKey(ctx, "")
	if err != nil || created || key.ID() != "" || key.ProofProviderName() != DeviceCertProviderName || key.SecurityLevel() != keysigner.SecurityLevelL1 {
		t.Fatalf("device key = %v, created = %v, err = %v", key, created, err)
	}
	for _, cert := range []string{"first", "renewed"} {
		activeCert = cert
		if got, err := key.signProof(ctx, proofRequest{method: "GET", url: "https://example.test/", tokenOperation: TokenAcquire}); err != nil || got != activeCert {
			t.Fatalf("signed with %q, want %q: %v", got, activeCert, err)
		}
	}
	activeCert = ""
	if err := key.ProbeWritable(ctx); !errors.Is(err, keysigner.ErrDeviceCertNotFound) {
		t.Fatalf("probe after certificate removal = %v", err)
	}
	if key, created, err := provider.GenerateDPoPKey(ctx, ""); key != nil || created ||
		GrantStageOf(err) != GrantProviderUnavailable || !errors.Is(err, keysigner.ErrDeviceCertNotFound) {
		t.Fatalf("generate without a certificate = (%v, %t, %v), want unavailable provider", key, created, err)
	}
	if key, err := provider.RestoreDPoPKey(ctx, ""); key == nil || err != nil {
		t.Fatalf("restore without a certificate = (%v, %v), want deferred selection", key, err)
	}
}

func TestAuthHelperProviderReportsL1SecurityLevel(t *testing.T) {
	ctx := context.Background()
	provider := NewAuthHelperProvider(
		authhelper.IPCClient{Endpoint: "/tmp/auth-helper.sock"},
		authhelper.Identity{ClientID: "cli_test", CredentialType: extcred.TokenTypeUAT},
	)

	key, created, err := provider.GenerateDPoPKey(ctx, "")
	if err != nil || created {
		t.Fatalf("GenerateDPoPKey() = (%v, %v, %v), want (key, false, nil)", key, created, err)
	}
	if key.ProofProviderName() != AuthHelperProviderName || key.Provider() != AuthHelperProviderName || key.SecurityLevel() != keysigner.SecurityLevelL1 {
		t.Fatalf("generated key = (%q, %q, %q), want (%q, %q, %q)",
			key.ProofProviderName(), key.Provider(), key.SecurityLevel(),
			AuthHelperProviderName, AuthHelperProviderName, keysigner.SecurityLevelL1)
	}

	restored, err := provider.RestoreDPoPKey(ctx, "kid_1")
	if err != nil {
		t.Fatalf("RestoreDPoPKey() error = %v", err)
	}
	if restored.SecurityLevel() != keysigner.SecurityLevelL1 {
		t.Fatalf("restored SecurityLevel() = %q, want %q", restored.SecurityLevel(), keysigner.SecurityLevelL1)
	}
	binding, err := RestoreBinding("u-token", "kid_1", "jkt_1", restored)
	if err != nil {
		t.Fatalf("RestoreBinding() error = %v", err)
	}
	if binding.KeyStoreSecureLevel != keysigner.SecurityLevelL1 {
		t.Fatalf("binding.KeyStoreSecureLevel = %q, want %q", binding.KeyStoreSecureLevel, keysigner.SecurityLevelL1)
	}
}

func TestProofIsIndependentlyVerifiableAndBoundToRequest(t *testing.T) {
	binding, signer := transportTestBinding(t)
	key := binding.Key()
	now := time.Unix(1700000000, 0)
	key.clock = NewClockWithState(fixedClock{now}, ClockState{OffsetMillis: 3600000})
	seen := map[string]bool{}
	ctx := context.Background()
	const target = "HTTPS://EXAMPLE.COM:443/a/%7e/b/../c?secret=query#fragment"
	tokenProof, err := key.signProof(ctx, proofRequest{method: "post", url: target, tokenOperation: TokenAcquire})
	if err != nil {
		t.Fatal(err)
	}
	resourceProof, err := binding.SignProof(ctx, "post", target)
	if err != nil {
		t.Fatal(err)
	}
	for _, proof := range []string{tokenProof, resourceProof} {
		parts := strings.Split(proof, ".")
		if len(parts) != 3 {
			t.Fatal("proof is not compact JWS")
		}
		var header struct {
			Typ string            `json:"typ"`
			Alg string            `json:"alg"`
			JWK map[string]string `json:"jwk"`
		}
		var claims struct {
			JTI string `json:"jti"`
			HTM string `json:"htm"`
			HTU string `json:"htu"`
			IAT int64  `json:"iat"`
		}
		headerBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(headerBytes, &header); err != nil {
			t.Fatal(err)
		}
		claimBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(claimBytes, &claims); err != nil {
			t.Fatal(err)
		}
		if header.Typ != "dpop+jwt" || header.Alg != "ES256" || len(header.JWK) != 4 || header.JWK["kty"] != "EC" || header.JWK["crv"] != "P-256" {
			t.Fatal("invalid header or non-public JWK fields")
		}
		x, err := base64.RawURLEncoding.DecodeString(header.JWK["x"])
		if err != nil {
			t.Fatal(err)
		}
		y, err := base64.RawURLEncoding.DecodeString(header.JWK["y"])
		if err != nil {
			t.Fatal(err)
		}
		if len(x) != 32 || len(y) != 32 {
			t.Fatal("JWK coordinates must be fixed-width")
		}
		public := &ecdsa.PublicKey{Curve: elliptic.P256(), X: new(big.Int).SetBytes(x), Y: new(big.Int).SetBytes(y)}
		if !public.Equal(&signer.key.PublicKey) {
			t.Fatal("proof embeds a different key")
		}
		sig, err := base64.RawURLEncoding.DecodeString(parts[2])
		if err != nil {
			t.Fatal(err)
		}
		digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
		if len(sig) != 64 || !ecdsa.Verify(public, digest[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])) {
			t.Fatal("stdlib rejected proof signature")
		}
		if claims.HTM != "POST" || claims.HTU != "https://example.com/a/~/c" || claims.IAT != now.Add(time.Hour).Unix() || claims.JTI == "" || seen[claims.JTI] {
			t.Fatalf("incorrect or reused claims: %+v", claims)
		}
		seen[claims.JTI] = true
		// The documented Lark profile intentionally omits ath. Assert this wire
		// shape directly without reusing the production claims type.
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(claimBytes, &fields); err != nil {
			t.Fatal(err)
		}
		if len(fields) != 4 {
			t.Fatalf("unexpected proof claims: %s", claimBytes)
		}
		canonical, err := json.Marshal(header.JWK)
		if err != nil {
			t.Fatal(err)
		}
		thumbprint := sha256.Sum256(canonical)
		got, err := key.Thumbprint()
		if err != nil || got != base64.RawURLEncoding.EncodeToString(thumbprint[:]) {
			t.Fatalf("noncanonical JWK thumbprint: %v", err)
		}
	}
}

type wrongSignatureSigner struct {
	keysigner.Signer
	signature []byte
	algorithm string
}

func (s wrongSignatureSigner) Sign(context.Context, keysigner.KeyRef, []byte) ([]byte, string, error) {
	return s.signature, s.algorithm, nil
}

func TestProofRejectsSignerFailuresAndMalformedSignatures(t *testing.T) {
	binding, signer := transportTestBinding(t)
	cause := errors.New("signing denied")
	signer.signErr = cause
	if proof, err := binding.SignProof(context.Background(), "GET", "https://example.com/"); proof != "" || !errors.Is(err, cause) {
		t.Fatalf("signing failure = %q, %v", proof, err)
	}
	for _, tc := range []struct {
		length    int
		algorithm string
	}{{63, "ES256"}, {65, "ES256"}, {64, "RS256"}} {
		key := newLocalKey(nil, "key", &signer.key.PublicKey, wrongSignatureSigner{Signer: signer, signature: make([]byte, tc.length), algorithm: tc.algorithm}, NewClock(nil))
		if proof, err := key.signProof(context.Background(), proofRequest{method: "GET", url: "https://example.com/", tokenOperation: TokenAcquire}); err == nil || proof != "" {
			t.Fatal("accepted incompatible signer output")
		}
	}
}

func TestRestoreBindingRejectsKeySubstitution(t *testing.T) {
	binding, signer := transportTestBinding(t)
	for _, tc := range []struct{ token, id, jkt string }{
		{"", binding.KeyID, binding.JKT}, {binding.Token, "other-key", binding.JKT},
		{binding.Token, binding.KeyID, "wrong-thumbprint"}, {binding.Token, binding.KeyID, ""},
	} {
		if _, err := RestoreBinding(tc.token, tc.id, tc.jkt, binding.Key()); err == nil {
			t.Fatal("accepted inconsistent binding")
		}
	}
	// Snapshot public coordinates; a backend must not mutate the key whose
	// thumbprint has already been bound to an issued token.
	signer.key.PublicKey.X.SetInt64(0)
	got, err := binding.Key().Thumbprint()
	if err != nil || got != binding.JKT {
		t.Fatalf("backend mutated bound public key: %v", err)
	}
}
