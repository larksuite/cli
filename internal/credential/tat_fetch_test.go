// Copyright (c) 2026 Lark Technologies Pte. Ltd.
// SPDX-License-Identifier: MIT

package credential

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/larksuite/cli/errs"
	"github.com/larksuite/cli/internal/auth"
	"github.com/larksuite/cli/internal/auth/jwt"
	"github.com/larksuite/cli/internal/core"
	"github.com/larksuite/cli/internal/dpop"
	"github.com/larksuite/cli/internal/keysigner"
	"github.com/larksuite/cli/internal/vfs"
	"github.com/stretchr/testify/require"
	"github.com/zalando/go-keyring"
)

var invalidProofTATResponse = `{"code":` + strconv.Itoa(dpop.ClockSkewErrorCode) + `,"error":"` + dpop.InvalidProofOAuthError + `"}`

// stubRoundTripper lets us assert request shape and return canned responses.
type stubRoundTripper struct {
	gotReq     *http.Request
	gotBody    string
	respCode   int
	respBody   string
	respHeader http.Header
	err        error
}

func (s *stubRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	s.gotReq = req
	if req.Body != nil {
		b, _ := io.ReadAll(req.Body)
		s.gotBody = string(b)
	}
	if s.err != nil {
		return nil, s.err
	}
	header := make(http.Header)
	if s.respHeader != nil {
		header = s.respHeader.Clone()
	}
	return &http.Response{
		StatusCode: s.respCode,
		Body:       io.NopCloser(strings.NewReader(s.respBody)),
		Header:     header,
	}, nil
}

type tatRoundTripFunc func(*http.Request) (*http.Response, error)

