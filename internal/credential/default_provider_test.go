// Copyright (c) 2026 Lark Technologies Pte. Ltd.
// SPDX-License-Identifier: MIT

package credential

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/larksuite/cli/errs"
	"github.com/larksuite/cli/internal/auth"
	"github.com/larksuite/cli/internal/core"
	"github.com/larksuite/cli/internal/keychain"
)

var _ DefaultTokenResolver = (*DefaultTokenProvider)(nil)
var _ DefaultAccountResolver = (*DefaultAccountProvider)(nil)

type tatWaiterContext struct {
	context.Context
	waiting chan<- struct{}
}

func (c tatWaiterContext) Done() <-chan struct{} {
	select {
	case c.waiting <- struct{}{}:
	default:
	}
	return c.Context.Done()
}

func TestDefaultTokenProviderSharesRefreshAndCachesDefensiveCopies(t *testing.T) {
	t.Setenv("LARKSUITE_CLI_CONFIG_DIR", t.TempDir())
	config := &core.MultiAppConfig{Apps: []core.AppConfig{{
		AppId:     "cli-cache",
		AppSecret: core.PlainSecret("secret"),
		Brand:     core.BrandFeishu,
		DPoPMode:  core.DPoPModeDisabled,
	}}}
	if err := core.SaveMultiAppConfig(config); err != nil {
		t.Fatal(err)
	}
	account := NewDefaultAccountProvider(
		func() keychain.KeychainAccess { return &tenantTokenStoreKeychain{} },
		"",
		core.ProfileFromConfig,
	)
	type requestContextKey struct{}
	const requestContextValue = "exec-123"
	var calls atomic.Int32
	var lookups atomic.Int32
	started, release := make(chan any, 1), make(chan struct{})
	client := &http.Client{Transport: tatRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == auth.PathDeviceFlowConfiguration {
			lookups.Add(1)
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"client_assertion_config_list":[]}`)), Request: req}, nil
		}
		call := calls.Add(1)
		if call == 1 {
			started <- req.Context().Value(requestContextKey{})
			<-release
		}
		body := fmt.Sprintf(`{"code":0,"access_token":"token-%d","token_type":"Bearer","expires_in":120}`, call)
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    req,
		}, nil
	})}
	provider := NewDefaultTokenProvider(account, func() (*http.Client, error) { return client, nil }, io.Discard)
	now := time.Unix(1700000000, 0)
	provider.timeNow = func() time.Time { return now }

	type tokenResult struct {
		token *TokenResult
		err   error
	}
	leaderCtx, cancelLeader := context.WithCancel(
		context.WithValue(context.Background(), requestContextKey{}, requestContextValue),
	)
	defer cancelLeader()
	leader := make(chan tokenResult, 1)
	go func() {
		token, err := provider.ResolveToken(leaderCtx, TokenSpec{Type: TokenTypeTAT})
		leader <- tokenResult{token: token, err: err}
	}()
	released := false
	defer func() {
		if !released {
			close(release)
		}
	}()
	select {
	case got := <-started:
		if got != requestContextValue {
			t.Fatalf("mint context value = %v, want %q", got, requestContextValue)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("initial token request did not start")
	}
	waiting := make(chan struct{}, 1)
	follower := make(chan tokenResult, 1)
	go func() {
		ctx := tatWaiterContext{Context: context.Background(), waiting: waiting}
		token, err := provider.ResolveToken(ctx, TokenSpec{Type: TokenTypeTAT})
		follower <- tokenResult{token: token, err: err}
	}()
	select {
	case <-waiting:
	case <-time.After(5 * time.Second):
		t.Fatal("second caller did not join the refresh")
	}
	cancelLeader()
	if result := <-leader; result.token != nil || !errors.Is(result.err, context.Canceled) {
		t.Fatalf("canceled leader = (%+v, %v)", result.token, result.err)
	}
	close(release)
	released = true
	resolved := <-follower
	initial, err := resolved.token, resolved.err
	if err != nil || initial == nil || initial.Token != "token-1" {
		t.Fatalf("initial token = (%+v, %v)", initial, err)
	}
	initial.Token = "mutated"
	cached, err := provider.ResolveToken(context.Background(), TokenSpec{Type: TokenTypeTAT})
	if err != nil || cached == nil || cached.Token != "token-1" || calls.Load() != 1 {
		t.Fatalf("cached token = (%+v, %v), calls=%d", cached, err, calls.Load())
	}
	now = now.Add(121 * time.Second)
	refreshed, err := provider.ResolveToken(context.Background(), TokenSpec{Type: TokenTypeTAT})
	if err != nil || refreshed == nil || refreshed.Token != "token-2" || calls.Load() != 2 {
		t.Fatalf("refreshed token = (%+v, %v), calls=%d", refreshed, err, calls.Load())
	}
	if lookups.Load() != 2 {
		t.Fatalf("Terminal queries = %d, want one per issuance", lookups.Load())
	}
	credentials := NewCredentialProvider(nil, account, provider, nil)
	challenge := &url.Error{
		URL: core.ResolveOpenBaseURL(core.BrandFeishu) + "/open-apis/test",
		Err: errs.NewSecurityPolicyError(errs.SubtypeChallengeRequired, "blocked").WithCode(99991684),
	}
	// Another request has already refreshed the challenged token.
	next, err := credentials.RecoverResourceToken(context.Background(), cached, challenge)
	if err != nil || next == nil || next.Token != refreshed.Token || calls.Load() != 2 || lookups.Load() != 2 {
		t.Fatalf("stale challenge = (%+v, %v), grants=%d, Terminal queries=%d", next, err, calls.Load(), lookups.Load())
	}
	for range 2 {
		next, err := credentials.RecoverResourceToken(context.Background(), refreshed, challenge)
		if err != nil || next == nil || next.Token != "token-3" || calls.Load() != 3 || lookups.Load() != 3 {
			t.Fatalf("challenge result = (%+v, %v), grants=%d, Terminal queries=%d", next, err, calls.Load(), lookups.Load())
		}
	}
	external := &TokenResult{Token: "external-token", Source: core.CredentialSourceEnv}
	if next, err := credentials.RecoverResourceToken(context.Background(), external, challenge); err != nil || next != nil || calls.Load() != 3 {
		t.Fatalf("external grant reissued: (%+v, %v), grants=%d", next, err, calls.Load())
	}
}

func TestDefaultAccountProviderResolvesSelectedDPoPPolicy(t *testing.T) {
	t.Setenv("LARKSUITE_CLI_CONFIG_DIR", t.TempDir())
	config := &core.MultiAppConfig{
		CurrentApp: "required",
		Apps: []core.AppConfig{
			{Name: "required", AppId: "cli-required", DPoPMode: core.DPoPModeRequired},
			{Name: "disabled", AppId: "cli-disabled", DPoPMode: core.DPoPModeDisabled},
		},
	}
	if err := core.SaveMultiAppConfig(config); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		profile, appID string
		want           core.DPoPMode
	}{
		{profile: "", appID: "cli-required", want: core.DPoPModeRequired},
		{profile: "disabled", appID: "cli-disabled", want: core.DPoPModeDisabled},
		{profile: "disabled", appID: "other", want: core.DPoPModePreferred},
		{profile: "missing", appID: "cli-required", want: core.DPoPModePreferred},
	} {
		provider := NewDefaultAccountProvider(nil, tc.profile, core.ProfileFromFlag)
		if got := provider.ResolveLocalDPoPMode(tc.appID); got != tc.want {
			t.Errorf("ResolveLocalDPoPMode(%q, %q) = %q, want %q", tc.profile, tc.appID, got, tc.want)
		}
	}
}

// TestClassifyTATResponseCode_InvalidClient_MapsToInvalidClient pins that the
// unified Token Endpoint's OAuth2 invalid_client error surfaces as
// CategoryConfig/InvalidClient — the configured app_id/app_secret cannot mint a
// tenant access token, the same actionable failure the legacy 10003/10014 codes
// produced. The numeric code is intentionally not asserted: the v3 endpoint may
// return invalid_client with no Lark code (code defaults to 0).
func TestClassifyTATResponseCode_InvalidClient_MapsToInvalidClient(t *testing.T) {
	err := classifyTATResponseCode(0, "invalid_client", "client authentication failed", "feishu", "cli_app_x")
	if err == nil {
		t.Fatal("expected non-nil error for invalid_client")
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
	if cfgErr.Hint == "" {
		t.Error("Hint must be non-empty so the user gets a recovery action")
	}
}

func TestClassifyTATResponseCode_OAuthErrors(t *testing.T) {
	for _, tc := range []struct {
		oauthError string
		category   errs.Category
		subtype    errs.Subtype
	}{
		{"invalid_client", errs.CategoryConfig, errs.SubtypeInvalidClient},
		{"unauthorized_client", errs.CategoryAuthorization, errs.SubtypeUnauthorizedClient},
		{"invalid_grant", errs.CategoryAuthentication, errs.SubtypeInvalidGrant},
		{"invalid_request", errs.CategoryAPI, errs.SubtypeInvalidParameters},
		{"unsupported_grant_type", errs.CategoryAPI, errs.SubtypeUnsupportedGrantType},
		{"invalid_scope", errs.CategoryAPI, errs.SubtypeInvalidScope},
		{"vendor_error", errs.CategoryAPI, errs.SubtypeUnknown},
	} {
		t.Run(tc.oauthError, func(t *testing.T) {
			err := classifyTATResponseCode(0, tc.oauthError, "", "feishu", "cli_app_x")
			problem, ok := errs.ProblemOf(err)
			if !ok || problem.Category != tc.category || problem.Subtype != tc.subtype || problem.Code != 0 || problem.Message != tc.oauthError || problem.Retryable {
				t.Fatalf("unexpected OAuth classification: %+v", problem)
			}
		})
	}
}

func TestClassifyTATResponseCode_NumericPrecedence(t *testing.T) {
	for _, tc := range []struct {
		code       int
		oauthError string
		category   errs.Category
		subtype    errs.Subtype
		retryable  bool
	}{
		{99999, "invalid_scope", errs.CategoryAPI, errs.SubtypeInvalidScope, false},
		{21000, "invalid_client", errs.CategoryPolicy, errs.SubtypeChallengeRequired, false},
		{21001, "unauthorized_client", errs.CategoryPolicy, errs.SubtypeAccessDenied, false},
		{20037, "invalid_grant", errs.CategoryAuthentication, errs.SubtypeRefreshTokenExpired, false},
		{99991672, "invalid_scope", errs.CategoryAuthorization, errs.SubtypeAppScopeNotApplied, false},
		{99991400, "invalid_request", errs.CategoryAPI, errs.SubtypeRateLimit, true},
		{10014, "unauthorized_client", errs.CategoryConfig, errs.SubtypeInvalidClient, false},
		{20068, "invalid_scope", errs.CategoryAPI, errs.SubtypeInvalidScope, false},
		{800100112, "invalid_scope", errs.CategoryInternal, errs.SubtypeUnknown, false},
	} {
		t.Run(fmt.Sprint(tc.code), func(t *testing.T) {
			err := classifyTATResponseCode(tc.code, tc.oauthError, "server detail", "feishu", "cli_app_x")
			problem, ok := errs.ProblemOf(err)
			if !ok || problem.Category != tc.category || problem.Subtype != tc.subtype || problem.Code != tc.code || problem.Retryable != tc.retryable {
				t.Fatalf("error = %+v, want %s/%s code=%d retryable=%t", problem, tc.category, tc.subtype, tc.code, tc.retryable)
			}
			if tc.category == errs.CategoryConfig && problem.Hint == "" {
				t.Fatal("numeric configuration errors must retain recovery guidance")
			}
		})
	}
}
