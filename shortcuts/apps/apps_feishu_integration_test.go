// Copyright (c) 2026 Lark Technologies Pte. Ltd.
// SPDX-License-Identifier: MIT

package apps

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/larksuite/cli/errs"
	"github.com/larksuite/cli/internal/httpmock"
	"github.com/larksuite/cli/shortcuts/common"
)

const feishuIntegrationTestBase = "/open-apis/spark/v1/apps/app_x/feishu-integration"

func decodeFeishuEnvelope(t *testing.T, raw string) map[string]interface{} {
	t.Helper()
	var envelope map[string]interface{}
	if err := json.Unmarshal([]byte(raw), &envelope); err != nil {
		t.Fatalf("stdout is not JSON: %v\n%s", err, raw)
	}
	return envelope
}

func TestFeishuIntegrationList_SendsQueryAndReportsPagination(t *testing.T) {
	factory, stdout, reg := newAppsExecuteFactory(t)
	var query string
	reg.Register(&httpmock.Stub{
		Method:  http.MethodGet,
		URL:     "/open-apis/spark/v1/feishu-integration/available-apps",
		OnMatch: func(req *http.Request) { query = req.URL.RawQuery },
		Body: map[string]interface{}{"code": 0, "data": map[string]interface{}{
			"apps": []interface{}{map[string]interface{}{
				"lark_app_id": "cli_a1", "name": "生产数据助手", "avatar_url": "https://a/b.png",
				"app_status": "enabled", "console_url": "https://open.feishu.cn/app/cli_a1",
			}},
			"has_more": true, "page_token": "next-1",
		}},
	})

	err := runAppsShortcut(t, AppsFeishuIntegrationList, []string{"+lark-integration-list",
		"--keyword", "生产", "--page-size", "15", "--page-token", "p0", "--as", "user"}, factory, stdout)
	if err != nil {
		t.Fatalf("execute err=%v", err)
	}
	for _, want := range []string{"keyword=", "page_size=15", "page_token=p0"} {
		if !strings.Contains(query, want) {
			t.Errorf("query %q missing %q", query, want)
		}
	}
	envelope := decodeFeishuEnvelope(t, stdout.String())
	data := envelope["data"].(map[string]interface{})
	apps := data["apps"].([]interface{})
	if len(apps) != 1 || apps[0].(map[string]interface{})["lark_app_id"] != "cli_a1" {
		t.Fatalf("apps not passed through: %v", data)
	}
	if data["page_token"] != "next-1" || data["has_more"] != true {
		t.Fatalf("page_token/has_more must pass through: %v", data)
	}
	meta, _ := envelope["meta"].(map[string]interface{})
	pagination, _ := meta["pagination"].(map[string]interface{})
	if pagination["complete"] != false || pagination["next_token"] != "next-1" {
		t.Fatalf("pagination meta = %v, want incomplete with next-1", meta)
	}
}

func TestFeishuIntegrationList_OmitsUnsetQueryAndPassesResponseThrough(t *testing.T) {
	factory, stdout, reg := newAppsExecuteFactory(t)
	var query string
	reg.Register(&httpmock.Stub{
		Method:  http.MethodGet,
		URL:     "/open-apis/spark/v1/feishu-integration/available-apps",
		OnMatch: func(req *http.Request) { query = req.URL.RawQuery },
		Body:    map[string]interface{}{"code": 0, "data": map[string]interface{}{"has_more": false, "page_token": ""}},
	})
	if err := runAppsShortcut(t, AppsFeishuIntegrationList,
		[]string{"+lark-integration-list", "--as", "user"}, factory, stdout); err != nil {
		t.Fatalf("execute err=%v", err)
	}
	if query != "" {
		t.Fatalf("unset flags must not be sent, got query %q", query)
	}
	// The response is passed through as-is: no apps key is added.
	data := decodeFeishuEnvelope(t, stdout.String())["data"].(map[string]interface{})
	if _, ok := data["apps"]; ok || data["has_more"] != false {
		t.Fatalf("response must pass through unchanged: %v", data)
	}
}

