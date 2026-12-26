// Copyright (c) 2026 Lark Technologies Pte. Ltd.
// SPDX-License-Identifier: MIT

package apps

import (
	"context"
	"testing"
	"time"

	clie2e "github.com/larksuite/cli/tests/cli_e2e"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAppsFeishuIntegrationDryRun(t *testing.T) {
	setAppsDryRunEnv(t)
	const base = "/open-apis/spark/v1/apps/app_x/feishu-integration"

	cases := []struct {
		name   string
		args   []string
		method string
		url    string
		check  func(t *testing.T, stdout string)
	}{
		{
			name:   "List",
			args:   []string{"+lark-integration-list", "--keyword", "bot", "--page-size", "15"},
			method: "GET", url: "/open-apis/spark/v1/feishu-integration/available-apps",
			check: func(t *testing.T, stdout string) {
				assert.Equal(t, "bot", clie2e.DryRunGet(stdout, "api.0.params.keyword").String())
				assert.Equal(t, int64(15), clie2e.DryRunGet(stdout, "api.0.params.page_size").Int())
			},
		},
		{name: "Get", args: []string{"+lark-integration-get", "--app-id", "app_x"}, method: "GET", url: base},
		{
			name:   "Bind",
			args:   []string{"+lark-integration-bind", "--app-id", "app_x", "--lark-app-id", "cli_a1"},
			method: "POST", url: base + "/bindings",
			check: func(t *testing.T, stdout string) {
				assert.Equal(t, "cli_a1", clie2e.DryRunGet(stdout, "api.0.body.lark_app_id").String())
				assertOnlyBodyKeys(t, stdout, "lark_app_id")
			},
		},
		{
			name:   "Unbind",
			args:   []string{"+lark-integration-unbind", "--app-id", "app_x"},
			method: "DELETE", url: base + "/bindings",
			check: func(t *testing.T, stdout string) {
				assert.False(t, clie2e.DryRunGet(stdout, "api.0.body").Exists())
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			t.Cleanup(cancel)

			result, err := clie2e.RunCmd(ctx, clie2e.Request{
				Args:      append(append([]string{"apps"}, tc.args...), "--dry-run"),
				DefaultAs: "user",
			})
			require.NoError(t, err)
			result.AssertExitCode(t, 0)

			assert.Equal(t, tc.method, clie2e.DryRunGet(result.Stdout, "api.0.method").String())
			assert.Equal(t, tc.url, clie2e.DryRunGet(result.Stdout, "api.0.url").String())
			if tc.check != nil {
				tc.check(t, result.Stdout)
			}
		})
	}
}

func assertOnlyBodyKeys(t *testing.T, stdout string, keys ...string) {
	t.Helper()
	body := clie2e.DryRunGet(stdout, "api.0.body").Map()
	assert.Len(t, body, len(keys))
	for _, k := range keys {
		assert.Contains(t, body, k)
	}
}
