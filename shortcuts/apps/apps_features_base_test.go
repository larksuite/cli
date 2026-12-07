// Copyright (c) 2026 Lark Technologies Pte. Ltd.
// SPDX-License-Identifier: MIT

package apps

import (
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/larksuite/cli/errs"
	"github.com/larksuite/cli/internal/httpmock"
	"github.com/larksuite/cli/internal/output"
)

func dualFeaturesResponse(pg, base bool, op map[string]any) map[string]any {
	response := featuresResponse(featureStatusWire(pg), op)
	response["data"].(map[string]any)["features"] = []any{
		map[string]any{"name": "larkbase", "enabled": base},
		featureStatusWire(pg),
	}
	return response
}

func TestAppsFeatures_ProjectsIndependentDatabaseAndBaseSwitches(t *testing.T) {
	factory, stdout, reg := newAppsExecuteFactory(t)
	reg.Register(&httpmock.Stub{Method: "GET", URL: "/open-apis/spark/v1/apps/app_x/features",
		Body: dualFeaturesResponse(false, true, nil)})
	if err := runAppsShortcut(t, AppsFeatures, []string{"+features", "--app-id", "app_x", "--as", "user"}, factory, stdout); err != nil {
		t.Fatalf("execute: %v", err)
	}
	data := decodeSuccessData(t, stdout)
	want := []any{map[string]any{"name": "larkbase", "enabled": true}, map[string]any{"name": "database", "enabled": false}}
	if !reflect.DeepEqual(data["features"], want) {
		t.Fatalf("features = %#v, want independent switches %#v", data["features"], want)
	}
	reg.Verify(t)
}

func TestAppsFeatureEnable_UsesFeatureNameReturnedByServer(t *testing.T) {
	const name = "Future feature.v2"
	factory, stdout, reg := newAppsExecuteFactory(t)
	reg.Register(&httpmock.Stub{Method: "GET", URL: "/open-apis/spark/v1/apps/app_x/features",
		Body: featuresResponse(map[string]any{"name": name, "enabled": false}, nil)})
	post := echoKeyStub(t, "POST", "/open-apis/spark/v1/apps/app_x/features/Future%20feature.v2/enable", func(key string) map[string]any {
		return featuresResponse(map[string]any{"name": name, "enabled": true}, map[string]any{"ref": key, "state": "succeeded"})
	})
	reg.Register(post)
	if err := runAppsShortcut(t, AppsFeatures, []string{"+features", "--app-id", "app_x", "--as", "user"}, factory, stdout); err != nil {
		t.Fatal(err)
	}
	listed := decodeSuccessData(t, stdout)["features"].([]any)[0].(map[string]any)["name"].(string)
	stdout.Reset()
	if err := runAppsShortcut(t, AppsFeatureEnable, []string{"+feature-enable", "--feature", listed, "--app-id", "app_x", "--as", "user"}, factory, stdout); err != nil {
		t.Fatal(err)
	}
	data := decodeSuccessData(t, stdout)
	if !reflect.DeepEqual(data["features"], []any{map[string]any{"name": name, "enabled": true}}) || !reflect.DeepEqual(data["next_steps"], []any{}) {
		t.Fatalf("data = %#v, want the server feature without database-specific steps", data)
	}
	reg.Verify(t)
}

func TestAppsFeatureEnable_ReturnsServerRejectionForUnsupportedName(t *testing.T) {
	factory, stdout, reg := newAppsExecuteFactory(t)
	forbidFeaturesGET(t, reg, "the server validates the requested name on POST")
	reg.Register(&httpmock.Stub{Method: "POST", URL: "/open-apis/spark/v1/apps/app_x/features/future-feature/enable",
		Status: http.StatusBadRequest, Body: map[string]any{"code": 3340009, "msg": "feature not supported"}})
	err := runAppsShortcut(t, AppsFeatureEnable, []string{"+feature-enable", "--feature", "future-feature", "--app-id", "app_x", "--as", "user"}, factory, stdout)
	p, ok := errs.ProblemOf(err)
	if !ok || p.Code != 3340009 || p.Subtype != errs.SubtypeFeatureNotAvailable {
		t.Fatalf("err = %v, want the server's unsupported feature error", err)
	}
	reg.Verify(t)
}

