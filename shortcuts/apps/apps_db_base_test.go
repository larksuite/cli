// Copyright (c) 2026 Lark Technologies Pte. Ltd.
// SPDX-License-Identifier: MIT

package apps

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/larksuite/cli/errs"
	"github.com/larksuite/cli/extension/fileio"
	"github.com/larksuite/cli/internal/cmdutil"
	"github.com/larksuite/cli/internal/httpmock"
	"github.com/larksuite/cli/internal/output"
	"github.com/larksuite/cli/shortcuts/common"
)

func TestAppsDBBaseDryRun(t *testing.T) {
	cases := []struct {
		sc           common.Shortcut
		args         []string
		method, path string
		body         map[string]any
	}{
		{AppsDBBaseList, nil, "POST", "/db_base/list", nil},
		{AppsDBBaseTableGet, []string{"--base-token", "base_x", "--table-ids", "tbl_a,tbl_b", "--table-ids", "tbl_c"}, "POST", "/db_base/table_ddl", map[string]any{"base_token": "base_x", "table_ids": []any{"tbl_a", "tbl_b", "tbl_c"}}},
		{AppsDBBaseCreate, []string{"--name", "Orders"}, "POST", "/db_base/create", map[string]any{"name": "Orders"}},
		{AppsDBBaseBind, []string{"--base-token", "base_x", "--table-ids", "tbl_a,tbl_b"}, "POST", "/db_base/bind", map[string]any{"base_token": "base_x", "table_ids": []any{"tbl_a", "tbl_b"}}},
		{AppsDBBaseUnbind, []string{"--base-token", "base_x", "--whole-base"}, "POST", "/db_base/unbind", map[string]any{"base_token": "base_x", "remove_whole_base": true}},
		{AppsDBBaseExecute, []string{"--sql", "  SELECT 1;\n"}, "POST", "/db_base/sql", map[string]any{"sql": "  SELECT 1;\n"}},
	}
	for _, tc := range cases {
		t.Run(tc.sc.Command, func(t *testing.T) {
			f, out, _ := newAppsExecuteFactory(t)
			args := append([]string{tc.sc.Command, "--app-id", "app_x", "--as", "user", "--dry-run"}, tc.args...)
			if err := runAppsShortcut(t, tc.sc, args, f, out); err != nil {
				t.Fatal(err)
			}
			var env dryRunAPIEnvelope
			if err := json.Unmarshal(out.Bytes(), &env); err != nil {
				t.Fatal(err)
			}
			if len(env.API) != 1 || env.API[0].Method != tc.method || env.API[0].URL != "/open-apis/spark/v1/apps/app_x"+tc.path {
				t.Fatalf("API = %+v", env.API)
			}
			if !reflect.DeepEqual(env.API[0].Body, tc.body) || len(env.API[0].Params) != 0 {
				t.Fatalf("body/params = %#v %#v", env.API[0].Body, env.API[0].Params)
			}
		})
	}
}

