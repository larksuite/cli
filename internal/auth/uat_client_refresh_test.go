// Copyright (c) 2026 Lark Technologies Pte. Ltd.
// SPDX-License-Identifier: MIT

package auth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptrace"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/larksuite/cli/errs"
	"github.com/larksuite/cli/internal/auth/jwt"
	"github.com/larksuite/cli/internal/core"
	"github.com/larksuite/cli/internal/dpop"
	"github.com/larksuite/cli/internal/keychain"
	"github.com/larksuite/cli/internal/keysigner"
	"github.com/larksuite/cli/internal/keysigner/authhelper"
	"github.com/larksuite/cli/internal/recovery"
	"github.com/larksuite/cli/internal/surface"
	"github.com/larksuite/cli/internal/testutil/authhelperstub"
	"github.com/larksuite/cli/internal/vfs"
)

type refreshHTTPTestStep struct {
	body        string
	err         error
	markWritten bool
	beforeReply func() error
	// readErr, when set, makes the response body return body and then readErr.
	readErr error
}

// partialErrBody returns its data and then fails, like a connection reset
// partway through a response.
type partialErrBody struct {
	data []byte
	err  error
}

func (b *partialErrBody) Read(p []byte) (int, error) {
	if len(b.data) > 0 {
		n := copy(p, b.data)
		b.data = b.data[n:]
		return n, nil
	}
	return 0, b.err
}

func (b *partialErrBody) Close() error {
	return nil
}

func TestRefreshRotatesAndRestoresHelperBinding(t *testing.T) {
	setupStoredTokenTest(t)
	ctx := context.Background()
	stored := newRefreshTestToken()
	require.NoError(t, SetStoredToken(stored))
	pairs := []authhelper.TokenProofs{
		authhelperstub.TokenProofs(t, stored.AppId, "first-kid"),
		authhelperstub.TokenProofs(t, stored.AppId, "second-kid"),
	}
	var issued atomic.Int32
	helper := authhelperstub.Listen(t, func(w http.ResponseWriter, req authhelperstub.Request) {
		switch req.Operation {
		case "heartbeat":
			authhelperstub.Result(w, req.ID, map[string]string{"status": "running"})
		case "create_asi_and_dpop":
			assert.Equal(t, "refresh", req.Params["token_operation"])
			assert.Equal(t, "uat", req.Params["credential_type"])
			index := int(issued.Add(1)) - 1
			if index >= len(pairs) {
				t.Error("unexpected extra refresh")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			authhelperstub.Result(w, req.ID, pairs[index])
		default:
			t.Errorf("unexpected operation %s", req.Operation)
			w.WriteHeader(http.StatusBadRequest)
		}
	})
	helper.RequestTimeout = 4 * time.Second
	opts := newRefreshTestOptions(stored)
	lookups := 0
	opts.QueryTerminalConfig = func(ctx context.Context, _ *http.Client, brand core.LarkBrand, ca ClientAuth) (TerminalPolicy, error) {
		lookups++
		_, bounded := ctx.Deadline()
		require.True(t, bounded)
		require.Equal(t, opts.Domain, brand)
		require.Equal(t, stored.AppId, ca.AppID)
		return NewTerminalPolicy(ProofProviderConfig{Name: dpop.AuthHelperProviderName, AuthHelper: helper}), nil
	}
	count := 0
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == dpop.HeartbeatPath {
			return refreshHTTPResponse(req, `{"code":0,"data":{"now":"`+strconv.FormatInt(time.Now().Unix(), 10)+`"}}`), nil
		}
		require.Equal(t, ResolveOAuthEndpoints(opts.Domain).Token, req.URL.String())
		require.Less(t, count, len(pairs))
		pair := pairs[count]
		var payload refreshRequest
		require.NoError(t, json.NewDecoder(req.Body).Decode(&payload))
		require.Equal(t, refreshRequest{ClientID: stored.AppId, GrantType: "refresh_token",
			RefreshToken: []string{stored.RefreshToken, "refresh-1"}[count], ClientAssertionType: jwt.ClientAssertionType, ClientAssertion: pair.ClientAssertionToken}, payload)
		require.Equal(t, pair.Proof, req.Header.Get(dpop.ProofHeader))
		count++
		n := strconv.Itoa(count)
		return refreshHTTPResponse(req, `{"access_token":"access-`+n+`","refresh_token":"refresh-`+n+`","token_type":"DPoP","expires_in":7200,"refresh_token_expires_in":86400}`), nil
	})}
	first, err := GetValidAccessToken(ctx, client, opts)
	require.NoError(t, err)
	require.Equal(t, pairs[0].Binding.KID, first.DPoP.KeyID)
	second, err := ReissueAccessToken(ctx, client, opts, first.AccessToken)
	require.NoError(t, err)
	require.Equal(t, pairs[1].Binding.KID, second.DPoP.KeyID)
	require.Equal(t, pairs[1].Binding.JKT, second.DPoP.JKT)
	current := mustGetStoredToken(t, stored.AppId, stored.UserOpenId)
	require.Equal(t, "refresh-2", current.RefreshToken)
	require.Equal(t, helper.Endpoint, current.AuthHelperEndpoint)
	require.EqualValues(t, 4000, current.AuthHelperRequestMs)
	require.Equal(t, dpop.AuthHelperProviderName, current.ClientAssertionProvider)
	restored, err := GetValidAccessToken(ctx, client, opts)
	require.NoError(t, err)
	require.Equal(t, second.AccessToken, restored.AccessToken)
	require.Equal(t, second.DPoP.KeyID, restored.DPoP.KeyID)
	require.Equal(t, second.DPoP.JKT, restored.DPoP.JKT)
	require.Equal(t, 2, lookups)
	require.Equal(t, 2, count)
	require.EqualValues(t, 2, issued.Load())
}

var invalidProofRefreshResponse = `{"code":` + strconv.Itoa(dpop.ClockSkewErrorCode) + `,"error":"` + dpop.InvalidProofOAuthError + `"}`

func newRefreshTestToken() *StoredUAToken {
	now := time.Now()
	return &StoredUAToken{
		AppId:            "cli_refresh_test",
		UserOpenId:       "ou_refresh_test",
		AccessToken:      "access-old",
		RefreshToken:     "refresh-old",
		ExpiresAt:        now.Add(-time.Minute).UnixMilli(),
		RefreshExpiresAt: now.Add(time.Hour).UnixMilli(),
		Scope:            "scope-old",
		GrantedAt:        now.Add(-24 * time.Hour).UnixMilli(),
	}
}

func newRefreshTestOptions(stored *StoredUAToken) UATCallOptions {
	return UATCallOptions{
		AppId:      stored.AppId,
		AppSecret:  "secret-test",
		UserOpenId: stored.UserOpenId,
		Domain:     core.BrandFeishu,
		ErrOut:     io.Discard,
	}
}

func refreshHTTPResponse(req *http.Request, body string) *http.Response {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    req,
	}
}

