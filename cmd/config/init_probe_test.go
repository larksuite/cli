// Copyright (c) 2026 Lark Technologies Pte. Ltd.
// SPDX-License-Identifier: MIT

package config

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	crand "crypto/rand"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/larksuite/cli/errs"
	"github.com/larksuite/cli/internal/auth"
	"github.com/larksuite/cli/internal/build"
	"github.com/larksuite/cli/internal/cmdutil"
	"github.com/larksuite/cli/internal/core"
	"github.com/larksuite/cli/internal/keysigner"
)

var probeTestClientAuth = auth.ClientAuth{AppID: "cli_x", AppSecret: "secret_y"}

// fakeRT routes requests to per-path handlers and records what it saw.
type fakeRT struct {
	tatHandler   func(req *http.Request) (*http.Response, error)
	probeHandler func(req *http.Request) (*http.Response, error)
	tatCalls     int
	probeCalls   int
	probeReq     *http.Request
	probeBody    string
}

func (f *fakeRT) RoundTrip(req *http.Request) (*http.Response, error) {
	switch {
	case strings.HasSuffix(req.URL.Path, "/oauth/v3/token"):
		f.tatCalls++
		if f.tatHandler == nil {
			return jsonResp(200, `{"code":0,"access_token":"t-ok","token_type":"Bearer","expires_in":7200}`), nil
		}
		return f.tatHandler(req)
	case strings.HasSuffix(req.URL.Path, "/application/v6/larksuite_cli_app/probe"):
		f.probeCalls++
		f.probeReq = req
		if req.Body != nil {
			b, _ := io.ReadAll(req.Body)
			f.probeBody = string(b)
		}
		if f.probeHandler == nil {
			return jsonResp(200, `{"code":0,"data":{},"msg":"success"}`), nil
		}
		return f.probeHandler(req)

	}
	return nil, errors.New("unexpected URL: " + req.URL.String())
}

type probeTestSigner struct {
	key                *ecdsa.PrivateKey
	name               string
	deleteCalls        int
	ensureErr, signErr error
}

func (p *probeTestSigner) Name() string {
	return p.name
}

func (*probeTestSigner) SecurityLevel() keysigner.SecurityLevel { return keysigner.SecurityLevelL2 }

func newProbeTestSigner(t *testing.T) *probeTestSigner {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), crand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return &probeTestSigner{key: k, name: keysigner.MacOSKeychainSignerName}
}

func (p *probeTestSigner) EnsureKey(context.Context, keysigner.KeyRef) (crypto.PublicKey, error) {
	if p.ensureErr != nil {
		return nil, p.ensureErr
	}
	return p.key.Public(), nil
}

func (p *probeTestSigner) PublicKey(context.Context, keysigner.KeyRef) (crypto.PublicKey, error) {
	return p.key.Public(), nil
}

func (p *probeTestSigner) Sign(_ context.Context, _ keysigner.KeyRef, in []byte) ([]byte, string, error) {
	if p.signErr != nil {
		return nil, "", p.signErr
	}
	return keysigner.SignWithPrivateKey(p.key, in)
}

func (p *probeTestSigner) DeleteKey(context.Context, keysigner.KeyRef) error {
	p.deleteCalls++
	return nil
}

func jsonResp(code int, body string) *http.Response {
	return &http.Response{
		StatusCode: code,
		Body:       io.NopCloser(strings.NewReader(body)),
		Header:     make(http.Header),
	}
}

// fakeFactory builds a test Factory whose HttpClient is overridden to use
// the caller-supplied RoundTripper.
//
// Wired through cmdutil.TestFactory(t, nil) so the canonical IOStreams,
// Credential, Keychain and FileIO wiring is in place (per repo test-factory
// guidance). The HttpClient is then swapped to our stub so we can drive
// exact HTTP responses for the probe. Config-dir isolation is set up via
// t.Setenv(LARKSUITE_CLI_CONFIG_DIR, t.TempDir()) so any incidental config
// touch lands in a temp dir rather than the developer's real config.
//
// The returned buffer is the Factory's stderr. runProbe stays silent unless a
// successful OAuth TAT response carries status_message, which is an advisory
// that must remain visible to the caller.
func fakeFactory(t *testing.T, rt http.RoundTripper) (*cmdutil.Factory, *bytes.Buffer) {
	t.Helper()
	isolateRegistrationStorage(t)
	f, _, errBuf, _ := cmdutil.TestFactory(t, nil)
	f.HttpClient = func() (*http.Client, error) {
		return &http.Client{Transport: rt}, nil
	}
	return f, errBuf
}

