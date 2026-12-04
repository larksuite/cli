// Copyright (c) 2026 Lark Technologies Pte. Ltd.
// SPDX-License-Identifier: MIT

package affordance

import (
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/larksuite/cli/internal/apicatalog"
	"github.com/larksuite/cli/internal/meta"
)

func TestAppsDBBaseGuidance(t *testing.T) {
	previous := mdSource
	t.Cleanup(func() { SetSource(previous) })
	SetSource(os.DirFS("../../affordance"))

	for _, command := range []string{"+db-base-list", "+db-base-table-get", "+db-base-create", "+db-base-bind", "+db-base-unbind", "+db-base-execute"} {
		t.Run(command, func(t *testing.T) {
			raw, ok := For(apicatalog.Catalog{}, "apps", command)
			if !ok {
				t.Fatalf("missing guidance for %s", command)
			}
			a, ok := (meta.Method{Affordance: raw}).ParsedAffordance()
			if !ok || !slices.Contains(a.Skills, "lark-apps/references/lark-apps-db-base.md") {
				t.Fatalf("%s must point to the Base workflow guide", command)
			}
			if len(a.Examples) != 1 || !strings.HasPrefix(a.Examples[0].Command, "lark-cli apps "+command+" ") || !strings.Contains(a.Examples[0].Command, "--dry-run") {
				t.Fatalf("%s must provide a dry-run example: %v", command, a.Examples)
			}
			guidance := strings.Join(append(append(append([]string{}, a.UseWhen...), a.Prerequisites...), a.Tips...), "\n")
			for _, want := range map[string][]string{
				"+db-base-list":      {"complete binding tree", "without pagination"},
				"+db-base-table-get": {"same Base", "entire batch"},
				"+db-base-create":    {"larkbase", "Owner", "bound=false", "default_table_id", "only binding failed", "does not prove", "stop"},
				"+db-base-bind":      {"larkbase", "remote", "changed=true"},
				"+db-base-unbind":    {"remote", "delete", "changed=true"},
				"+db-base-execute":   {"data", "string", "committed", "error_statement_index", "replay"},
			}[command] {
				if !strings.Contains(guidance, want) {
					t.Errorf("%s guidance lost %q: %s", command, want, guidance)
				}
			}
		})
	}
}

func TestAppsFeatureGuidance(t *testing.T) {
	previous := mdSource
	t.Cleanup(func() { SetSource(previous) })
	SetSource(os.DirFS("../../affordance"))

	for command, wantExamples := range map[string][]string{
		"+features": {
			"lark-cli apps +features --app-id <app_id>",
			"lark-cli apps +features --app-id <app_id> --operation-ref b3d93913-e777-4968-a00c-afd0a1c7ce44",
			"lark-cli apps +features --app-id <app_id> --dry-run --as user",
		},
		"+feature-enable": {
			"lark-cli apps +feature-enable --feature larkbase --app-id <app_id> --dry-run --as user",
			"lark-cli apps +feature-enable --feature database,larkbase --app-id <app_id> --dry-run --as user",
		},
	} {
		raw, ok := For(apicatalog.Catalog{}, "apps", command)
		if !ok {
			t.Fatalf("missing guidance for %s", command)
		}
		a, ok := (meta.Method{Affordance: raw}).ParsedAffordance()
		if !ok || !slices.Contains(a.Skills, "lark-apps/references/lark-apps-features.md") {
			t.Fatalf("%s must point to the feature workflow guide", command)
		}
		examples := make([]string, 0, len(a.Examples))
		for _, example := range a.Examples {
			examples = append(examples, example.Command)
		}
		if !slices.Equal(examples, wantExamples) {
			t.Errorf("%s examples = %v, want %v", command, examples, wantExamples)
		}
		if command == "+features" {
			tips := strings.Join(a.Tips, "\n")
			for _, want := range []string{"enabled=true", "+env-pull", "restart", "Miaoda sandbox"} {
				if !strings.Contains(tips, want) {
					t.Errorf("%s tips lost %q: %s", command, want, tips)
				}
			}
		}
	}
}