func TestAppsFeatureEnable_BasePostsOnlyKeyAndReturnsSkillPointer(t *testing.T) {
	for _, sandbox := range []string{"", "sandbox-test-credential"} {
		t.Run(sandbox, func(t *testing.T) {
			t.Setenv(envKeyMiaodaAuthnCode, sandbox)
			factory, stdout, reg := newAppsExecuteFactory(t)
			forbidFeaturesGET(t, reg, "a fresh Base enable needs no preflight")
			post := echoKeyStub(t, "POST", "/features/larkbase/enable", func(key string) map[string]any {
				return featuresResponse(map[string]any{"name": "larkbase", "enabled": true}, map[string]any{"ref": key, "state": "succeeded"})
			})
			reg.Register(post)
			if err := runAppsShortcut(t, AppsFeatureEnable, []string{"+feature-enable", "--feature", "larkbase", "--app-id", "app_x", "--as", "user"}, factory, stdout); err != nil {
				t.Fatalf("Base enable: %v", err)
			}
			body := decodeBody(t, post.CapturedBody)
			if !reflect.DeepEqual(sortedKeys(body), []string{"idempotent_key"}) || !idempotentKeyPattern.MatchString(sentKey(t, post.CapturedBody)) {
				t.Fatalf("request body = %#v, want only a generated UUID", body)
			}
			data := decodeSuccessData(t, stdout)
			if !reflect.DeepEqual(data["features"], []any{map[string]any{"name": "larkbase", "enabled": true}}) {
				t.Fatalf("features = %#v", data["features"])
			}
			steps, ok := data["next_steps"].([]any)
			if !ok || len(steps) != 1 || !strings.Contains(steps[0].(string), "lark-apps/references/lark-apps-db-base.md") {
				t.Fatalf("next_steps = %#v, want the Base skill pointer", data["next_steps"])
			}
			for _, forbid := range []string{"+env-pull", "+db-env-create", "dev database", "npm run dev"} {
				if strings.Contains(steps[0].(string), forbid) {
					t.Fatalf("Base steps include PG workflow %q: %#v", forbid, steps)
				}
			}
			reg.Verify(t)
		})
	}
}

func TestAppsFeatureEnable_SelectsRequestedNameFromFeatureList(t *testing.T) {
	base := map[string]any{"name": "larkbase", "enabled": true}
	pg := featureStatusWire(true)
	for _, tc := range []struct {
		name     string
		features any
		legacy   map[string]any
		wantErr  bool
	}{
		{name: "array only", features: []any{pg, base}},
		{name: "both fields", features: []any{pg, base}, legacy: pg},
		{name: "target missing from array", features: []any{pg}, legacy: base, wantErr: true},
		{name: "null array with legacy target", features: json.RawMessage("null"), legacy: base, wantErr: true},
		{name: "legacy feature only", legacy: base},
		{name: "legacy feature names a different target", legacy: pg, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			factory, stdout, reg := newAppsExecuteFactory(t)
			reg.Register(echoKeyStub(t, "POST", "/features/larkbase/enable", func(key string) map[string]any {
				data := map[string]any{
					"app_id":    "app_x",
					"operation": map[string]any{"ref": key, "state": "succeeded"},
				}
				if tc.features != nil {
					data["features"] = tc.features
				}
				if tc.legacy != nil {
					data["feature"] = tc.legacy
				}
				return map[string]any{"code": 0, "data": data}
			}))
			err := runAppsShortcut(t, AppsFeatureEnable, []string{"+feature-enable", "--app-id", "app_x", "--feature", "larkbase", "--as", "user"}, factory, stdout)
			if tc.wantErr {
				p := requireExit(t, err, output.ExitInternal)
				if p.Subtype != errs.SubtypeInvalidResponse || !strings.Contains(p.Hint, "--feature larkbase --app-id app_x --idempotent-key ") || stdout.Len() != 0 {
					t.Fatalf("want recovery hint and no success output, got %+v / %s", p, stdout.String())
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				data := decodeSuccessData(t, stdout)
				if !reflect.DeepEqual(data["features"], []any{base}) || data["feature"] != nil {
					t.Fatalf("want requested feature in the features array, got %v", data)
				}
			}
			reg.Verify(t)
		})
	}
}