func (f tatRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

type tatDPoPMetadata map[string]string

func (m tatDPoPMetadata) Get(_, account string) (string, error) { return m[account], nil }
func (m tatDPoPMetadata) Set(_, account, value string) error {
	m[account] = value
	return nil
}
func (m tatDPoPMetadata) Remove(_, account string) error {
	delete(m, account)
	return nil
}

func newTATDPoPStore(t *testing.T) *dpop.KeyStore {
	t.Helper()
	t.Setenv("LARKSUITE_CLI_CONFIG_DIR", t.TempDir())
	signer, err := keysigner.NewSoftwareSigner(t.TempDir(), func(context.Context) ([]byte, error) {
		return []byte("0123456789abcdef0123456789abcdef"), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return dpop.NewKeyStore(tatDPoPMetadata{}, signer)
}

type tatTestSigner struct {
	keys      map[string]*ecdsa.PrivateKey
	probeErr  error
	signErr   error
	deleteErr error
}

func newTATTestSigner() *tatTestSigner {
	return &tatTestSigner{keys: map[string]*ecdsa.PrivateKey{}}
}

func (*tatTestSigner) Name() string { return "tat-test" }

func (*tatTestSigner) SecurityLevel() keysigner.SecurityLevel {
	return keysigner.SecurityLevelL3
}

func (s *tatTestSigner) EnsureKey(ctx context.Context, ref keysigner.KeyRef) (crypto.PublicKey, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.probeErr != nil && strings.HasPrefix(ref.Label, "probe-") {
		return nil, s.probeErr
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

func (s *tatTestSigner) PublicKey(ctx context.Context, ref keysigner.KeyRef) (crypto.PublicKey, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	key := s.keys[ref.Label]
	if key == nil {
		return nil, keysigner.ErrKeyNotFound
	}
	return &key.PublicKey, nil
}

func (s *tatTestSigner) Sign(ctx context.Context, ref keysigner.KeyRef, input []byte) ([]byte, string, error) {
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

func (s *tatTestSigner) DeleteKey(ctx context.Context, ref keysigner.KeyRef) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.deleteErr != nil {
		return errors.Join(keysigner.ErrCleanupFailed, s.deleteErr)
	}
	delete(s.keys, ref.Label)
	return nil
}

func privateKeyJWTTestClient(t *testing.T) auth.ClientAuth {
	t.Helper()
	root := t.TempDir()
	for _, name := range []string{"HOME", "LOCALAPPDATA", "LARKSUITE_CLI_DATA_DIR", "LARKSUITE_CLI_CONFIG_DIR"} {
		t.Setenv(name, root)
	}
	signer := newTATTestSigner()
	const label = "app-key"
	if _, err := signer.EnsureKey(context.Background(), keysigner.KeyRef{Label: label}); err != nil {
		t.Fatal(err)
	}
	return auth.ClientAuth{AppID: "cli_app", AssertionProvider: &auth.LocalAssertionProvider{Signer: signer, KeyLabel: label}}
}

func TestFetchTATRequiresValidSignerBeforeHTTP(t *testing.T) {
	t.Setenv("LARKSUITE_CLI_CONFIG_DIR", t.TempDir())
	rt := &stubRoundTripper{}
	_, err := FetchTAT(context.Background(), &http.Client{Transport: rt}, core.BrandFeishu, auth.ClientAuth{
		AppID: "cli_app", AssertionProvider: &auth.LocalAssertionProvider{KeyLabel: "key"},
	}, core.DPoPModeDisabled, auth.TerminalPolicy{}, nil)
	if err == nil || rt.gotReq != nil {
		t.Fatal("missing signer must fail before the token request")
	}
}

func TestFetchTATPrivateKeyJWTErrorResponse(t *testing.T) {
	for _, tc := range []struct {
		status  int
		body    string
		subtype errs.Subtype
	}{
		{http.StatusOK, `{"error":"invalid_client","access_token":"must-not-use","expires_in":120}`, errs.SubtypeInvalidClient},
		{http.StatusForbidden, `{"code":21001,"error":"invalid_client"}`, errs.SubtypeAccessDenied},
		{http.StatusServiceUnavailable, `{"error":"invalid_client"}`, ""},
		{http.StatusOK, strings.Repeat(" ", 1<<20) + `{"access_token":"too-large","expires_in":120}`, ""},
	} {
		rt := &stubRoundTripper{respCode: tc.status, respBody: tc.body}
		token, err := FetchTAT(context.Background(), &http.Client{Transport: rt}, core.BrandFeishu, privateKeyJWTTestClient(t), core.DPoPModeDisabled, auth.TerminalPolicy{}, nil)
		if token != nil || err == nil {
			t.Fatalf("HTTP %d accepted an error response", tc.status)
		}
		problem, typed := errs.ProblemOf(err)
		if typed != (tc.subtype != "") || (typed && problem.Subtype != tc.subtype) {
			t.Fatalf("HTTP %d: unexpected classification: %v", tc.status, err)
		}
	}
}

type failFirstTATAssertionSigner struct {
	keysigner.Signer
	err   error
	calls int
}

func (s *failFirstTATAssertionSigner) Sign(ctx context.Context, ref keysigner.KeyRef, input []byte) ([]byte, string, error) {
	s.calls++
	if s.calls == 1 {
		return nil, "", s.err
	}
	return s.Signer.Sign(ctx, ref, input)
}

func TestFetchTATApplicationSigningFailureDoesNotFallBack(t *testing.T) {
	for _, tc := range []struct {
		name      string
		err       error
		deleteErr error
	}{
		{name: "unavailable", err: keysigner.ErrUnavailable},
		{name: "DPoP subtype", err: errs.NewAuthenticationError(errs.SubtypeDPoPProofFailed, "application signer failed").WithCause(keysigner.ErrUnavailable)},
		{name: "repeated proof sentinel", err: dpop.ErrRepeatedInvalidProof},
		{name: "policy", err: errs.NewSecurityPolicyError(errs.SubtypeAccessDenied, "application signing denied")},
		{name: "cleanup failure", err: keysigner.ErrUnavailable, deleteErr: errors.New("cleanup denied")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ca := privateKeyJWTTestClient(t)
			local := ca.AssertionProvider.(*auth.LocalAssertionProvider)
			app := &failFirstTATAssertionSigner{Signer: local.Signer, err: tc.err}
			local.Signer = app
			proof := newTATTestSigner()
			store := dpop.NewKeyStore(tatDPoPMetadata{}, proof)
			heartbeats, tokenCalls := 0, 0
			client := &http.Client{Transport: tatRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				body := fmt.Sprintf(`{"code":0,"data":{"now":"%d"}}`, time.Now().Unix())
				if req.URL.Path == dpop.HeartbeatPath {
					heartbeats++
					// Fail only uncommitted-key cleanup, not the earlier probe.
					proof.deleteErr = tc.deleteErr
				} else {
					tokenCalls++
					body = `{"access_token":"must-not-use","expires_in":120,"token_type":"Bearer"}`
				}
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
			})}
			token, err := fetchTAT(context.Background(), client, core.BrandFeishu, ca, core.DPoPModePreferred, auth.ProofProviderConfig{}, store)
			if token != nil || !errors.Is(err, tc.err) || app.calls != 1 || tokenCalls != 0 || heartbeats != 1 {
				t.Fatalf("application failure = (%+v, %v), assertion signs=%d, token calls=%d, heartbeats=%d; want original failure, one sign, zero token calls, one heartbeat", token, err, app.calls, tokenCalls, heartbeats)
			}
			if tc.deleteErr != nil {
				problem, ok := errs.ProblemOf(err)
				if !ok || problem.Category != errs.CategoryAuthentication || problem.Subtype != errs.SubtypeDPoPKeyMissing || !errors.Is(err, tc.deleteErr) {
					t.Fatalf("cleanup classification/cause changed: %v", err)
				}
			} else {
				if want, ok := errs.ProblemOf(tc.err); ok {
					got, ok := errs.ProblemOf(err)
					if !ok || got.Category != want.Category || got.Subtype != want.Subtype {
						t.Fatalf("application error classification changed: %v", err)
					}
				} else if errors.Is(tc.err, keysigner.ErrUnavailable) {
					got, ok := errs.ProblemOf(err)
					if !ok || got.Category != errs.CategoryAuthentication || got.Subtype != errs.SubtypeClientAssertionFailed ||
						!strings.Contains(got.Hint, "outside the sandbox") {
						t.Fatalf("unavailable application signer = %+v, want authentication/client_assertion_failed with sandbox hint", got)
					}
				}
				if len(proof.keys) != 0 {
					t.Fatalf("uncommitted proof keys retained: %d", len(proof.keys))
				}
			}
		})
	}
}

func TestFetchTATPrivateKeyJWTLocalKeyPairWithDPoP(t *testing.T) {
	for _, tc := range []struct {
		name     string
		mode     core.DPoPMode
		fallback bool
	}{
		{"required", core.DPoPModeRequired, false},
		{"preferred fallback", core.DPoPModePreferred, true},
		{"disabled", core.DPoPModeDisabled, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ca := privateKeyJWTTestClient(t)
			ca.AppSecret = "must-not-send"
			local := ca.AssertionProvider.(*auth.LocalAssertionProvider)
			public, err := local.Signer.PublicKey(context.Background(), keysigner.KeyRef{Label: local.KeyLabel})
			if err != nil {
				t.Fatal(err)
			}
			kid, err := keysigner.PublicKeyThumbprint(public)
			if err != nil {
				t.Fatal(err)
			}
			store := dpop.NewKeyStore(tatDPoPMetadata{}, newTATTestSigner())
			calls := 0
			seen := map[string]bool{}
			client := &http.Client{Transport: tatRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				body := `{"code":0,"data":{"now":"` + strconv.FormatInt(time.Now().Unix(), 10) + `"}}`
				if req.URL.Path != dpop.HeartbeatPath {
					calls++
					if req.URL.String() != core.ResolveEndpoints(core.BrandFeishu).Accounts+core.OAuthTokenV3Path {
						t.Fatalf("private_key_jwt_local_keypair TAT endpoint changed: %s", req.URL)
					}
					if err := req.ParseForm(); err != nil {
						t.Fatal(err)
					}
					form := req.PostForm
					if form.Has("client_secret") || req.Header.Get("Authorization") != "" || form.Get("grant_type") != jwt.GrantTypeJWTBearer ||
						form.Get("client_assertion_type") != jwt.ClientAssertionType || form.Get("client_id") != ca.AppID {
						t.Fatal("incorrect private-key JWT token request")
					}
					parts := strings.Split(form.Get("client_assertion"), ".")
					if len(parts) != 3 {
						t.Fatal("missing assertion")
					}
					h, err := base64.RawURLEncoding.DecodeString(parts[0])
					if err != nil {
						t.Fatal(err)
					}
					var header map[string]any
					if err := json.Unmarshal(h, &header); err != nil {
						t.Fatal(err)
					}
					if header["kid"] != kid || header["typ"] != "JWT" {
						t.Fatal("wrong application key")
					}
					for _, jwt := range []string{form.Get("client_assertion"), req.Header.Get(dpop.ProofHeader)} {
						if jwt == "" {
							continue
						}
						if seen[jwt] {
							t.Fatal("JWT was reused on retry")
						}
						seen[jwt] = true
					}
					wantProof := tc.mode != core.DPoPModeDisabled && (!tc.fallback || calls <= 3)
					if (req.Header.Get(dpop.ProofHeader) != "") != wantProof {
						t.Fatal("incorrect DPoP policy")
					}
					if tc.fallback && calls <= 3 {
						body = `{"error":"` + dpop.InvalidProofOAuthError + `"}`
					} else {
						tokenType := "Bearer"
						if wantProof {
							tokenType = dpop.TokenType
						}
						body = `{"access_token":"tenant-token","expires_in":120,"token_type":"` + tokenType + `"}`
					}
				}
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
			})}
			token, err := fetchTAT(context.Background(), client, core.BrandFeishu, ca, tc.mode, auth.ProofProviderConfig{}, store)
			if err != nil || token == nil || token.AccessToken != "tenant-token" || token.ExpiresIn != 120 {
				t.Fatalf("TAT = (%+v, %v)", token, err)
			}
			wantCalls := 1
			if tc.fallback {
				wantCalls = 4
			}
			if calls != wantCalls {
				t.Fatalf("calls=%d, want %d", calls, wantCalls)
			}
			if tc.mode == core.DPoPModeRequired {
				if token.DPoP == nil {
					t.Fatal("required TAT lost binding")
				}
				jkt, err := token.DPoP.Key().Thumbprint()
				if err != nil || kid == jkt {
					t.Fatal("application key reused for token binding")
				}
			} else if token.DPoP != nil {
				t.Fatal("Bearer fallback kept DPoP binding")
			}
		})
	}
}