func TestFeishuIntegrationList_RejectsNonPositivePageSize(t *testing.T) {
	factory, stdout, _ := newAppsExecuteFactory(t)
	err := runAppsShortcut(t, AppsFeishuIntegrationList,
		[]string{"+lark-integration-list", "--page-size", "0", "--as", "user"}, factory, stdout)
	assertFeishuValidationParam(t, err, "--page-size")
}

func TestFeishuIntegration_RejectsNonAppIDs(t *testing.T) {
	cases := []struct {
		name string
		run  func() error
	}{
		{"get", func() error {
			f, out, _ := newAppsExecuteFactory(t)
			return runAppsShortcut(t, AppsFeishuIntegrationGet, []string{"+lark-integration-get", "--app-id", "7123456789", "--as", "user"}, f, out)
		}},
		{"unbind", func() error {
			f, out, _ := newAppsExecuteFactory(t)
			return runAppsShortcut(t, AppsFeishuIntegrationUnbind, []string{"+lark-integration-unbind", "--app-id", "doccnX", "--as", "user"}, f, out)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) { assertFeishuValidationParam(t, tc.run(), "--app-id") })
	}
}

func TestFeishuIntegrationGet_PassesThroughUnchanged(t *testing.T) {
	factory, stdout, reg := newAppsExecuteFactory(t)
	reg.Register(&httpmock.Stub{
		Method: http.MethodGet,
		URL:    feishuIntegrationTestBase,
		Body: map[string]interface{}{"code": 0, "data": map[string]interface{}{
			"dev": map[string]interface{}{
				"lark_app_id": "cli_a1", "name": "生产数据助手", "avatar_url": "", "app_status": "pending",
				"console_url": "https://open.feishu.cn/app/cli_a1", "secret_valid": true,
				"audit_status": "auditing", "bound_by": "6912345678901234567",
				"bound_at":         "1762761600000",
				"new_server_field": "kept",
			},
			"consistent": false, "has_unpublished_change": true,
		}},
	})
	if err := runAppsShortcut(t, AppsFeishuIntegrationGet,
		[]string{"+lark-integration-get", "--app-id", "app_x", "--as", "user"}, factory, stdout); err != nil {
		t.Fatalf("execute err=%v", err)
	}
	got := stdout.String()
	data := decodeFeishuEnvelope(t, got)["data"].(map[string]interface{})
	dev := data["dev"].(map[string]interface{})
	if dev["audit_status"] != "auditing" || dev["secret_valid"] != true {
		t.Fatalf("dev binding not passed through: %v", dev)
	}
	// Fields are passed through unchanged, including ones the CLI does not model.
	if dev["bound_at"] != "1762761600000" || dev["new_server_field"] != "kept" {
		t.Fatalf("dev binding must pass through unchanged: %v", dev)
	}
	if _, ok := data["online"]; ok {
		t.Fatalf("an unbound online must stay absent: %v", data)
	}
	if data["has_unpublished_change"] != true || data["consistent"] != false {
		t.Fatalf("derived flags not kept: %v", data)
	}
}

func TestFeishuIntegrationGet_PrettyShowsBothEnvironments(t *testing.T) {
	factory, stdout, reg := newAppsExecuteFactory(t)
	reg.Register(&httpmock.Stub{
		Method: http.MethodGet,
		URL:    feishuIntegrationTestBase,
		Body: map[string]interface{}{"code": 0, "data": map[string]interface{}{
			"online": map[string]interface{}{
				"lark_app_id": "cli_old", "name": "旧机器人", "app_status": "enabled", "audit_status": "auditing", "bound_by": "1", "bound_at": 1,
			},
			"consistent": false, "has_unpublished_change": true,
		}},
	})
	if err := runAppsShortcut(t, AppsFeishuIntegrationGet,
		[]string{"+lark-integration-get", "--app-id", "app_x", "--format", "pretty", "--as", "user"}, factory, stdout); err != nil {
		t.Fatalf("execute err=%v", err)
	}
	got := stdout.String()
	for _, want := range []string{"online", "(not bound)", "cli_old", "unknown", "audit_status", "auditing", "has_unpublished_change: true"} {
		if !strings.Contains(got, want) {
			t.Errorf("pretty output missing %q:\n%s", want, got)
		}
	}
}

