// Copyright (c) 2026 Lark Technologies Pte. Ltd.
// SPDX-License-Identifier: MIT

package auth

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/larksuite/cli/errs"
	larkauth "github.com/larksuite/cli/internal/auth"
	"github.com/larksuite/cli/internal/auth/jwt"
	"github.com/larksuite/cli/internal/cmdutil"
	"github.com/larksuite/cli/internal/core"
	"github.com/larksuite/cli/internal/httpmock"
	"github.com/larksuite/cli/internal/keychain"
	"github.com/zalando/go-keyring"
)

type logoutSecretLookup struct {
	keychain.KeychainAccess
	reads int
}

func (kc *logoutSecretLookup) Get(string, string) (string, error) {
	kc.reads++
	return "", errors.New("unexpected App Secret lookup")
}

func writeTestSigningKey(t *testing.T, path string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestAuthLogoutRun_PrivateKeyJWT(t *testing.T) {
	for _, hint := range []string{"refresh_token", "access_token", "missing_key"} {
		t.Run(hint, func(t *testing.T) {
			keyring.MockInit()
			root := t.TempDir()
			for _, name := range []string{"HOME", "USERPROFILE", "LOCALAPPDATA"} {
				t.Setenv(name, root)
			}
			t.Setenv("LARKSUITE_CLI_CONFIG_DIR", filepath.Join(root, "config"))
			t.Setenv("LARKSUITE_CLI_DATA_DIR", filepath.Join(root, "data"))
			keyPath := filepath.Join(root, "private.pem")
			if hint != "missing_key" {
				writeTestSigningKey(t, keyPath)
			}
			app := core.AppConfig{Name: "keyless", AppId: "cli_keyless", Brand: core.BrandFeishu,
				AuthMethod: core.AuthMethodPrivateKeyJWTLocalKeyPair,
				KeyRef:     &core.KeyRef{Source: core.KeySourceFile, ID: keyPath},
				AppSecret:  core.SecretInput{Ref: &core.SecretRef{Source: "keychain", ID: "must-not-resolve"}},
				Users:      []core.AppUser{{UserOpenId: "ou_keyless"}}}
			other := core.AppConfig{Name: "other", AppId: "cli_other", Brand: core.BrandFeishu,
				Users: []core.AppUser{{UserOpenId: "ou_other"}}}
			if err := core.SaveMultiAppConfig(&core.MultiAppConfig{CurrentApp: "other", Apps: []core.AppConfig{other, app}}); err != nil {
				t.Fatal(err)
			}
			stored := &larkauth.StoredUAToken{AppId: app.AppId, UserOpenId: "ou_keyless", AccessToken: "access-token-to-revoke"}
			if hint != "access_token" {
				stored.RefreshToken = "refresh-token-to-revoke"
			}
			if err := larkauth.SetStoredToken(stored); err != nil {
				t.Fatal(err)
			}
			f, _, _, reg := cmdutil.TestFactory(t, nil)
			f.Invocation.Profile, f.Invocation.ProfileSource = "keyless", core.ProfileFromFlag
			kc := &logoutSecretLookup{}
			f.Keychain = kc
			if hint != "missing_key" {
				reg.Register(&httpmock.Stub{Method: "POST", URL: larkauth.PathOAuthRevoke,
					Body: map[string]interface{}{"code": 0}, BodyFilter: func(body []byte) bool {
						form, err := url.ParseQuery(string(body))
						return err == nil && form.Get("client_id") == app.AppId &&
							form.Get("token") == strings.TrimSuffix(hint, "_token")+"-token-to-revoke" &&
							form.Get("token_type_hint") == hint && form.Get("client_assertion") != "" &&
							form.Get("client_assertion_type") == jwt.ClientAssertionType && !form.Has("client_secret")
					}})
			}
			if err := authLogoutRun(&LogoutOptions{Factory: f, JSON: true}); err != nil {
				t.Fatal(err)
			}
			if kc.reads != 0 {
				t.Fatalf("keyless logout read App Secret %d times", kc.reads)
			}
			if token, err := larkauth.GetStoredToken(app.AppId, "ou_keyless"); err != nil || token != nil {
				t.Fatalf("local token was not cleared: token present=%v error=%v", token != nil, err)
			}
			saved, err := core.LoadMultiAppConfig()
			if err != nil {
				t.Fatal(err)
			}
			if len(saved.FindApp("keyless").Users) != 0 || len(saved.FindApp("other").Users) != 1 || saved.FindApp("keyless").KeyRef.ID != keyPath {
				t.Fatal("logout did not preserve the other profile and signing-key reference")
			}
			if hint != "missing_key" {
				if _, err := os.Stat(keyPath); err != nil {
					t.Fatalf("logout removed the private key file: %v", err)
				}
			}
		})
	}
}

func TestAuthLogoutRun_PreservesMalformedConfigError(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("LARKSUITE_CLI_CONFIG_DIR", dir)
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte("{"), 0600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	f, stdout, stderr, _ := cmdutil.TestFactory(t, nil)
	err := authLogoutRun(&LogoutOptions{Factory: f, JSON: true})
	var configErr *errs.ConfigError
	if !errors.As(err, &configErr) || configErr.Subtype != errs.SubtypeInvalidConfig {
		t.Fatalf("error = %T (%v), want config/invalid_config", err, err)
	}
	if !errors.Is(err, core.ErrMalformedConfig) {
		t.Fatalf("error = %v, want malformed-config cause", err)
	}
	if stdout.Len() != 0 || stderr.Len() != 0 {
		t.Fatalf("direct runner wrote output before root error rendering: stdout=%q stderr=%q", stdout, stderr)
	}
}

func writeLogoutConfig(t *testing.T, users []core.AppUser) {
	t.Helper()
	if err := core.SaveMultiAppConfig(&core.MultiAppConfig{
		CurrentApp: "test-app",
		Apps: []core.AppConfig{
			{
				AppId:     "test-app",
				AppSecret: core.PlainSecret("test-secret"),
				Brand:     core.BrandFeishu,
				Users:     users,
			},
		},
	}); err != nil {
		t.Fatalf("SaveMultiAppConfig() error = %v", err)
	}
}

func TestAuthLogoutRun_JSONMode_NotConfigured_WritesStdoutOnly(t *testing.T) {
	t.Setenv("LARKSUITE_CLI_CONFIG_DIR", t.TempDir())

	f, stdout, stderr, _ := cmdutil.TestFactory(t, nil)
	if err := authLogoutRun(&LogoutOptions{Factory: f, JSON: true}); err != nil {
		t.Fatalf("authLogoutRun() error = %v", err)
	}

	var payload map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &payload); err != nil {
		t.Fatalf("stdout must be valid JSON: %v\nstdout=%s", err, stdout.String())
	}
	if payload["ok"] != true {
		t.Errorf("stdout.ok = %v, want true", payload["ok"])
	}
	if payload["loggedOut"] != false {
		t.Errorf("stdout.loggedOut = %v, want false", payload["loggedOut"])
	}
	if payload["reason"] != "not_configured" {
		t.Errorf("stdout.reason = %v, want not_configured", payload["reason"])
	}
	if stderr.Len() != 0 {
		t.Errorf("stderr must stay empty in JSON mode, got:\n%s", stderr.String())
	}
}