func TestAppsFeatureEnable_BaseDryRunUsesDedicatedFeaturePath(t *testing.T) {
	factory, stdout, reg := newAppsExecuteFactory(t)
	if err := runAppsShortcut(t, AppsFeatureEnable, []string{"+feature-enable", "--feature", "larkbase", "--app-id", "app_x", "--dry-run", "--as", "user"}, factory, stdout); err != nil {
		t.Fatalf("dry-run: %v", err)
	}
	if !strings.Contains(stdout.String(), "/features/larkbase/enable") || !strings.Contains(stdout.String(), "idempotent_key") {
		t.Fatalf("dry-run missing Base path/key: %s", stdout.String())
	}
	reg.Verify(t)
}

func TestAppsFeatureEnable_BatchPostsOnceAndReturnsAllTargets(t *testing.T) {
	for name, flags := range map[string][]string{
		"comma separated": {"--feature", "database,larkbase"},
		"repeated":        {"--feature", "database", "--feature", "larkbase"},
	} {
		t.Run(name, func(t *testing.T) {
			factory, stdout, reg := newAppsExecuteFactory(t)
			forbidFeaturesGET(t, reg, "a fresh batch enable needs no preflight")
			post := echoKeyStub(t, "POST", "/open-apis/spark/v1/apps/app_x/features/database%2Clarkbase/enable", func(key string) map[string]any {
				response := dualFeaturesResponse(true, true, map[string]any{"ref": key, "state": "succeeded"})
				response["data"].(map[string]any)["feature"] = featureStatusWire(true)
				return response
			})
			reg.Register(post)
			args := append([]string{"+feature-enable", "--app-id", "app_x", "--as", "user"}, flags...)
			if err := runAppsShortcut(t, AppsFeatureEnable, args, factory, stdout); err != nil {
				t.Fatal(err)
			}
			key := sentKey(t, post.CapturedBody)
			if !idempotentKeyPattern.MatchString(key) || !reflect.DeepEqual(sortedKeys(decodeBody(t, post.CapturedBody)), []string{"idempotent_key"}) {
				t.Fatalf("body = %s, want only one batch key", post.CapturedBody)
			}
			want := []any{featureStatusWire(true), map[string]any{"name": "larkbase", "enabled": true}}
			data := decodeSuccessData(t, stdout)
			if !reflect.DeepEqual(data["features"], want) || data["feature"] != nil || data["idempotent_key"] != key {
				t.Fatalf("data = %#v, want ordered batch results and the request key", data)
			}
			reg.Verify(t)
		})
	}
}

func TestAppsFeatureEnable_BatchWaitsForWholeOperation(t *testing.T) {
	fastFeatureTiming(t)
	factory, stdout, reg := newAppsExecuteFactory(t)
	post := echoKeyStub(t, "POST", "/features/database%2Clarkbase/enable", func(key string) map[string]any {
		return dualFeaturesResponse(false, false, map[string]any{"ref": key, "state": "running"})
	})
	// The read checks the key; only the same-key batch POST verifies its targets.
	reg.Register(&httpmock.Stub{
		Method: "GET", URL: "/apps/app_x/features",
		Body: dualFeaturesResponse(false, false, map[string]any{"ref": testKey, "state": "running"}),
	})
	reg.Register(post)
	reg.Register(&httpmock.Stub{
		Method: "GET", URL: "/apps/app_x/features",
		OnMatch: func(req *http.Request) {
			if got, key := req.URL.Query().Get("operation_ref"), sentKey(t, post.CapturedBody); got != key {
				t.Errorf("operation_ref = %q, want %q", got, key)
			}
		},
		Body: dualFeaturesResponse(true, true, map[string]any{"ref": testKey, "state": "succeeded"}),
	})
	args := []string{"+feature-enable", "--app-id", "app_x", "--feature", "database,larkbase", "--idempotent-key", testKey, "--as", "user"}
	if err := runAppsShortcut(t, AppsFeatureEnable, args, factory, stdout); err != nil {
		t.Fatal(err)
	}
	want := []any{featureStatusWire(true), map[string]any{"name": "larkbase", "enabled": true}}
	if got := decodeSuccessData(t, stdout)["features"]; !reflect.DeepEqual(got, want) {
		t.Fatalf("features = %#v, want %#v", got, want)
	}
	reg.Verify(t)
}