func scriptedRefreshClient(t *testing.T, steps []refreshHTTPTestStep, calls *atomic.Int32) *http.Client {
	t.Helper()
	return &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		index := int(calls.Add(1)) - 1
		if index >= len(steps) {
			t.Fatalf("unexpected refresh request %d; only %d step(s) configured", index+1, len(steps))
		}
		step := steps[index]
		if step.beforeReply != nil {
			if err := step.beforeReply(); err != nil {
				t.Fatalf("refresh step %d setup error: %v", index+1, err)
			}
		}
		if step.markWritten {
			// Simulate a request that reached the wire before failing.
			if trace := httptrace.ContextClientTrace(req.Context()); trace != nil && trace.WroteRequest != nil {
				trace.WroteRequest(httptrace.WroteRequestInfo{})
			}
		}
		if step.err != nil {
			return nil, step.err
		}
		resp := refreshHTTPResponse(req, step.body)
		if step.readErr != nil {
			resp.Body = &partialErrBody{data: []byte(step.body), err: step.readErr}
		}
		return resp, nil
	})}
}

func requireRefreshProblem(t *testing.T, err error, category errs.Category, subtype errs.Subtype, retryable bool) *errs.Problem {
	t.Helper()
	problem, ok := errs.ProblemOf(err)
	if !ok {
		t.Fatalf("error = %v (%T), want typed error", err, err)
	}
	if problem.Category != category || problem.Subtype != subtype || problem.Retryable != retryable {
		t.Fatalf("problem = (%q, %q, retryable=%v), want (%q, %q, retryable=%v)",
			problem.Category, problem.Subtype, problem.Retryable, category, subtype, retryable)
	}
	return problem
}

func TestDoRefreshToken_UncertainRequestThenSigningFailurePreservesToken(t *testing.T) {
	signer := newFakeAuthSigner(t)
	setupStoredTokenTest(t)
	stored := newRefreshTestToken()
	if err := SetStoredToken(stored); err != nil {
		t.Fatalf("SetStoredToken() error = %v", err)
	}
	opts := newRefreshTestOptions(stored)
	opts.AssertionProvider = &LocalAssertionProvider{Signer: signer, KeyLabel: "app-key"}
	signErr := errors.New("second assertion failed")

	var calls atomic.Int32
	client := scriptedRefreshClient(t, []refreshHTTPTestStep{{
		err: errors.New("connection lost after write"), markWritten: true,
		beforeReply: func() error {
			signer.signErr = signErr
			return nil
		},
	}}, &calls)
	refreshed, _, err := doRefreshToken(context.Background(), client, &opts, stored, false)
	if !errors.Is(err, signErr) || refreshed != nil || calls.Load() != 1 {
		t.Fatalf("doRefreshToken() = (%v, %v), HTTP calls=%d, want signing error after one request", refreshed, err, calls.Load())
	}
	if IsNeedUserAuthorizationError(err) {
		t.Fatalf("signing failure replaced with need-user-authorization: %v", err)
	}
	if got := mustGetStoredToken(t, stored.AppId, stored.UserOpenId); got == nil || got.RefreshToken != stored.RefreshToken {
		t.Fatalf("stored token = %#v, want original token preserved", got)
	}
}

func TestGetValidAccessTokenPrivateKeyJWTLocalKeyPairFinishesRefreshAfterCallerCancellation(t *testing.T) {
	signer := newFakeAuthSigner(t)
	setupStoredTokenTest(t)
	stored := newRefreshTestToken()
	opts := newRefreshTestOptions(stored)
	opts.AssertionProvider = &LocalAssertionProvider{Signer: signer, KeyLabel: "app-key"}
	if err := SetStoredToken(stored); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		cancel()
		if req.Context().Err() != nil {
			t.Fatal("caller cancellation interrupted token rotation")
		}
		return refreshHTTPResponse(req, `{"access_token":"access-new","refresh_token":"refresh-new","expires_in":120,"refresh_token_expires_in":600}`), nil
	})}
	token, err := GetValidAccessToken(ctx, client, opts)
	if err != nil || token == nil || token.AccessToken != "access-new" {
		t.Fatalf("refresh result = (%+v, %v)", token, err)
	}
	if got := mustGetStoredToken(t, stored.AppId, stored.UserOpenId); got == nil || got.RefreshToken != "refresh-new" {
		t.Fatalf("rotated token not stored: %#v", got)
	}
	if err := withTokenStorageLock(stored.AppId, stored.UserOpenId, func() error { return nil }); err != nil {
		t.Fatalf("lock not released: %v", err)
	}
}

func TestGetValidAccessTokenRetriesAndStoresSuccessfulRefresh(t *testing.T) {
	setupStoredTokenTest(t)
	stored := newRefreshTestToken()
	opts := newRefreshTestOptions(stored)
	var errOut bytes.Buffer
	opts.ErrOut = &errOut
	seedLegacyToken(t, stored)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var calls atomic.Int32
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		call := calls.Add(1)
		if req.Method != http.MethodPost || req.URL.String() != ResolveOAuthEndpoints(opts.Domain).Token {
			t.Fatalf("refresh request = %s %s, want documented token endpoint", req.Method, req.URL)
		}
		if req.Header.Get("Content-Type") != "application/json; charset=utf-8" {
			t.Fatalf("Content-Type = %q, want JSON", req.Header.Get("Content-Type"))
		}
		var payload refreshRequest
		if err := json.NewDecoder(req.Body).Decode(&payload); err != nil {
			t.Fatalf("decode refresh request: %v", err)
		}
		want := refreshRequest{
			GrantType:    "refresh_token",
			RefreshToken: stored.RefreshToken,
			ClientID:     opts.AppId,
			ClientSecret: opts.AppSecret,
		}
		if payload != want {
			t.Fatalf("refresh payload = %#v, want %#v", payload, want)
		}
		if call == 1 {
			return refreshHTTPResponse(req, `{"code":20050,"error_description":"retry"}`), nil
		}
		if deadline, ok := req.Context().Deadline(); !ok || time.Until(deadline) > uatRefreshTimeout {
			return nil, errors.New("refresh request has no independent timeout")
		}
		cancel()
		if err := req.Context().Err(); err != nil {
			return nil, err
		}
		// OAuth success is identified by access_token; code may be omitted.
		return refreshHTTPResponse(req,
			`{"access_token":"access-new","refresh_token":"refresh-new","expires_in":120,"refresh_token_expires_in":600,"status_message":"Some requested scopes were silently trimmed"}`), nil
	})}

	token, err := GetValidAccessToken(ctx, client, opts)
	if err != nil {
		t.Fatalf("GetValidAccessToken() error = %v", err)
	}
	if token == nil || token.AccessToken != "access-new" || calls.Load() != 2 {
		t.Fatalf("refresh result = (%+v, %d calls), want access-new after one retry", token, calls.Load())
	}
	current := requireMigratedToken(t, stored)
	if current == nil || current.RefreshToken != "refresh-new" || current.Scope != stored.Scope || current.GrantedAt != stored.GrantedAt {
		t.Fatalf("stored token = %#v, want refreshed generation with stable metadata", current)
	}
	if got := errOut.String(); !strings.Contains(got, "Some requested scopes were silently trimmed") {
		t.Fatalf("stderr = %q, want status_message", got)
	}
}

