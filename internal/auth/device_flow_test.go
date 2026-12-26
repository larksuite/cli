// Copyright (c) 2026 Lark Technologies Pte. Ltd.
// SPDX-License-Identifier: MIT

package auth

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/larksuite/cli/errs"
	"github.com/larksuite/cli/internal/auth/jwt"
	"github.com/larksuite/cli/internal/core"
	"github.com/larksuite/cli/internal/dpop"
	"github.com/larksuite/cli/internal/httpmock"
	"github.com/larksuite/cli/internal/keychain"
	"github.com/larksuite/cli/internal/keysigner"
	"github.com/larksuite/cli/internal/testutil/authhelperstub"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return fn(req)
}

func TestHelperDeviceLoginKeepsProviderAcrossAuthorizationAndPoll(t *testing.T) {
	const appID = "device-flow-test"
	endpoints := ResolveOAuthEndpoints(core.BrandLark)
	authorization := authhelperstub.TokenProofs(t, appID, "authorization-key")
	grant := authhelperstub.TokenProofs(t, appID, "token-key")
	helper := authhelperstub.Listen(t, func(w http.ResponseWriter, req authhelperstub.Request) {
		if req.Operation == "heartbeat" {
			authhelperstub.Result(w, req.ID, map[string]string{"status": "running"})
			return
		}
		assert.Equal(t, "create_asi_and_dpop", req.Operation)
		assert.Equal(t, "acquire", req.Params["token_operation"])
		assert.Equal(t, "uat", req.Params["credential_type"])
		switch req.Params["htu"] {
		case endpoints.DeviceAuthorization:
			authhelperstub.Result(w, req.ID, authorization)
		case endpoints.Token:
			authhelperstub.Result(w, req.ID, grant)
		default:
			t.Errorf("unexpected proof target: %s", req.Params["htu"])
			w.WriteHeader(http.StatusBadRequest)
		}
	})
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == dpop.HeartbeatPath {
			return jsonResponse(fmt.Sprintf(`{"data":{"now":"%d"}}`, time.Now().Unix())), nil
		}
		require.NoError(t, req.ParseForm())
		require.Empty(t, req.Header.Get("Authorization"))
		require.False(t, req.PostForm.Has("client_secret"))
		require.Equal(t, appID, req.PostForm.Get("client_id"))
		require.Equal(t, jwt.ClientAssertionType, req.PostForm.Get("client_assertion_type"))
		switch req.URL.String() {
		case endpoints.DeviceAuthorization:
			require.Equal(t, authorization.ClientAssertionToken, req.PostForm.Get("client_assertion"))
			require.Equal(t, "test-scope offline_access", req.PostForm.Get("scope"))
			return jsonResponse(`{"device_code":"issued","expires_in":120,"interval":1}`), nil
		case endpoints.Token:
			require.Equal(t, grant.ClientAssertionToken, req.PostForm.Get("client_assertion"))
			require.Equal(t, "issued", req.PostForm.Get("device_code"))
			require.Equal(t, grant.Proof, req.Header.Get(dpop.ProofHeader))
			return jsonResponse(`{"access_token":"issued-token","token_type":"DPoP","expires_in":3600}`), nil
		default:
			return nil, fmt.Errorf("unexpected HTTP request: %s", req.URL)
		}
	})}
	flow := DeviceFlow{ClientAuth: ClientAuth{AppID: appID, AppSecret: "unused"}, Brand: core.BrandLark, HTTPClient: client,
		DPoPMode: core.DPoPModeDisabled, Policy: NewTerminalPolicy(ProofProviderConfig{Name: dpop.AuthHelperProviderName, AuthHelper: helper})}
	ctx := context.Background()
	device, err := flow.Authorize(ctx, "test-scope")
	require.NoError(t, err)
	require.Equal(t, helper.Endpoint, device.AuthHelperEndpoint)
	require.Equal(t, dpop.AuthHelperProviderName, device.ProofProvider)
	result, err := flow.PollToken(ctx, *device)
	require.NoError(t, err)
	require.True(t, result.OK, "%+v", result)
	require.Equal(t, "issued-token", result.Token.DPoP.Token)
	require.Equal(t, grant.Binding.KID, result.Token.DPoP.KeyID)
	require.Equal(t, dpop.AuthHelperProviderName, result.Token.ClientAssertionProvider)
}

// TestResolveOAuthEndpoints_Feishu validates endpoints for the Feishu brand.
func TestResolveOAuthEndpoints_Feishu(t *testing.T) {
	ep := ResolveOAuthEndpoints(core.BrandFeishu)
	if ep.DeviceAuthorization != "https://accounts.feishu.cn/oauth/v1/device_authorization" {
		t.Errorf("DeviceAuthorization = %q", ep.DeviceAuthorization)
	}
	if ep.Revoke != "https://accounts.feishu.cn/oauth/v1/revoke" {
		t.Errorf("Revoke = %q", ep.Revoke)
	}
	if ep.Token != "https://accounts.feishu.cn/oauth/v3/token" {
		t.Errorf("Token = %q", ep.Token)
	}
}