func TestAppsFeatureEnable_BatchRejectsAnIncompleteAnswer(t *testing.T) {
	for name, makeResponse := range map[string]func(string) map[string]any{
		"legacy feature only": func(key string) map[string]any {
			return map[string]any{"code": 0, "data": map[string]any{
				"app_id": "app_x", "feature": featureStatusWire(true),
				"operation": map[string]any{"ref": key, "state": "succeeded"},
			}}
		},
		"missing target": func(key string) map[string]any {
			return featuresResponse(featureStatusWire(true), map[string]any{"ref": key, "state": "succeeded"})
		},
		"one disabled": func(key string) map[string]any {
			return dualFeaturesResponse(true, false, map[string]any{"ref": key, "state": "succeeded"})
		},
	} {
		t.Run(name, func(t *testing.T) {
			factory, stdout, reg := newAppsExecuteFactory(t)
			forbidFeaturesGET(t, reg, "only the matching POST can identify the operation")
			post := echoKeyStub(t, "POST", "/features/database%2Clarkbase/enable", makeResponse)
			reg.Register(post)
			args := []string{"+feature-enable", "--app-id", "app_x", "--feature", "database,larkbase", "--as", "user"}
			err := runAppsShortcut(t, AppsFeatureEnable, args, factory, stdout)
			p := requireExit(t, err, output.ExitInternal)
			if p.Subtype != errs.SubtypeInvalidResponse || !strings.Contains(p.Hint, "database,larkbase") ||
				!strings.Contains(p.Hint, "--idempotent-key "+sentKey(t, post.CapturedBody)) || stdout.Len() != 0 {
				t.Fatalf("want a batch recovery hint and no success payload, got %+v / %q", p, stdout.String())
			}
			reg.Verify(t)
		})
	}
}

func TestAppsFeatureEnable_BaseRecoveryNamesRequestedFeature(t *testing.T) {
	cases := []struct {
		name    string
		code    int
		message string
		wantSub errs.Subtype
		want    string
	}{
		{name: "step failure", code: 3350001, message: "restart_failed", wantSub: errs.SubtypeUnknown, want: "--feature larkbase --app-id app_x --idempotent-key "},
		{name: "new request rate limited", code: 3342900, message: "rate_limited", wantSub: errs.SubtypeRateLimit, want: "--feature larkbase --app-id app_x` again without --idempotent-key"},
		{name: "key unavailable", code: 3340915, message: "operation_unavailable", wantSub: errs.SubtypeFailedPrecondition, want: "--feature larkbase --app-id app_x` without --idempotent-key"},
		{name: "unsupported app", code: 3340914, message: "unsupported_app_type", wantSub: errs.SubtypeFailedPrecondition, want: "lark-apps/references/lark-apps-db-base.md"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			factory, stdout, reg := newAppsExecuteFactory(t)
			reg.Register(&httpmock.Stub{Method: "POST", URL: "/features/larkbase/enable", Status: http.StatusBadRequest,
				Body: map[string]any{"code": tc.code, "msg": tc.message}})
			err := runAppsShortcut(t, AppsFeatureEnable, []string{"+feature-enable", "--feature", "larkbase", "--app-id", "app_x", "--as", "user"}, factory, stdout)
			p := requireExit(t, err, output.ExitAPI)
			if p.Code != tc.code || p.Subtype != tc.wantSub || !strings.Contains(p.Message, tc.message) {
				t.Fatalf("wrong typed server rejection: %+v", p)
			}
			if !strings.Contains(p.Hint, tc.want) {
				t.Fatalf("hint missing %q: %s", tc.want, p.Hint)
			}
			for _, forbid := range []string{"--feature database ", "only new-contract", "not a new-contract", "dev database", "+db-env-create"} {
				if strings.Contains(p.Hint+p.Message, forbid) {
					t.Fatalf("Base error contains PG recovery %q: %+v", forbid, p)
				}
			}
			if stdout.Len() != 0 {
				t.Fatalf("failure wrote success output: %s", stdout.String())
			}
			reg.Verify(t)
		})
	}
}