func TestGetValidAccessTokenPreservesCorruptStoredTokenError(t *testing.T) {
	setupStoredTokenTest(t)
	stored := newRefreshTestToken()
	if err := keychain.Set(
		keychain.LarkCliService,
		accountKey(stored.AppId, stored.UserOpenId),
		`{"accessToken":`,
	); err != nil {
		t.Fatalf("keychain.Set() error = %v", err)
	}

	token, err := GetValidAccessToken(context.Background(), http.DefaultClient, newRefreshTestOptions(stored))
	if token != nil {
		t.Fatalf("token = %+v, want nil", token)
	}
	problem, ok := errs.ProblemOf(err)
	if !ok || problem.Category != errs.CategoryInternal || problem.Subtype != errs.SubtypeStorage {
		t.Fatalf("error = %v (%T), want internal/storage", err, err)
	}
	if IsNeedUserAuthorizationError(err) {
		t.Fatalf("error = %v, must not be classified as token_missing", err)
	}
	if !errors.Is(err, ErrStoredTokenCorrupt) {
		t.Fatalf("error = %v, want corruption cause preserved", err)
	}
	if !strings.Contains(problem.Hint, "auth login") {
		t.Fatalf("hint = %q, want re-authorization guidance for a corrupt stored token", problem.Hint)
	}
}

func TestRefreshDPoPTokenRecoversClockAndKeepsBinding(t *testing.T) {
	setupStoredTokenTest(t)
	store, key := newAuthDPoPStore(t)
	if err := key.Save(context.Background()); err != nil {
		t.Fatal(err)
	}
	jkt, err := key.Thumbprint()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	stored := &StoredUAToken{
		AppId:                "cli-dpop-refresh",
		UserOpenId:           "ou-dpop-refresh",
		AccessToken:          "access-old",
		RefreshToken:         "refresh-old",
		ExpiresAt:            now.Add(-time.Minute).UnixMilli(),
		RefreshExpiresAt:     now.Add(time.Hour).UnixMilli(),
		TokenType:            StoredTokenTypeDPoP,
		DPoPKeyID:            key.ID(),
		DPoPJKT:              jkt,
		DPoPKeySecurityLevel: string(key.SecurityLevel()),
	}
	seedLegacyToken(t, stored)

	var heartbeatCalls, tokenCalls int
	var proofs []string
	serverTime := now.Add(2 * time.Minute).UTC()
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		requireMigratedToken(t, stored)
		switch req.URL.Path {
		case dpop.HeartbeatPath:
			heartbeatCalls++
			return refreshHTTPResponse(req, `{"code":0,"data":{"now":"`+
				strconv.FormatInt(serverTime.Unix(), 10)+`"}}`), nil
		case core.OAuthTokenV3Path:
			tokenCalls++
			proof := req.Header.Get(dpop.ProofHeader)
			if proof == "" {
				t.Fatal("DPoP refresh request omitted proof")
			}
			proofs = append(proofs, proof)
			response := refreshHTTPResponse(req, invalidProofRefreshResponse)
			response.Header.Set("Date", serverTime.Add(time.Minute).Format(http.TimeFormat))
			if tokenCalls == 2 {
				response = refreshHTTPResponse(req,
					`{"code":0,"access_token":"access-new","refresh_token":"refresh-new","token_type":"DPoP","expires_in":7200,"refresh_token_expires_in":86400}`)
			}
			return response, nil
		default:
			t.Fatalf("unexpected request path %q", req.URL.Path)
			return nil, nil
		}
	})}
	opts := newRefreshTestOptions(stored)
	opts.DPoPMode = core.DPoPModeRequired
	opts.DPoPKeyStore = store
	result, err := GetValidAccessToken(context.Background(), client, opts)
	if err != nil || result == nil || result.AccessToken != "access-new" || result.DPoP == nil {
		t.Fatalf("GetValidAccessToken() = (%+v, %v)", result, err)
	}
	if heartbeatCalls != 1 || tokenCalls != 2 || len(proofs) != 2 || proofs[0] == proofs[1] {
		t.Fatalf("requests = heartbeat:%d token:%d proofs:%d", heartbeatCalls, tokenCalls, len(proofs))
	}
	current := requireMigratedToken(t, stored)
	if current == nil || current.TokenType != StoredTokenTypeDPoP || current.DPoPKeyID != key.ID() ||
		current.DPoPJKT != jkt || current.RefreshToken != "refresh-new" || current.ClockSyncedAtMs == 0 {
		t.Fatalf("stored refreshed binding = %#v", current)
	}

	otherKey, err := store.Ensure(context.Background(), "other-user-key")
	if err != nil {
		t.Fatal(err)
	}
	expiresIn, refreshExpiresIn := int64(7200), int64(86400)
	if _, _, err := saveRefreshResponse(opts, current, refreshResponse{
		AccessToken:           "substituted",
		RefreshToken:          "substituted",
		TokenType:             StoredTokenTypeDPoP,
		ExpiresIn:             &expiresIn,
		RefreshTokenExpiresIn: &refreshExpiresIn,
	}, otherKey, "", false); err == nil {
		t.Fatal("refresh accepted a different DPoP key")
	}

	clientAuth := ClientAuth{AppID: opts.AppId, AppSecret: opts.AppSecret}
	for _, tc := range []struct {
		name          string
		body          string
		date          string
		key           *dpop.Key
		allowRecovery bool
		subtype       errs.Subtype
	}{
		{
			name:    "proof cannot yield bearer",
			body:    `{"code":0,"access_token":"access","token_type":"Bearer","expires_in":7200}`,
			key:     key,
			subtype: errs.SubtypeDPoPRequired,
		},
		{
			name:    "unbound request cannot accept DPoP",
			body:    `{"code":0,"access_token":"access","token_type":"DPoP","expires_in":7200}`,
			subtype: errs.SubtypeDPoPKeyMissing,
		},
		{
			name:    "second clock rejection is terminal",
			body:    invalidProofRefreshResponse,
			date:    serverTime.Format(http.TimeFormat),
			key:     key,
			subtype: errs.SubtypeDPoPTokenRejected,
		},
		{
			name:          "clock rejection requires valid server time",
			body:          invalidProofRefreshResponse,
			date:          "invalid",
			key:           key,
			allowRecovery: true,
			subtype:       errs.SubtypeDPoPClockSyncFailed,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				response := refreshHTTPResponse(req, tc.body)
				response.Header.Set("Date", tc.date)
				return response, nil
			})}
			result := refreshOnce(context.Background(), client, ResolveOAuthEndpoints(opts.Domain).Token,
				clientAuth, opts, current, tc.key, false, tc.allowRecovery)
			problem := requireRefreshProblem(t, result.err, errs.CategoryAuthentication, tc.subtype, false)
			if result.action != refreshStopAndPreserve || problem.Hint == "" {
				t.Fatalf("refresh result = %+v", result)
			}
			if tc.subtype == errs.SubtypeDPoPRequired {
				concealed := recovery.Render(result.err, surface.NewPlan(map[surface.CommandID]surface.CommandState{
					surface.CommandAuthLogin: surface.CommandConcealed,
				}))
				concealedProblem := requireRefreshProblem(t, concealed, errs.CategoryAuthentication, tc.subtype, false)
				if strings.Contains(concealedProblem.Hint, "auth login") || concealedProblem.Hint == "" {
					t.Fatalf("concealed hint = %q, want target-free recovery", concealedProblem.Hint)
				}
			}
		})
	}
}