// assertConfigRejection asserts runProbe propagated a deterministic credential
// rejection: a *errs.ConfigError (CategoryConfig / SubtypeInvalidClient). This
// is the same typed error every other token-resolving command returns for the
// same bad credentials, and nothing is written to stderr (the root dispatcher
// renders the envelope). The numeric code is not asserted: the unified v3 Token
// Endpoint reports invalid_client via the OAuth2 error string, not a Lark code.
func assertConfigRejection(t *testing.T, err error, errBuf *bytes.Buffer) {
	t.Helper()
	if err == nil {
		t.Fatal("expected *errs.ConfigError, got nil")
	}
	var cfgErr *errs.ConfigError
	if !errors.As(err, &cfgErr) {
		t.Fatalf("expected *errs.ConfigError, got %T: %v", err, err)
	}
	if cfgErr.Category != errs.CategoryConfig {
		t.Errorf("Category = %q, want %q", cfgErr.Category, errs.CategoryConfig)
	}
	if cfgErr.Subtype != errs.SubtypeInvalidClient {
		t.Errorf("Subtype = %q, want %q", cfgErr.Subtype, errs.SubtypeInvalidClient)
	}
	if errBuf.Len() != 0 {
		t.Errorf("runProbe must not write to stderr, got: %q", errBuf.String())
	}
}

// assertSilent asserts runProbe stayed quiet: no propagated error and nothing
// written to stderr. Used for every ambiguous (non-credential) outcome.
func assertSilent(t *testing.T, err error, errBuf *bytes.Buffer) {
	t.Helper()
	if err != nil {
		t.Errorf("expected nil (silent), got error: %v", err)
	}
	if errBuf.Len() != 0 {
		t.Errorf("expected no stderr output, got: %q", errBuf.String())
	}
}

// invalid_client (bad / non-existent app_id or wrong secret) → the v3 Token
// Endpoint returns HTTP 400 with the OAuth2 error → ConfigError/InvalidClient,
// propagated. The probe endpoint must not be called when TAT fails.
func TestRunProbe_TATInvalidClient_ReturnsConfigError(t *testing.T) {
	rt := &fakeRT{
		tatHandler: func(req *http.Request) (*http.Response, error) {
			return jsonResp(400, `{"error":"invalid_client","error_description":"The client secret is invalid.","code":20002}`), nil
		},
	}
	f, errBuf := fakeFactory(t, rt)

	_, err := runProbe(context.Background(), f, probeTestClientAuth, core.BrandFeishu, auth.TerminalPolicy{})

	if rt.probeCalls != 0 {
		t.Error("probe endpoint must not be called when TAT fails")
	}
	assertConfigRejection(t, err, errBuf)
}

// Deterministic OAuth request errors retain their classification through the probe.
func TestRunProbe_TATOtherClientError_Propagates(t *testing.T) {
	rt := &fakeRT{
		tatHandler: func(req *http.Request) (*http.Response, error) {
			return jsonResp(400, `{"code":20068,"error":"invalid_scope","error_description":"unauthorized scope"}`), nil
		},
	}
	f, errBuf := fakeFactory(t, rt)
	_, err := runProbe(context.Background(), f, probeTestClientAuth, core.BrandFeishu, auth.TerminalPolicy{})
	problem, ok := errs.ProblemOf(err)
	if !ok || problem.Category != errs.CategoryAPI || problem.Subtype != errs.SubtypeInvalidScope || problem.Code != 20068 {
		t.Fatalf("error = %+v, want api/invalid_scope code=20068", problem)
	}
	if errBuf.Len() != 0 {
		t.Errorf("runProbe must not write to stderr, got: %q", errBuf.String())
	}
}

// Non-200 HTTP at the TAT endpoint is ambiguous (not a payload credential
// rejection) → silent, exit 0.
func TestRunProbe_TATHTTPNon200_Silent(t *testing.T) {
	for _, code := range []int{401, 403, 500} {
		rt := &fakeRT{
			tatHandler: func(req *http.Request) (*http.Response, error) {
				return jsonResp(code, `nope`), nil
			},
		}
		f, errBuf := fakeFactory(t, rt)
		_, err := runProbe(context.Background(), f, probeTestClientAuth, core.BrandFeishu, auth.TerminalPolicy{})
		assertSilent(t, err, errBuf)
	}
}