// TestResolveOAuthEndpoints_Lark validates endpoints for the Lark brand.
func TestResolveOAuthEndpoints_Lark(t *testing.T) {
	ep := ResolveOAuthEndpoints(core.BrandLark)
	if ep.DeviceAuthorization != "https://accounts.larksuite.com/oauth/v1/device_authorization" {
		t.Errorf("DeviceAuthorization = %q", ep.DeviceAuthorization)
	}
	if ep.Revoke != "https://accounts.larksuite.com/oauth/v1/revoke" {
		t.Errorf("Revoke = %q", ep.Revoke)
	}
	if ep.Token != "https://accounts.larksuite.com/oauth/v3/token" {
		t.Errorf("Token = %q", ep.Token)
	}
}

// TestRequestDeviceAuthorization_LogsResponse checks if API responses are logged correctly.
func TestRequestDeviceAuthorization_LogsResponse(t *testing.T) {
	reg := &httpmock.Registry{}
	t.Cleanup(func() { reg.Verify(t) })

	reg.Register(&httpmock.Stub{
		Method: "POST",
		URL:    PathDeviceAuthorization,
		Body: map[string]interface{}{
			"device_code":               "device-code",
			"user_code":                 "user-code",
			"verification_uri":          "https://example.com/verify",
			"verification_uri_complete": "https://example.com/verify?code=123",
			"expires_in":                240,
			"interval":                  5,
		},
		Headers: http.Header{
			"Content-Type": []string{"application/json"},
			"X-Tt-Logid":   []string{"device-log-id"},
		},
	})

	var buf bytes.Buffer
	restore := keychain.SetAuthLogHooksForTest(log.New(&buf, "", 0), func() time.Time {
		return time.Date(2026, 4, 2, 3, 4, 5, 0, time.UTC)
	}, func() []string {
		return []string{"lark-cli", "auth", "login", "--device-code", "device-code-secret", "--app-secret=top-secret"}
	})
	t.Cleanup(restore)

	flow := DeviceFlow{
		HTTPClient: httpmock.NewClient(reg),
		ClientAuth: ClientAuth{AppID: "cli_a", AppSecret: "secret_b"},
		Brand:      core.BrandFeishu,
	}
	_, err := flow.Authorize(context.Background(), "")
	if err != nil {
		t.Fatalf("Authorize() error: %v", err)
	}

	got := buf.String()
	if !strings.Contains(got, "time=2026-04-02T03:04:05Z") {
		t.Fatalf("expected time in log, got %q", got)
	}
	if !strings.Contains(got, "path=missing") {
		t.Fatalf("expected path in log, got %q", got)
	}
	if !strings.Contains(got, "status=200") {
		t.Fatalf("expected status=200 in log, got %q", got)
	}
	if !strings.Contains(got, "x-tt-logid=device-log-id") {
		t.Fatalf("expected x-tt-logid in log, got %q", got)
	}
	if !strings.Contains(got, "cmdline=lark-cli auth login ...") {
		t.Fatalf("expected cmdline in log, got %q", got)
	}
}

func TestDeviceAuthorizationClientAuthentication(t *testing.T) {
	for _, ca := range []ClientAuth{
		{AppID: "cli_a", AppSecret: "secret"},
		{AppID: "cli_a", AppSecret: "must-not-send", AssertionProvider: &LocalAssertionProvider{Signer: newFakeAuthSigner(t), KeyLabel: "key"}},
	} {
		client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if err := req.ParseForm(); err != nil {
				t.Fatal(err)
			}
			if ca.AssertionProvider == nil {
				id, secret, ok := req.BasicAuth()
				if !ok || id != ca.AppID || secret != ca.AppSecret || req.PostForm.Has("client_assertion") {
					t.Fatal("expected Basic authentication")
				}
			} else if req.Header.Get("Authorization") != "" || req.PostForm.Has("client_secret") ||
				req.PostForm.Get("client_assertion") == "" || req.PostForm.Get("client_assertion_type") != jwt.ClientAssertionType {
				t.Fatal("expected assertion-only authentication")
			}
			return jsonResponse(`{"device_code":"dc","user_code":"uc","verification_uri":"https://example.com","expires_in":60,"interval":1}`), nil
		})}
		flow := DeviceFlow{
			HTTPClient: client,
			ClientAuth: ca,
			Brand:      core.BrandFeishu,
		}
		if _, err := flow.Authorize(context.Background(), ""); err != nil {
			t.Fatal(err)
		}
	}
}

func TestFormatAuthCmdline_TruncatesExtraArgs(t *testing.T) {
	got := keychain.FormatAuthCmdline([]string{
		"lark-cli",
		"auth",
		"login",
		"--device-code", "device-code-secret",
		"--app-secret=top-secret",
		"--scope", "contact:read",
	})

	want := "lark-cli auth login ..."
	if got != want {
		t.Fatalf("formatAuthCmdline() = %q, want %q", got, want)
	}
}

