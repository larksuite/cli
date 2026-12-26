// Copyright (c) 2026 Lark Technologies Pte. Ltd.
// SPDX-License-Identifier: MIT

package authhelper_test

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/larksuite/cli/errs"
	"github.com/larksuite/cli/internal/keysigner/authhelper"
	"github.com/larksuite/cli/internal/testutil/authhelperstub"
)

func TestHelperProofExchange(t *testing.T) {
	id := authhelper.Identity{ClientID: "test-app", CredentialType: "uat"}
	pair := authhelperstub.TokenProofs(t, id.ClientID, "test-key")
	const resource = "https://example.org/resource"
	const token = "test-access-token"
	hash := sha256.Sum256([]byte(token))
	var sequence atomic.Int32
	client := authhelperstub.Listen(t, func(w http.ResponseWriter, request authhelperstub.Request) {
		switch step := sequence.Add(1); step {
		case 1, 4:
			assert.Equal(t, "heartbeat", request.Operation)
			assert.Empty(t, request.Params)
			authhelperstub.Result(w, request.ID, map[string]string{"status": "running"})
		case 2, 3:
			assert.Equal(t, "create_asi_and_dpop", request.Operation)
			assert.Equal(t, map[string]string{"client_id": id.ClientID, "credential_type": "uat", "scene": "token_request",
				"htm": "POST", "htu": resource, "token_operation": "refresh"}, request.Params)
			if step == 2 {
				_, _ = io.WriteString(w, `{"error":{"code":"busy","retryable":true}}`)
				return
			}
			authhelperstub.Result(w, request.ID, pair)
		case 5:
			assert.Equal(t, "create_dpop_proof", request.Operation)
			assert.Equal(t, map[string]string{"client_id": id.ClientID, "credential_type": "uat", "scene": "resource_access",
				"htm": "GET", "htu": resource, "kid": pair.Binding.KID, "ath": base64.RawURLEncoding.EncodeToString(hash[:])}, request.Params)
			authhelperstub.Result(w, request.ID, pair.DPoPProof)
		default:
			t.Errorf("unexpected RPC %d: %s", step, request.Operation)
			w.WriteHeader(http.StatusBadRequest)
		}
	})
	got, err := client.CreateClientAssertionAndDPoP(context.Background(), authhelper.TokenRequest{
		Identity: id, HTM: "POST", HTU: resource + "?private=query", TokenOperation: "refresh",
	})
	require.NoError(t, err)
	require.Equal(t, pair, *got)
	proof, err := client.CreateDPoPProof(context.Background(), authhelper.ResourceRequest{
		Identity: id, HTM: "GET", HTU: resource + "#fragment", KID: pair.Binding.KID, AccessToken: token,
	})
	require.NoError(t, err)
	require.Equal(t, pair.DPoPProof, *proof)
	require.EqualValues(t, 5, sequence.Load())
}

func TestHelperRejectsMalformedHeartbeat(t *testing.T) {
	for _, tc := range []struct {
		name, response string
		status         int
	}{
		{"wrong_id", `{"request_id":"other","result":{"status":"running"}}`, 200},
		{"wrong_version", `{"protocol_version":"2","request_id":"ID","result":{}}`, 200},
		{"both_error_and_result", `{"error":{"code":"busy"},"result":{}}`, 200},
		{"missing_result", `{"request_id":"ID","result":null}`, 200},
		{"invalid_status_type", `{"request_id":"ID","result":{"status":42}}`, 200},
		{"not_running", `{"request_id":"ID","result":{"status":"stopped"}}`, 200},
		{"bad_json", `{`, 200},
		{"server_error", `{}`, 503},
		{"oversized", strings.Repeat(" ", (1<<20)+1), 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := authhelperstub.Listen(t, func(w http.ResponseWriter, request authhelperstub.Request) {
				assert.Equal(t, "heartbeat", request.Operation)
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, strings.ReplaceAll(tc.response, `"ID"`, fmt.Sprintf("%q", request.ID)))
			})
			err := client.Heartbeat(context.Background())
			require.ErrorIs(t, err, authhelper.ErrProtocol)
			require.ErrorIs(t, err, authhelper.ErrProofFailed)
			require.NotErrorIs(t, err, authhelper.ErrEndpointUnavailable)
		})
	}
}

func TestHelperRejectsNonRetryableProof(t *testing.T) {
	var calls atomic.Int32
	client := authhelperstub.Listen(t, func(w http.ResponseWriter, request authhelperstub.Request) {
		if request.Operation == "heartbeat" {
			authhelperstub.Result(w, request.ID, map[string]string{"status": "running"})
			return
		}
		calls.Add(1)
		_, _ = io.WriteString(w, `{"error":{"code":"binding_invalid","stage":"sign","reason":"expired","message":"renew","retryable":false}}`)
	})
	_, err := client.CreateDPoPProof(context.Background(), authhelper.ResourceRequest{
		Identity: authhelper.Identity{ClientID: "test-app", CredentialType: "uat"}, HTU: "https://example.org", HTM: "GET", AccessToken: "test",
	})
	require.True(t, authhelper.IsBindingInvalid(err))
	require.EqualValues(t, 1, calls.Load())
	err = authhelper.ProofError(errs.SubtypeDPoPProofFailed, err)
	require.ErrorIs(t, err, authhelper.ErrProofFailed)
	problem, ok := errs.ProblemOf(err)
	require.True(t, ok)
	require.False(t, problem.Retryable)
	require.Contains(t, problem.Message, "binding_invalid (stage=sign, reason=expired): renew")
}