func TestAuthLogoutRun_JSONMode_NotLoggedIn_WritesStdoutOnly(t *testing.T) {
	t.Setenv("LARKSUITE_CLI_CONFIG_DIR", t.TempDir())
	writeLogoutConfig(t, nil)

	f, stdout, stderr, _ := cmdutil.TestFactory(t, nil)
	if err := authLogoutRun(&LogoutOptions{Factory: f, JSON: true}); err != nil {
		t.Fatalf("authLogoutRun() error = %v", err)
	}

	var payload map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &payload); err != nil {
		t.Fatalf("stdout must be valid JSON: %v\nstdout=%s", err, stdout.String())
	}
	if payload["ok"] != true {
		t.Errorf("stdout.ok = %v, want true", payload["ok"])
	}
	if payload["loggedOut"] != false {
		t.Errorf("stdout.loggedOut = %v, want false", payload["loggedOut"])
	}
	if payload["reason"] != "not_logged_in" {
		t.Errorf("stdout.reason = %v, want not_logged_in", payload["reason"])
	}
	if stderr.Len() != 0 {
		t.Errorf("stderr must stay empty in JSON mode, got:\n%s", stderr.String())
	}
}

func TestAuthLogoutRun_JSONMode_Success_WritesStdoutOnly(t *testing.T) {
	keyring.MockInit()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("LARKSUITE_CLI_DATA_DIR", t.TempDir())
	t.Setenv("LARKSUITE_CLI_CONFIG_DIR", t.TempDir())
	writeLogoutConfig(t, []core.AppUser{{UserOpenId: "ou_user", UserName: "tester"}})
	if err := larkauth.SetStoredToken(&larkauth.StoredUAToken{
		AppId:       "test-app",
		UserOpenId:  "ou_user",
		AccessToken: "user-access-token",
	}); err != nil {
		t.Fatalf("SetStoredToken() error = %v", err)
	}

	f, stdout, stderr, _ := cmdutil.TestFactory(t, nil)
	if err := authLogoutRun(&LogoutOptions{Factory: f, JSON: true}); err != nil {
		t.Fatalf("authLogoutRun() error = %v", err)
	}

	var payload map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &payload); err != nil {
		t.Fatalf("stdout must be valid JSON: %v\nstdout=%s", err, stdout.String())
	}
	if payload["ok"] != true {
		t.Errorf("stdout.ok = %v, want true", payload["ok"])
	}
	if payload["loggedOut"] != true {
		t.Errorf("stdout.loggedOut = %v, want true", payload["loggedOut"])
	}
	if _, hasReason := payload["reason"]; hasReason {
		t.Errorf("stdout.reason must be absent on success, got %v", payload["reason"])
	}
	if stderr.Len() != 0 {
		t.Errorf("stderr must stay empty in JSON mode, got:\n%s", stderr.String())
	}
}