func TestRefreshPrivateKeyJWTLocalKeyPairWithDPoPPreservesBinding(t *testing.T) {
	appSigner := newFakeAuthSigner(t)
	setupStoredTokenTest(t)
	store, key := newAuthDPoPStore(t)
	if err := key.Save(context.Background()); err != nil {
		t.Fatal(err)
	}
	jkt, err := key.Thumbprint()
	if err != nil {
		t.Fatal(err)
	}
	kid, err := keysigner.PublicKeyThumbprint(appSigner.key.Public())
	if err != nil {
		t.Fatal(err)
	}
	if kid == jkt {
		t.Fatal("keys are not independent")
	}
	stored := newRefreshTestToken()
	stored.TokenType, stored.DPoPKeyID, stored.DPoPJKT, stored.DPoPKeySecurityLevel = StoredTokenTypeDPoP, key.ID(), jkt, string(key.SecurityLevel())
	if err := SetStoredToken(stored); err != nil {
		t.Fatal(err)
	}
	opts := newRefreshTestOptions(stored)
	opts.AssertionProvider = &LocalAssertionProvider{Signer: appSigner, KeyLabel: "app-key"}
	opts.DPoPMode, opts.DPoPKeyStore = core.DPoPModeRequired, store
	seen, calls := map[string]bool{}, 0
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == dpop.HeartbeatPath {
			return refreshHTTPResponse(req, `{"code":0,"data":{"now":"`+strconv.FormatInt(time.Now().Unix(), 10)+`"}}`), nil
		}
		calls++
		var payload map[string]string
		if err := json.NewDecoder(req.Body).Decode(&payload); err != nil {
			t.Fatal(err)
		}
		if _, ok := payload["client_secret"]; ok {
			t.Fatal("refresh sent client_secret")
		}
		proof := req.Header.Get(dpop.ProofHeader)
		if proof == "" {
			t.Fatal("refresh lost DPoP proof")
		}
		checkPrivateKeyJWTLocalKeyPairRequest(t, payload["client_assertion"], proof, opts.AppId, kid, seen)
		if calls == 1 {
			return refreshHTTPResponse(req, `{"code":20050,"error_description":"retry"}`), nil
		}
		return refreshHTTPResponse(req, `{"access_token":"access-new","refresh_token":"refresh-new","token_type":"DPoP","expires_in":7200,"refresh_token_expires_in":86400}`), nil
	})}
	result, err := GetValidAccessToken(context.Background(), client, opts)
	if err != nil || result == nil || result.DPoP == nil || calls != 2 {
		t.Fatalf("refresh = (%+v, %v), calls=%d", result, err, calls)
	}
	current := mustGetStoredToken(t, stored.AppId, stored.UserOpenId)
	if current == nil || current.DPoPKeyID != key.ID() || current.DPoPJKT != jkt || current.RefreshToken != "refresh-new" {
		t.Fatal("refresh lost binding or rotation")
	}
}