func TestRunProbe_TATTransportError_Silent(t *testing.T) {
	rt := &fakeRT{
		tatHandler: func(req *http.Request) (*http.Response, error) {
			return nil, errors.New("network down")
		},
	}
	f, errBuf := fakeFactory(t, rt)
	_, err := runProbe(context.Background(), f, probeTestClientAuth, core.BrandFeishu, auth.TerminalPolicy{})
	assertSilent(t, err, errBuf)
}

func TestRunProbe_TATSuccess_ProbeFails_Silent(t *testing.T) {
	rt := &fakeRT{
		probeHandler: func(req *http.Request) (*http.Response, error) {
			return jsonResp(500, `server error`), nil
		},
	}
	f, errBuf := fakeFactory(t, rt)
	_, err := runProbe(context.Background(), f, probeTestClientAuth, core.BrandFeishu, auth.TerminalPolicy{})
	if rt.probeCalls != 1 {
		t.Errorf("probe should be called once, got %d", rt.probeCalls)
	}
	assertSilent(t, err, errBuf)
}

func TestRunProbe_TATSuccess_ProbePolicyError_Propagates(t *testing.T) {
	const message = "Access denied by security policy"
	rt := &fakeRT{
		probeHandler: func(req *http.Request) (*http.Response, error) {
			return nil, errs.NewSecurityPolicyError(errs.SubtypeAccessDenied, "%s", message).WithCode(21001)
		},
	}
	f, errBuf := fakeFactory(t, rt)

	_, err := runProbe(context.Background(), f, probeTestClientAuth, core.BrandFeishu, auth.TerminalPolicy{})
	var policyErr *errs.SecurityPolicyError
	if !errors.As(err, &policyErr) {
		t.Fatalf("runProbe() error = %T (%v), want *errs.SecurityPolicyError", err, err)
	}
	if policyErr.Subtype != errs.SubtypeAccessDenied || policyErr.Code != 21001 || policyErr.Message != message {
		t.Fatalf("policy error = %#v, want access_denied/21001 with message %q", policyErr.Problem, message)
	}
	if errBuf.Len() != 0 {
		t.Fatalf("runProbe must leave rendering to the root dispatcher, stderr = %q", errBuf.String())
	}
}

