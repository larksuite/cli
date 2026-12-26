// Copyright (c) 2026 Lark Technologies Pte. Ltd.
// SPDX-License-Identifier: MIT

package auth

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/larksuite/cli/errs"
	"github.com/larksuite/cli/internal/core"
	testurlrewrite "github.com/larksuite/cli/internal/testutil/urlrewrite"
	"github.com/smartystreets/goconvey/convey"
)

// jsonResponse builds a canned registration response (transport fakes reuse
// roundTripFunc from device_flow_test.go).
func jsonResponse(body string) *http.Response {
	return &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(strings.NewReader(body)),
		Header:     make(http.Header),
	}
}

// Test_BuildVerificationURL verifies that tracking parameters are correctly appended.
func Test_BuildVerificationURL(t *testing.T) {
	t.Run("URL不含问号则添加?分隔符", func(t *testing.T) {
		result := BuildVerificationURL("https://example.com/verify", "1.0.0", "")
		got, err := url.Parse(result)
		if err != nil {
			t.Fatal(err)
		}
		convey.Convey("should add ? separator", t, func() {
			convey.So(got.Query().Get("lpv"), convey.ShouldEqual, "1.0.0")
			convey.So(got.Query().Get("ocv"), convey.ShouldEqual, "1.0.0")
			convey.So(got.Query().Get("from"), convey.ShouldEqual, "cli")
			convey.So(result, convey.ShouldStartWith, "https://example.com/verify?")
		})
	})

	t.Run("URL已含问号则添加&分隔符", func(t *testing.T) {
		result := BuildVerificationURL("https://example.com/verify?code=abc", "2.0.0", "")
		convey.Convey("should add & separator", t, func() {
			convey.So(result, convey.ShouldContainSubstring, "&lpv=2.0.0")
			convey.So(result, convey.ShouldContainSubstring, "&ocv=2.0.0")
			convey.So(result, convey.ShouldContainSubstring, "&from=cli")
			convey.So(result, convey.ShouldNotContainSubstring, "?lpv=")
		})
	})

	t.Run("指定已有应用时添加clientID", func(t *testing.T) {
		result := BuildVerificationURL("https://example.com/verify?user_code=abc", "2.0.0", "cli_existing")
		got, err := url.Parse(result)
		if err != nil {
			t.Fatal(err)
		}
		convey.Convey("should include target clientID", t, func() {
			convey.So(got.Query().Get("clientID"), convey.ShouldEqual, "cli_existing")
			convey.So(got.Query().Get("lpv"), convey.ShouldEqual, "2.0.0")
		})
	})

	t.Run("服务端已返回clientID时不覆盖", func(t *testing.T) {
		result := BuildVerificationURL("https://example.com/verify?clientID=cli_server&user_code=abc", "2.0.0", "cli_existing")
		got, err := url.Parse(result)
		if err != nil {
			t.Fatal(err)
		}
		convey.Convey("should keep server clientID", t, func() {
			convey.So(got.Query().Get("clientID"), convey.ShouldEqual, "cli_server")
		})
	})
}

func TestAppRegistrationEndpoint(t *testing.T) {
	cases := []struct {
		brand core.LarkBrand
		want  string
	}{
		{core.BrandFeishu, "https://accounts.feishu.cn" + PathAppRegistration},
		{core.BrandLark, "https://accounts.larksuite.com" + PathAppRegistration},
	}
	for _, c := range cases {
		if got := appRegistrationEndpoint(c.brand); got != c.want {
			t.Errorf("brand %q: endpoint = %q, want %q", c.brand, got, c.want)
		}
	}
}