func TestFeishuIntegrationGet_PrettyMissingAndEmptyAuditStatus(t *testing.T) {
	factory, stdout, reg := newAppsExecuteFactory(t)
	reg.Register(&httpmock.Stub{
		Method: http.MethodGet,
		URL:    feishuIntegrationTestBase,
		RawBody: []byte(`{"code":0,"data":{
			"dev":{"lark_app_id":"cli_dev","secret_valid":true},
			"online":{"lark_app_id":"cli_online","secret_valid":true,"audit_status":""}
		}}`),
	})
	if err := runAppsShortcut(t, AppsFeishuIntegrationGet,
		[]string{"+lark-integration-get", "--app-id", "app_x", "--format", "pretty", "--as", "user"}, factory, stdout); err != nil {
		t.Fatal(err)
	}
	for _, row := range []string{"dev cli_dev true unknown", "online cli_online true none"} {
		if !strings.Contains(strings.Join(strings.Fields(stdout.String()), " "), row) {
			t.Errorf("pretty output missing %q:\n%s", row, stdout.String())
		}
	}
}

func TestFeishuIntegrationGet_PrettyMissingState(t *testing.T) {
	for _, tc := range []struct {
		name, data, binding, consistent, unpublished string
	}{
		{"empty", `{}`, "(unknown)", "unknown", "unknown"},
		{"partial", `{"consistent":false,"has_unpublished_change":null}`, "(unknown)", "false", "unknown"},
		{"unbound", `{"consistent":false,"has_unpublished_change":false}`, "(not bound)", "false", "false"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			factory, stdout, reg := newAppsExecuteFactory(t)
			reg.Register(&httpmock.Stub{Method: http.MethodGet, URL: feishuIntegrationTestBase,
				RawBody: []byte(`{"code":0,"data":` + tc.data + `}`)})
			err := runAppsShortcut(t, AppsFeishuIntegrationGet, []string{"+lark-integration-get", "--app-id", "app_x", "--format", "pretty", "--as", "user"}, factory, stdout)
			if err != nil {
				t.Fatal(err)
			}
			got := stdout.String()
			flags := "consistent: " + tc.consistent + "\nhas_unpublished_change: " + tc.unpublished + "\n"
			if strings.Count(got, tc.binding) != 2 || !strings.Contains(got, flags) {
				t.Fatalf("unexpected binding state:\n%s", got)
			}
		})
	}
}

func TestFeishuIntegrationList_PrettyRendersTableAndNextPage(t *testing.T) {
	cases := []struct {
		name  string
		data  map[string]interface{}
		wants []string
	}{
		{
			name: "apps with more pages",
			data: map[string]interface{}{
				"apps":     []interface{}{map[string]interface{}{"lark_app_id": "cli_a1", "name": "report bot", "app_status": "enabled"}},
				"has_more": true, "page_token": "p1",
			},
			wants: []string{"lark_app_id", "cli_a1", "report bot", "enabled", `--page-token "p1"`},
		},
		{
			name:  "no apps",
			data:  map[string]interface{}{"apps": []interface{}{}, "has_more": false},
			wants: []string{"No bindable Feishu/Lark apps found."},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			factory, stdout, reg := newAppsExecuteFactory(t)
			reg.Register(&httpmock.Stub{
				Method: http.MethodGet,
				URL:    "/open-apis/spark/v1/feishu-integration/available-apps",
				Body:   map[string]interface{}{"code": 0, "data": tc.data},
			})
			if err := runAppsShortcut(t, AppsFeishuIntegrationList,
				[]string{"+lark-integration-list", "--format", "pretty", "--as", "user"}, factory, stdout); err != nil {
				t.Fatalf("execute err=%v", err)
			}
			got := stdout.String()
			for _, want := range tc.wants {
				if !strings.Contains(got, want) {
					t.Errorf("pretty output missing %q:\n%s", want, got)
				}
			}
		})
	}
}