// TestLogAuthResponse_IgnoresTypedNilHTTPResponse tests that a typed nil HTTP response is ignored gracefully.
func TestLogAuthResponse_IgnoresTypedNilHTTPResponse(t *testing.T) {
	var buf bytes.Buffer
	restore := keychain.SetAuthLogHooksForTest(log.New(&buf, "", 0), nil, nil)
	t.Cleanup(restore)

	var resp *http.Response
	logHTTPResponse(resp)

	if got := buf.String(); got != "" {
		t.Fatalf("expected no log output, got %q", got)
	}
}

// TestLogAuthResponse_HandlesNilSDKResponse verifies that a nil SDK response is handled without panicking.
func TestLogAuthResponse_HandlesNilSDKResponse(t *testing.T) {
	var buf bytes.Buffer
	restore := keychain.SetAuthLogHooksForTest(log.New(&buf, "", 0), func() time.Time {
		return time.Date(2026, 4, 2, 3, 4, 5, 0, time.UTC)
	}, func() []string {
		return []string{"lark-cli", "auth", "status", "--verify"}
	})
	t.Cleanup(restore)

	logSDKResponse(PathUserInfoV1, nil)

	got := buf.String()
	if !strings.Contains(got, "path="+PathUserInfoV1) {
		t.Fatalf("expected sdk path in log, got %q", got)
	}
	if !strings.Contains(got, "status=0") {
		t.Fatalf("expected zero status in log, got %q", got)
	}
}

func TestLogAuthError_RecordsStructuredEntry(t *testing.T) {
	var buf bytes.Buffer
	restore := keychain.SetAuthLogHooksForTest(log.New(&buf, "", 0), func() time.Time {
		return time.Date(2026, 4, 2, 3, 4, 5, 0, time.UTC)
	}, func() []string {
		return []string{"lark-cli", "auth", "login", "--device-code", "secret"}
	})
	t.Cleanup(restore)

	keychain.LogAuthError("keychain", "Set", fmt.Errorf("keychain Set error: %w", http.ErrUseLastResponse))

	got := buf.String()
	if !strings.Contains(got, "auth-error") {
		t.Fatalf("expected auth-error log entry, got %q", got)
	}
	if !strings.Contains(got, "component=keychain") {
		t.Fatalf("expected component in log, got %q", got)
	}
	if !strings.Contains(got, "op=Set") {
		t.Fatalf("expected op in log, got %q", got)
	}
	if !strings.Contains(got, "error=\"keychain Set error: net/http: use last response\"") {
		t.Fatalf("expected quoted error in log, got %q", got)
	}
	if !strings.Contains(got, "cmdline=lark-cli auth login ...") {
		t.Fatalf("expected truncated cmdline in log, got %q", got)
	}
}

func TestPollDeviceToken_DefaultsZeroIntervalToFiveSeconds(t *testing.T) {
	t.Parallel()

	var requests atomic.Int32
	client := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			requests.Add(1)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       http.NoBody,
			}, nil
		}),
	}

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	t.Cleanup(cancel)

	flow := DeviceFlow{
		HTTPClient: client,
		ClientAuth: ClientAuth{AppID: "cli_a", AppSecret: "secret_b"},
		Brand:      core.BrandFeishu,
		DPoPMode:   core.DPoPModeDisabled,
	}
	result, err := flow.PollToken(ctx, DeviceAuthResponse{DeviceCode: "device-code", Interval: 0, ExpiresIn: 10})
	if err != nil {
		t.Fatalf("PollToken() error = %v", err)
	}
	if result == nil {
		t.Fatal("PollToken() returned nil result")
	}
	if result.Message != "Polling was cancelled" {
		t.Fatalf("PollToken() message = %q, want polling cancellation", result.Message)
	}
	if got := requests.Load(); got != 0 {
		t.Fatalf("PollToken() sent %d requests before context cancellation, want 0", got)
	}
}

func TestPollDeviceToken_PreservesStatusMessage(t *testing.T) {
	t.Parallel()

	const statusMessage = "[不可申请，勿重试] 企业管理员禁止申请的权限：mail:user_mailbox.message:send\n" +
		"[待审核，通过后用户需重新授权] 以下权限正在等待管理员审核：offline_access"
	client := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body: io.NopCloser(strings.NewReader(`{
					"code": 0,
					"access_token": "access-token",
					"expires_in": 7200,
					"scope": "approval:task:read",
					"status_message": "[不可申请，勿重试] 企业管理员禁止申请的权限：mail:user_mailbox.message:send\n[待审核，通过后用户需重新授权] 以下权限正在等待管理员审核：offline_access"
				}`)),
			}, nil
		}),
	}

	flow := DeviceFlow{
		HTTPClient: client,
		ClientAuth: ClientAuth{AppID: "cli_a", AppSecret: "secret_b"},
		Brand:      core.BrandFeishu,
		DPoPMode:   core.DPoPModeDisabled,
	}
	result, err := flow.PollToken(context.Background(), DeviceAuthResponse{DeviceCode: "device-code", Interval: 1, ExpiresIn: 3})
	if err != nil {
		t.Fatalf("PollToken() error = %v", err)
	}
	if result == nil || !result.OK || result.Token == nil {
		t.Fatalf("PollToken() = %#v, want successful token result", result)
	}
	if result.Token.StatusMessage != statusMessage {
		t.Fatalf("StatusMessage = %q, want %q", result.Token.StatusMessage, statusMessage)
	}
}