func TestRequestAppRegistration_UsesFeishuBootstrapAndConfiguredVerificationBrand(t *testing.T) {
	cases := []struct {
		brand            core.LarkBrand
		verificationHost string
	}{
		{core.BrandFeishu, "open.feishu.cn"},
		{core.BrandLark, "open.larksuite.com"},
	}
	for _, c := range cases {
		t.Run(string(c.brand), func(t *testing.T) {
			client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if got, want := r.URL.Host, "accounts.feishu.cn"; got != want {
					t.Errorf("begin host = %q, want bootstrap host %q", got, want)
				}
				return jsonResponse(`{"device_code":"d","user_code":"TEST-CODE","verification_uri_complete":"https://open.feishu.cn/page/launcher?user_code=TEST-CODE","expire_in":60,"interval":5}`), nil
			})}
			resp, err := RequestAppRegistration(context.Background(), client, c.brand, AppRegistrationBeginOptions{AuthMethod: core.AuthMethodClientSecret}, io.Discard)
			if err != nil {
				t.Fatalf("RequestAppRegistration(%q) error = %v", c.brand, err)
			}
			if got, want := resp.VerificationUriComplete, "https://"+c.verificationHost+"/page/cli?user_code=TEST-CODE"; got != want {
				t.Errorf("verification URL = %q, want %q", got, want)
			}
		})
	}
}

// TestRequestAppRegistration_RewritesVerificationURL pins the presentation
// boundary: the final confirmation URL passes through the URL rewrite extension
// for both brands without losing its path or query parameters.
func TestRequestAppRegistration_RewritesVerificationURL(t *testing.T) {
	testurlrewrite.Register(t, func(rawURL string) string {
		rawURL = strings.Replace(rawURL, "open.feishu.cn", "open.mirror.test", 1)
		return strings.Replace(rawURL, "open.larksuite.com", "open.mirror.test", 1)
	})
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return jsonResponse(`{"device_code":"d","user_code":"TEST-CODE","expire_in":60,"interval":5}`), nil
	})}

	for _, brand := range []core.LarkBrand{core.BrandFeishu, core.BrandLark} {
		resp, err := RequestAppRegistration(context.Background(), client, brand, AppRegistrationBeginOptions{AuthMethod: core.AuthMethodClientSecret}, io.Discard)
		if err != nil {
			t.Fatalf("RequestAppRegistration(%q) error = %v", brand, err)
		}
		got, err := url.Parse(BuildVerificationURL(resp.VerificationUriComplete, "1.2.3", ""))
		if err != nil {
			t.Fatalf("parse verification URL: %v", err)
		}
		if got.Host != "open.mirror.test" || got.Path != "/page/cli" {
			t.Errorf("brand %q: verification URL = %q, want rewritten CLI page URL", brand, got)
		}
		query := got.Query()
		if query.Get("user_code") != "TEST-CODE" ||
			query.Get("lpv") != "1.2.3" ||
			query.Get("ocv") != "1.2.3" ||
			query.Get("from") != "cli" {
			t.Errorf("brand %q: verification query = %v", brand, query)
		}
	}
}

// Full Lark routing contract: Lark selects the Lark verification page, while
// registration bootstraps on Feishu and switches only after the tenant signal.
// The Lark credential response omits user_info, so the effective domain must
// still determine the saved brand.
func TestRegisterAppWithDiscovery_LarkFlowUsesProtocolBootstrap(t *testing.T) {
	var calls []string
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if err := r.ParseForm(); err != nil {
			t.Fatalf("parse form: %v", err)
		}
		action := r.Form.Get("action")
		calls = append(calls, action+"@"+r.URL.Host)
		if action == "begin" {
			return jsonResponse(`{"device_code":"device","user_code":"TEST-CODE","expire_in":60,"interval":0}`), nil
		}
		switch r.URL.Host {
		case "accounts.feishu.cn":
			return jsonResponse(`{"user_info":{"open_id":"ou_x","tenant_brand":"lark"}}`), nil
		case "accounts.larksuite.com":
			return jsonResponse(`{"client_id":"cli_x","client_secret":"test-secret"}`), nil
		}
		t.Errorf("unexpected host polled: %s", r.URL.Host)
		return jsonResponse(`{}`), nil
	})}
	resp, err := RequestAppRegistration(context.Background(), client, core.BrandLark, AppRegistrationBeginOptions{AuthMethod: core.AuthMethodClientSecret}, io.Discard)
	if err != nil {
		t.Fatalf("RequestAppRegistration error = %v", err)
	}
	if got, want := resp.VerificationUriComplete, "https://open.larksuite.com/page/cli?user_code=TEST-CODE"; got != want {
		t.Errorf("verification URL = %q, want %q", got, want)
	}

	result, finalBrand, err := RegisterAppWithDiscovery(context.Background(), client, resp, io.Discard)
	if err != nil {
		t.Fatalf("RegisterAppWithDiscovery error = %v, want nil", err)
	}
	if finalBrand != core.BrandLark {
		t.Errorf("finalBrand = %q, want %q (credentials were issued on the lark domain)", finalBrand, core.BrandLark)
	}
	if result.ClientID != "cli_x" || result.ClientSecret != "test-secret" {
		t.Errorf("credentials = (%q, %q), want (cli_x, test-secret)", result.ClientID, result.ClientSecret)
	}
	want := []string{"begin@accounts.feishu.cn", "poll@accounts.feishu.cn", "poll@accounts.larksuite.com"}
	if len(calls) != len(want) {
		t.Fatalf("calls = %v, want %v", calls, want)
	}
	for i := range want {
		if calls[i] != want[i] {
			t.Errorf("calls = %v, want %v", calls, want)
			break
		}
	}
}