func TestAppsDBBaseValidation(t *testing.T) {
	cases := []struct {
		sc    common.Shortcut
		args  []string
		param string
	}{
		{AppsDBBaseTableGet, []string{"--base-token", "base_x", "--table-ids", ""}, "--table-ids"},
		{AppsDBBaseTableGet, []string{"--base-token", "base_x", "--table-ids", strings.Repeat("a", 513)}, "--table-ids"},
		{AppsDBBaseBind, []string{"--base-token", "base_x", "--table-ids", "tbl_a,,tbl_b"}, "--table-ids"},
		{AppsDBBaseBind, []string{"--base-token", "base_x", "--table-ids", strings.Repeat("tbl_a,", 1000) + "tbl_b"}, "--table-ids"},
		{AppsDBBaseUnbind, []string{"--base-token", "base_x"}, "--table-ids"},
		{AppsDBBaseUnbind, []string{"--base-token", "base_x", "--whole-base", "--table-ids", "tbl_a"}, "--whole-base"},
		{AppsDBBaseExecute, []string{"--sql", " \n"}, "--sql"},
		{AppsDBBaseExecute, []string{"--sql", "SELECT 1", "--file", "query.sql"}, "--file"},
		{AppsDBBaseExecute, []string{"--sql", strings.Repeat("a", 1048577)}, "--sql"},
	}
	for _, tc := range cases {
		t.Run(tc.sc.Command+tc.param+strings.Join(tc.args[:1], ""), func(t *testing.T) {
			f, out, _ := newAppsExecuteFactory(t)
			args := append([]string{tc.sc.Command, "--app-id", "app_x", "--as", "user", "--dry-run"}, tc.args...)
			err := runAppsShortcut(t, tc.sc, args, f, out)
			p := requireAppsValidationProblem(t, err)
			var ve *errs.ValidationError
			if !errors.As(err, &ve) || ve.Param != tc.param {
				t.Fatalf("problem=%+v err=%#v", p, err)
			}
		})
	}
}

func TestAppsDBBaseUnbindRejectsExplicitEmptyTableIDsWithWholeBase(t *testing.T) {
	f, out, _ := newAppsExecuteFactory(t)
	args := []string{
		"+db-base-unbind", "--app-id", "app_x", "--as", "user",
		"--base-token", "base_x", "--whole-base", "--table-ids", "", "--dry-run",
	}
	err := runAppsShortcut(t, AppsDBBaseUnbind, args, f, out)
	requireAppsValidationProblem(t, err)
	var invalid *errs.ValidationError
	if !errors.As(err, &invalid) || invalid.Param != "--whole-base" || out.Len() != 0 {
		t.Fatalf("want mutually exclusive flags rejected before generating a plan, err=%v stdout=%s", err, out)
	}
}

func TestAppsDBBaseRequiresRealAppID(t *testing.T) {
	for _, tc := range []struct {
		sc   common.Shortcut
		args []string
	}{
		{AppsDBBaseList, nil},
		{AppsDBBaseTableGet, []string{"--base-token", "base_x", "--table-ids", "tbl_a"}},
		{AppsDBBaseCreate, nil},
		{AppsDBBaseBind, []string{"--base-token", "base_x", "--table-ids", "tbl_a"}},
		{AppsDBBaseUnbind, []string{"--base-token", "base_x", "--whole-base"}},
		{AppsDBBaseExecute, []string{"--sql", "SELECT 1"}},
	} {
		t.Run(tc.sc.Command, func(t *testing.T) {
			f, out, _ := newAppsExecuteFactory(t)
			args := append([]string{tc.sc.Command, "--app-id", "page_example123", "--as", "user", "--dry-run"}, tc.args...)
			err := runAppsShortcut(t, tc.sc, args, f, out)
			p := requireAppsValidationProblem(t, err)
			var ve *errs.ValidationError
			if !errors.As(err, &ve) || ve.Param != "--app-id" || !strings.Contains(p.Hint, "apps +get") || out.Len() != 0 {
				t.Fatalf("want --app-id validation with a +get hint and no request preview, got %+v / %s", p, out.String())
			}
		})
	}
}

func TestAppsDBBaseListKeepsEmptyArrays(t *testing.T) {
	f, out, reg := newAppsExecuteFactory(t)
	list := &httpmock.Stub{Method: "POST", URL: "/open-apis/spark/v1/apps/app_x/db_base/list", Body: map[string]any{"code": 0, "data": map[string]any{"bindings": []any{}}}}
	reg.Register(list)
	if err := runAppsShortcut(t, AppsDBBaseList, []string{"+db-base-list", "--app-id", "app_x", "--as", "user"}, f, out); err != nil {
		t.Fatal(err)
	}
	data := decodeSuccessData(t, out)
	if bindings, ok := data["bindings"].([]any); !ok || len(bindings) != 0 {
		t.Fatalf("data = %v", data)
	}
	if len(list.CapturedBody) != 0 {
		t.Fatalf("list body = %q, want no body", list.CapturedBody)
	}
	reg.Verify(t)
}