func TestAuthLogoutRun_DefaultMode_KeepsTextOutput(t *testing.T) {
	keyring.MockInit()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("LARKSUITE_CLI_DATA_DIR", t.TempDir())
	t.Setenv("LARKSUITE_CLI_CONFIG_DIR", t.TempDir())
	writeLogoutConfig(t, []core.AppUser{{UserOpenId: "ou_user", UserName: "tester"}})
	if err := larkauth.SetStoredToken(&larkauth.StoredUAToken{
		AppId:       "test-app",
		UserOpenId:  "ou_user",
		AccessToken: "user-access-token",
	}); err != nil {
		t.Fatalf("SetStoredToken() error = %v", err)
	}

	f, stdout, stderr, _ := cmdutil.TestFactory(t, nil)
	if err := authLogoutRun(&LogoutOptions{Factory: f}); err != nil {
		t.Fatalf("authLogoutRun() error = %v", err)
	}

	if stdout.Len() != 0 {
		t.Errorf("stdout must stay empty in default mode, got:\n%s", stdout.String())
	}
	if !strings.Contains(stderr.String(), "Logged out") {
		t.Errorf("stderr = %q, want success text", stderr.String())
	}
}

func TestAuthLogoutRun_RevokesTokenAndClearsLocalState(t *testing.T) {
	keyring.MockInit()
	setupLoginConfigDir(t)
	t.Setenv("HOME", t.TempDir())

	multi := &core.MultiAppConfig{
		CurrentApp: "default",
		Apps: []core.AppConfig{
			{
				Name:      "default",
				AppId:     "cli_test",
				AppSecret: core.PlainSecret("secret"),
				Brand:     core.BrandFeishu,
				Users:     []core.AppUser{{UserOpenId: "ou_user", UserName: "tester"}},
			},
		},
	}
	if err := core.SaveMultiAppConfig(multi); err != nil {
		t.Fatalf("SaveMultiAppConfig() error = %v", err)
	}
	if err := larkauth.SetStoredToken(&larkauth.StoredUAToken{
		AppId:        "cli_test",
		UserOpenId:   "ou_user",
		AccessToken:  "user-access-token",
		RefreshToken: "user-refresh-token",
	}); err != nil {
		t.Fatalf("SetStoredToken() error = %v", err)
	}

	f, _, stderr, reg := cmdutil.TestFactory(t, &core.CliConfig{
		ProfileName: "default",
		AppID:       "cli_test",
		AppSecret:   "secret",
		Brand:       core.BrandFeishu,
	})

	reg.Register(&httpmock.Stub{
		Method: "POST",
		URL:    larkauth.PathOAuthRevoke,
		Body:   map[string]interface{}{"code": 0},
		BodyFilter: func(body []byte) bool {
			values, err := url.ParseQuery(string(body))
			if err != nil {
				return false
			}
			return values.Get("client_id") == "cli_test" &&
				values.Get("client_secret") == "secret" &&
				values.Get("token") == "user-refresh-token" &&
				values.Get("token_type_hint") == "refresh_token"
		},
	})

	if err := authLogoutRun(&LogoutOptions{Factory: f}); err != nil {
		t.Fatalf("authLogoutRun() error = %v", err)
	}

	if got := stderr.String(); !strings.Contains(got, "Logged out") {
		t.Fatalf("stderr = %q, want Logged out", got)
	}
	got, readErr := larkauth.GetStoredToken("cli_test", "ou_user")
	if readErr != nil {
		t.Fatalf("GetStoredToken() error = %v", readErr)
	}
	if got != nil {
		t.Fatalf("expected stored token removed, got %#v", got)
	}
	saved, err := core.LoadMultiAppConfig()
	if err != nil {
		t.Fatalf("LoadMultiAppConfig() error = %v", err)
	}
	if len(saved.Apps) != 1 || len(saved.Apps[0].Users) != 0 {
		t.Fatalf("expected users cleared, got %#v", saved.Apps)
	}
}