// Plain path: the bootstrap domain can return complete Feishu credentials in
// one poll, even when user_info is absent.
func TestRegisterAppWithDiscovery_BootstrapBrandSinglePoll(t *testing.T) {
	polls := 0
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		polls++
		if got, want := r.URL.Host, "accounts.feishu.cn"; got != want {
			t.Errorf("poll host = %q, want %q", got, want)
		}
		return jsonResponse(`{"client_id":"cli_x","client_secret":"test-secret"}`), nil
	})}
	resp := &AppRegistrationResponse{DeviceCode: "device", Interval: 0, ExpiresIn: 5}

	_, finalBrand, err := RegisterAppWithDiscovery(context.Background(), client, resp, io.Discard)
	if err != nil {
		t.Fatalf("RegisterAppWithDiscovery error = %v, want nil", err)
	}
	if finalBrand != core.BrandFeishu {
		t.Errorf("finalBrand = %q, want %q", finalBrand, core.BrandFeishu)
	}
	if polls != 1 {
		t.Errorf("polls = %d, want 1", polls)
	}
}

// The discovery deadline must cancel in-flight requests: the fake transport
// hangs until the request context is done.
func TestRegisterAppWithDiscovery_DeadlineBoundsInFlightRequests(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		<-r.Context().Done()
		return nil, r.Context().Err()
	})}
	resp := &AppRegistrationResponse{DeviceCode: "device", Interval: 0, ExpiresIn: 1}

	start := time.Now()
	_, _, err := RegisterAppWithDiscovery(context.Background(), client, resp, io.Discard)
	if err == nil {
		t.Fatal("expected timeout error, got nil")
	}
	if !strings.Contains(err.Error(), "timed out") {
		t.Errorf("error = %v, want a timed-out terminal reason", err)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Errorf("discovery not bounded by its deadline: took %v", elapsed)
	}
}

// Empty payloads and incomplete same-brand responses are not terminal.
func TestRegisterAppWithDiscovery_PollsUntilCredentials(t *testing.T) {
	responses := []string{
		`{}`,
		`{"code":1061045,"msg":"internal service error","client_id":"not-issued","client_secret":"not-issued"}`,
		`{"code":1107010,"msg":"not a public-key quota error"}`,
		`{"client_id":"cli_x","user_info":{"open_id":"ou_x","tenant_brand":"feishu"}}`,
		`{"client_id":"cli_x","client_secret":"test-secret","user_info":{"open_id":"ou_x","tenant_brand":"feishu"}}`,
	}
	polls := 0
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		body := responses[polls]
		polls++
		return jsonResponse(body), nil
	})}
	resp := &AppRegistrationResponse{DeviceCode: "device", Interval: 0, ExpiresIn: 5}

	result, finalBrand, err := RegisterAppWithDiscovery(context.Background(), client, resp, io.Discard)
	if err != nil {
		t.Fatalf("RegisterAppWithDiscovery error = %v, want nil", err)
	}
	if polls != len(responses) {
		t.Errorf("polls = %d, want %d", polls, len(responses))
	}
	if result.ClientSecret != "test-secret" || finalBrand != core.BrandFeishu {
		t.Errorf("result = (%q, %q), want (test-secret, feishu)", result.ClientSecret, finalBrand)
	}
}