func TestAppsDBBaseTableGetReturnsDDL(t *testing.T) {
	f, out, reg := newAppsExecuteFactory(t)
	firstDDL := "CREATE TABLE \"base_x\".\"tbl_a\" (\n  \"id\" text\n);"
	secondDDL := "CREATE TABLE \"base_x\".\"tbl_b\" (\"quantity\" bigint);"
	want := map[string]any{"tables": []any{
		map[string]any{"table_id": "tbl_a", "table_name": "订单", "ddl": firstDDL},
		map[string]any{"table_id": "tbl_b", "table_name": "库存", "ddl": secondDDL},
	}}
	stub := &httpmock.Stub{
		Method: "POST", URL: "/open-apis/spark/v1/apps/app_x/db_base/table_ddl",
		Body: map[string]any{"code": 0, "data": want},
	}
	reg.Register(stub)
	args := []string{"+db-base-table-get", "--app-id", "app_x", "--as", "user", "--base-token", "base_x", "--table-ids", "tbl_a,tbl_b"}
	if err := runAppsShortcut(t, AppsDBBaseTableGet, args, f, out); err != nil {
		t.Fatal(err)
	}
	if got := decodeSuccessData(t, out); !reflect.DeepEqual(got, want) {
		t.Fatalf("data = %#v, want %#v", got, want)
	}
	var request map[string]any
	if err := json.Unmarshal(stub.CapturedBody, &request); err != nil {
		t.Fatal(err)
	}
	wantRequest := map[string]any{"base_token": "base_x", "table_ids": []any{"tbl_a", "tbl_b"}}
	if !reflect.DeepEqual(request, wantRequest) {
		t.Fatalf("body = %#v, want %#v", request, wantRequest)
	}
	reg.Verify(t)
}

func TestAppsDBBaseTableGetRejectsInvalidResponse(t *testing.T) {
	for name, data := range map[string]map[string]any{
		"missing_tables": {},
		"missing_ddl":    {"tables": []any{map[string]any{"table_id": "tbl_a", "table_name": "订单"}}},
	} {
		t.Run(name, func(t *testing.T) {
			f, out, reg := newAppsExecuteFactory(t)
			reg.Register(&httpmock.Stub{Method: "POST", URL: "/db_base/table_ddl", Body: map[string]any{"code": 0, "data": data}})
			args := []string{"+db-base-table-get", "--app-id", "app_x", "--as", "user", "--base-token", "base_x", "--table-ids", "tbl_a"}
			err := runAppsShortcut(t, AppsDBBaseTableGet, args, f, out)
			var problem *errs.InternalError
			if !errors.As(err, &problem) || problem.Subtype != errs.SubtypeInvalidResponse || out.Len() != 0 {
				t.Fatalf("err = %v, stdout = %q", err, out.String())
			}
			reg.Verify(t)
		})
	}
}

func TestAppsDBBaseTableGetPreservesBatchError(t *testing.T) {
	f, out, reg := newAppsExecuteFactory(t)
	reg.Register(&httpmock.Stub{Method: "POST", URL: "/db_base/table_ddl", Body: map[string]any{
		"code": 2200, "msg": "one table could not be read", "log_id": "ddl-log",
	}})
	args := []string{"+db-base-table-get", "--app-id", "app_x", "--as", "user", "--base-token", "base_x", "--table-ids", "tbl_a,tbl_b"}
	err := runAppsShortcut(t, AppsDBBaseTableGet, args, f, out)
	var apiErr *errs.APIError
	if !errors.As(err, &apiErr) || apiErr.Code != 2200 || apiErr.LogID != "ddl-log" || out.Len() != 0 {
		t.Fatalf("err = %v, stdout = %q", err, out.String())
	}
	reg.Verify(t)
}