func TestDefaultTokenProviderPrivateKeyJWTQueriesTerminal(t *testing.T) {
	t.Setenv("LARKSUITE_CLI_CONFIG_DIR", t.TempDir())
	t.Setenv("LARKSUITE_CLI_DATA_DIR", t.TempDir())
	t.Setenv("HOME", t.TempDir())

	public, private, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	der, err := x509.MarshalPKCS8PrivateKey(private)
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "app.pem")
	require.NoError(t, vfs.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), 0600))
	const appID, user = "cli-keyless", "test-user"
	require.NoError(t, core.SaveMultiAppConfig(&core.MultiAppConfig{Apps: []core.AppConfig{{
		AppId: appID, Brand: core.BrandFeishu, AuthMethod: core.AuthMethodPrivateKeyJWTLocalKeyPair,
		KeyRef: &core.KeyRef{Source: core.KeySourceFile, ID: path}, DPoPMode: core.DPoPModeDisabled,
		AppSecret: core.SecretInput{Ref: &core.SecretRef{Source: "file", ID: filepath.Join(t.TempDir(), "unused-secret")}},
		Users:     []core.AppUser{{UserOpenId: user}},
	}}}))
	for _, kind := range []TokenType{TokenTypeTAT, TokenTypeUAT} {
		t.Run(string(kind), func(t *testing.T) {
			if kind == TokenTypeUAT {
				if runtime.GOOS == "windows" {
					t.Skip("Windows UAT storage uses the host registry")
				}
				keyring.MockInit()
				now := time.Now()
				require.NoError(t, auth.SetStoredToken(&auth.StoredUAToken{
					AppId: appID, UserOpenId: user, AccessToken: "old-access", RefreshToken: "old-refresh",
					ExpiresAt: now.Add(-time.Minute).UnixMilli(), RefreshExpiresAt: now.Add(time.Hour).UnixMilli(),
				}))
			}
			rt := &stubRoundTripper{respCode: 200, respBody: `{"access_token":"new-access","expires_in":7200,"token_type":"Bearer"}`}
			var requests []string
			var terminalForm url.Values
			client := &http.Client{Transport: tatRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				requests = append(requests, req.URL.Path)
				if req.URL.Path == auth.PathDeviceFlowConfiguration {
					body, err := io.ReadAll(req.Body)
					require.NoError(t, err)
					terminalForm, err = url.ParseQuery(string(body))
					require.NoError(t, err)
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     make(http.Header),
						Body:       io.NopCloser(strings.NewReader(`{"client_assertion_config_list":[]}`)),
						Request:    req,
					}, nil
				}
				return rt.RoundTrip(req)
			})}
			account := NewDefaultAccountProvider(nil, "", core.ProfileFromConfig)
			provider := NewDefaultTokenProvider(account, func() (*http.Client, error) { return client, nil }, io.Discard)
			result, err := provider.ResolveToken(context.Background(), TokenSpec{Type: kind})
			require.NoError(t, err)
			require.Equal(t, "new-access", result.Token)
			require.Equal(t, []string{auth.PathDeviceFlowConfiguration, core.OAuthTokenV3Path}, requests)

			require.Equal(t, appID, terminalForm.Get("client_id"))
			require.False(t, terminalForm.Has("client_secret"))
			require.Equal(t, jwt.ClientAssertionType, terminalForm.Get("client_assertion_type"))
			tParts := strings.Split(terminalForm.Get("client_assertion"), ".")
			require.Len(t, tParts, 3)
			tSig, err := base64.RawURLEncoding.DecodeString(tParts[2])
			require.NoError(t, err)
			require.True(t, ed25519.Verify(public, []byte(tParts[0]+"."+tParts[1]), tSig))

			fields := make(map[string]string)
			if kind == TokenTypeTAT {
				require.Equal(t, dpop.LocalKeyProviderName, result.ClientAssertionProvider)
				form, err := url.ParseQuery(rt.gotBody)
				require.NoError(t, err)
				for name := range form {
					fields[name] = form.Get(name)
				}
				require.Equal(t, jwt.GrantTypeJWTBearer, fields["grant_type"])
			} else {
				require.NoError(t, json.Unmarshal([]byte(rt.gotBody), &fields))
				require.Equal(t, "refresh_token", fields["grant_type"])
				require.Equal(t, "old-refresh", fields["refresh_token"])
			}
			require.NotContains(t, fields, "client_secret")
			require.Equal(t, jwt.ClientAssertionType, fields["client_assertion_type"])
			parts := strings.Split(fields["client_assertion"], ".")
			require.Len(t, parts, 3)
			signature, err := base64.RawURLEncoding.DecodeString(parts[2])
			require.NoError(t, err)
			require.True(t, ed25519.Verify(public, []byte(parts[0]+"."+parts[1]), signature))
		})
	}
}