func TestAppsFeatureEnable_BaseUnknownAnswerAndReadFailureKeepFeatureAndKey(t *testing.T) {
	for _, failure := range []string{"network", "invalid answer", "resume read", "retryable failure", "wait timeout"} {
		t.Run(failure, func(t *testing.T) {
			fastFeatureTiming(t)
			factory, stdout, reg := newAppsExecuteFactory(t)
			args := []string{"+feature-enable", "--feature", "larkbase", "--app-id", "app_x", "--as", "user"}
			if failure == "resume read" {
				args = append(args, "--idempotent-key", testKey)
				reg.Register(&httpmock.Stub{Method: "GET", URL: "operation_ref=" + testKey, Error: errors.New("connection reset"), Reusable: true})
			} else {
				post := echoKeyStub(t, "POST", "/features/larkbase/enable", func(key string) map[string]any {
					state := "failed"
					if failure == "wait timeout" {
						state = "running"
					}
					return featuresResponse(map[string]any{"name": "larkbase", "enabled": false}, map[string]any{"ref": key, "state": state, "retryable": true})
				})
				switch failure {
				case "network":
					post.Error, post.Reusable = errors.New("connection reset"), true
				case "invalid answer":
					post.RawBody = []byte("null")
					forbidFeaturesGET(t, reg, "an invalid POST provides no feature-verified operation")
				case "wait timeout":
					featureEnableMaxWait = 5 * time.Millisecond
					featureEnablePollInterval = time.Second
					get := &httpmock.Stub{Method: "GET", URL: "operation_ref=", Reusable: true, Optional: true}
					get.OnMatch = func(req *http.Request) {
						get.Body = dualFeaturesResponse(true, false, map[string]any{"ref": req.URL.Query().Get("operation_ref"), "state": "running"})
					}
					reg.Register(get)
				}
				reg.Register(post)
			}
			err := runAppsShortcut(t, AppsFeatureEnable, args, factory, stdout)
			p, ok := errs.ProblemOf(err)
			if !ok {
				t.Fatalf("expected typed failure, got %T %v", err, err)
			}
			if failure == "wait timeout" && p.Subtype != errs.SubtypeNetworkTimeout {
				t.Fatalf("expected a network timeout, got %+v", p)
			}
			if !strings.Contains(p.Hint, "--feature larkbase --app-id app_x --idempotent-key ") || strings.Contains(p.Hint, "--feature database ") {
				t.Fatalf("recovery lost the Base feature: %+v", p)
			}
			if stdout.Len() != 0 {
				t.Fatalf("failure wrote success output: %s", stdout.String())
			}
			reg.Verify(t)
		})
	}
}

func TestAppsFeatureEnable_ResumeDoesNotClaimAnUnidentifiedDualFeatureOperation(t *testing.T) {
	for _, feature := range []string{"database", "larkbase"} {
		for _, state := range []string{"succeeded", "running", "failed", "unknown", "conflicted"} {
			t.Run(feature+"/"+state, func(t *testing.T) {
				fastFeatureTiming(t)
				featureEnableMaxWait = 5 * time.Millisecond
				factory, stdout, reg := newAppsExecuteFactory(t)
				reg.Register(&httpmock.Stub{Method: "GET", URL: "operation_ref=" + testKey, Reusable: true,
					Body: dualFeaturesResponse(true, true, map[string]any{"ref": testKey, "state": state})})
				post := &httpmock.Stub{Method: "POST", URL: "/features/" + feature + "/enable", Status: http.StatusConflict,
					Body: map[string]any{"code": 3340913, "msg": "idempotent_key belongs to another feature"}}
				reg.Register(post)
				err := runAppsShortcut(t, AppsFeatureEnable, []string{"+feature-enable", "--feature", feature, "--app-id", "app_x", "--idempotent-key", testKey, "--as", "user"}, factory, stdout)
				p := requireExit(t, err, output.ExitAPI)
				if p.Code != 3340913 || p.Subtype != errs.SubtypeConflict {
					t.Fatalf("operation without a feature identity masked the POST rejection: %+v", p)
				}
				if len(post.CapturedBodies) != 1 || sentKey(t, post.CapturedBody) != testKey {
					t.Fatalf("resume must validate the same key through the requested feature POST")
				}
				if stdout.Len() != 0 {
					t.Fatalf("claimed another feature's operation: %s", stdout.String())
				}
				reg.Verify(t)
			})
		}
	}
}