func TestPollDeviceToken_MissingStatusMessageIsEmpty(t *testing.T) {
	t.Parallel()

	client := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body: io.NopCloser(strings.NewReader(`{
					"code": 0,
					"access_token": "access-token",
					"expires_in": 7200,
					"scope": "approval:task:read"
				}`)),
			}, nil
		}),
	}

	flow := DeviceFlow{
		HTTPClient: client,
		ClientAuth: ClientAuth{AppID: "cli_a", AppSecret: "secret_b"},
		Brand:      core.BrandFeishu,
		DPoPMode:   core.DPoPModeDisabled,
	}
	result, err := flow.PollToken(context.Background(), DeviceAuthResponse{DeviceCode: "device-code", Interval: 1, ExpiresIn: 3})
	if err != nil {
		t.Fatalf("PollToken() error = %v", err)
	}
	if result == nil || !result.OK || result.Token == nil {
		t.Fatalf("PollToken() = %#v, want successful token result", result)
	}
	if result.Token.StatusMessage != "" {
		t.Fatalf("StatusMessage = %q, want empty string", result.Token.StatusMessage)
	}
}

func TestPollDeviceToken_ReturnsPolicyErrorWithoutRetry(t *testing.T) {
	var requests atomic.Int32
	client := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			requests.Add(1)
			return nil, errs.NewSecurityPolicyError(errs.SubtypeChallengeRequired, "challenge required").WithCode(21000)
		}),
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	t.Cleanup(cancel)

	flow := DeviceFlow{
		HTTPClient: client,
		ClientAuth: ClientAuth{AppID: "cli_a", AppSecret: "secret_b"},
		Brand:      core.BrandFeishu,
		DPoPMode:   core.DPoPModeDisabled,
	}
	result, err := flow.PollToken(ctx, DeviceAuthResponse{DeviceCode: "device-code", Interval: 1, ExpiresIn: 10})
	if result != nil {
		t.Fatalf("PollToken() result = %#v, want nil", result)
	}
	if !errs.IsSecurityPolicy(err) {
		t.Fatalf("PollToken() error = %T (%v), want security policy error", err, err)
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("PollToken() sent %d requests, want exactly 1", got)
	}
}

func TestPollDeviceTokenPolicyWithoutSigner(t *testing.T) {
	for _, mode := range []core.DPoPMode{"", core.DPoPModeDisabled, core.DPoPModePreferred, core.DPoPModeRequired} {
		t.Run(string(mode), func(t *testing.T) {
			t.Parallel()
			requests := 0
			client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				requests++
				if req.URL.Path != core.OAuthTokenV3Path || req.Header.Get(dpop.ProofHeader) != "" {
					t.Fatal("expected a Bearer token request without a proof")
				}
				return refreshHTTPResponse(req, `{"access_token":"synthetic-token","token_type":"Bearer"}`), nil
			})}
			flow := DeviceFlow{
				HTTPClient: client,
				ClientAuth: ClientAuth{AppID: "cli_test", AppSecret: "synthetic-secret"},
				Brand:      core.BrandFeishu,
				keyStore:   &dpop.KeyStore{},
				DPoPMode:   mode,
			}
			result, err := flow.PollToken(context.Background(), DeviceAuthResponse{DeviceCode: "device-code", Interval: 1, ExpiresIn: 5})
			if err != nil {
				t.Fatalf("PollToken() error = %v", err)
			}
			if mode == core.DPoPModeRequired {
				problem, ok := errs.ProblemOf(result.Err)
				if result.OK || !ok || problem.Subtype != errs.SubtypeDPoPKeyMissing ||
					!errors.Is(result.Err, keysigner.ErrUnavailable) || requests != 0 {
					t.Fatalf("required = %#v, requests = %d; want key-unavailable failure before HTTP", result, requests)
				}
			} else if !result.OK || result.Token == nil || result.Token.DPoP != nil || requests != 1 {
				t.Fatalf("result = %#v, requests = %d; want one successful Bearer exchange", result, requests)
			}
		})
	}
}

type deviceFlowMetadata map[string]string

func (s deviceFlowMetadata) Get(_, account string) (string, error) { return s[account], nil }
func (s deviceFlowMetadata) Set(_, account, value string) error {
	s[account] = value
	return nil
}
func (s deviceFlowMetadata) Remove(_, account string) error { delete(s, account); return nil }

type authDPoPTestSigner struct {
	keys      map[string]*ecdsa.PrivateKey
	ensureErr func(keysigner.KeyRef) error
	signErr   error
	deleteErr error
}

func newAuthDPoPTestSigner() *authDPoPTestSigner {
	return &authDPoPTestSigner{keys: map[string]*ecdsa.PrivateKey{}}
}

