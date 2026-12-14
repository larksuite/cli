// Copyright (c) 2026 Lark Technologies Pte. Ltd.
// SPDX-License-Identifier: MIT

package dpop

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/larksuite/cli/errs"
	"github.com/larksuite/cli/internal/keysigner"
	"github.com/larksuite/cli/internal/keysigner/authhelper"
	"github.com/larksuite/cli/internal/testutil/authhelperstub"
)

func TestPairedTokenRequestAndResourceBinding(t *testing.T) {
	ctx := context.Background()
	id := authhelper.Identity{ClientID: "fixture", CredentialType: "uat"}
	first := authhelperstub.TokenProofs(t, id.ClientID, "first")
	second := authhelperstub.TokenProofs(t, id.ClientID, "second")
	var grants atomic.Int32
	client := authhelperstub.Listen(t, func(w http.ResponseWriter, req authhelperstub.Request) {
		switch req.Operation {
		case "heartbeat":
			authhelperstub.Result(w, req.ID, map[string]string{"status": "running"})
		case "create_asi_and_dpop":
			assert.Equal(t, "refresh", req.Params["token_operation"])
			if grants.Add(1) == 1 {
				authhelperstub.Result(w, req.ID, first)
			} else {
				authhelperstub.Result(w, req.ID, second)
			}
		case "create_dpop_proof":
			assert.Equal(t, first.Binding.KID, req.Params["kid"])
			authhelperstub.Result(w, req.ID, first.DPoPProof)
		default:
			t.Errorf("unexpected operation %s", req.Operation)
			w.WriteHeader(http.StatusBadRequest)
		}
	})
	config := ProviderConfig{Name: AuthHelperProviderName, AuthHelper: client}
	provider, err := NewProvider(config, nil, id)
	require.NoError(t, err)
	key, owned, err := provider.GenerateDPoPKey(ctx, "unrelated-tenant-slot")
	require.NoError(t, err)
	require.False(t, owned)
	require.Empty(t, key.ID())
	require.True(t, key.UsesAuthHelper(client.Endpoint, id))
	require.False(t, key.UsesAuthHelper(client.Endpoint, authhelper.Identity{ClientID: id.ClientID, CredentialType: "tat"}))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://example.org/token", strings.NewReader("old"))
	require.NoError(t, err)
	req, err = PrepareTokenRequest(req, key, TokenRefresh, func(assertion string) ([]byte, error) { return []byte(assertion), nil })
	require.NoError(t, err)
	require.Equal(t, first.Binding.KID, key.ID())
	require.Nil(t, req.GetBody)
	var sent int
	transport := Transport{Base: transportTestRoundTripper(func(wire *http.Request) (*http.Response, error) {
		pair := []authhelper.TokenProofs{first, second}[sent]
		sent++
		body, err := io.ReadAll(wire.Body)
		require.NoError(t, err)
		require.NoError(t, wire.Body.Close())
		require.Equal(t, pair.ClientAssertionToken, string(body))
		require.EqualValues(t, len(body), wire.ContentLength)
		require.Equal(t, pair.Proof, wire.Header.Get(ProofHeader))
		require.Nil(t, wire.GetBody)
		return &http.Response{StatusCode: 200, Body: http.NoBody}, nil
	})}
	_, err = transport.RoundTrip(req)
	require.NoError(t, err)
	require.EqualValues(t, 1, grants.Load())
	binding, err := NewBinding("first-token", key)
	require.NoError(t, err)
	restored, err := provider.RestoreDPoPKey(ctx, binding.KeyID)
	require.NoError(t, err)
	saved, err := RestoreBinding(binding.Token, binding.KeyID, binding.JKT, restored)
	require.NoError(t, err)
	proof, err := saved.SignProof(ctx, http.MethodGet, "https://example.org/resource")
	require.NoError(t, err)
	require.Equal(t, first.Proof, proof)
	_, err = RestoreBinding(binding.Token, binding.KeyID, second.Binding.JKT, restored)
	require.ErrorIs(t, err, ErrBindingMismatch)
	_, err = transport.RoundTrip(req)
	require.NoError(t, err)
	require.Equal(t, second.Binding.KID, key.ID())
	require.Equal(t, first.Binding.KID, restored.ID())
	redirect := req.Clone(req.Context())
	redirect.Response = &http.Response{StatusCode: http.StatusTemporaryRedirect}
	_, err = transport.RoundTrip(redirect)
	require.ErrorIs(t, err, authhelper.ErrProofFailed)
	require.Equal(t, 2, sent)
	require.EqualValues(t, 2, grants.Load())
}