func TestAppsDBBaseCreatePartialKeepsResources(t *testing.T) {
	f, out, reg := newAppsExecuteFactory(t)
	reg.Register(&httpmock.Stub{Method: "POST", URL: "/db_base/create", Body: map[string]any{"code": 0, "data": map[string]any{"base_token": "base_x", "default_table_id": "tbl_a", "bound": false, "binding_error": map[string]any{"code": "bind_failed", "message": "binding failed"}, "secret": "must not be projected"}}})
	err := runAppsShortcut(t, AppsDBBaseCreate, []string{"+db-base-create", "--app-id", "app_x", "--as", "user", "--yes"}, f, out)
	if output.ExitCodeOf(err) != 1 {
		t.Fatalf("err = %v", err)
	}
	var env struct {
		OK   bool           `json:"ok"`
		Data map[string]any `json:"data"`
	}
	if e := json.Unmarshal(out.Bytes(), &env); e != nil {
		t.Fatal(e)
	}
	if env.OK || env.Data["base_token"] != "base_x" || env.Data["default_table_id"] != "tbl_a" || env.Data["bound"] != false || env.Data["secret"] != nil {
		t.Fatalf("output = %s", out.String())
	}
}

func TestAppsDBBaseBindingChangedFalseAndPartial(t *testing.T) {
	for _, tc := range []struct {
		name     string
		changed  bool
		apiCode  int
		bizError bool
	}{
		{"no_change", false, 0, false}, {"committed_with_error", true, 2200, true},
		{"business_error_only", true, 0, true}, {"api_error_only", true, 2200, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, out, reg := newAppsExecuteFactory(t)
			result := map[string]any{"changed": tc.changed}
			if tc.bizError {
				result["error"] = map[string]any{"code": "postprocess_failed", "message": "committed, follow-up failed"}
			}
			stub := &httpmock.Stub{Method: "POST", URL: "/db_base/bind", Body: map[string]any{"code": tc.apiCode, "msg": "server error", "log_id": "mock_log", "data": map[string]any{"result": result}}}
			reg.Register(stub)
			err := runAppsShortcut(t, AppsDBBaseBind, []string{"+db-base-bind", "--app-id", "app_x", "--as", "user", "--base-token", "base_x", "--table-ids", "tbl_a,tbl_b", "--table-ids", "tbl_c", "--yes"}, f, out)
			partial := tc.bizError || tc.apiCode != 0
			var partialErr *output.PartialFailureError
			if (err != nil) != partial || (partial && !errors.As(err, &partialErr)) {
				t.Fatalf("err=%v", err)
			}
			var env struct {
				OK   bool `json:"ok"`
				Data struct {
					AppID     string        `json:"app_id"`
					BaseToken string        `json:"base_token"`
					Tables    []string      `json:"table_ids"`
					APIError  *errs.Problem `json:"api_error"`
					Result    struct {
						Changed *bool         `json:"changed"`
						Error   *appBaseError `json:"error"`
					} `json:"result"`
				} `json:"data"`
			}
			if e := json.Unmarshal(out.Bytes(), &env); e != nil {
				t.Fatal(e)
			}
			if env.OK == partial || env.Data.Result.Changed == nil || *env.Data.Result.Changed != tc.changed || env.Data.AppID != "app_x" || env.Data.BaseToken != "base_x" || !reflect.DeepEqual(env.Data.Tables, []string{"tbl_a", "tbl_b", "tbl_c"}) {
				t.Fatalf("output=%s", out.String())
			}
			bizError := env.Data.Result.Error
			if (bizError != nil) != tc.bizError || (bizError != nil &&
				(appBaseString(bizError.Code) != "postprocess_failed" || appBaseString(bizError.Message) != "committed, follow-up failed")) {
				t.Fatalf("unexpected result.error: %s", out.String())
			}
			apiError := env.Data.APIError
			if (apiError != nil) != (tc.apiCode != 0) || (apiError != nil &&
				(apiError.Code != tc.apiCode || apiError.LogID != "mock_log" || apiError.Retryable)) {
				t.Fatalf("unexpected api_error: %s", out.String())
			}
			if len(stub.CapturedBodies) != 1 {
				t.Fatalf("request count=%d", len(stub.CapturedBodies))
			}
		})
	}
}