func (*authDPoPTestSigner) Name() string                           { return "auth-test" }
func (*authDPoPTestSigner) SecurityLevel() keysigner.SecurityLevel { return keysigner.SecurityLevelL3 }
func (s *authDPoPTestSigner) EnsureKey(ctx context.Context, ref keysigner.KeyRef) (crypto.PublicKey, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.ensureErr != nil {
		if err := s.ensureErr(ref); err != nil {
			return nil, err
		}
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
func (s *authDPoPTestSigner) PublicKey(ctx context.Context, ref keysigner.KeyRef) (crypto.PublicKey, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	key := s.keys[ref.Label]
	if key == nil {
		return nil, keysigner.ErrKeyNotFound
	}
	return &key.PublicKey, nil
}
func (s *authDPoPTestSigner) Sign(ctx context.Context, ref keysigner.KeyRef, input []byte) ([]byte, string, error) {
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	if s.signErr != nil && !strings.HasPrefix(ref.Label, "probe-") {
		return nil, "", s.signErr
	}
	key := s.keys[ref.Label]
	if key == nil {
		return nil, "", keysigner.ErrKeyNotFound
	}
	digest := sha256.Sum256(input)
	r, value, err := ecdsa.Sign(rand.Reader, key, digest[:])
	if err != nil {
		return nil, "", err
	}
	signature := make([]byte, 64)
	r.FillBytes(signature[:32])
	value.FillBytes(signature[32:])
	return signature, keysigner.AlgES256, nil
}
func (s *authDPoPTestSigner) DeleteKey(ctx context.Context, ref keysigner.KeyRef) error {
	if s.deleteErr != nil {
		return s.deleteErr
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	delete(s.keys, ref.Label)
	return nil
}

func TestPollDeviceTokenPolicyAndKeyLifetime(t *testing.T) {
	heartbeat := fmt.Sprintf(`{"data":{"now":"%d"}}`, time.Now().Unix())
	const bearer = `{"access_token":"synthetic-token","token_type":"Bearer"}`
	const bound = `{"access_token":"synthetic-token","token_type":"DPoP"}`
	type step struct {
		path, body   string
		proof        bool
		cancel       bool
		networkError bool
	}
	for _, tc := range []struct {
		name       string
		mode       core.DPoPMode
		steps      []step
		subtype    errs.Subtype
		wantBearer bool
	}{
		{"preferred_clock_failure_before_request", core.DPoPModePreferred, []step{
			{path: dpop.HeartbeatPath, body: `{}`},
			{path: core.OAuthTokenV3Path, body: `{"error":"authorization_pending"}`, proof: true},
			{path: core.OAuthTokenV3Path, body: bound, proof: true},
		}, "", false},
		{"required_clock_failure", core.DPoPModeRequired, []step{
			{path: dpop.HeartbeatPath, body: `{}`},
			{path: core.OAuthTokenV3Path, body: `{"error":"authorization_pending"}`, proof: true},
			{path: core.OAuthTokenV3Path, body: bound, proof: true},
		}, "", false},
		{"preferred_pending_then_success", core.DPoPModePreferred, []step{
			{path: dpop.HeartbeatPath, body: heartbeat},
			{path: core.OAuthTokenV3Path, body: `{"error":"authorization_pending"}`, proof: true},
			{path: core.OAuthTokenV3Path, body: bound, proof: true},
		}, "", false},
		{"required_clock_network_failure", core.DPoPModeRequired, []step{
			{path: dpop.HeartbeatPath, networkError: true},
			{path: core.OAuthTokenV3Path, body: `{"error":"authorization_pending"}`, proof: true},
			{path: core.OAuthTokenV3Path, body: bound, proof: true},
		}, "", false},
		{"preferred_accepts_bearer_response", core.DPoPModePreferred, []step{
			{path: dpop.HeartbeatPath, body: heartbeat},
			{path: core.OAuthTokenV3Path, body: bearer, proof: true},
		}, "", true},
		{"required_rejects_bearer_response", core.DPoPModeRequired, []step{
			{path: dpop.HeartbeatPath, body: heartbeat},
			{path: core.OAuthTokenV3Path, body: bearer, proof: true},
		}, errs.SubtypeDPoPRequired, false},
		{"preferred_cancellation", core.DPoPModePreferred, []step{
			{path: dpop.HeartbeatPath, cancel: true},
		}, errs.SubtypeDPoPClockSyncFailed, false},
		{"required_pending_then_success", core.DPoPModeRequired, []step{
			{path: dpop.HeartbeatPath, body: heartbeat},
			{path: core.OAuthTokenV3Path, body: `{"error":"authorization_pending"}`, proof: true},
			{path: core.OAuthTokenV3Path, body: bound, proof: true},
		}, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("LARKSUITE_CLI_CONFIG_DIR", t.TempDir())
			signer := newAuthDPoPTestSigner()
			store := dpop.NewKeyStore(deviceFlowMetadata{}, signer)
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			requests := 0
			var proofs []string
			client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if requests >= len(tc.steps) {
					t.Fatalf("unexpected request to %s", req.URL.Path)
				}
				step := tc.steps[requests]
				requests++
				proof := req.Header.Get(dpop.ProofHeader)
				if req.URL.Path != step.path || (proof != "") != step.proof {
					t.Fatalf("request %d: path = %s, proof present = %v", requests, req.URL.Path, proof != "")
				}
				if proof != "" {
					proofs = append(proofs, proof)
				}
				if step.networkError {
					return nil, errors.New("heartbeat unavailable")
				}
				if step.cancel {
					cancel()
					return nil, ctx.Err()
				}
				return refreshHTTPResponse(req, step.body), nil
			})}
			var warnings bytes.Buffer
			flow := DeviceFlow{
				HTTPClient: client,
				ClientAuth: ClientAuth{AppID: "cli_test", AppSecret: "synthetic-secret"},
				Brand:      core.BrandFeishu,
				keyStore:   store,
				DPoPMode:   tc.mode,
				ErrOut:     &warnings,
			}
			result, err := flow.PollToken(ctx, DeviceAuthResponse{DeviceCode: "device-code", Interval: 1, ExpiresIn: 10})
			if err != nil {
				t.Fatalf("PollToken() error = %v", err)
			}
			if strings.Contains(tc.name, "clock_failure") || tc.name == "required_clock_network_failure" {
				if !strings.Contains(warnings.String(), "clock synchronization failed") {
					t.Fatal("missing clock warning")
				}
			}
			if requests != len(tc.steps) {
				t.Fatalf("requests = %d, want %d", requests, len(tc.steps))
			}
			if tc.subtype != "" {
				problem, ok := errs.ProblemOf(result.Err)
				if result.OK || !ok || problem.Category != errs.CategoryAuthentication || problem.Subtype != tc.subtype {
					t.Fatalf("result = %#v, want authentication/%s", result, tc.subtype)
				}
				if ctx.Err() != nil && !errors.Is(result.Err, ctx.Err()) {
					t.Fatalf("cancellation cause lost: %v", result.Err)
				}
			} else if !result.OK || result.Token == nil {
				t.Fatalf("expected successful exchange: %#v", result)
			}
			wantKeys := 0
			if result.Token != nil && result.Token.DPoP != nil {
				wantKeys = 1
				defer func() {
					if err := result.Token.DPoP.Key().Delete(context.Background()); err != nil {
						t.Error(err)
					}
				}()
				if len(proofs) != 2 || proofs[0] == proofs[1] || strings.Split(proofs[0], ".")[0] != strings.Split(proofs[1], ".")[0] {
					t.Fatal("polls must use fresh proofs with the same public key")
				}
			} else if tc.wantBearer {
				if len(proofs) != 1 {
					t.Fatalf("Bearer downgrade proofs = %d, want 1", len(proofs))
				}
			} else if tc.subtype == "" && len(proofs) != 0 {
				t.Fatal("DPoP exchange succeeded without a key binding")
			}
			if len(signer.keys) != wantKeys {
				t.Fatalf("retained keys = %d, want %d", len(signer.keys), wantKeys)
			}
		})
	}
}