func TestRefreshFailureDeterminesStoredTokenDisposition(t *testing.T) {
	sentinel := errors.New("transport unavailable")
	sharedNetworkErr := errs.NewNetworkError(errs.SubtypeNetworkTransport,
		"shared transport failure").WithRetryable().WithCause(sentinel)
	dialErr := &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", syscall.EADDRNOTAVAIL)}
	readErr := &net.OpError{Op: "read", Net: "tcp", Err: os.NewSyscallError("read", syscall.ECONNRESET)}
	tests := []struct {
		name                     string
		steps                    []refreshHTTPTestStep
		wantCalls                int32
		wantPreserved            bool
		wantCategory             errs.Category
		wantSubtype              errs.Subtype
		wantRetryable            bool
		wantNeedAuth             bool
		wantCause                error
		wantInvalidResponseCause bool
	}{
		{
			name: "policy challenge stops and preserves",
			steps: []refreshHTTPTestStep{{
				body: `{"code":21000,"error_description":"challenge required","challenge_url":"https://example.test/challenge"}`,
			}},
			wantCalls:     1,
			wantPreserved: true,
			wantCategory:  errs.CategoryPolicy,
			wantSubtype:   errs.SubtypeChallengeRequired,
		},
		{
			name: "retryable server errors preserve after retry",
			steps: []refreshHTTPTestStep{
				{body: `{"code":20050,"error_description":"retry"}`},
				{body: `{"code":20050,"error_description":"retry"}`},
			},
			wantCalls:     2,
			wantPreserved: true,
			wantCategory:  errs.CategoryAuthentication,
			wantSubtype:   errs.SubtypeRefreshServerError,
			wantRetryable: true,
		},
		{
			name: "pre-write transport errors preserve after retry",
			steps: []refreshHTTPTestStep{
				{err: sharedNetworkErr},
				{err: sharedNetworkErr},
			},
			wantCalls:     2,
			wantPreserved: true,
			wantCategory:  errs.CategoryNetwork,
			wantSubtype:   errs.SubtypeNetworkTransport,
			wantRetryable: true,
			wantCause:     sharedNetworkErr,
		},
		{
			name: "post-write transport errors preserve after retry",
			steps: []refreshHTTPTestStep{
				{err: sharedNetworkErr, markWritten: true},
				{err: sharedNetworkErr, markWritten: true},
			},
			wantCalls:     2,
			wantPreserved: true,
			wantCategory:  errs.CategoryNetwork,
			wantSubtype:   errs.SubtypeNetworkTransport,
			wantRetryable: true,
			wantCause:     sharedNetworkErr,
		},
		{
			name: "raw dial errors preserve after retry",
			steps: []refreshHTTPTestStep{
				{err: dialErr, markWritten: true},
				{err: dialErr, markWritten: true},
			},
			wantCalls:     2,
			wantPreserved: true,
			wantCategory:  errs.CategoryNetwork,
			wantSubtype:   errs.SubtypeNetworkTransport,
			wantRetryable: true,
			wantCause:     syscall.EADDRNOTAVAIL,
		},
		{
			name: "deadline errors preserve after retry",
			steps: []refreshHTTPTestStep{
				{err: context.DeadlineExceeded, markWritten: true},
				{err: context.DeadlineExceeded, markWritten: true},
			},
			wantCalls:     2,
			wantPreserved: true,
			wantCategory:  errs.CategoryNetwork,
			wantSubtype:   errs.SubtypeNetworkTransport,
			wantRetryable: true,
			wantCause:     context.DeadlineExceeded,
		},
		{
			name: "unreadable response bodies preserve after retry",
			steps: []refreshHTTPTestStep{
				{body: `{"code":0,"access_token":"partial`, readErr: readErr},
				{body: `{"code":0,"access_token":"partial`, readErr: readErr},
			},
			wantCalls:     2,
			wantPreserved: true,
			wantCategory:  errs.CategoryNetwork,
			wantSubtype:   errs.SubtypeNetworkTransport,
			wantRetryable: true,
			wantCause:     readErr,
		},
		{
			name: "invalid responses preserve after retry",
			steps: []refreshHTTPTestStep{
				{body: `{`},
				{body: `{`},
			},
			wantCalls:                2,
			wantPreserved:            true,
			wantCategory:             errs.CategoryInternal,
			wantSubtype:              errs.SubtypeInvalidResponse,
			wantRetryable:            true,
			wantInvalidResponseCause: true,
		},
		{
			name:         "invalid refresh credential stops and clears",
			steps:        []refreshHTTPTestStep{{body: `{"code":20026,"error":"invalid_grant","error_description":"invalid"}`}},
			wantCalls:    1,
			wantCategory: errs.CategoryAuthentication,
			wantSubtype:  errs.SubtypeRefreshTokenInvalid,
		},
		{
			name:         "expired refresh credential stops and clears",
			steps:        []refreshHTTPTestStep{{body: `{"code":20037,"error_description":"expired"}`}},
			wantCalls:    1,
			wantCategory: errs.CategoryAuthentication,
			wantSubtype:  errs.SubtypeRefreshTokenExpired,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setupStoredTokenTest(t)
			stored := newRefreshTestToken()
			if err := SetStoredToken(stored); err != nil {
				t.Fatalf("SetStoredToken() error = %v", err)
			}
			var calls atomic.Int32
			token, err := GetValidAccessToken(
				context.Background(),
				scriptedRefreshClient(t, tt.steps, &calls),
				newRefreshTestOptions(stored),
			)
			if token != nil {
				t.Fatalf("token = %+v, want nil on refresh failure", token)
			}
			problem := requireRefreshProblem(t, err, tt.wantCategory, tt.wantSubtype, tt.wantRetryable)
			if tt.wantNeedAuth {
				if !IsNeedUserAuthorizationError(err) {
					t.Fatalf("error = %v, want need-user-authorization sentinel", err)
				}
				const wantHint = "refresh state is unrecoverable because the stored token was cleared; run `lark-cli auth login` to re-authorize"
				if problem.Hint != wantHint {
					t.Fatalf("hint = %q, want %q", problem.Hint, wantHint)
				}
			}
			if tt.wantCause != nil && !errors.Is(err, tt.wantCause) {
				t.Fatalf("error = %v, want cause %v", err, tt.wantCause)
			}
			if tt.wantInvalidResponseCause {
				var cause *errs.InternalError
				if !errors.As(err, &cause) || cause.Subtype != errs.SubtypeInvalidResponse {
					t.Fatalf("error = %v, want invalid-response cause", err)
				}
			}
			if calls.Load() != tt.wantCalls {
				t.Fatalf("request count = %d, want %d", calls.Load(), tt.wantCalls)
			}
			current := mustGetStoredToken(t, stored.AppId, stored.UserOpenId)
			if tt.wantPreserved {
				if current == nil || current.RefreshToken != stored.RefreshToken {
					t.Fatalf("stored token = %#v, want original generation preserved", current)
				}
			} else if current != nil {
				t.Fatalf("stored token = %#v, want cleared", current)
			}
		})
	}
	if !sharedNetworkErr.Retryable {
		t.Fatal("shared network error was mutated")
	}
}

func TestRefreshDoesNotOverwriteNewerGeneration(t *testing.T) {
	tests := []struct {
		name       string
		body       string
		deleteNext bool
	}{
		{
			name: "success cannot overwrite a new login",
			body: `{"code":0,"access_token":"refresh-result","refresh_token":"refresh-result","expires_in":120,"refresh_token_expires_in":600}`,
		},
		{
			name: "terminal failure cannot clear a new login",
			body: `{"code":20037,"error_description":"expired"}`,
		},
		{
			name:       "success cannot resurrect a logged-out generation",
			body:       `{"code":0,"access_token":"refresh-result","refresh_token":"refresh-result","expires_in":120,"refresh_token_expires_in":600}`,
			deleteNext: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setupStoredTokenTest(t)
			stored := newRefreshTestToken()
			if err := SetStoredToken(stored); err != nil {
				t.Fatalf("SetStoredToken() error = %v", err)
			}
			newGeneration := *stored
			newGeneration.AccessToken = "access-login-new"
			newGeneration.RefreshToken = "refresh-login-new"
			newGeneration.ExpiresAt = time.Now().Add(time.Hour).UnixMilli()
			newGeneration.RefreshExpiresAt = time.Now().Add(24 * time.Hour).UnixMilli()
			var calls atomic.Int32
			client := scriptedRefreshClient(t, []refreshHTTPTestStep{{
				body: tt.body,
				beforeReply: func() error {
					if tt.deleteNext {
						// Simulate another process deleting the Bearer entry during refresh.
						return keychain.Remove(keychain.LarkCliService, accountKeyV2(stored.AppId, stored.UserOpenId))
					}
					return writeStoredToken(stored.AppId, stored.UserOpenId, &newGeneration)
				},
			}}, &calls)

			token, err := GetValidAccessToken(context.Background(), client, newRefreshTestOptions(stored))
			current := mustGetStoredToken(t, stored.AppId, stored.UserOpenId)
			if tt.deleteNext {
				if !IsNeedUserAuthorizationError(err) || token != nil || current != nil {
					t.Fatalf("logout result = (token=%+v, err=%v, stored=%#v), want deleted generation", token, err, current)
				}
				return
			}
			if err != nil || token == nil || token.AccessToken != newGeneration.AccessToken {
				t.Fatalf("refresh result = (token=%+v, err=%v), want newer login generation", token, err)
			}
			if current == nil || current.RefreshToken != newGeneration.RefreshToken {
				t.Fatalf("stored token = %#v, want newer login generation preserved", current)
			}
		})
	}
}