func TestAppsDBBaseRejectsMissingChanged(t *testing.T) {
	f, out, reg := newAppsExecuteFactory(t)
	reg.Register(&httpmock.Stub{Method: "POST", URL: "/db_base/unbind", Body: map[string]any{"code": 0, "data": map[string]any{"result": map[string]any{}}}})
	err := runAppsShortcut(t, AppsDBBaseUnbind, []string{"+db-base-unbind", "--app-id", "app_x", "--as", "user", "--base-token", "base_x", "--whole-base", "--yes"}, f, out)
	p := requireAppsProblem(t, err, errs.CategoryInternal)
	if p.Subtype != errs.SubtypeInvalidResponse || out.Len() != 0 {
		t.Fatalf("err=%v out=%s", err, out)
	}
}

func TestAppsDBBaseBindingWritesKeepAPIErrorWithoutSuggestingRetry(t *testing.T) {
	for _, tc := range []struct {
		name string
		data map[string]any
	}{
		{"missing data", nil},
		{"null result", map[string]any{"result": nil}},
		{"missing changed", map[string]any{"result": map[string]any{}}},
		{"malformed error", map[string]any{"result": map[string]any{"changed": true, "error": map[string]any{"code": "failed"}}}},
	} {
		for _, sc := range []common.Shortcut{AppsDBBaseBind, AppsDBBaseUnbind} {
			t.Run(sc.Command+"/"+tc.name, func(t *testing.T) {
				f, out, reg := newAppsExecuteFactory(t)
				stub := &httpmock.Stub{Method: "POST", URL: "/db_base/", Reusable: true, Body: map[string]any{
					"code": 2200, "msg": "server error", "log_id": "mock_log", "data": tc.data,
				}}
				reg.Register(stub)
				args := []string{sc.Command, "--app-id", "app_x", "--as", "user", "--base-token", "base_x", "--yes"}
				if sc.Command == "+db-base-bind" {
					args = append(args, "--table-ids", "tbl_a")
				} else {
					args = append(args, "--whole-base")
				}
				err := runAppsShortcut(t, sc, args, f, out)
				p := requireAppsProblem(t, err, errs.CategoryAPI)
				if p.Code != 2200 || p.LogID != "mock_log" || p.Retryable || !strings.Contains(p.Hint, "+db-base-list --app-id 'app_x'") || len(stub.CapturedBodies) != 1 || out.Len() != 0 {
					t.Fatalf("err=%+v attempts=%d stdout=%s", p, len(stub.CapturedBodies), out)
				}
			})
		}
	}
}

func TestAppsDBBaseSQLPreservesPartialPrefix(t *testing.T) {
	for _, tc := range []struct {
		name         string
		index        int
		wireIndex    any
		affectedRows any
	}{
		{"numeric first failure", 0, 0, nil},
		{"numeric after commit", 1, 1, 0},
		{"string first failure", 0, "0", nil},
		{"string after commit", 1, "1", "0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, out, reg := newAppsExecuteFactory(t)
			results := []any{}
			if tc.index == 1 {
				results = append(results, map[string]any{"statement_type": "UPDATE", "data": "", "affected_rows": tc.affectedRows})
			}
			reg.Register(&httpmock.Stub{Method: "POST", URL: "/db_base/sql", Body: map[string]any{"code": 2200, "msg": "failed", "data": map[string]any{"results": results, "error_statement_index": tc.wireIndex, "error": map[string]any{"code": "statement_failed", "message": "bad statement"}}}})
			err := runAppsShortcut(t, AppsDBBaseExecute, []string{"+db-base-execute", "--app-id", "app_x", "--as", "user", "--sql", "UPDATE x; bad;", "--yes"}, f, out)
			if output.ExitCodeOf(err) != 1 {
				t.Fatalf("err=%v", err)
			}
			var env struct {
				OK   bool `json:"ok"`
				Data struct {
					Results []map[string]any `json:"results"`
					Index   *int             `json:"error_statement_index"`
				} `json:"data"`
			}
			if e := json.Unmarshal(out.Bytes(), &env); e != nil {
				t.Fatal(e)
			}
			if env.OK || env.Data.Index == nil || *env.Data.Index != tc.index || len(env.Data.Results) != tc.index {
				t.Fatalf("output=%s", out.String())
			}
			if tc.index == 1 && env.Data.Results[0]["affected_rows"] != float64(0) {
				t.Fatalf("zero affected_rows lost: %s", out.String())
			}
		})
	}
}

