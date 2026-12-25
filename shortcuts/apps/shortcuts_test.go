// Copyright (c) 2026 Lark Technologies Pte. Ltd.
// SPDX-License-Identifier: MIT

package apps

import (
	"testing"

	"github.com/spf13/cobra"
)

// 钉死域内 shortcut 数量。少一条（漏挂）或多一条（误加）都会被这个测试拦截。
// 7 基础（create/get/update/delete/list/access-scope-set/access-scope-get） + 1 init + 1 export + 3 publish + 1 env-pull + 2 features（features/feature-enable）
//   - 6 observability（log-list/log-get/trace-list/trace-get/metric-list/analytics-list）
//   - 3 env（list/set/delete）
//   - 23 db（table-list/table-schema/sql/dev-init/data-import/data-export/sync create/list/get/enable/disable/update/delete/changelog-list/
//     audit-status/audit-enable/audit-disable/audit-list/
//     env-diff/env-migrate/recovery-diff/recovery-apply/quota-get）
//   - 7 file（list/get/sign/download/upload/delete/quota-get）
//   - 3 git-credential
//   - 5 session（create/list/get/stop/chat）+ 1 session-messages-list
//   - 8 openapi-key（list/get/create/update/enable/disable/delete/reset）
//   - 3 cache（get/delete/clear）
//   - 3 plugin（install/uninstall/list）
//   - 6 automation（list/get/create/update/enable/disable）
//   - 9 role（role CRUD + role-member list/add/remove + role-match-list）
//   - 6 creative app member/permission settings
//   - 7 db-sync（create/list/get/enable/disable/update/delete）
//   - 2 source（list/get）
//   - 4 Lark integration（list/get/bind/unbind）
//   - 1 user-id-convert = 106。
func TestAppsShortcuts_Returns112(t *testing.T) {
	got := Shortcuts()
	if len(got) != 112 {
		t.Fatalf("Shortcuts() returned %d entries, want 112", len(got))
	}
}

func TestAppsShortcuts_IncludesMemberCommandsWithExactSecurityMetadata(t *testing.T) {
	want := map[string]struct {
		risk  string
		scope string
	}{
		"+member-list":         {risk: "read", scope: "spark:app:read"},
		"+member-add":          {risk: "high-risk-write", scope: "spark:app:write"},
		"+member-update":       {risk: "high-risk-write", scope: "spark:app:write"},
		"+member-remove":       {risk: "high-risk-write", scope: "spark:app:write"},
		"+member-settings-get": {risk: "read", scope: "spark:app:read"},
		"+member-settings-set": {risk: "high-risk-write", scope: "spark:app:write"},
	}

	for _, sc := range Shortcuts() {
		expected, ok := want[sc.Command]
		if !ok {
			continue
		}
		delete(want, sc.Command)
		if sc.Hidden {
			t.Errorf("%s must be visible", sc.Command)
		}
		if sc.Risk != expected.risk {
			t.Errorf("%s risk = %q, want %q", sc.Command, sc.Risk, expected.risk)
		}
		if len(sc.Scopes) != 1 || sc.Scopes[0] != expected.scope {
			t.Errorf("%s scopes = %#v, want [%q]", sc.Command, sc.Scopes, expected.scope)
		}
		if len(sc.AuthTypes) != 1 || sc.AuthTypes[0] != "user" {
			t.Errorf("%s auth types = %#v, want [user]", sc.Command, sc.AuthTypes)
		}
	}

	for command := range want {
		t.Errorf("Shortcuts() missing %s", command)
	}
}

func TestAppsShortcuts_DoesNotIncludeEnvGet(t *testing.T) {
	for _, sc := range Shortcuts() {
		switch sc.Command {
		case "+env-get", "+envvar-get", "+envvar-list", "+envvar-set", "+envvar-delete":
			t.Fatalf("Shortcuts() must not register %s", sc.Command)
		}
	}
}

func TestAppsShortcuts_DoesNotIncludeMetricQueryAliases(t *testing.T) {
	for _, sc := range Shortcuts() {
		switch sc.Command {
		case "+metric-query", "+analytics-query":
			t.Fatalf("Shortcuts() must not register %s", sc.Command)
		}
	}
}