func TestDeviceFlowProofFailureBeforeRequestFallsBack(t *testing.T) {
	t.Setenv("LARKSUITE_CLI_CONFIG_DIR", t.TempDir())
	signer := newAuthDPoPTestSigner()
	signer.signErr = errors.New("sign denied")
	store := dpop.NewKeyStore(deviceFlowMetadata{}, signer)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	tokenCalls := 0
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		body := fmt.Sprintf(`{"data":{"now":"%d"}}`, time.Now().Unix())
		if req.URL.Path == core.OAuthTokenV3Path {
			tokenCalls++
			if req.Header.Get(dpop.ProofHeader) != "" {
				t.Fatal("fallback request carried proof")
			}
			body = `{"access_token":"bearer-token","token_type":"Bearer"}`
		}
		return refreshHTTPResponse(req, body), nil
	})}

	flow := DeviceFlow{
		HTTPClient: client,
		ClientAuth: ClientAuth{AppID: "app", AppSecret: "secret"},
		Brand:      core.BrandFeishu,
		keyStore:   store,
		DPoPMode:   core.DPoPModePreferred,
	}
	result, err := flow.PollToken(ctx, DeviceAuthResponse{DeviceCode: "device", Interval: 1, ExpiresIn: 5})
	if err != nil {
		t.Fatalf("PollToken() error = %v", err)
	}
	if !result.OK || result.Token == nil || result.Token.AccessToken != "bearer-token" || result.Token.DPoP != nil {
		t.Fatalf("device flow proof failure fallback = %+v", result)
	}
	if tokenCalls != 1 {
		t.Fatalf("token requests = %d, want one Bearer fallback request", tokenCalls)
	}
}