func TestConcurrentRefreshesAreCoalesced(t *testing.T) {
	setupStoredTokenTest(t)
	stored := newRefreshTestToken()
	if err := SetStoredToken(stored); err != nil {
		t.Fatalf("SetStoredToken() error = %v", err)
	}

	var calls atomic.Int32
	requestStarted := make(chan struct{})
	releaseRequest := make(chan struct{})
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if calls.Add(1) == 1 {
			close(requestStarted)
			<-releaseRequest
		}
		return refreshHTTPResponse(req,
			`{"code":0,"access_token":"access-new","refresh_token":"refresh-new","expires_in":7200,"refresh_token_expires_in":86400}`), nil
	})}

	const callers = 6
	type result struct {
		token *AccessTokenResult
		err   error
	}
	start := make(chan struct{})
	results := make(chan result, callers)
	var ready sync.WaitGroup
	ready.Add(callers)
	for range callers {
		go func() {
			ready.Done()
			<-start
			token, err := GetValidAccessToken(context.Background(), client, newRefreshTestOptions(stored))
			results <- result{token: token, err: err}
		}()
	}
	ready.Wait()
	close(start)
	select {
	case <-requestStarted:
		close(releaseRequest)
	case <-time.After(2 * time.Second):
		close(releaseRequest)
		t.Fatal("refresh request did not start")
	}

	for range callers {
		result := <-results
		if result.err != nil || result.token == nil || result.token.AccessToken != "access-new" {
			t.Fatalf("concurrent refresh = (token=%+v, err=%v), want shared refreshed token", result.token, result.err)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("refresh request count = %d, want 1", calls.Load())
	}
}

func TestRefreshStopsBeforeRequestWhenStorageProbeFails(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("vfs failure injection does not reach the Windows registry token store")
	}
	setupStoredTokenTest(t)
	stored := newRefreshTestToken()
	if err := SetStoredToken(stored); err != nil {
		t.Fatalf("SetStoredToken() error = %v", err)
	}
	sentinel := errors.New("token storage is read-only")
	useAuthFSStub(t, authFSStub{
		writeFile: func(path string, data []byte, perm fs.FileMode) error {
			if strings.Contains(filepath.Base(path), "refresh-storage-probe") {
				return sentinel
			}
			return vfs.OsFs{}.WriteFile(path, data, perm)
		},
	})
	var calls atomic.Int32
	client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		return nil, errors.New("unexpected refresh request")
	})}

	token, err := GetValidAccessToken(context.Background(), client, newRefreshTestOptions(stored))
	if token != nil || calls.Load() != 0 {
		t.Fatalf("refresh result = (token=%+v, %d calls), want failure before HTTP", token, calls.Load())
	}
	if _, ok := errs.ProblemOf(err); !ok || !errors.Is(err, sentinel) {
		t.Fatalf("error = %v (%T), want typed storage failure preserving cause", err, err)
	}
	current := mustGetStoredToken(t, stored.AppId, stored.UserOpenId)
	if current == nil || current.RefreshToken != stored.RefreshToken {
		t.Fatalf("stored token = %#v, want original token preserved", current)
	}
}

func TestExpiredRefreshTokenIsClearedWithoutRequest(t *testing.T) {
	setupStoredTokenTest(t)
	stored := newRefreshTestToken()
	stored.RefreshExpiresAt = time.Now().Add(-time.Minute).UnixMilli()
	if err := SetStoredToken(stored); err != nil {
		t.Fatalf("SetStoredToken() error = %v", err)
	}
	var calls atomic.Int32
	client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		return nil, errors.New("unexpected refresh request")
	})}

	token, err := GetValidAccessToken(context.Background(), client, newRefreshTestOptions(stored))
	if token != nil || !IsNeedUserAuthorizationError(err) {
		t.Fatalf("expired refresh result = (token=%+v, err=%v), want authorization required", token, err)
	}
	if calls.Load() != 0 || mustGetStoredToken(t, stored.AppId, stored.UserOpenId) != nil {
		t.Fatalf("expired refresh made %d request(s) or left token stored", calls.Load())
	}
}

func TestTokenWithoutRefreshTokenRemainsValidUntilAccessExpiry(t *testing.T) {
	setupStoredTokenTest(t)
	now := time.Now()
	expiresAt := now.Add(2 * time.Minute).UnixMilli()
	// 0 = never set; expiresAt = what the device flow stores when no
	// refresh_token is issued; +24h = an inconsistent future value.
	for _, refreshExpiresAt := range []int64{0, expiresAt, now.Add(24 * time.Hour).UnixMilli()} {
		stored := &StoredUAToken{
			AppId:            "cli_no_rt",
			UserOpenId:       "ou_no_rt",
			AccessToken:      "access-only",
			RefreshToken:     "",
			ExpiresAt:        expiresAt,
			RefreshExpiresAt: refreshExpiresAt,
			Scope:            "contact:user.base:readonly",
			GrantedAt:        now.Add(-118 * time.Minute).UnixMilli(),
		}
		if got := TokenStatus(stored); got != "valid" {
			t.Fatalf("TokenStatus(RefreshExpiresAt=%d) = %q, want valid", refreshExpiresAt, got)
		}
		if err := SetStoredToken(stored); err != nil {
			t.Fatalf("SetStoredToken() error = %v", err)
		}
		var calls atomic.Int32
		client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			calls.Add(1)
			return nil, errors.New("unexpected refresh request")
		})}

		result, err := GetValidAccessToken(context.Background(), client, newRefreshTestOptions(stored))
		if err != nil || result == nil || result.AccessToken != "access-only" {
			t.Fatalf("GetValidAccessToken() = (%+v, %v), want valid access-only token", result, err)
		}
		if calls.Load() != 0 {
			t.Fatalf("refresh request count = %d, want 0", calls.Load())
		}
		if current := mustGetStoredToken(t, stored.AppId, stored.UserOpenId); current == nil {
			t.Fatal("stored token was unexpectedly deleted before ExpiresAt")
		}
	}
}