func TestAuthLogoutRun_FallsBackToAccessTokenWhenRefreshTokenMissing(t *testing.T) {
	keyring.MockInit()
	setupLoginConfigDir(t)
	t.Setenv("HOME", t.TempDir())

	multi := &core.MultiAppConfig{
		CurrentApp: "default",
		Apps: []core.AppConfig{
			{
				Name:      "default",
				AppId:     "cli_test",
				AppSecret: core.PlainSecret("secret"),
				Brand:     core.BrandFeishu,
				Users:     []core.AppUser{{UserOpenId: "ou_user", UserName: "tester"}},
			},
		},
	}
	if err := core.SaveMultiAppConfig(multi); err != nil {
		t.Fatalf("SaveMultiAppConfig() error = %v", err)
	}
	if err := larkauth.SetStoredToken(&larkauth.StoredUAToken{
		AppId:       "cli_test",
		UserOpenId:  "ou_user",
		AccessToken: "user-access-token",
	}); err != nil {
		t.Fatalf("SetStoredToken() error = %v", err)
	}

	f, _, stderr, reg := cmdutil.TestFactory(t, &core.CliConfig{
		ProfileName: "default",
		AppID:       "cli_test",
		AppSecret:   "secret",
		Brand:       core.BrandFeishu,
	})

	reg.Register(&httpmock.Stub{
		Method: "POST",
		URL:    larkauth.PathOAuthRevoke,
		Body:   map[string]interface{}{"code": 0},
		BodyFilter: func(body []byte) bool {
			values, err := url.ParseQuery(string(body))
			if err != nil {
				return false
			}
			return values.Get("client_id") == "cli_test" &&
				values.Get("client_secret") == "secret" &&
				values.Get("token") == "user-access-token" &&
				values.Get("token_type_hint") == "access_token"
		},
	})

	if err := authLogoutRun(&LogoutOptions{Factory: f}); err != nil {
		t.Fatalf("authLogoutRun() error = %v", err)
	}

	if got := stderr.String(); !strings.Contains(got, "Logged out") {
		t.Fatalf("stderr = %q, want Logged out", got)
	}
	got, readErr := larkauth.GetStoredToken("cli_test", "ou_user")
	if readErr != nil {
		t.Fatalf("GetStoredToken() error = %v", readErr)
	}
	if got != nil {
		t.Fatalf("expected stored token removed, got %#v", got)
	}
	saved, err := core.LoadMultiAppConfig()
	if err != nil {
		t.Fatalf("LoadMultiAppConfig() error = %v", err)
	}
	if len(saved.Apps) != 1 || len(saved.Apps[0].Users) != 0 {
		t.Fatalf("expected users cleared, got %#v", saved.Apps)
	}
}