func TestFeishuIntegrationBind_SendsOnlyLarkAppID(t *testing.T) {
	t.Setenv(envKeyMiaodaAuthnCode, "")
	factory, stdout, reg := newAppsExecuteFactory(t)
	stub := &httpmock.Stub{
		Method: http.MethodPost,
		URL:    feishuIntegrationTestBase + "/bindings",
		Body: map[string]interface{}{"code": 0, "data": map[string]interface{}{
			"env":     "dev",
			"binding": map[string]interface{}{"lark_app_id": "cli_a1", "name": "生产数据助手", "app_status": "enabled", "bound_by": "1", "bound_at": "1762761600000"},
		}},
	}
	reg.Register(stub)
	if err := runAppsShortcut(t, AppsFeishuIntegrationBind, []string{"+lark-integration-bind",
		"--app-id", "app_x", "--lark-app-id", " cli_a1 ", "--as", "user"}, factory, stdout); err != nil {
		t.Fatalf("execute err=%v", err)
	}
	var sent map[string]interface{}
	if err := json.Unmarshal(stub.CapturedBody, &sent); err != nil {
		t.Fatalf("body is not JSON: %v", err)
	}
	if len(sent) != 1 || sent["lark_app_id"] != "cli_a1" {
		t.Fatalf("body = %v, want only lark_app_id=cli_a1", sent)
	}
	data := decodeFeishuEnvelope(t, stdout.String())["data"].(map[string]interface{})
	if data["env"] != "dev" || data["binding"].(map[string]interface{})["bound_at"] != "1762761600000" {
		t.Fatalf("bind result must pass through unchanged: %v", data)
	}
	if _, ok := data["next_steps"]; ok {
		t.Fatalf("output must not add next_steps: %v", data)
	}
}

func TestFeishuIntegrationBind_RejectsNonClientID(t *testing.T) {
	for _, value := range []string{"", "app_x", "7123456789"} {
		factory, stdout, _ := newAppsExecuteFactory(t)
		err := runAppsShortcut(t, AppsFeishuIntegrationBind, []string{"+lark-integration-bind",
			"--app-id", "app_x", "--lark-app-id", value, "--as", "user"}, factory, stdout)
		assertFeishuValidationParam(t, err, "--lark-app-id")
	}
}

func TestFeishuIntegrationUnbind_CallsDeleteWithoutBody(t *testing.T) {
	t.Setenv(envKeyMiaodaAuthnCode, "")
	factory, stdout, reg := newAppsExecuteFactory(t)
	stub := &httpmock.Stub{
		Method: http.MethodDelete,
		URL:    feishuIntegrationTestBase + "/bindings",
		Body:   map[string]interface{}{"code": 0, "data": map[string]interface{}{}},
	}
	reg.Register(stub)
	if err := runAppsShortcut(t, AppsFeishuIntegrationUnbind,
		[]string{"+lark-integration-unbind", "--app-id", "app_x", "--as", "user", "--format", "pretty"}, factory, stdout); err != nil {
		t.Fatalf("execute err=%v", err)
	}
	if len(stub.CapturedBody) != 0 {
		t.Fatalf("unbind must send no body, got %s", stub.CapturedBody)
	}
	got := stdout.String()
	for _, want := range []string{"unbound the Feishu/Lark app from dev"} {
		if !strings.Contains(got, want) {
			t.Errorf("pretty output missing %q:\n%s", want, got)
		}
	}
}