func TestHelperRejectsInvalidProofResults(t *testing.T) {
	id := authhelper.Identity{ClientID: "app", CredentialType: "uat"}
	pair := authhelperstub.TokenProofs(t, id.ClientID, "key")
	for _, tc := range []struct {
		name   string
		change func(*authhelper.TokenProofs)
	}{
		{"missing_assertion", func(p *authhelper.TokenProofs) { p.ClientAssertionToken = "" }},
		{"invalid_assertion_encoding", func(p *authhelper.TokenProofs) { p.ClientAssertionToken = "!!.e30.e30" }},
		{"missing_assertion_expiry", func(p *authhelper.TokenProofs) { p.ClientAssertionExpiresAt = 0 }},
		{"empty_proof_segment", func(p *authhelper.TokenProofs) { p.Proof = "e30..e30" }},
		{"missing_proof_expiry", func(p *authhelper.TokenProofs) { p.ExpiresAt = 0 }},
		{"wrong_client", func(p *authhelper.TokenProofs) { p.Binding.ClientID = "other" }},
		{"invalid_header", func(p *authhelper.TokenProofs) { p.Proof = "YQ.e30.e30" }},
		{"wrong_thumbprint", func(p *authhelper.TokenProofs) { p.Binding.JKT = "other" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			bad := pair
			tc.change(&bad)
			var calls atomic.Int32
			client := authhelperstub.Listen(t, func(w http.ResponseWriter, req authhelperstub.Request) {
				if req.Operation == "heartbeat" {
					authhelperstub.Result(w, req.ID, map[string]string{"status": "running"})
					return
				}
				calls.Add(1)
				authhelperstub.Result(w, req.ID, bad)
			})
			got, err := client.CreateClientAssertionAndDPoP(context.Background(), authhelper.TokenRequest{
				Identity: id, HTM: "POST", HTU: "https://example.org/token", TokenOperation: "acquire",
			})
			require.Nil(t, got)
			require.ErrorIs(t, err, authhelper.ErrProtocol)
			require.NotErrorIs(t, err, authhelper.ErrEndpointUnavailable)
			require.EqualValues(t, 2, calls.Load())
		})
	}
}

func TestHelperValidatesInputsBeforeIPC(t *testing.T) {
	client := authhelper.IPCClient{}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	id := authhelper.Identity{ClientID: "app", CredentialType: "uat"}
	for _, req := range []authhelper.TokenRequest{
		{HTM: "POST", HTU: "https://example.org", TokenOperation: "acquire"},
		{Identity: id, HTU: "https://example.org", TokenOperation: "acquire"},
		{Identity: id, HTM: "POST", HTU: "http://example.org", TokenOperation: "acquire"},
		{Identity: authhelper.Identity{ClientID: "app", CredentialType: "tat"}, HTM: "POST", HTU: "https://example.org", TokenOperation: "refresh"},
	} {
		got, err := client.CreateClientAssertionAndDPoP(ctx, req)
		require.Nil(t, got)
		require.Error(t, err)
		require.NotErrorIs(t, err, context.Canceled)
	}
	_, err := client.CreateDPoPProof(context.Background(), authhelper.ResourceRequest{Identity: id, HTM: "GET", HTU: "https://example.org"})
	require.ErrorContains(t, err, "access token")
}

func TestHelperUnavailableIsNotCallerCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	client := authhelper.IPCClient{Endpoint: filepath.Join(t.TempDir(), "absent")}
	if runtime.GOOS == "windows" {
		require.ErrorIs(t, client.Heartbeat(ctx), context.Canceled)
		return
	}
	err := client.Heartbeat(context.Background())
	require.ErrorIs(t, err, authhelper.ErrEndpointUnavailable)
	problem, ok := errs.ProblemOf(err)
	require.True(t, ok)
	require.Equal(t, errs.SubtypeDPoPProofFailed, problem.Subtype)
	require.NotEmpty(t, problem.Hint)
	err = client.Heartbeat(ctx)
	require.ErrorIs(t, err, context.Canceled)
	require.NotErrorIs(t, err, authhelper.ErrEndpointUnavailable)
}

func TestHelperDeadlineAfterHeartbeatCannotAuthorizeFallback(t *testing.T) {
	var proofs atomic.Int32
	release := make(chan struct{})
	defer close(release)
	client := authhelperstub.Listen(t, func(w http.ResponseWriter, req authhelperstub.Request) {
		if req.Operation == "heartbeat" {
			authhelperstub.Result(w, req.ID, map[string]string{"status": "running"})
			return
		}
		proofs.Add(1)
		<-release
	})
	client.RequestTimeout = time.Second
	_, err := client.CreateDPoPProof(context.Background(), authhelper.ResourceRequest{
		Identity: authhelper.Identity{ClientID: "app", CredentialType: "uat"}, HTM: "GET", HTU: "https://example.org", AccessToken: "fixture",
	})
	err = authhelper.ProofError(errs.SubtypeDPoPProofFailed, err)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.ErrorIs(t, err, authhelper.ErrProofFailed)
	require.NotErrorIs(t, err, authhelper.ErrEndpointUnavailable)
	problem, ok := errs.ProblemOf(err)
	require.True(t, ok)
	require.Equal(t, errs.SubtypeDPoPProofFailed, problem.Subtype)
	require.NotEmpty(t, problem.Hint)
	require.EqualValues(t, 1, proofs.Load())
}