func TestFetchTAT_Success(t *testing.T) {
	const statusMessage = "Some scopes were silently trimmed"
	rt := &stubRoundTripper{
		respCode: 200,
		respBody: `{"code":0,"access_token":"t-abc","token_type":"Bearer","expires_in":7200,"status_message":"Some scopes were silently trimmed"}`,
	}
	hc := &http.Client{Transport: rt}

	token, err := FetchTAT(context.Background(), hc, core.BrandFeishu, auth.ClientAuth{AppID: "cli_app", AppSecret: "secret_x"}, core.DPoPModeDisabled, auth.TerminalPolicy{}, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if token.AccessToken != "t-abc" || token.StatusMessage != statusMessage {
		t.Errorf("result = (%q, %q), want token and status message", token.AccessToken, token.StatusMessage)
	}
	if rt.gotReq.URL.String() != "https://accounts.feishu.cn/oauth/v3/token" {
		t.Errorf("url = %s", rt.gotReq.URL.String())
	}
	if ct := rt.gotReq.Header.Get("Content-Type"); ct != "application/x-www-form-urlencoded" {
		t.Errorf("Content-Type = %q, want application/x-www-form-urlencoded", ct)
	}
	// client_secret_post: grant_type + client_id + client_secret in the form body.
	for _, want := range []string{"grant_type=client_credentials", "client_id=cli_app", "client_secret=secret_x"} {
		if !strings.Contains(rt.gotBody, want) {
			t.Errorf("request body missing %q: %s", want, rt.gotBody)
		}
	}
}

func TestFetchTATDPoPPolicyAndKeyLifetime(t *testing.T) {
	heartbeat := `{"code":0,"data":{"now":"` + strconv.FormatInt(time.Now().Unix(), 10) + `"}}`
	for _, tc := range []struct {
		name           string
		mode           core.DPoPMode
		heartbeat      string
		wantDPoP       bool
		wantTokenCalls int
		wantErrSubtype errs.Subtype
	}{
		{name: "required", mode: core.DPoPModeRequired, heartbeat: heartbeat, wantDPoP: true, wantTokenCalls: 1},
		{name: "preferred clock failure keeps DPoP", mode: core.DPoPModePreferred, heartbeat: `{}`, wantDPoP: true, wantTokenCalls: 1},
		{name: "required clock failure", mode: core.DPoPModeRequired, heartbeat: `{}`, wantDPoP: true, wantTokenCalls: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("LARKSUITE_CLI_CONFIG_DIR", t.TempDir())
			signer := newTATTestSigner()
			signer.probeErr = keysigner.ErrUnlockRequired
			store := dpop.NewKeyStore(tatDPoPMetadata{}, signer)
			var heartbeatCalls, tokenCalls int
			client := &http.Client{Transport: tatRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				body := tc.heartbeat
				switch req.URL.Path {
				case dpop.HeartbeatPath:
					heartbeatCalls++
					if req.Header.Get(dpop.ProofHeader) != "" {
						t.Fatal("clock synchronization sent a DPoP proof")
					}
				case core.OAuthTokenV3Path:
					tokenCalls++
					hasProof := req.Header.Get(dpop.ProofHeader) != ""
					if hasProof != tc.wantDPoP {
						t.Fatalf("token request proof present = %v, want %v", hasProof, tc.wantDPoP)
					}
					tokenType := "Bearer"
					if tc.wantDPoP {
						tokenType = dpop.TokenType
					}
					body = `{"code":0,"access_token":"tenant-token","token_type":"` + tokenType + `","expires_in":7200}`
				default:
					t.Fatalf("unexpected request path %q", req.URL.Path)
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(body)),
					Request:    req,
				}, nil
			})}

			token, err := fetchTAT(context.Background(), client, core.BrandFeishu,
				auth.ClientAuth{AppID: "cli-dpop", AppSecret: "secret"}, tc.mode, auth.ProofProviderConfig{}, store)
			if tc.wantErrSubtype != "" {
				problem, ok := errs.ProblemOf(err)
				if token != nil || !ok || problem.Subtype != tc.wantErrSubtype || tokenCalls != 0 {
					t.Fatalf("fetchTAT() = (%+v, %v), token calls = %d", token, err, tokenCalls)
				}
				return
			}
			if err != nil || token == nil || (token.DPoP != nil) != tc.wantDPoP ||
				heartbeatCalls != 1 || tokenCalls != tc.wantTokenCalls {
				t.Fatalf("fetchTAT() = (%+v, %v), heartbeat=%d token=%d", token, err, heartbeatCalls, tokenCalls)
			}
			if (token.clockSyncErr != nil) != (tc.heartbeat == `{}`) {
				t.Fatal("clock synchronization warning was lost")
			}
			keyID := tatDPoPKeyID(core.BrandFeishu, "cli-dpop") + "-" + signer.Name()
			_, loadErr := store.Load(context.Background(), keyID)
			if tc.wantDPoP && loadErr != nil {
				t.Fatalf("committed DPoP key was not retained: %v", loadErr)
			}
			if !tc.wantDPoP && !errors.Is(loadErr, dpop.ErrKeyNotFound) {
				t.Fatalf("uncommitted fallback key was retained: %v", loadErr)
			}
		})
	}
}