func TestRegisterAppWithDiscovery_RejectsBeforeAcceptingCredentialsOrSwitching(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		code   int
		reason string
	}{
		{"HTTP denial alone", 403, `{"code":0,"msg":"forbidden","client_id":"app"}`, 0, "forbidden"},
		{"policy denial alone", 200, `{"code":21001,"msg":"denied","client_id":"app"}`, 21001, "denied"},
		{"denial with ID", 403, `{"code":21001,"msg":"denied","client_id":"app","user_info":{"tenant_brand":"lark"}}`, 21001, "denied"},
		{"denial without ID", 403, `{"code":21001,"msg":"denied"}`, 21001, "denied"},
		{"policy guidance", 403, `{"code":21001,"error":{"message":"denied","data":{"cli_hint":"ask the admin"}}}`, 21001, "denied"},
		{"OAuth policy guidance", 403, `{"code":21001,"error":"access_denied","msg":"denied","error_description":"blocked by policy","cli_hint":"ask the admin"}`, 21001, "blocked by policy"},
		{"HTTP denial without JSON", 403, `Forbidden`, 0, "403"},
		{"OAuth denial before brand", 400, `{"code":20096,"error":"access_denied","error_description":"not approved","user_info":{"tenant_brand":"lark"}}`, 20096, "not approved"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			polls := 0
			client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				polls++
				if polls > 1 {
					t.Fatal("polled again after a terminal denial")
				}
				response := jsonResponse(tc.body)
				response.StatusCode = tc.status
				return response, nil
			})}
			begin := &AppRegistrationResponse{ExpiresIn: 5, RequestedAuthMethod: core.AuthMethodPrivateKeyJWTLocalKeyPair}
			result, brand, err := RegisterAppWithDiscovery(context.Background(), client, begin, io.Discard)
			if result != nil || brand != core.BrandFeishu || err == nil || !strings.Contains(err.Error(), tc.reason) {
				t.Fatalf("result = %v, brand = %s, err = %v; want denial %q", result, brand, err, tc.reason)
			}
			if tc.code != 0 {
				problem, ok := errs.ProblemOf(err)
				if !ok || problem.Code != tc.code {
					t.Fatalf("error = %v, want upstream code %d", err, tc.code)
				}
				if tc.code == 21001 && (problem.Category != errs.CategoryPolicy || problem.Subtype != errs.SubtypeAccessDenied) {
					t.Errorf("problem = %#v, want policy/access_denied", problem)
				}
				if strings.HasSuffix(tc.name, "policy guidance") && problem.Hint != "ask the admin" {
					t.Errorf("hint = %q, want upstream guidance", problem.Hint)
				}
			}
		})
	}
}

func TestRegisterAppWithDiscovery_PrivateKeyAcceptsOnlySuccessfulPoll(t *testing.T) {
	replies := []struct {
		status int
		body   string
	}{
		{500, `{"client_id":"not-issued"}`},
		{400, `{"code":20094,"error":"authorization_pending","client_id":"not-issued"}`},
		{200, `{"code":null,"client_id":"not-issued"}`},
		{201, `{"code":0,"client_id":"issued"}`},
	}
	polls := 0
	client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		if polls == len(replies) {
			t.Fatal("polled after receiving valid keyless credentials")
		}
		reply := replies[polls]
		polls++
		response := jsonResponse(reply.body)
		response.StatusCode = reply.status
		return response, nil
	})}
	begin := &AppRegistrationResponse{ExpiresIn: 5, RequestedAuthMethod: core.AuthMethodPrivateKeyJWTLocalKeyPair}
	result, _, err := RegisterAppWithDiscovery(context.Background(), client, begin, io.Discard)
	if err != nil || result == nil || result.ClientID != "issued" || result.ClientSecret != "" || polls != len(replies) {
		t.Fatalf("result = %v, err = %v, polls = %d", result, err, polls)
	}
}