func TestExpiredTokenWithoutRefreshTokenExplainsRefreshSettingAndClearsWithoutRequest(t *testing.T) {
	setupStoredTokenTest(t)
	now := time.Now()
	stored := &StoredUAToken{
		AppId:            "cli_refresh_test",
		UserOpenId:       "ou_refresh_test",
		AccessToken:      "access-expired",
		RefreshToken:     "",
		ExpiresAt:        now.Add(-time.Minute).UnixMilli(),
		RefreshExpiresAt: 0,
		Scope:            "contact:user.base:readonly",
		GrantedAt:        now.Add(-2 * time.Hour).UnixMilli(),
	}
	if got := TokenStatus(stored); got != "expired" {
		t.Fatalf("TokenStatus() = %q, want expired", got)
	}
	if err := SetStoredToken(stored); err != nil {
		t.Fatalf("SetStoredToken() error = %v", err)
	}
	var calls atomic.Int32
	client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		return nil, errors.New("unexpected refresh request")
	})}
	var errBuf bytes.Buffer
	opts := newRefreshTestOptions(stored)
	opts.ErrOut = &errBuf

	token, err := GetValidAccessToken(context.Background(), client, opts)
	if token != nil || !IsNeedUserAuthorizationError(err) {
		t.Fatalf("expired result = (token=%+v, err=%v), want authorization required", token, err)
	}
	if calls.Load() != 0 || mustGetStoredToken(t, stored.AppId, stored.UserOpenId) != nil {
		t.Fatalf("expired token made %d request(s) or left token stored", calls.Load())
	}
	if !strings.Contains(errBuf.String(), "access_token expired and no refresh_token available") {
		t.Fatalf("stderr = %q, want access_token expired without refresh_token log", errBuf.String())
	}

	problem := requireRefreshProblem(t, err, errs.CategoryAuthentication, errs.SubtypeTokenMissing, false)
	for _, want := range []string{
		"received no refresh_token",
		`"Refresh user_access_token"`,
		"publish a new app version",
		"/app/cli_refresh_test/safe",
		"lark-cli auth login",
	} {
		if !strings.Contains(problem.Hint, want) {
			t.Fatalf("problem.Hint = %q, want substring %q", problem.Hint, want)
		}
	}

	profiled := recovery.NewProjectorWithContext(nil, recovery.RenderContext{Profile: "team-beta"}).Render(err)
	profiledProblem := requireRefreshProblem(t, profiled, errs.CategoryAuthentication, errs.SubtypeTokenMissing, false)
	for _, want := range []string{
		`"Refresh user_access_token"`,
		"`lark-cli auth login --profile='team-beta' --recommend --no-wait --json`",
		"`lark-cli auth login --profile='team-beta' --device-code <device_code>`",
	} {
		if !strings.Contains(profiledProblem.Hint, want) {
			t.Fatalf("profile-rendered hint = %q, want substring %q", profiledProblem.Hint, want)
		}
	}

	plan := surface.NewPlan(map[surface.CommandID]surface.CommandState{
		surface.CommandAuthLogin: surface.CommandConcealed,
	})
	concealed := recovery.Render(err, plan)
	concealedProblem := requireRefreshProblem(t, concealed, errs.CategoryAuthentication, errs.SubtypeTokenMissing, false)
	if strings.Contains(concealedProblem.Hint, "auth login") {
		t.Fatalf("concealed hint = %q, must not mention auth login", concealedProblem.Hint)
	}
	for _, want := range []string{
		`"Refresh user_access_token"`,
		"/app/cli_refresh_test/safe",
		"supported authorization flow",
	} {
		if !strings.Contains(concealedProblem.Hint, want) {
			t.Fatalf("concealed hint = %q, want substring %q", concealedProblem.Hint, want)
		}
	}
}

func TestDPoPTokenWithoutRefreshTokenSynchronizesClockBeforeExpiryDecision(t *testing.T) {
	setupStoredTokenTest(t)
	store, key := newAuthDPoPStore(t)
	if err := key.Save(context.Background()); err != nil {
		t.Fatal(err)
	}
	jkt, err := key.Thumbprint()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	var heartbeatCalls atomic.Int32
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != dpop.HeartbeatPath {
			t.Fatalf("unexpected request path %q", req.URL.Path)
		}
		heartbeatCalls.Add(1)
		return refreshHTTPResponse(req, `{"code":0,"data":{"now":"`+strconv.FormatInt(now.Unix(), 10)+`"}}`), nil
	})}

	// 1. Stale positive clock offset makes the DPoP token look expired locally,
	//    but after clock sync it is still valid and returned without refresh.
	staleClockToken := &StoredUAToken{
		AppId:                "cli_dpop_no_rt",
		UserOpenId:           "ou_dpop_no_rt",
		AccessToken:          "access-dpop-valid",
		RefreshToken:         "",
		ExpiresAt:            now.Add(10 * time.Minute).UnixMilli(),
		RefreshExpiresAt:     0,
		TokenType:            StoredTokenTypeDPoP,
		DPoPKeyID:            key.ID(),
		DPoPJKT:              jkt,
		DPoPKeySecurityLevel: string(key.SecurityLevel()),
		ClockOffsetMs:        (30 * time.Minute).Milliseconds(),
		ClockSyncedAtMs:      now.Add(-time.Hour).UnixMilli(),
	}
	if err := SetStoredToken(staleClockToken); err != nil {
		t.Fatal(err)
	}
	var errBuf bytes.Buffer
	opts := newRefreshTestOptions(staleClockToken)
	opts.DPoPMode = core.DPoPModeRequired
	opts.DPoPKeyStore = store
	opts.ErrOut = &errBuf
	got, err := GetValidAccessToken(context.Background(), client, opts)
	if err != nil || got == nil || got.AccessToken != "access-dpop-valid" || heartbeatCalls.Load() != 1 {
		t.Fatalf("GetValidAccessToken(stale positive clock) = (%+v, %v, heartbeats=%d), want valid token after 1 sync", got, err, heartbeatCalls.Load())
	}

	// 2. Near-expiry DPoP token without refresh_token synchronizes its clock
	//    before returning; when still valid on server time, it returns the token
	//    without logging a false "already refreshed" message.
	nearExpiryValidToken := *staleClockToken
	nearExpiryValidToken.ExpiresAt = now.Add(2 * time.Minute).UnixMilli()
	nearExpiryValidToken.ClockOffsetMs = -(time.Minute).Milliseconds()
	if err := SetStoredToken(&nearExpiryValidToken); err != nil {
		t.Fatal(err)
	}
	errBuf.Reset()
	got, err = GetValidAccessToken(context.Background(), client, opts)
	if err != nil || got == nil || got.AccessToken != "access-dpop-valid" || heartbeatCalls.Load() != 2 {
		t.Fatalf("GetValidAccessToken(near-expiry valid) = (%+v, %v, heartbeats=%d), want valid token after sync", got, err, heartbeatCalls.Load())
	}
	if strings.Contains(errBuf.String(), "already refreshed") {
		t.Fatalf("stderr = %q, must not log false already-refreshed message", errBuf.String())
	}

	// 3. Stale negative clock offset (-2m) makes an already-expired token (-1m)
	//    appear locally valid within the 5-minute pre-expiry window; clock sync
	//    detects actual expiry, clears the token, and explains the refresh setting.
	negativeSkewExpiredToken := *staleClockToken
	negativeSkewExpiredToken.ExpiresAt = now.Add(-time.Minute).UnixMilli()
	negativeSkewExpiredToken.ClockOffsetMs = -(2 * time.Minute).Milliseconds()
	if err := SetStoredToken(&negativeSkewExpiredToken); err != nil {
		t.Fatal(err)
	}
	got, err = GetValidAccessToken(context.Background(), client, opts)
	if got != nil || !IsNeedUserAuthorizationError(err) || heartbeatCalls.Load() != 3 {
		t.Fatalf("GetValidAccessToken(negative skew expired) = (%+v, %v, heartbeats=%d), want authorization required after sync", got, err, heartbeatCalls.Load())
	}
	problem := requireRefreshProblem(t, err, errs.CategoryAuthentication, errs.SubtypeTokenMissing, false)
	if !strings.Contains(problem.Hint, `"Refresh user_access_token"`) || mustGetStoredToken(t, negativeSkewExpiredToken.AppId, negativeSkewExpiredToken.UserOpenId) != nil {
		t.Fatalf("expired DPoP hint = %q or token still stored", problem.Hint)
	}
}