func TestAppsFeatureEnable_BaseResumeChecksKeyBeforeFollowingOperation(t *testing.T) {
	fastFeatureTiming(t)
	factory, stdout, reg := newAppsExecuteFactory(t)
	reg.Register(&httpmock.Stub{Method: "GET", URL: "operation_ref=" + testKey,
		Body: dualFeaturesResponse(true, false, map[string]any{"ref": testKey, "state": "succeeded"})})
	post := &httpmock.Stub{Method: "POST", URL: "/features/larkbase/enable",
		Body: featuresResponse(map[string]any{"name": "larkbase", "enabled": false}, map[string]any{"ref": testKey, "state": "running"})}
	reg.Register(post)
	reg.Register(&httpmock.Stub{Method: "GET", URL: "operation_ref=" + testKey,
		Body: dualFeaturesResponse(true, true, map[string]any{"ref": testKey, "state": "succeeded"})})
	if err := runAppsShortcut(t, AppsFeatureEnable, []string{"+feature-enable", "--feature", "larkbase", "--app-id", "app_x", "--idempotent-key", testKey, "--as", "user"}, factory, stdout); err != nil {
		t.Fatalf("verified Base resume: %v", err)
	}
	if len(post.CapturedBodies) != 1 || !reflect.DeepEqual(decodeBody(t, post.CapturedBody), map[string]any{"idempotent_key": testKey}) {
		t.Fatal("resume must validate the same key through the Base POST")
	}
	data := decodeSuccessData(t, stdout)
	if !reflect.DeepEqual(data["features"], []any{map[string]any{"name": "larkbase", "enabled": true}}) {
		t.Fatalf("wrong enabled feature: %#v", data)
	}
	reg.Verify(t)
}

func TestAppsFeatures_UnavailableOperationDoesNotGuessFeature(t *testing.T) {
	factory, stdout, reg := newAppsExecuteFactory(t)
	reg.Register(&httpmock.Stub{Method: "GET", URL: "operation_ref=" + testKey, Status: http.StatusConflict,
		Body: map[string]any{"code": 3340915, "msg": "operation_unavailable"}})
	err := runAppsShortcut(t, AppsFeatures, []string{"+features", "--app-id", "app_x", "--operation-ref", testKey, "--as", "user"}, factory, stdout)
	p := requireExit(t, err, output.ExitAPI)
	if strings.Contains(p.Hint, "--feature database") || strings.Contains(p.Hint, "if database is already enabled") {
		t.Fatalf("a read-only query cannot know the original feature: %s", p.Hint)
	}
	reg.Verify(t)
}

func TestAppsFeatureEnable_RateLimitedReplayDoesNotClaimAnUnidentifiedFeatureOperation(t *testing.T) {
	for _, feature := range []string{"database", "larkbase"} {
		t.Run(feature, func(t *testing.T) {
			fastFeatureTiming(t)
			factory, stdout, reg := newAppsExecuteFactory(t)
			lost := &httpmock.Stub{Method: "POST", URL: "/features/" + feature + "/enable", Error: errors.New("connection reset")}
			reg.Register(lost)
			limited := &httpmock.Stub{Method: "POST", URL: "/features/" + feature + "/enable", Status: http.StatusTooManyRequests,
				Body: map[string]any{"code": 3342900, "msg": "rate_limited"}}
			reg.Register(limited)
			get := &httpmock.Stub{Method: "GET", URL: "operation_ref="}
			get.OnMatch = func(req *http.Request) {
				get.Body = dualFeaturesResponse(true, true, map[string]any{"ref": req.URL.Query().Get("operation_ref"), "state": "succeeded"})
			}
			reg.Register(get)
			err := runAppsShortcut(t, AppsFeatureEnable, []string{"+feature-enable", "--feature", feature, "--app-id", "app_x", "--as", "user"}, factory, stdout)
			p := requireExit(t, err, output.ExitAPI)
			key := sentKey(t, lost.CapturedBody)
			if p.Subtype != errs.SubtypeRateLimit || !p.Retryable || sentKey(t, limited.CapturedBody) != key {
				t.Fatalf("rate-limited replay lost its typed failure or key: %+v", p)
			}
			if !strings.Contains(p.Hint, "--feature "+feature+" --app-id app_x --idempotent-key "+key) || strings.Contains(p.Hint, "nothing to resume") {
				t.Fatalf("unidentified operation must retain the requested feature and key: %s", p.Hint)
			}
			if stdout.Len() != 0 {
				t.Fatalf("rate limit claimed another feature's operation: %s", stdout.String())
			}
			reg.Verify(t)
		})
	}
}