func TestRegisterAppWithDiscovery_SlowDownOnHTTPError(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		response := jsonResponse(`{"code":20094,"error":"slow_down","client_id":"not-issued"}`)
		response.StatusCode = http.StatusBadRequest
		return response, nil
	})}
	var log strings.Builder
	begin := &AppRegistrationResponse{ExpiresIn: 1, Interval: 1, RequestedAuthMethod: core.AuthMethodPrivateKeyJWTLocalKeyPair}
	result, _, err := RegisterAppWithDiscovery(context.Background(), client, begin, &log)
	if result != nil || !errors.Is(err, ErrRegistrationTimedOut) || !strings.Contains(log.String(), "interval increased to 6s") {
		t.Fatalf("result = %v, err = %v, log = %q", result, err, log.String())
	}
}

// Neither the first poll nor the cross-brand switch waits out the interval
// (a 5s interval would blow the elapsed bound).
func TestRegisterAppWithDiscovery_ImmediateFirstPollAndSwitch(t *testing.T) {
	var polledHosts []string
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		polledHosts = append(polledHosts, r.URL.Host)
		if r.URL.Host == "accounts.feishu.cn" {
			return jsonResponse(`{"user_info":{"open_id":"ou_x","tenant_brand":"lark"}}`), nil
		}
		return jsonResponse(`{"client_id":"cli_x","client_secret":"test-secret"}`), nil
	})}
	resp := &AppRegistrationResponse{DeviceCode: "device", Interval: 5, ExpiresIn: 60}

	start := time.Now()
	result, finalBrand, err := RegisterAppWithDiscovery(context.Background(), client, resp, io.Discard)
	if err != nil {
		t.Fatalf("RegisterAppWithDiscovery error = %v, want nil", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("discovery waited an interval somewhere: took %v", elapsed)
	}
	if finalBrand != core.BrandLark || result.ClientSecret != "test-secret" {
		t.Errorf("result = (%q, %q), want (test-secret, lark)", result.ClientSecret, finalBrand)
	}
	want := []string{"accounts.feishu.cn", "accounts.larksuite.com"}
	if len(polledHosts) != 2 || polledHosts[0] != want[0] || polledHosts[1] != want[1] {
		t.Errorf("polled hosts = %v, want %v", polledHosts, want)
	}
}

// Denial and expiry map to sentinels; cancellation preserves its cause.
func TestRegisterAppWithDiscovery_TerminalSentinels(t *testing.T) {
	deny := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return jsonResponse(`{"error":"access_denied"}`), nil
	})}
	resp := &AppRegistrationResponse{DeviceCode: "device", Interval: 0, ExpiresIn: 5}
	_, _, err := RegisterAppWithDiscovery(context.Background(), deny, resp, io.Discard)
	if !errors.Is(err, ErrRegistrationDeniedByUser) {
		t.Errorf("denied err = %v, want ErrRegistrationDeniedByUser", err)
	}
	for _, tc := range []struct {
		body    string
		message string
	}{
		{`{"error":"access_denied","error_description":"registration rejected"}`, "registration rejected"},
		{`{"error":"access_denied","status_message":"status reason","error_description":"description reason"}`, "status reason"},
	} {
		client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return jsonResponse(tc.body), nil
		})}
		_, _, err := RegisterAppWithDiscovery(context.Background(), client, resp, io.Discard)
		if !errors.Is(err, ErrRegistrationDenied) || !strings.Contains(err.Error(), tc.message) {
			t.Errorf("denied err = %v, want ErrRegistrationDenied with %q", err, tc.message)
		}
	}

	expired := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return jsonResponse(`{"error":"expired_token"}`), nil
	})}
	_, _, err = RegisterAppWithDiscovery(context.Background(), expired, resp, io.Discard)
	if !errors.Is(err, ErrRegistrationExpired) {
		t.Errorf("expired err = %v, want ErrRegistrationExpired", err)
	}

	cancelledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	_, _, err = RegisterAppWithDiscovery(cancelledCtx, deny, resp, io.Discard)
	if !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled err = %v, want a context.Canceled cause", err)
	}
}