func TestDeviceFlowRepeatedProofFallback(t *testing.T) {
	for _, tc := range []struct {
		name       string
		mode       core.DPoPMode
		responses  []string
		cancel     bool
		wantBearer bool
		wantError  bool
	}{
		{"preferred", core.DPoPModePreferred, []string{dpop.InvalidProofOAuthError, dpop.InvalidProofOAuthError, dpop.InvalidProofOAuthError, "Bearer"}, false, true, false},
		{"without Date", core.DPoPModePreferred, []string{dpop.InvalidProofOAuthError, dpop.InvalidProofOAuthError, dpop.InvalidProofOAuthError, "Bearer"}, false, true, false},
		{"required", core.DPoPModeRequired, []string{dpop.InvalidProofOAuthError, dpop.InvalidProofOAuthError}, false, false, true},
		{"recovered", core.DPoPModePreferred, []string{dpop.InvalidProofOAuthError, dpop.InvalidProofOAuthError, "DPoP"}, false, false, false},
		{"pending resets count", core.DPoPModePreferred, []string{dpop.InvalidProofOAuthError, dpop.InvalidProofOAuthError, "authorization_pending", dpop.InvalidProofOAuthError, dpop.InvalidProofOAuthError, "DPoP"}, false, false, false},
		{"cleanup failed", core.DPoPModePreferred, []string{dpop.InvalidProofOAuthError, dpop.InvalidProofOAuthError, dpop.InvalidProofOAuthError, "Bearer"}, false, true, false},
		{"malformed resets count", core.DPoPModePreferred, []string{dpop.InvalidProofOAuthError, dpop.InvalidProofOAuthError, "malformed", dpop.InvalidProofOAuthError, dpop.InvalidProofOAuthError, "DPoP"}, false, false, false},
		{"canceled", core.DPoPModePreferred, []string{dpop.InvalidProofOAuthError, dpop.InvalidProofOAuthError, dpop.InvalidProofOAuthError}, true, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("LARKSUITE_CLI_CONFIG_DIR", t.TempDir())
			signer := newAuthDPoPTestSigner()
			store := dpop.NewKeyStore(deviceFlowMetadata{}, signer)
			ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
			defer cancel()
			calls := 0
			proofs := map[string]bool{}
			client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				body := fmt.Sprintf(`{"data":{"now":"%d"}}`, time.Now().Unix())
				if req.URL.Path == core.OAuthTokenV3Path {
					if calls >= len(tc.responses) {
						t.Fatal("unexpected extra token request")
					}
					response := tc.responses[calls]
					calls++
					proof := req.Header.Get(dpop.ProofHeader)
					if response == "Bearer" {
						if proof != "" {
							t.Fatal("Bearer fallback carried proof")
						}
						if tc.name != "cleanup failed" && len(signer.keys) != 0 {
							t.Fatal("fallback retained uncommitted key")
						}
					} else {
						if proof == "" || proofs[proof] {
							t.Fatal("missing or reused proof")
						}
						proofs[proof] = true
					}
					body = fmt.Sprintf(`{"error":"%s","code":%d}`, response, dpop.ClockSkewErrorCode)
					if response == "Bearer" || response == "DPoP" {
						body = `{"access_token":"token","token_type":"` + response + `"}`
					}
					if response == "malformed" {
						body = "{"
					}
					if tc.name == "cleanup failed" && calls == 3 {
						signer.deleteErr = errors.New("cleanup denied")
					}
					if tc.cancel && calls == len(tc.responses) {
						cancel()
					}
				}
				if tc.name == "without Date" {
					body = strings.ReplaceAll(body, fmt.Sprintf(`,"code":%d`, dpop.ClockSkewErrorCode), "")
				}
				resp := refreshHTTPResponse(req, body)
				if tc.name != "without Date" {
					resp.Header.Set("Date", time.Now().UTC().Format(http.TimeFormat))
				}
				return resp, nil
			})}
			var warnings bytes.Buffer
			flow := DeviceFlow{
				HTTPClient: client,
				ClientAuth: ClientAuth{AppID: "app", AppSecret: "secret"},
				Brand:      core.BrandFeishu,
				keyStore:   store,
				DPoPMode:   tc.mode,
				ErrOut:     &warnings,
			}
			result, err := flow.PollToken(ctx, DeviceAuthResponse{DeviceCode: "device", Interval: 1, ExpiresIn: 22})
			if err != nil {
				t.Fatalf("PollToken() error = %v", err)
			}
			if calls != len(tc.responses) || result.OK == tc.wantError {
				t.Fatalf("calls=%d result=%+v", calls, result)
			}
			if tc.name == "cleanup failed" && !strings.Contains(warnings.String(), "DPoP key cleanup failed") {
				t.Fatalf("cleanup fallback warning = %q", warnings.String())
			}
			if !tc.wantError && (result.Token == nil || (result.Token.DPoP == nil) != tc.wantBearer) {
				t.Fatalf("unexpected token: %+v", result.Token)
			}
		})
	}
}