func TestAppsFeatureEnable_BaseOnlyOperationStillNeedsFeatureValidation(t *testing.T) {
	factory, stdout, reg := newAppsExecuteFactory(t)
	reg.Register(&httpmock.Stub{Method: "GET", URL: "operation_ref=" + testKey,
		Body: featuresResponse(map[string]any{"name": "larkbase", "enabled": true}, map[string]any{"ref": testKey, "state": "succeeded"})})
	post := &httpmock.Stub{Method: "POST", URL: "/features/larkbase/enable",
		Body: featuresResponse(map[string]any{"name": "larkbase", "enabled": true}, map[string]any{"ref": testKey, "state": "succeeded"})}
	reg.Register(post)
	if err := runAppsShortcut(t, AppsFeatureEnable, []string{"+feature-enable", "--feature", "larkbase", "--app-id", "app_x", "--idempotent-key", testKey, "--as", "user"}, factory, stdout); err != nil {
		t.Fatalf("Base resume: %v", err)
	}
	if len(post.CapturedBodies) != 1 || sentKey(t, post.CapturedBody) != testKey {
		t.Fatal("a Base-only list cannot identify the operation feature and must validate its key through POST")
	}
	reg.Verify(t)
}

func TestAppsFeatureEnable_PGOnlyListDoesNotProveOperationFeature(t *testing.T) {
	factory, stdout, reg := newAppsExecuteFactory(t)
	reg.Register(&httpmock.Stub{Method: "GET", URL: "operation_ref=" + testKey, Reusable: true,
		Body: featuresResponse(featureStatusWire(true), map[string]any{"ref": testKey, "state": "succeeded"})})
	post := &httpmock.Stub{Method: "POST", URL: "/features/database/enable", Status: http.StatusConflict,
		Body: map[string]any{"code": 3340913, "msg": "idempotent_key belongs to larkbase"}}
	reg.Register(post)
	err := runAppsShortcut(t, AppsFeatureEnable, []string{"+feature-enable", "--feature", "database", "--app-id", "app_x", "--idempotent-key", testKey, "--as", "user"}, factory, stdout)
	p := requireExit(t, err, output.ExitAPI)
	if p.Code != 3340913 || p.Subtype != errs.SubtypeConflict || p.Message != "idempotent_key belongs to larkbase" {
		t.Fatalf("a PG-only list masked the feature mismatch: %+v", p)
	}
	if len(post.CapturedBodies) != 1 || sentKey(t, post.CapturedBody) != testKey {
		t.Fatal("the requested feature's POST must validate the original key")
	}
	if stdout.Len() != 0 {
		t.Fatalf("a Base operation was claimed as PG success: %s", stdout.String())
	}
	reg.Verify(t)
}

func TestFeatureEnableRecoveryShellQuotesFeatureList(t *testing.T) {
	for _, tc := range []struct {
		name    string
		wantArg string
	}{
		{"database", "database"},
		{`database,report"beta`, `'database,report"beta'`},
		{"database,larkbase", "'database,larkbase'"},
	} {
		hint := featureEnableCommand("app_x", tc.name, testKey)
		if !strings.Contains(hint, "--feature "+tc.wantArg+" --app-id app_x --idempotent-key "+testKey) {
			t.Errorf("recovery hint for %q did not preserve the feature list: %s", tc.name, hint)
		}
	}
}