// Begin parsing: expire_in (legacy expires_in fallback), normalization, and
// required device_code.
func TestRequestAppRegistration_ProtocolFields(t *testing.T) {
	serve := func(body string) *http.Client {
		return &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return jsonResponse(body), nil
		})}
	}

	resp, err := RequestAppRegistration(context.Background(),
		serve(`{"device_code":"d","expire_in":60,"interval":3}`), core.BrandFeishu, AppRegistrationBeginOptions{AuthMethod: core.AuthMethodClientSecret}, io.Discard)
	if err != nil {
		t.Fatalf("begin error = %v", err)
	}
	if resp.ExpiresIn != 60 || resp.Interval != 3 {
		t.Errorf("parsed (expire=%d, interval=%d), want (60, 3)", resp.ExpiresIn, resp.Interval)
	}

	resp, err = RequestAppRegistration(context.Background(),
		serve(`{"device_code":"d","expires_in":45}`), core.BrandFeishu, AppRegistrationBeginOptions{AuthMethod: core.AuthMethodClientSecret}, io.Discard)
	if err != nil {
		t.Fatalf("legacy begin error = %v", err)
	}
	if resp.ExpiresIn != 45 || resp.Interval != 5 {
		t.Errorf("legacy parsed (expire=%d, interval=%d), want (45, 5 — normalized default)", resp.ExpiresIn, resp.Interval)
	}

	resp, err = RequestAppRegistration(context.Background(),
		serve(`{"device_code":"d","interval":0}`), core.BrandFeishu, AppRegistrationBeginOptions{AuthMethod: core.AuthMethodClientSecret}, io.Discard)
	if err != nil {
		t.Fatalf("defaults begin error = %v", err)
	}
	if resp.ExpiresIn != 600 || resp.Interval != 5 {
		t.Errorf("defaults parsed (expire=%d, interval=%d), want (600, 5)", resp.ExpiresIn, resp.Interval)
	}

	if _, err := RequestAppRegistration(context.Background(),
		serve(`{"interval":5}`), core.BrandFeishu, AppRegistrationBeginOptions{AuthMethod: core.AuthMethodClientSecret}, io.Discard); err == nil {
		t.Error("missing device_code: expected error, got nil")
	}
}

// A tenant signal arriving alongside authorization_pending must still switch
// the polled domain (the official SDK checks the signal before the error).
func TestRegisterAppWithDiscovery_PendingWithTenantSignalSwitches(t *testing.T) {
	var polledHosts []string
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		polledHosts = append(polledHosts, r.URL.Host)
		if r.URL.Host == "accounts.feishu.cn" {
			response := jsonResponse(`{"code":20094,"error":"authorization_pending","user_info":{"tenant_brand":"lark"}}`)
			response.StatusCode = http.StatusBadRequest
			return response, nil
		}
		return jsonResponse(`{"client_id":"cli_x","client_secret":"test-secret"}`), nil
	})}
	resp := &AppRegistrationResponse{DeviceCode: "device", Interval: 0, ExpiresIn: 5}

	result, finalBrand, err := RegisterAppWithDiscovery(context.Background(), client, resp, io.Discard)
	if err != nil {
		t.Fatalf("RegisterAppWithDiscovery error = %v, want nil", err)
	}
	if finalBrand != core.BrandLark || result.ClientSecret != "test-secret" {
		t.Errorf("result = (%q, %q), want (test-secret, lark)", result.ClientSecret, finalBrand)
	}
	want := []string{"accounts.feishu.cn", "accounts.larksuite.com"}
	if len(polledHosts) != 2 || polledHosts[0] != want[0] || polledHosts[1] != want[1] {
		t.Errorf("polled hosts = %v, want %v", polledHosts, want)
	}
}

