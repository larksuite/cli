// Copyright (c) 2026 Lark Technologies Pte. Ltd.
// SPDX-License-Identifier: MIT

package main

import (
	"io/fs"
	"slices"
	"strings"
	"testing"

	"github.com/larksuite/cli/cmd/skill"
	"github.com/larksuite/cli/internal/affordance"
	"github.com/larksuite/cli/internal/apicatalog"
	"github.com/larksuite/cli/internal/cmdutil"
	"github.com/larksuite/cli/internal/meta"
)

func TestEmbeddedAppsDBBaseGuideReachable(t *testing.T) {
	const ref = "lark-apps/references/lark-apps-db-base.md"
	main, err := embeddedContentFS.ReadFile("skills/lark-apps/SKILL.md")
	if err != nil || !strings.Contains(string(main), "](references/lark-apps-db-base.md)") {
		t.Fatalf("apps skill must link the Base guide: %v", err)
	}
	skillFS, err := fs.Sub(embeddedContentFS, "skills")
	if err != nil {
		t.Fatal(err)
	}
	guide, err := fs.ReadFile(skillFS, ref)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"不能据此证明 Owner 授权已完成", "只有绑定失败", "阶段不明"} {
		if !strings.Contains(string(guide), want) {
			t.Errorf("Base create recovery guide lost %q", want)
		}
	}
	resolver := affordance.NewResolver(affordance.Source(), apicatalog.Catalog{})
	for _, command := range []string{"+db-base-list", "+db-base-table-get", "+db-base-create", "+db-base-bind", "+db-base-unbind", "+db-base-execute"} {
		raw, ok := resolver.For("apps", command)
		parsed, parsedOK := (meta.Method{Affordance: raw}).ParsedAffordance()
		if !ok || !parsedOK || !slices.Contains(parsed.Skills, ref) {
			t.Errorf("%s must link the embedded Base guide", command)
		}
	}
	t.Setenv("LARKSUITE_CLI_CONFIG_DIR", t.TempDir())
	factory, stdout, _, _ := cmdutil.TestFactory(t, nil)
	factory.SkillContent = skillFS
	read := skill.NewCmdSkill(factory)
	read.SetArgs([]string{"read", ref})
	if err := read.Execute(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stdout.String(), string(guide)) {
		t.Fatalf("skills read %s did not return the embedded guide", ref)
	}
}