func TestRequestTATRecoversClockOnceAndRejectsBindingDowngrade(t *testing.T) {
	store := newTATDPoPStore(t)
	key, err := store.Ensure(context.Background(), "clock-recovery")
	if err != nil {
		t.Fatal(err)
	}
	if err := key.Save(context.Background()); err != nil {
		t.Fatal(err)
	}
	serverTime := time.Now().Add(2 * time.Minute).UTC().Format(http.TimeFormat)
	var proofs []string
	client := &http.Client{Transport: tatRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		proofs = append(proofs, req.Header.Get(dpop.ProofHeader))
		body := invalidProofTATResponse
		header := http.Header{"Date": []string{serverTime}}
		if len(proofs) == 2 {
			body = `{"code":0,"access_token":"tenant-token","token_type":"DPoP","expires_in":7200}`
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     header,
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    req,
		}, nil
	})}
	token, err := requestTAT(context.Background(), client, core.BrandFeishu,
		auth.ClientAuth{AppID: "cli-dpop", AppSecret: "secret"}, key, nil, false, 0)
	if err != nil || token == nil || token.DPoP == nil || len(proofs) != 2 ||
		proofs[0] == "" || proofs[0] == proofs[1] || key.Clock().State().SyncedAtMillis == 0 {
		t.Fatalf("clock recovery = (%+v, %v), proofs=%d state=%+v", token, err, len(proofs), key.Clock().State())
	}

	for _, tc := range []struct {
		name      string
		tokenType string
		key       *dpop.Key
		subtype   errs.Subtype
	}{
		{name: "proof cannot yield bearer", tokenType: "Bearer", key: key, subtype: errs.SubtypeDPoPRequired},
		{name: "unbound request cannot accept DPoP", tokenType: dpop.TokenType, subtype: errs.SubtypeDPoPKeyMissing},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &http.Client{Transport: tatRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				body := `{"code":0,"access_token":"tenant-token","token_type":"` + tc.tokenType + `","expires_in":7200}`
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header),
					Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
			})}
			token, err := requestTAT(context.Background(), client, core.BrandFeishu,
				auth.ClientAuth{AppID: "cli-dpop", AppSecret: "secret"}, tc.key, nil, false, 0)
			problem, ok := errs.ProblemOf(err)
			if token != nil || !ok || problem.Subtype != tc.subtype {
				t.Fatalf("requestTAT() = (%+v, %v), want %s", token, err, tc.subtype)
			}
		})
	}
}

func TestFetchTATAcceptsBearerTokenTypeInPreferred(t *testing.T) {
	store := newTATDPoPStore(t)
	var heartbeatCalls, tokenCalls int
	client := &http.Client{Transport: tatRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		body := `{"code":0,"data":{"now":"` + strconv.FormatInt(time.Now().Unix(), 10) + `"}}`
		switch req.URL.Path {
		case dpop.HeartbeatPath:
			heartbeatCalls++
		case core.OAuthTokenV3Path:
			tokenCalls++
			if req.Header.Get(dpop.ProofHeader) == "" {
				t.Fatal("DPoP request omitted proof before Bearer downgrade")
			}
			body = `{"code":0,"access_token":"bearer-token","token_type":"Bearer","expires_in":7200}`
		default:
			t.Fatalf("unexpected request path %q", req.URL.Path)
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    req,
		}, nil
	})}

	token, err := fetchTAT(context.Background(), client, core.BrandFeishu, auth.ClientAuth{AppID: "server-bearer", AppSecret: "secret"}, core.DPoPModePreferred, auth.ProofProviderConfig{}, store)
	if err != nil || token == nil || token.AccessToken != "bearer-token" || token.DPoP != nil ||
		!strings.Contains(token.bearerWarning, "returned a Bearer tenant token for a DPoP request") {
		t.Fatalf("fetchTAT server Bearer downgrade = (%+v, %v)", token, err)
	}
	if heartbeatCalls != 1 || tokenCalls != 1 {
		t.Fatalf("requests: heartbeat=%d token=%d", heartbeatCalls, tokenCalls)
	}
	keyID := tatDPoPKeyID(core.BrandFeishu, "server-bearer") + "-" + keysigner.SoftwareSignerName
	if _, err := store.Load(context.Background(), keyID); !errors.Is(err, dpop.ErrKeyNotFound) {
		t.Fatalf("uncommitted key was retained after Bearer downgrade: %v", err)
	}
}

func TestFetchTATLocalFailureBeforeRequestFallsBack(t *testing.T) {
	for _, tc := range []struct {
		name      string
		signErr   error
		deleteErr error
	}{
		{name: "unavailable", signErr: keysigner.ErrUnavailable},
		{name: "hard failure", signErr: errors.New("sign denied")},
		{name: "hard failure with cleanup failure", signErr: errors.New("sign denied"), deleteErr: errors.New("cleanup denied")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("LARKSUITE_CLI_CONFIG_DIR", t.TempDir())
			signer := newTATTestSigner()
			signer.signErr = tc.signErr
			signer.deleteErr = tc.deleteErr
			store := dpop.NewKeyStore(tatDPoPMetadata{}, signer)
			tokenCalls := 0
			client := &http.Client{Transport: tatRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				body := `{"code":0,"data":{"now":"` + strconv.FormatInt(time.Now().Unix(), 10) + `"}}`
				if req.URL.Path == core.OAuthTokenV3Path {
					tokenCalls++
					if req.Header.Get(dpop.ProofHeader) != "" {
						t.Fatal("fallback request carried proof")
					}
					body = `{"code":0,"access_token":"bearer-token","expires_in":7200,"token_type":"Bearer"}`
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(body)),
					Request:    req,
				}, nil
			})}

			if tc.deleteErr != nil {
				provider := dpop.NewLocalKeyProvider(store)
				key, _, err := provider.GenerateDPoPKey(context.Background(), tatDPoPKeyID(core.BrandFeishu, "proof-failure"))
				if err != nil {
					t.Fatal(err)
				}
				if err := key.Save(context.Background()); err != nil {
					t.Fatal(err)
				}
				delete(signer.keys, key.ID())
				_, err = fetchTAT(context.Background(), client, core.BrandFeishu, auth.ClientAuth{AppID: "proof-failure", AppSecret: "secret"}, core.DPoPModeRequired, auth.ProofProviderConfig{}, store)
				problem, ok := errs.ProblemOf(err)
				if !ok || problem.Subtype != errs.SubtypeDPoPKeyMissing || !errors.Is(err, tc.deleteErr) ||
					problem.Hint == "" || strings.Contains(problem.Hint, "auth login") || tokenCalls != 0 {
					t.Fatalf("required failure = %v, token calls = %d", err, tokenCalls)
				}
			} else {
				_, err := fetchTAT(context.Background(), client, core.BrandFeishu, auth.ClientAuth{AppID: "proof-failure", AppSecret: "secret"}, core.DPoPModeRequired, auth.ProofProviderConfig{}, store)
				p, ok := errs.ProblemOf(err)
				if !ok || p.Subtype != errs.SubtypeDPoPProofFailed || !errors.Is(err, tc.signErr) || !strings.Contains(p.Hint, "outside the sandbox") || tokenCalls != 0 {
					t.Fatalf("required signing failure = %+v, token calls = %d", p, tokenCalls)
				}
			}
			token, err := fetchTAT(context.Background(), client, core.BrandFeishu, auth.ClientAuth{AppID: "proof-failure", AppSecret: "secret"}, core.DPoPModePreferred, auth.ProofProviderConfig{}, store)
			if err != nil || token == nil || token.AccessToken != "bearer-token" || token.DPoP != nil ||
				!strings.Contains(token.bearerWarning, "Local DPoP setup or signing failed") || !strings.Contains(token.bearerWarning, "Bearer") ||
				!strings.Contains(token.bearerWarning, "outside the sandbox") {
				t.Fatalf("fetchTAT proof failure fallback = (%+v, %v)", token, err)
			}
			if tokenCalls != 1 {
				t.Fatalf("token requests = %d, want one Bearer fallback request", tokenCalls)
			}
		})
	}
}