func TestRunProbe_ProbeRequestShape(t *testing.T) {
	const statusMessage = "Some scopes were silently trimmed"
	rt := &fakeRT{tatHandler: func(req *http.Request) (*http.Response, error) {
		return jsonResp(http.StatusOK, `{"code":0,"access_token":"t-ok","token_type":"Bearer","expires_in":7200,"status_message":"Some scopes were silently trimmed"}`), nil
	}}
	f, errBuf := fakeFactory(t, rt)
	if _, err := runProbe(context.Background(), f, probeTestClientAuth, core.BrandFeishu, auth.TerminalPolicy{}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := errBuf.String(); got != "[lark-cli] tat-client: "+statusMessage+"\n" {
		t.Fatalf("stderr = %q, want status_message", got)
	}

	if rt.probeReq == nil {
		t.Fatal("probe request not captured")
	}
	if rt.probeReq.Method != http.MethodPost {
		t.Errorf("probe method = %s, want POST", rt.probeReq.Method)
	}
	if got := rt.probeReq.URL.String(); got != "https://open.feishu.cn/open-apis/application/v6/larksuite_cli_app/probe" {
		t.Errorf("probe URL = %s", got)
	}
	if got := rt.probeReq.Header.Get("Authorization"); got != "Bearer t-ok" {
		t.Errorf("Authorization = %q, want Bearer t-ok", got)
	}
	if !strings.Contains(rt.probeBody, `"from":"lark-cli/`+build.Version+`"`) {
		t.Errorf("probe body missing from field: %s", rt.probeBody)
	}
}

func TestRunProbe_LarkBrand_HostRoutedCorrectly(t *testing.T) {
	rt := &fakeRT{}
	f, _ := fakeFactory(t, rt)
	if _, err := runProbe(context.Background(), f, probeTestClientAuth, core.BrandLark, auth.TerminalPolicy{}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if rt.probeReq == nil {
		t.Fatal("probe request not captured")
	}
	if !strings.Contains(rt.probeReq.URL.Host, "larksuite.com") {
		t.Errorf("probe host = %s, want larksuite.com", rt.probeReq.URL.Host)
	}
}

func TestRunProbe_HTTPClientError_Silent(t *testing.T) {
	t.Setenv("LARKSUITE_CLI_CONFIG_DIR", t.TempDir())
	f, _, errBuf, _ := cmdutil.TestFactory(t, nil)
	f.HttpClient = func() (*http.Client, error) {
		return nil, errors.New("client init failed")
	}
	_, err := runProbe(context.Background(), f, probeTestClientAuth, core.BrandFeishu, auth.TerminalPolicy{})
	assertSilent(t, err, errBuf)
}

func TestRunProbe_TimeoutHonored(t *testing.T) {
	if probeTimeout != 30*time.Second {
		t.Fatalf("default probeTimeout = %v, want 30s", probeTimeout)
	}
	prev := probeTimeout
	probeTimeout = 100 * time.Millisecond
	t.Cleanup(func() { probeTimeout = prev })

	rt := &fakeRT{
		tatHandler: func(req *http.Request) (*http.Response, error) {
			<-req.Context().Done()
			return nil, req.Context().Err()
		},
	}
	f, errBuf := fakeFactory(t, rt)

	start := time.Now()
	_, err := runProbe(context.Background(), f, probeTestClientAuth, core.BrandFeishu, auth.TerminalPolicy{})
	elapsed := time.Since(start)

	if elapsed > time.Second {
		t.Errorf("runProbe took %v, expected <= 1s", elapsed)
	}
	// A timeout is an ambiguous failure (context deadline → untyped), so it
	// must stay silent and not block.
	assertSilent(t, err, errBuf)
}

// Deterministic OAuth rejections propagate so config init cannot report success.
func TestPrivateKeyJWTProbeTokenErrors(t *testing.T) {
	for _, tc := range []struct {
		name     string
		status   int
		rejected bool
	}{
		{"OAuth rejection", http.StatusBadRequest, true},
		{"upstream failure", http.StatusServiceUnavailable, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rt := &fakeRT{tatHandler: func(*http.Request) (*http.Response, error) {
				return jsonResp(tc.status, `{"error":"invalid_client"}`), nil
			}}
			f, stderr := fakeFactory(t, rt)
			ca := auth.ClientAuth{AppID: "cli_x", AssertionProvider: &auth.LocalAssertionProvider{Signer: newProbeTestSigner(t), KeyLabel: "agent-key"}}
			_, err := runProbe(context.Background(), f, ca, core.BrandFeishu, auth.TerminalPolicy{})
			if tc.rejected {
				assertConfigRejection(t, err, stderr)
			} else {
				assertSilent(t, err, stderr)
			}
			if rt.tatCalls != 1 || rt.probeCalls != 0 {
				t.Fatalf("TAT calls=%d probe calls=%d", rt.tatCalls, rt.probeCalls)
			}
		})
	}
}

func TestProbeInitResultRequiresRegistrationSigner(t *testing.T) {
	rt := &fakeRT{}
	f, errBuf := fakeFactory(t, rt)
	result := &configInitResult{
		AppID: "cli_x", AuthMethod: core.AuthMethodPrivateKeyJWTLocalKeyPair,
		KeyRef: &core.KeyRef{Source: core.KeySourceTEE, Provider: keysigner.SoftwareSignerName, ID: "k"},
	}
	err := finishInitWithProbe(&ConfigInitOptions{Ctx: context.Background(), Factory: f}, result, func() error { t.Fatal("saved without signer"); return nil })
	var configErr *errs.ConfigError
	if !errors.As(err, &configErr) || configErr.Subtype != errs.SubtypeInvalidConfig {
		t.Fatalf("error = %T %v, want config/invalid_config", err, err)
	}
	if rt.tatCalls != 0 || errBuf.Len() != 0 {
		t.Errorf("probe made %d token requests, stderr = %q", rt.tatCalls, errBuf.String())
	}
}

func TestRunProbe_EnterpriseCausePropagation(t *testing.T) {
	enterprise := auth.NewTerminalPolicy(auth.ProofProviderConfig{Name: "auth-helper"})
	f, _ := fakeFactory(t, &fakeRT{})
	expiredCtx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	if _, err := runProbe(expiredCtx, f, probeTestClientAuth, core.BrandFeishu, enterprise); err == nil ||
		!strings.Contains(err.Error(), "could not verify the enterprise tenant grant: context deadline exceeded") {
		t.Fatalf("runProbe() error = %v, want cause propagated", err)
	}
}