// Polling has no attempt cap: only the expiry budget terminates the loop.
func TestRegisterAppWithDiscovery_NoAttemptCap(t *testing.T) {
	polls := 0
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		polls++
		if polls <= 250 {
			return jsonResponse(`{"error":"authorization_pending"}`), nil
		}
		return jsonResponse(`{"client_id":"cli_x","client_secret":"test-secret"}`), nil
	})}
	resp := &AppRegistrationResponse{DeviceCode: "device", Interval: 0, ExpiresIn: 30}

	result, _, err := RegisterAppWithDiscovery(context.Background(), client, resp, io.Discard)
	if err != nil {
		t.Fatalf("RegisterAppWithDiscovery error = %v, want nil (no attempts cap)", err)
	}
	if polls != 251 || result.ClientSecret != "test-secret" {
		t.Errorf("polls = %d (want 251), secret = %q", polls, result.ClientSecret)
	}
}

// A final tenant report contradicting the issuing domain is a protocol
// violation, not a brand override: the saved brand must never diverge from
// the domain that issued the credentials.
func TestRegisterAppWithDiscovery_ContradictoryFinalBrandFails(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "accounts.feishu.cn" {
			return jsonResponse(`{"error":"authorization_pending","user_info":{"tenant_brand":"lark"}}`), nil
		}
		// The lark domain issues credentials but reports a feishu tenant.
		return jsonResponse(`{"client_id":"cli_x","client_secret":"test-secret","user_info":{"tenant_brand":"feishu"}}`), nil
	})}
	resp := &AppRegistrationResponse{DeviceCode: "device", Interval: 0, ExpiresIn: 5}

	_, _, err := RegisterAppWithDiscovery(context.Background(), client, resp, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "contradictory tenant brand") {
		t.Errorf("err = %v, want contradictory-tenant-brand protocol error", err)
	}
}

// A cancelled body read during begin must keep its context cause so the
// command layer classifies it as a cancellation, not an API failure.
func TestRequestAppRegistration_BodyReadCancelKeepsCause(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(&errReader{err: context.Canceled}),
			Header:     make(http.Header),
		}, nil
	})}
	_, err := RequestAppRegistration(context.Background(), client, core.BrandFeishu, AppRegistrationBeginOptions{AuthMethod: core.AuthMethodClientSecret}, io.Discard)
	if !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want a context.Canceled cause", err)
	}
}

type errReader struct{ err error }

func (r *errReader) Read([]byte) (int, error) { return 0, r.err }

func captureRegistrationForm(t *testing.T, form *url.Values, reply string) *http.Client {
	t.Helper()
	return &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if err := req.ParseForm(); err != nil {
			t.Fatal(err)
		}
		*form = req.PostForm
		return jsonResponse(reply), nil
	})}
}

func TestRequestAppRegistrationInit_ErrorOnMissingNonce(t *testing.T) {
	var body url.Values
	httpClient := captureRegistrationForm(t, &body, `{"supported_auth_methods":["client_secret"]}`)
	if _, err := RequestAppRegistrationInit(context.Background(), httpClient); err == nil {
		t.Fatal("expected error when server returns no nonce")
	}
}

const beginRespJSON = `{"device_code":"dc","user_code":"uc","verification_uri":"https://example/verify","expires_in":300,"interval":5}`

func TestRequestAppRegistrationTargetsExistingApp(t *testing.T) {
	var form url.Values
	opts := AppRegistrationBeginOptions{AuthMethod: core.AuthMethodPrivateKeyJWTLocalKeyPair, AuthAttestation: "signed.jwt.value", TargetAppID: "cli_existing"}
	resp, err := RequestAppRegistration(context.Background(), captureRegistrationForm(t, &form, beginRespJSON), core.BrandLark, opts, nil)
	if err != nil {
		t.Fatal(err)
	}
	if form.Get("client_id") != opts.TargetAppID || form.Get("auth_attestation") != opts.AuthAttestation {
		t.Fatalf("unexpected begin form: %v", form)
	}
	displayURL, err := url.Parse(BuildVerificationURL(resp.VerificationUriComplete, "1.2.3", opts.TargetAppID))
	if err != nil {
		t.Fatal(err)
	}
	if displayURL.Host != "open.larksuite.com" || displayURL.Path != "/page/cli" ||
		displayURL.Query().Get("user_code") != "uc" || displayURL.Query().Get("clientID") != opts.TargetAppID {
		t.Errorf("existing-app verification URL = %q", displayURL)
	}
}