func TestDeviceCertificateBindingUsesPolicySelector(t *testing.T) {
	ctx := context.Background()
	selector := keysigner.DeviceCertSelector{CommonNames: []string{"fixture CA"}}
	provider := newDeviceCertProvider(selector)
	selector.CommonNames[0] = "changed"
	provider.read = func(_ context.Context, s keysigner.DeviceCertSelector) ([]*x509.Certificate, error) {
		require.Equal(t, []string{"fixture CA"}, s.CommonNames)
		return []*x509.Certificate{{}}, errors.New("another identity was unreadable")
	}
	provider.sign = func(_ context.Context, s keysigner.DeviceCertSelector, payload json.RawMessage) (string, error) {
		require.Equal(t, []string{"fixture CA"}, s.CommonNames)
		var claims proofClaims
		require.NoError(t, json.Unmarshal(payload, &claims))
		require.Equal(t, "POST", claims.HTM)
		require.Equal(t, "https://example.org/resource", claims.HTU)
		require.NotEmpty(t, claims.JTI)
		return "fixture-proof", nil
	}
	key, owned, err := provider.GenerateDPoPKey(ctx, "")
	require.NoError(t, err)
	require.False(t, owned)
	config := key.ProviderConfig()
	config.DeviceCertSelector.CommonNames[0] = "mutated copy"
	restored, err := provider.RestoreDPoPKey(ctx, "")
	require.NoError(t, err)
	binding, err := RestoreBinding("token", "", "", restored)
	require.NoError(t, err)
	proof, err := binding.SignProof(ctx, "post", "https://example.org/resource?query")
	require.NoError(t, err)
	require.Equal(t, "fixture-proof", proof)
	require.Empty(t, binding.KeyID)
	require.Empty(t, binding.JKT)
	require.NoError(t, key.Save(ctx))
	require.NoError(t, key.Delete(ctx))
}

func TestProviderFailuresRespectGrantBoundary(t *testing.T) {
	for _, tc := range []struct {
		name    string
		cause   error
		subtype errs.Subtype
		stage   GrantStage
	}{
		{"bad_selector", keysigner.ErrDeviceCertSelector, errs.SubtypeDeviceCertUnavailable, GrantProviderUnavailable},
		{"not_found", keysigner.ErrDeviceCertNotFound, errs.SubtypeDPoPKeyMissing, GrantProviderUnavailable},
		{"sign_failed", keysigner.ErrDeviceCertSigning, errs.SubtypeDPoPProofFailed, GrantProviderUnavailable},
		{"cleanup_failed", keysigner.ErrCleanupFailed, errs.SubtypeDPoPProofFailed, 0},
		{"cancelled", context.Canceled, "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			provider := newDeviceCertProvider(keysigner.DeviceCertSelector{})
			provider.read = func(context.Context, keysigner.DeviceCertSelector) ([]*x509.Certificate, error) {
				if tc.cause == keysigner.ErrDeviceCertNotFound {
					return nil, nil
				}
				return nil, tc.cause
			}
			key, owned, err := provider.GenerateDPoPKey(ctx, "")
			require.Nil(t, key)
			require.False(t, owned)
			require.ErrorIs(t, err, tc.cause)
			require.Equal(t, tc.stage, GrantStageOf(err))
			if tc.subtype != "" {
				problem, ok := errs.ProblemOf(err)
				require.True(t, ok)
				require.Equal(t, tc.subtype, problem.Subtype)
			}
			provider.sign = func(context.Context, keysigner.DeviceCertSelector, json.RawMessage) (string, error) {
				return "", tc.cause
			}
			key, err = provider.RestoreDPoPKey(ctx, "")
			require.NoError(t, err)
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://example.org/token", nil)
			require.NoError(t, err)
			_, err = PrepareTokenRequest(req, key, TokenAcquire, nil)
			require.ErrorIs(t, err, tc.cause)
			require.Equal(t, tc.stage, GrantStageOf(err))
			_, err = (&Transport{Base: transportTestRoundTripper(func(*http.Request) (*http.Response, error) {
				t.Fatal("a token request with a failed proof must not reach the server")
				return nil, nil
			})}).RoundTrip(req.WithContext(WithTokenEndpointKey(ctx, key)))
			require.ErrorIs(t, err, tc.cause)
			require.Zero(t, GrantStageOf(err))
		})
	}
}

func TestProofErrorPreservesProviderSpecificRecovery(t *testing.T) {
	helper := authHelperProvider{client: authhelper.IPCClient{Endpoint: "/fixture"}, identity: authhelper.Identity{ClientID: "app", CredentialType: "uat"}}
	remote, _, err := helper.GenerateDPoPKey(context.Background(), "")
	require.NoError(t, err)
	cert := newDeviceCertProvider(keysigner.DeviceCertSelector{}).key()
	local, _ := transportTestBinding(t)
	cause := errors.New("signing unavailable")
	for _, tc := range []struct {
		key       *Key
		err       error
		hint      string
		unchanged bool
	}{
		{local.Key(), cause, KeyStoreAccessHint, false},
		{cert, cause, DeviceCertUnavailableHint, false},
		{cert, ErrBindingMismatch, "", false},
		{cert, context.DeadlineExceeded, "", true},
		{cert, errs.NewConfigError(errs.SubtypeInvalidConfig, "invalid"), "", true},
		{remote, authhelper.ErrProofFailed, "", true},
	} {
		got := tc.key.ClassifyProofError(tc.err, "token request")
		require.ErrorIs(t, got, tc.err)
		if tc.unchanged {
			require.Equal(t, tc.err, got)
			continue
		}
		problem, ok := errs.ProblemOf(got)
		require.True(t, ok)
		require.Equal(t, errs.SubtypeDPoPProofFailed, problem.Subtype)
		require.Equal(t, tc.hint, problem.Hint)
	}
}