func TestAppsShortcuts_EnvCommandsUseCanonicalNames(t *testing.T) {
	want := map[string]bool{
		"+env-list":   false,
		"+env-set":    false,
		"+env-delete": false,
	}
	for _, sc := range Shortcuts() {
		if _, ok := want[sc.Command]; ok {
			want[sc.Command] = true
			if sc.Hidden {
				t.Errorf("%s must be visible", sc.Command)
			}
		}
	}
	for cmd, found := range want {
		if !found {
			t.Errorf("Shortcuts() missing canonical %s", cmd)
		}
	}
}

// 确认 5 个 session 生命周期命令都已挂载。
func TestAppsShortcuts_IncludesSessionCommands(t *testing.T) {
	want := map[string]bool{
		"+session-create": false,
		"+session-list":   false,
		"+session-get":    false,
		"+session-stop":   false,
		"+chat":           false,
	}
	for _, sc := range Shortcuts() {
		if _, ok := want[sc.Command]; ok {
			want[sc.Command] = true
		}
	}
	for cmd, found := range want {
		if !found {
			t.Errorf("Shortcuts() missing %s", cmd)
		}
	}
}

// 确认 role 管理命令都已挂载，避免实现存在但 shortcut 漏注册。
func TestAppsShortcuts_IncludesRoleCommands(t *testing.T) {
	want := map[string]bool{
		"+role-list":          false,
		"+role-get":           false,
		"+role-create":        false,
		"+role-update":        false,
		"+role-delete":        false,
		"+role-member-list":   false,
		"+role-member-add":    false,
		"+role-member-remove": false,
		"+role-match-list":    false,
	}
	for _, sc := range Shortcuts() {
		if _, ok := want[sc.Command]; ok {
			want[sc.Command] = true
			if sc.Hidden {
				t.Errorf("%s must be visible", sc.Command)
			}
		}
	}
	for cmd, found := range want {
		if !found {
			t.Errorf("Shortcuts() missing %s", cmd)
		}
	}
}

// TestAppsGitCredentialHelper_IsNotAShortcut 确认 git credential helper 不作为 shortcut 暴露。
func TestAppsGitCredentialHelper_IsNotAShortcut(t *testing.T) {
	for _, shortcut := range Shortcuts() {
		if shortcut.Command == "git-credential-helper" {
			t.Fatalf("git credential helper must be installed as a hidden apps command, not as a shortcut")
		}
	}
}

// TestAppsGitCredentialRemove_IsLocalCleanupWithoutScopes 确认 git credential remove 是本地清理、不带任何 scope。
func TestAppsGitCredentialRemove_IsLocalCleanupWithoutScopes(t *testing.T) {
	if len(AppsGitCredentialRemove.Scopes) != 0 {
		t.Fatalf("git credential remove scopes = %#v, want none for local cleanup", AppsGitCredentialRemove.Scopes)
	}
}

// TestAppsGitCredentialList_IsLocalReadWithoutScopes 确认 git credential list 是本地读取、不带任何 scope。
func TestAppsGitCredentialList_IsLocalReadWithoutScopes(t *testing.T) {
	if len(AppsGitCredentialList.Scopes) != 0 {
		t.Fatalf("git credential list scopes = %#v, want none for local read", AppsGitCredentialList.Scopes)
	}
}

// TestInstallOnApps_AddsHiddenGitCredentialHelper 验证 InstallOnApps 挂载一个隐藏、带 RunE 且独立于 shortcut 管线的 git-credential-helper 命令。
func TestInstallOnApps_AddsHiddenGitCredentialHelper(t *testing.T) {
	parent := &cobra.Command{Use: "apps"}
	InstallOnApps(parent, nil)
	cmd, _, err := parent.Find([]string{"git-credential-helper"})
	if err != nil {
		t.Fatalf("find helper returned error: %v", err)
	}
	if cmd == nil || cmd.Name() != "git-credential-helper" {
		t.Fatalf("helper command not installed: %#v", cmd)
	}
	if !cmd.Hidden {
		t.Fatalf("git credential helper must be hidden")
	}
	if cmd.RunE == nil {
		t.Fatalf("git credential helper must run outside the shortcut pipeline")
	}
}