// invalid_client (wrong app_id/app_secret on the client_credentials grant) is a
// deterministic client-side rejection that FetchTAT routes to
// classifyTATResponseCode as CategoryConfig / SubtypeInvalidClient — the same
// typed error doResolveTAT (and thus every token-resolving command) returns.
// The v3 endpoint reports it as HTTP 400 with the OAuth2 error body (wrong
// secret → code 20002, unknown app → code 20048).
func TestFetchTAT_InvalidClient_ConfigInvalidClient(t *testing.T) {
	rt := &stubRoundTripper{respCode: 400, respBody: `{"error":"invalid_client","error_description":"The client secret is invalid.","code":20002}`}
	hc := &http.Client{Transport: rt}

	token, err := FetchTAT(context.Background(), hc, core.BrandFeishu, auth.ClientAuth{AppID: "cli_app", AppSecret: "secret_x"}, core.DPoPModeDisabled, auth.TerminalPolicy{}, nil)
	if err == nil {
		t.Fatal("expected error for invalid_client")
	}
	if token != nil {
		t.Errorf("token = %+v, want nil", token)
	}
	var cfgErr *errs.ConfigError
	if !errors.As(err, &cfgErr) {
		t.Fatalf("error not *errs.ConfigError: %T %v", err, err)
	}
	if cfgErr.Category != errs.CategoryConfig {
		t.Errorf("Category = %q, want %q", cfgErr.Category, errs.CategoryConfig)
	}
	if cfgErr.Subtype != errs.SubtypeInvalidClient {
		t.Errorf("Subtype = %q, want %q", cfgErr.Subtype, errs.SubtypeInvalidClient)
	}
}

// An unknown numeric code must not hide a recognized OAuth rejection.
func TestFetchTAT_OtherClientError_Typed(t *testing.T) {
	rt := &stubRoundTripper{respCode: 400, respBody: `{"code":20068,"error":"invalid_scope","error_description":"unauthorized scope"}`}
	hc := &http.Client{Transport: rt}

	_, err := FetchTAT(context.Background(), hc, core.BrandFeishu, auth.ClientAuth{AppID: "cli_app", AppSecret: "secret_x"}, core.DPoPModeDisabled, auth.TerminalPolicy{}, nil)
	if err == nil {
		t.Fatal("expected error for invalid_scope")
	}
	if !errs.IsTyped(err) {
		t.Fatalf("expected a typed errs.* error, got %T %v", err, err)
	}
	problem, _ := errs.ProblemOf(err)
	if problem.Category != errs.CategoryAPI || problem.Subtype != errs.SubtypeInvalidScope || problem.Code != 20068 {
		t.Fatalf("error = %+v, want api/invalid_scope code=20068", problem)
	}
}

// OAuth rejections without numeric codes must not become empty-token successes.
func TestFetchTAT_OtherClientError_CodeZero_Typed(t *testing.T) {
	rt := &stubRoundTripper{respCode: 400, respBody: `{"error":"invalid_scope","error_description":"the requested scope is not granted"}`}
	hc := &http.Client{Transport: rt}

	tok, err := FetchTAT(context.Background(), hc, core.BrandFeishu, auth.ClientAuth{AppID: "cli_app", AppSecret: "secret_x"}, core.DPoPModeDisabled, auth.TerminalPolicy{}, nil)
	if err == nil {
		t.Fatal("expected non-nil error for code-0 invalid_scope (must not return empty token + nil error)")
	}
	if tok != nil {
		t.Errorf("token = %+v, want nil", tok)
	}
	if !errs.IsTyped(err) {
		t.Fatalf("expected a typed errs.* error, got %T %v", err, err)
	}
}

// A gateway-style {code, msg} error (no OAuth error / error_description fields)
// must still surface its msg on the typed error, not degrade to a generic
// "API error: [code]". Guards the legacy-msg fallback in FetchTAT.
func TestFetchTAT_LarkStyleMsg_FallsBackOnTypedError(t *testing.T) {
	rt := &stubRoundTripper{respCode: 400, respBody: `{"code":99999,"msg":"app ticket invalid"}`}
	hc := &http.Client{Transport: rt}

	_, err := FetchTAT(context.Background(), hc, core.BrandFeishu, auth.ClientAuth{AppID: "cli_app", AppSecret: "secret_x"}, core.DPoPModeDisabled, auth.TerminalPolicy{}, nil)
	if err == nil {
		t.Fatal("expected error for {code, msg} response")
	}
	if !errs.IsTyped(err) {
		t.Fatalf("expected a typed errs.* error, got %T %v", err, err)
	}
	if !strings.Contains(err.Error(), "app ticket invalid") {
		t.Errorf("typed error must carry the Lark msg, got: %v", err)
	}
}

// Transient server-side failures (5xx / server_error) are NOT deterministic
// credential rejections — they must stay UNTYPED so a probe caller treats them
// as upstream noise and stays silent (and retryers can back off).
func TestFetchTAT_ServerError_Untyped(t *testing.T) {
	rt := &stubRoundTripper{respCode: 500, respBody: `{"code":20050,"error":"server_error","error_description":"please retry"}`}
	hc := &http.Client{Transport: rt}

	_, err := FetchTAT(context.Background(), hc, core.BrandFeishu, auth.ClientAuth{AppID: "cli_app", AppSecret: "secret_x"}, core.DPoPModeDisabled, auth.TerminalPolicy{}, nil)
	if err == nil {
		t.Fatal("expected error for server_error")
	}
	if errs.IsTyped(err) {
		t.Errorf("server_error must be UNTYPED (transient), got typed %T %v", err, err)
	}
}