func TestAppsDBBaseSQLSuccessPreservesOpaqueData(t *testing.T) {
	for _, tc := range []struct {
		name      string
		wireCount any
		wantCount int64
	}{
		{"numeric zero", 0, 0},
		{"quoted integer", "1", 1},
		{"numeric int64 max", int64(9223372036854775807), 9223372036854775807},
		{"quoted int64 max", "9223372036854775807", 9223372036854775807},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, out, reg := newAppsExecuteFactory(t)
			reg.Register(&httpmock.Stub{Method: "POST", URL: "/db_base/sql", Body: map[string]any{"code": 0, "data": map[string]any{"results": []any{map[string]any{"statement_type": "SELECT", "data": "opaque value", "record_count": tc.wireCount}}}}})
			if err := runAppsShortcut(t, AppsDBBaseExecute, []string{"+db-base-execute", "--app-id", "app_x", "--as", "user", "--sql", "SELECT 1", "--yes"}, f, out); err != nil {
				t.Fatal(err)
			}
			var env struct {
				Data struct {
					Results []struct {
						Data  string `json:"data"`
						Count *int64 `json:"record_count"`
					} `json:"results"`
				} `json:"data"`
			}
			if err := json.Unmarshal(out.Bytes(), &env); err != nil {
				t.Fatal(err)
			}
			if len(env.Data.Results) != 1 || env.Data.Results[0].Data != "opaque value" || env.Data.Results[0].Count == nil || *env.Data.Results[0].Count != tc.wantCount {
				t.Fatalf("output=%s", out.String())
			}
		})
	}
}

func TestAppsDBBaseSQLRejectsInvalidInteger(t *testing.T) {
	for _, count := range []string{"1.5", "9223372036854775808"} {
		t.Run(count, func(t *testing.T) {
			f, out, reg := newAppsExecuteFactory(t)
			reg.Register(&httpmock.Stub{Method: "POST", URL: "/db_base/sql", Body: map[string]any{"code": 0, "data": map[string]any{"results": []any{map[string]any{"statement_type": "SELECT", "data": "[]", "record_count": count}}}}})
			err := runAppsShortcut(t, AppsDBBaseExecute, []string{"+db-base-execute", "--app-id", "app_x", "--as", "user", "--sql", "SELECT 1", "--yes"}, f, out)
			p := requireAppsProblem(t, err, errs.CategoryInternal)
			if p.Subtype != errs.SubtypeInvalidResponse || out.Len() != 0 {
				t.Fatalf("err=%v out=%s", err, out)
			}
		})
	}
}