func TestDeviceFlowPrivateKeyJWTLocalKeyPairWithDPoP(t *testing.T) {
	for _, tc := range []struct {
		name     string
		mode     core.DPoPMode
		fallback bool
	}{
		{"disabled", core.DPoPModeDisabled, false},
		{"required", core.DPoPModeRequired, false},
		{"preferred proof rejection", core.DPoPModePreferred, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			appSigner := newFakeAuthSigner(t)
			kid, err := keysigner.PublicKeyThumbprint(appSigner.key.Public())
			if err != nil {
				t.Fatal(err)
			}
			proofSigner := newAuthDPoPTestSigner()
			store := dpop.NewKeyStore(deviceFlowMetadata{}, proofSigner)
			ca := ClientAuth{AppID: "cli-pkjwt", AppSecret: "must-not-send", AssertionProvider: &LocalAssertionProvider{Signer: appSigner, KeyLabel: "app-key"}}
			seen, calls := map[string]bool{}, 0
			client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.URL.Path == dpop.HeartbeatPath {
					return refreshHTTPResponse(req, `{"code":0,"data":{"now":"`+strconv.FormatInt(time.Now().Unix(), 10)+`"}}`), nil
				}
				calls++
				if req.URL.String() != ResolveOAuthEndpoints(core.BrandFeishu).Token {
					t.Fatalf("unexpected endpoint: %s", req.URL)
				}
				body, err := io.ReadAll(req.Body)
				if err != nil {
					t.Fatal(err)
				}
				form, err := url.ParseQuery(string(body))
				if err != nil {
					t.Fatal(err)
				}
				if form.Has("client_secret") || req.Header.Get("Authorization") != "" {
					t.Fatal("private_key_jwt_local_keypair leaked secret authentication")
				}
				proof := req.Header.Get(dpop.ProofHeader)
				checkPrivateKeyJWTLocalKeyPairRequest(t, form.Get("client_assertion"), proof, ca.AppID, kid, seen)
				if tc.fallback && calls <= 3 {
					if proof == "" {
						t.Fatal("preferred issuance skipped proof before rejection")
					}
					return refreshHTTPResponse(req, `{"error":"`+dpop.InvalidProofOAuthError+`"}`), nil
				}
				wantProof := tc.mode != core.DPoPModeDisabled && !tc.fallback
				if (proof != "") != wantProof {
					t.Fatal("incorrect DPoP fallback policy")
				}
				if wantProof && calls == 1 {
					return refreshHTTPResponse(req, `{"error":"authorization_pending"}`), nil
				}
				tokenType := "Bearer"
				if wantProof {
					tokenType = dpop.TokenType
				}
				return refreshHTTPResponse(req, `{"access_token":"access","refresh_token":"refresh","token_type":"`+tokenType+`","expires_in":7200,"refresh_token_expires_in":86400}`), nil
			})}
			flow := DeviceFlow{
				HTTPClient: client,
				ClientAuth: ca,
				Brand:      core.BrandFeishu,
				keyStore:   store,
				DPoPMode:   tc.mode,
				ErrOut:     io.Discard,
			}
			result, err := flow.PollToken(context.Background(), DeviceAuthResponse{DeviceCode: "device-code", Interval: 1, ExpiresIn: 15})
			if err != nil || result == nil || !result.OK {
				t.Fatalf("device flow = (%+v, %v)", result, err)
			}
			if result.Token.DPoP != nil {
				jkt, err := result.Token.DPoP.Key().Thumbprint()
				if err != nil || jkt == kid {
					t.Fatalf("application key reused as proof key: %v", err)
				}
			} else if tc.mode == core.DPoPModeRequired {
				t.Fatal("required token binding lost")
			}
			wantCalls := 1
			if tc.fallback {
				wantCalls = 4
			} else if tc.mode == core.DPoPModeRequired {
				wantCalls = 2
			}
			if calls != wantCalls {
				t.Fatalf("token calls=%d, want %d", calls, wantCalls)
			}
		})
	}
}

func TestDeviceFlowPrivateKeyJWTLocalKeyPairSigningFailureDoesNotDowngrade(t *testing.T) {
	t.Setenv("LARKSUITE_CLI_CONFIG_DIR", t.TempDir())
	signer := newAuthDPoPTestSigner()
	store := dpop.NewKeyStore(deviceFlowMetadata{}, signer)
	calls := 0
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != dpop.HeartbeatPath {
			calls++
			t.Error("signing failure sent token request")
		}
		return refreshHTTPResponse(req, `{}`), nil
	})}
	flow := DeviceFlow{
		HTTPClient: client,
		ClientAuth: ClientAuth{AppID: "cli", AppSecret: "must-not-send", AssertionProvider: &LocalAssertionProvider{}},
		Brand:      core.BrandFeishu,
		keyStore:   store,
		DPoPMode:   core.DPoPModePreferred,
		ErrOut:     io.Discard,
	}
	result, err := flow.PollToken(context.Background(), DeviceAuthResponse{DeviceCode: "device", Interval: 1, ExpiresIn: 3})
	if result != nil || err == nil || calls != 0 {
		t.Fatalf("signing failure = (%+v, %v)", result, err)
	}
	if len(signer.keys) != 0 {
		t.Fatal("signing failure retained an uncommitted DPoP key")
	}
}