// HTTP 429 is actionable even while fetching TAT: surface a typed rate-limit
// error and carry the platform reset interval instead of misreporting a bad
// credential or returning an opaque transient error.
func TestFetchTAT_HTTP429_TypedRateLimit(t *testing.T) {
	tests := []struct {
		name      string
		body      string
		header    http.Header
		wantCode  int
		wantDelay int
	}{
		{
			name:      "platform envelope",
			body:      `{"code":99991400,"error":"too_many_requests","error_description":"rate limit exceeded"}`,
			header:    http.Header{"X-Ogw-Ratelimit-Reset": []string{"8"}, "Retry-After": []string{"4"}},
			wantCode:  99991400,
			wantDelay: 8,
		},
		{
			name:      "standard retry-after fallback",
			body:      `{"error":"too_many_requests"}`,
			header:    http.Header{"Retry-After": []string{"4"}},
			wantCode:  http.StatusTooManyRequests,
			wantDelay: 4,
		},
		{
			name:      "non-JSON gateway response",
			body:      "rate limit exceeded",
			wantCode:  http.StatusTooManyRequests,
			wantDelay: 0,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rt := &stubRoundTripper{
				respCode:   http.StatusTooManyRequests,
				respBody:   tc.body,
				respHeader: tc.header,
			}
			hc := &http.Client{Transport: rt}

			_, err := FetchTAT(context.Background(), hc, core.BrandFeishu, auth.ClientAuth{AppID: "cli_app", AppSecret: "secret_x"}, core.DPoPModeDisabled, auth.TerminalPolicy{}, nil)
			var apiErr *errs.APIError
			if !errors.As(err, &apiErr) {
				t.Fatalf("HTTP 429 error = %T %v, want *errs.APIError", err, err)
			}
			if apiErr.Subtype != errs.SubtypeRateLimit || !apiErr.Retryable {
				t.Fatalf("problem = %+v, want retryable api/rate_limit", apiErr.Problem)
			}
			if apiErr.Code != tc.wantCode {
				t.Fatalf("code = %d, want %d", apiErr.Code, tc.wantCode)
			}
			if apiErr.RetryAfterSeconds != tc.wantDelay {
				t.Fatalf("retry_after_seconds = %v, want %d", apiErr.RetryAfterSeconds, tc.wantDelay)
			}
			if !strings.Contains(apiErr.Hint, "exponential backoff with jitter") {
				t.Fatalf("hint = %q, want backoff guidance", apiErr.Hint)
			}
		})
	}
}

// OAuth slow_down without HTTP 429 remains an ambiguous transient response;
// it has no OpenAPI reset header from which to produce precise retry metadata.
func TestFetchTAT_OAuthSlowDown_Untyped(t *testing.T) {
	rt := &stubRoundTripper{respCode: 200, respBody: `{"error":"slow_down","error_description":"polling too fast"}`}
	hc := &http.Client{Transport: rt}

	_, err := FetchTAT(context.Background(), hc, core.BrandFeishu, auth.ClientAuth{AppID: "cli_app", AppSecret: "secret_x"}, core.DPoPModeDisabled, auth.TerminalPolicy{}, nil)
	if err == nil {
		t.Fatal("expected error for slow_down")
	}
	if errs.IsTyped(err) {
		t.Errorf("slow_down without HTTP 429 must stay untyped, got %T %v", err, err)
	}
}

// Non-2xx HTTP with a non-JSON body is ambiguous (not a structured OAuth
// rejection) — it must stay UNTYPED so a probe caller treats it as upstream
// noise and stays silent.
func TestFetchTAT_HTTPNon200_Untyped(t *testing.T) {
	for _, code := range []int{401, 403, 500, 503} {
		rt := &stubRoundTripper{respCode: code, respBody: `whatever`}
		hc := &http.Client{Transport: rt}
		_, err := FetchTAT(context.Background(), hc, core.BrandFeishu, auth.ClientAuth{AppID: "cli_app", AppSecret: "secret_x"}, core.DPoPModeDisabled, auth.TerminalPolicy{}, nil)
		if err == nil {
			t.Fatalf("HTTP %d: expected error", code)
		}
		if errs.IsTyped(err) {
			t.Errorf("HTTP %d: must be UNTYPED (ambiguous), got typed %T %v", code, err, err)
		}
	}
}

func TestFetchTAT_TransportError_Untyped(t *testing.T) {
	sentinel := errors.New("network down")
	rt := &stubRoundTripper{err: sentinel}
	hc := &http.Client{Transport: rt}

	_, err := FetchTAT(context.Background(), hc, core.BrandFeishu, auth.ClientAuth{AppID: "cli_app", AppSecret: "secret_x"}, core.DPoPModeDisabled, auth.TerminalPolicy{}, nil)
	if err == nil {
		t.Fatal("expected error")
	}
	if errs.IsTyped(err) {
		t.Errorf("transport error must be UNTYPED, got typed %T", err)
	}
	if !errors.Is(err, sentinel) {
		t.Errorf("error chain missing sentinel: %v", err)
	}
}

func TestFetchTAT_ParseError_Untyped(t *testing.T) {
	rt := &stubRoundTripper{respCode: 200, respBody: `not json`}
	hc := &http.Client{Transport: rt}

	_, err := FetchTAT(context.Background(), hc, core.BrandFeishu, auth.ClientAuth{AppID: "cli_app", AppSecret: "secret_x"}, core.DPoPModeDisabled, auth.TerminalPolicy{}, nil)
	if err == nil {
		t.Fatal("expected parse error")
	}
	if errs.IsTyped(err) {
		t.Errorf("parse error must be UNTYPED, got typed %T", err)
	}
}