func TestFeishuIntegration_APIErrorKeepsTypedProblem(t *testing.T) {
	factory, stdout, reg := newAppsExecuteFactory(t)
	reg.Register(&httpmock.Stub{
		Method: http.MethodPost,
		URL:    feishuIntegrationTestBase + "/bindings",
		Body:   map[string]interface{}{"code": 1234567, "msg": "lark app not visible"},
	})
	err := runAppsShortcut(t, AppsFeishuIntegrationBind, []string{"+lark-integration-bind",
		"--app-id", "app_x", "--lark-app-id", "cli_a1", "--as", "user"}, factory, stdout)
	p, ok := errs.ProblemOf(err)
	if !ok {
		t.Fatalf("err = %v, want a typed problem", err)
	}
	if p.Code != 1234567 || !strings.Contains(p.Message, "lark app not visible") {
		t.Fatalf("server code/message not preserved: %+v", p)
	}
	if !strings.Contains(p.Hint, "+lark-integration-list") {
		t.Fatalf("hint must point at the list command, got %q", p.Hint)
	}
}

func assertFeishuValidationParam(t *testing.T, err error, param string) {
	t.Helper()
	p, ok := errs.ProblemOf(err)
	if !ok {
		t.Fatalf("err = %v, want a typed validation error", err)
	}
	if p.Category != errs.CategoryValidation {
		t.Fatalf("category = %s, want validation (%v)", p.Category, err)
	}
	if got := validationParamOf(t, err); got != param {
		t.Fatalf("param = %q, want %q (%v)", got, param, err)
	}
}

func TestFeishuIntegration_TerminalNamesSanitizedButJSONPreserved(t *testing.T) {
	name := "safe\x1b[2J\x1b]0;title\x07name"
	for _, tc := range []struct {
		name         string
		shortcut     common.Shortcut
		method, path string
		args         []string
		data         map[string]interface{}
	}{
		{"list", AppsFeishuIntegrationList, http.MethodGet, "/open-apis/spark/v1/feishu-integration/available-apps", nil, map[string]interface{}{"apps": []interface{}{map[string]interface{}{"name": name}}}},
		{"get", AppsFeishuIntegrationGet, http.MethodGet, feishuIntegrationTestBase, []string{"--app-id", "app_x"}, map[string]interface{}{"dev": map[string]interface{}{"name": name}}},
		{"bind", AppsFeishuIntegrationBind, http.MethodPost, feishuIntegrationTestBase + "/bindings", []string{"--app-id", "app_x", "--lark-app-id", "cli_test"}, map[string]interface{}{"binding": map[string]interface{}{"name": name}}},
	} {
		for _, format := range []string{"pretty", "json"} {
			t.Run(tc.name+"/"+format, func(t *testing.T) {
				factory, stdout, reg := newAppsExecuteFactory(t)
				reg.Register(&httpmock.Stub{Method: tc.method, URL: tc.path, Body: map[string]interface{}{"code": 0, "data": tc.data}})
				args := append([]string{"+lark-integration-" + tc.name, "--as", "user", "--format", format}, tc.args...)
				if err := runAppsShortcut(t, tc.shortcut, args, factory, stdout); err != nil {
					t.Fatal(err)
				}
				if format == "pretty" {
					if strings.ContainsAny(stdout.String(), "\x1b\x07") || !strings.Contains(stdout.String(), "safename") {
						t.Fatalf("unsafe pretty output: %q", stdout.String())
					}
				} else {
					data := decodeFeishuEnvelope(t, stdout.String())["data"]
					got, _ := json.Marshal(data)
					want, _ := json.Marshal(tc.data)
					if string(got) != string(want) {
						t.Fatalf("JSON changed: %s want %s", got, want)
					}
				}
			})
		}
	}
}