func TestAppsDBBaseUnknownWritesAreNotRetryable(t *testing.T) {
	for _, sc := range []common.Shortcut{AppsDBBaseCreate, AppsDBBaseExecute} {
		t.Run(sc.Command, func(t *testing.T) {
			f, out, reg := newAppsExecuteFactory(t)
			stub := &httpmock.Stub{Method: "POST", URL: "/db_base/", Reusable: true, Status: 502, RawBody: []byte("bad gateway"), Headers: http.Header{"X-Tt-Logid": []string{"mock-log"}}}
			reg.Register(stub)
			args := []string{sc.Command, "--app-id", "app_x", "--as", "user", "--yes"}
			if sc.Command == "+db-base-execute" {
				args = append(args, "--sql", "UPDATE x SET a=1")
			}
			err := runAppsShortcut(t, sc, args, f, out)
			p, ok := errs.ProblemOf(err)
			if !ok || p.Retryable || p.Code != 502 || len(stub.CapturedBodies) != 1 || out.Len() != 0 {
				t.Fatalf("err=%+v attempts=%d stdout=%s", p, len(stub.CapturedBodies), out.String())
			}
		})
	}
}

func TestAppsDBBasePartialKeepsAPIError(t *testing.T) {
	for _, sc := range []common.Shortcut{AppsDBBaseCreate, AppsDBBaseBind, AppsDBBaseExecute} {
		t.Run(sc.Command, func(t *testing.T) {
			f, out, reg := newAppsExecuteFactory(t)
			data := map[string]any{"result": map[string]any{"changed": true}}
			if sc.Command == "+db-base-create" {
				data = map[string]any{"base_token": "base_x", "default_table_id": "tbl_a", "bound": true}
			}
			args := []string{sc.Command, "--app-id", "app_x", "--as", "user", "--yes"}
			if sc.Command == "+db-base-bind" {
				args = append(args, "--base-token", "base_x", "--table-ids", "tbl_a")
			} else if sc.Command == "+db-base-execute" {
				args = append(args, "--sql", "UPDATE x SET a=1")
				data = map[string]any{"results": []any{map[string]any{"statement_type": "UPDATE", "data": "", "affected_rows": 1}}}
			}
			reg.Register(&httpmock.Stub{Method: "POST", URL: "/db_base/", Body: map[string]any{"code": 2200, "msg": "follow-up unavailable", "log_id": "mock_log", "data": data}})
			err := runAppsShortcut(t, sc, args, f, out)
			if output.ExitCodeOf(err) != 1 {
				t.Fatalf("err=%v", err)
			}
			var env struct {
				OK   bool `json:"ok"`
				Data struct {
					APIError *errs.Problem `json:"api_error"`
				} `json:"data"`
			}
			if e := json.Unmarshal(out.Bytes(), &env); e != nil {
				t.Fatal(e)
			}
			if env.OK || env.Data.APIError == nil || env.Data.APIError.Code != 2200 || env.Data.APIError.LogID != "mock_log" || env.Data.APIError.Retryable {
				t.Fatalf("missing original API error: %s", out.String())
			}
		})
	}
}

func TestAppsDBBaseSQLFileAndStdin(t *testing.T) {
	const sql = "  SELECT 1;\n"
	for _, input := range []string{"file", "stdin"} {
		t.Run(input, func(t *testing.T) {
			cmdutil.TestChdir(t, t.TempDir())
			f, out, _ := newAppsExecuteFactory(t)
			args := []string{"+db-base-execute", "--app-id", "app_x", "--as", "user", "--dry-run"}
			if input == "file" {
				if err := os.WriteFile("query.sql", []byte(sql), 0600); err != nil {
					t.Fatal(err)
				}
				args = append(args, "--file", "query.sql")
			} else {
				f.IOStreams.In = strings.NewReader(sql)
				args = append(args, "--sql", "-")
			}
			if err := runAppsShortcut(t, AppsDBBaseExecute, args, f, out); err != nil {
				t.Fatal(err)
			}
			var env dryRunAPIEnvelope
			if err := json.Unmarshal(out.Bytes(), &env); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(env.API[0].Body, map[string]any{"sql": sql}) {
				t.Fatalf("body=%#v", env.API[0].Body)
			}
		})
	}
}