func TestFetchTAT_BrandRouting(t *testing.T) {
	tests := []struct {
		brand   core.LarkBrand
		wantURL string
	}{
		{core.BrandFeishu, "https://accounts.feishu.cn/oauth/v3/token"},
		{core.BrandLark, "https://accounts.larksuite.com/oauth/v3/token"},
	}
	for _, tc := range tests {
		t.Run(string(tc.brand), func(t *testing.T) {
			rt := &stubRoundTripper{respCode: 200, respBody: `{"code":0,"access_token":"t","token_type":"Bearer","expires_in":7200}`}
			hc := &http.Client{Transport: rt}
			if _, err := FetchTAT(context.Background(), hc, tc.brand, auth.ClientAuth{AppID: "a", AppSecret: "b"}, core.DPoPModeDisabled, auth.TerminalPolicy{}, nil); err != nil {
				t.Fatal(err)
			}
			if got := rt.gotReq.URL.String(); got != tc.wantURL {
				t.Errorf("url = %s, want %s", got, tc.wantURL)
			}
		})
	}
}

func TestFetchTAT_ContextCanceled(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer srv.Close()

	rt := &urlRewriteRT{base: srv.URL}
	hc := &http.Client{Transport: rt}

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // pre-canceled

	_, err := FetchTAT(ctx, hc, core.BrandFeishu, auth.ClientAuth{AppID: "a", AppSecret: "b"}, core.DPoPModeDisabled, auth.TerminalPolicy{}, nil)
	if err == nil {
		t.Fatal("expected error for canceled context")
	}
	if errs.IsTyped(err) {
		t.Errorf("canceled context must be UNTYPED, got typed %T", err)
	}
	if !errors.Is(err, context.Canceled) {
		t.Errorf("error chain missing context.Canceled: %v", err)
	}
}

// urlRewriteRT forwards requests to a fixed base URL (test server).
type urlRewriteRT struct{ base string }

func (r *urlRewriteRT) RoundTrip(req *http.Request) (*http.Response, error) {
	newURL := r.base + req.URL.Path
	req2, err := http.NewRequestWithContext(req.Context(), req.Method, newURL, req.Body)
	if err != nil {
		return nil, err
	}
	req2.Header = req.Header
	return http.DefaultTransport.RoundTrip(req2)
}

func TestFetchTATRepeatedProofFallback(t *testing.T) {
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
		{"other rejection", core.DPoPModePreferred, []string{dpop.InvalidProofOAuthError, "invalid_client"}, false, false, true},
		{"canceled", core.DPoPModePreferred, []string{dpop.InvalidProofOAuthError, dpop.InvalidProofOAuthError, dpop.InvalidProofOAuthError}, true, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newTATDPoPStore(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			calls := 0
			proofs := map[string]bool{}
			client := &http.Client{Transport: tatRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				body := `{"data":{"now":"` + strconv.FormatInt(time.Now().Unix(), 10) + `"}}`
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
						if _, err := store.Load(ctx, tatDPoPKeyID(core.BrandFeishu, "fallback")+"-"+keysigner.SoftwareSignerName); !errors.Is(err, dpop.ErrKeyNotFound) {
							t.Fatalf("key not rolled back before fallback: %v", err)
						}
					} else {
						if proof == "" || proofs[proof] {
							t.Fatal("missing or reused proof")
						}
						proofs[proof] = true
					}
					body = `{"error":"` + response + `","code":` + strconv.Itoa(dpop.ClockSkewErrorCode) + `}`
					if response == "Bearer" || response == "DPoP" {
						body = `{"access_token":"token","expires_in":7200,"token_type":"` + response + `"}`
					}
					if tc.cancel && calls == len(tc.responses) {
						cancel()
					}
				}
				header := http.Header{}
				if tc.name != "without Date" {
					header.Set("Date", time.Now().UTC().Format(http.TimeFormat))
				} else {
					body = strings.ReplaceAll(body, `,"code":`+strconv.Itoa(dpop.ClockSkewErrorCode), "")
				}
				return &http.Response{StatusCode: 200, Header: header, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
			})}
			token, err := fetchTAT(ctx, client, core.BrandFeishu, auth.ClientAuth{AppID: "fallback", AppSecret: "secret"}, tc.mode, auth.ProofProviderConfig{}, store)
			if calls != len(tc.responses) || (err != nil) != tc.wantError {
				t.Fatalf("calls=%d token=%+v err=%v", calls, token, err)
			}
			if !tc.wantError && (token == nil || (token.DPoP == nil) != tc.wantBearer ||
				strings.Contains(token.bearerWarning, "outside the sandbox") ||
				strings.Contains(token.bearerWarning, dpop.InvalidProofOAuthError) != tc.wantBearer) {
				t.Fatalf("unexpected token: %+v", token)
			}
		})
	}
}

func TestFetchTATCleanupFailureDoesNotBlockBearerFallback(t *testing.T) {
	t.Setenv("LARKSUITE_CLI_CONFIG_DIR", t.TempDir())
	signer := newTATTestSigner()
	store := dpop.NewKeyStore(tatDPoPMetadata{}, signer)
	calls := 0
	client := &http.Client{Transport: tatRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		body := `{"code":0,"data":{"now":"` + strconv.FormatInt(time.Now().Unix(), 10) + `"}}`
		if req.URL.Path == core.OAuthTokenV3Path {
			calls++
			proof := req.Header.Get(dpop.ProofHeader)
			switch calls {
			case 1, 2, 3:
				if proof == "" {
					t.Fatal("DPoP retry omitted proof")
				}
				body = invalidProofTATResponse
				if calls == 3 {
					signer.deleteErr = errors.New("cleanup denied")
				}
			case 4:
				if proof != "" {
					t.Fatal("Bearer fallback carried proof")
				}
				if len(signer.keys) == 0 {
					t.Fatal("test did not exercise cleanup failure")
				}
				body = `{"code":0,"access_token":"bearer-token","expires_in":7200,"token_type":"Bearer"}`
			default:
				t.Fatal("unexpected extra token request")
			}
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Date": []string{time.Now().UTC().Format(http.TimeFormat)}},
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    req,
		}, nil
	})}

	token, err := fetchTAT(context.Background(), client, core.BrandFeishu, auth.ClientAuth{AppID: "cleanup", AppSecret: "secret"}, core.DPoPModePreferred, auth.ProofProviderConfig{}, store)
	if err != nil || token == nil || token.AccessToken != "bearer-token" || token.DPoP != nil ||
		!strings.Contains(token.bearerWarning, dpop.InvalidProofOAuthError) {
		t.Fatalf("fetchTAT cleanup fallback = (%+v, %v)", token, err)
	}
	if calls != 4 {
		t.Fatalf("token requests = %d, want 4", calls)
	}
}