func TestDPoPUATClockSyncTTL(t *testing.T) {
	setupStoredTokenTest(t)
	store, stored := newPersistedDPoPToken(t)
	now := time.Now()
	stored.ExpiresAt = now.Add(2 * time.Hour).UnixMilli()
	stored.ClockSyncedAtMs = now.Add(-uatClockSyncTTL).UnixMilli()
	seedLegacyToken(t, stored)
	opts := newRefreshTestOptions(stored)
	opts.DPoPKeyStore = store
	calls := 0
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		if req.URL.Path != dpop.HeartbeatPath {
			t.Fatalf("clock synchronization rotated token: %s", req.URL.Path)
		}
		return refreshHTTPResponse(req, `{"code":0,"data":{"now":"`+strconv.FormatInt(time.Now().Add(time.Minute).Unix(), 10)+`"}}`), nil
	})}
	for range 2 {
		result, err := GetValidAccessToken(context.Background(), client, opts)
		if err != nil || result == nil || result.DPoP == nil || result.AccessToken != stored.AccessToken {
			t.Fatalf("GetValidAccessToken() = (%+v, %v)", result, err)
		}
	}
	current := requireMigratedToken(t, stored)
	if calls != 1 || current.ClockSyncedAtMs < now.UnixMilli() || current.ClockOffsetMs < 58_000 || current.ClockOffsetMs > 61_000 {
		t.Fatalf("clock was not calibrated once and reused: calls=%d token=%+v", calls, current)
	}
	want := *stored
	want.ClockOffsetMs, want.ClockSyncedAtMs = current.ClockOffsetMs, current.ClockSyncedAtMs
	if !reflect.DeepEqual(current, &want) {
		t.Fatal("calibration changed credentials")
	}
}

func TestDPoPUATClockSyncFailuresPreserveCredentials(t *testing.T) {
	for _, scenario := range []string{"network", "expired RT", "cancel"} {
		t.Run(scenario, func(t *testing.T) {
			setupStoredTokenTest(t)
			store, stored := newPersistedDPoPToken(t)
			stored.ClockSyncedAtMs = time.Now().Add(-time.Hour).UnixMilli()
			if scenario == "expired RT" {
				stored.ClockOffsetMs = (24 * time.Hour).Milliseconds()
			}
			if err := SetStoredToken(stored); err != nil {
				t.Fatal(err)
			}
			opts := newRefreshTestOptions(stored)
			opts.DPoPKeyStore = store
			var warnings bytes.Buffer
			opts.ErrOut = &warnings
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var heartbeatCalls, refreshCalls int
			client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.URL.Path == core.OAuthTokenV3Path {
					refreshCalls++
					return refreshHTTPResponse(req, `{"access_token":"access-new","refresh_token":"refresh-new","token_type":"DPoP","expires_in":7200,"refresh_token_expires_in":86400}`), nil
				}
				heartbeatCalls++
				if deadline, ok := req.Context().Deadline(); !ok || time.Until(deadline) > 5*time.Second {
					t.Fatal("heartbeat must have a timeout of at most 5 seconds")
				}
				if scenario == "cancel" {
					cancel()
					<-req.Context().Done()
					return nil, req.Context().Err()
				}
				return nil, errors.New("injected failure")
			})}
			result, err := GetValidAccessToken(ctx, client, opts)
			current := mustGetStoredToken(t, stored.AppId, stored.UserOpenId)
			switch scenario {
			case "cancel":
				if result != nil || !errors.Is(err, ctx.Err()) {
					t.Fatalf("cancellation = (%+v, %v)", result, err)
				}
			case "expired RT":
				if err != nil || result == nil || result.AccessToken != "access-new" || current.RefreshToken != "refresh-new" || refreshCalls != 1 {
					t.Fatalf("stale clock prevented server refresh: %v", err)
				}
			default:
				if err != nil || result == nil || result.AccessToken != stored.AccessToken || warnings.Len() == 0 {
					t.Fatalf("best-effort calibration = (%+v, %v)", result, err)
				}
			}
			if heartbeatCalls != 1 || (scenario != "expired RT" && (refreshCalls != 0 || !reflect.DeepEqual(current, stored))) {
				t.Fatal("failed calibration changed credentials or retried")
			}
			if _, err := store.Load(context.Background(), stored.DPoPKeyID); err != nil {
				t.Fatalf("failed calibration removed key: %v", err)
			}
		})
	}
}

func TestRefreshOnceExpiredContextStopsAndPreserves(t *testing.T) {
	for _, tc := range []struct {
		name         string
		deadline     time.Duration
		wroteRequest bool
	}{
		// Context already expired before the request is sent.
		{name: "before write", deadline: -time.Second},
		// Request reaches the wire, then the refresh context expires.
		{name: "after write", deadline: 100 * time.Millisecond, wroteRequest: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupStoredTokenTest(t)
			stored := newRefreshTestToken()
			if err := SetStoredToken(stored); err != nil {
				t.Fatalf("SetStoredToken() error = %v", err)
			}
			opts := newRefreshTestOptions(stored)
			ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(tc.deadline))
			defer cancel()
			var calls atomic.Int32
			client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				calls.Add(1)
				if tc.wroteRequest {
					trace := httptrace.ContextClientTrace(req.Context())
					if trace == nil || trace.WroteRequest == nil {
						t.Fatal("refresh request has no WroteRequest trace")
					}
					trace.WroteRequest(httptrace.WroteRequestInfo{})
				}
				<-req.Context().Done()
				return nil, req.Context().Err()
			})}

			result := refreshOnce(ctx, client, ResolveOAuthEndpoints(opts.Domain).Token,
				ClientAuth{AppID: opts.AppId, AppSecret: opts.AppSecret}, opts, stored, nil, false, true)
			if result.action != refreshStopAndPreserve {
				t.Fatalf("action = %d, want refreshStopAndPreserve", result.action)
			}
			if !errors.Is(result.err, context.DeadlineExceeded) {
				t.Fatalf("error = %v, want context.DeadlineExceeded", result.err)
			}
			if tc.wroteRequest && calls.Load() != 1 {
				t.Fatalf("HTTP calls = %d, want 1", calls.Load())
			}
			if calls.Load() > 1 {
				t.Fatalf("HTTP calls = %d, want at most 1", calls.Load())
			}
			if got := mustGetStoredToken(t, stored.AppId, stored.UserOpenId); got == nil || got.RefreshToken != stored.RefreshToken {
				t.Fatalf("stored token = %#v, want original token preserved", got)
			}
		})
	}
}