func TestAppsDBBaseRegisteredAndRiskGate(t *testing.T) {
	want := map[string]string{"+db-base-list": "read", "+db-base-table-get": "read", "+db-base-create": "high-risk-write", "+db-base-bind": "high-risk-write", "+db-base-unbind": "high-risk-write", "+db-base-execute": "high-risk-write"}
	for _, sc := range Shortcuts() {
		risk, ok := want[sc.Command]
		if !ok {
			continue
		}
		delete(want, sc.Command)
		if sc.Risk != risk || !reflect.DeepEqual(sc.AuthTypes, []string{"user"}) || !sc.HasFormat || sc.Validate == nil || sc.DryRun == nil {
			t.Fatalf("metadata=%+v", sc)
		}
		if risk == "read" {
			if !reflect.DeepEqual(sc.Scopes, []string{"spark:app:read"}) {
				t.Fatalf("%s scopes = %v", sc.Command, sc.Scopes)
			}
			continue
		}
		t.Run(sc.Command, func(t *testing.T) {
			f, out, _ := newAppsExecuteFactory(t)
			args := []string{sc.Command, "--app-id", "app_x", "--as", "user"}
			if sc.Command == "+db-base-bind" {
				args = append(args, "--base-token", "base_x", "--table-ids", "tbl_a")
			}
			if sc.Command == "+db-base-unbind" {
				args = append(args, "--base-token", "base_x", "--whole-base")
			}
			if sc.Command == "+db-base-execute" {
				args = append(args, "--sql", "SELECT 1")
			}
			err := runAppsShortcut(t, sc, args, f, out)
			if output.ExitCodeOf(err) != 10 {
				t.Fatalf("risk gate err=%v", err)
			}
		})
	}
	if len(want) != 0 {
		t.Fatalf("unregistered commands=%v", want)
	}
}

type sqlFileAvailableOnce struct {
	fileio.FileIO
	opens int
}

func (provider *sqlFileAvailableOnce) Open(path string) (fileio.File, error) {
	provider.opens++
	if provider.opens > 1 {
		return nil, os.ErrNotExist
	}
	return provider.FileIO.Open(path)
}

func TestAppsDBBaseSQLUsesValidatedFileContents(t *testing.T) {
	const sql = "  SELECT 1;\n"
	for _, mode := range []string{"--dry-run", "--yes"} {
		t.Run(mode, func(t *testing.T) {
			cmdutil.TestChdir(t, t.TempDir())
			if err := os.WriteFile("query.sql", []byte(sql), 0600); err != nil {
				t.Fatal(err)
			}
			f, out, reg := newAppsExecuteFactory(t)
			provider := &sqlFileAvailableOnce{FileIO: f.ResolveFileIO(context.Background())}
			f.FileIOProvider = sourceFileIOProvider{fio: provider}
			stub := &httpmock.Stub{Method: "POST", URL: "/db_base/sql",
				Body: map[string]any{"code": 0, "data": map[string]any{"results": []any{}}}}
			if mode == "--yes" {
				reg.Register(stub)
			}
			args := []string{"+db-base-execute", "--app-id", "app_x", "--as", "user", "--file", "query.sql", mode}
			if err := runAppsShortcut(t, AppsDBBaseExecute, args, f, out); err != nil {
				t.Fatal(err)
			}
			if provider.opens != 1 {
				t.Fatalf("SQL file opened %d times, want 1", provider.opens)
			}
			if mode == "--dry-run" {
				var env dryRunAPIEnvelope
				if err := json.Unmarshal(out.Bytes(), &env); err != nil {
					t.Fatal(err)
				}
				if len(env.API) != 1 || env.API[0].Body["sql"] != sql {
					t.Fatalf("preview did not use validated SQL: %s", out)
				}
			} else {
				var body appBaseSQLRequest
				if err := json.Unmarshal(stub.CapturedBody, &body); err != nil || body.SQL != sql {
					t.Fatalf("request did not use validated SQL: %s (%v)", stub.CapturedBody, err)
				}
			}
			reg.Verify(t)
		})
	}
}