func TestAuthLogoutRun_RevokeFailureStillClearsLocalState(t *testing.T) {
	keyring.MockInit()
	setupLoginConfigDir(t)
	t.Setenv("HOME", t.TempDir())

	multi := &core.MultiAppConfig{
		CurrentApp: "default",
		Apps: []core.AppConfig{
			{
				Name:      "default",
				AppId:     "cli_test",
				AppSecret: core.PlainSecret("secret"),
				Brand:     core.BrandFeishu,
				Users:     []core.AppUser{{UserOpenId: "ou_user", UserName: "tester"}},
			},
		},
	}
	if err := core.SaveMultiAppConfig(multi); err != nil {
		t.Fatalf("SaveMultiAppConfig() error = %v", err)
	}
	if err := larkauth.SetStoredToken(&larkauth.StoredUAToken{
		AppId:        "cli_test",
		UserOpenId:   "ou_user",
		AccessToken:  "user-access-token",
		RefreshToken: "user-refresh-token",
	}); err != nil {
		t.Fatalf("SetStoredToken() error = %v", err)
	}

	f, _, stderr, reg := cmdutil.TestFactory(t, &core.CliConfig{
		ProfileName: "default",
		AppID:       "cli_test",
		AppSecret:   "secret",
		Brand:       core.BrandFeishu,
	})

	reg.Register(&httpmock.Stub{
		Method: "POST",
		URL:    larkauth.PathOAuthRevoke,
		Status: 500,
		Body:   map[string]interface{}{"error": "server_error"},
	})

	if err := authLogoutRun(&LogoutOptions{Factory: f}); err != nil {
		t.Fatalf("authLogoutRun() error = %v", err)
	}

	gotErr := stderr.String()
	if strings.Contains(gotErr, "failed to revoke token for ou_user") {
		t.Fatalf("stderr = %q, want no revoke warning", gotErr)
	}
	if !strings.Contains(gotErr, "Logged out") {
		t.Fatalf("stderr = %q, want Logged out", gotErr)
	}
	got, readErr := larkauth.GetStoredToken("cli_test", "ou_user")
	if readErr != nil {
		t.Fatalf("GetStoredToken() error = %v", readErr)
	}
	if got != nil {
		t.Fatalf("expected stored token removed, got %#v", got)
	}
	saved, err := core.LoadMultiAppConfig()
	if err != nil {
		t.Fatalf("LoadMultiAppConfig() error = %v", err)
	}
	if len(saved.Apps) != 1 || len(saved.Apps[0].Users) != 0 {
		t.Fatalf("expected users cleared, got %#v", saved.Apps)
	}
}
