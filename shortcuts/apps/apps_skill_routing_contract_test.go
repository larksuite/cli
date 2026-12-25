// Copyright (c) 2026 Lark Technologies Pte. Ltd.
// SPDX-License-Identifier: MIT

package apps

import (
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestAppsSkillRoutesRuntimeDomain(t *testing.T) {
	doc := readAppsSkillDoc(t, larkAppsSkillDoc)
	frontmatterEnd := strings.Index(strings.TrimPrefix(doc, "---\n"), "\n---\n")
	if !strings.HasPrefix(doc, "---\n") || frontmatterEnd < 0 {
		t.Fatal("lark-apps skill must have YAML frontmatter")
	}
	frontmatter := strings.TrimPrefix(doc, "---\n")[:frontmatterEnd]
	var metadata struct {
		Description string `yaml:"description"`
	}
	if err := yaml.Unmarshal([]byte(frontmatter), &metadata); err != nil {
		t.Fatalf("parse lark-apps skill frontmatter: %v", err)
	}

	const runtimeDomain = "*.feishuapp.com"
	if !strings.Contains(metadata.Description, runtimeDomain) {
		t.Errorf("lark-apps description must route runtime URL %q", runtimeDomain)
	}
}

func TestAppsSkillRoutesNewBaseOnlyApp(t *testing.T) {
	mainDoc := readAppsSkillDoc(t, larkAppsSkillDoc)
	devPath := skillSection(t, mainDoc, "## 选择开发路径")
	_, persistence, found := strings.Cut(devPath, "| 含数据库 / 后端持久化")
	if !found {
		t.Fatal("missing the app type entry for server-side persistence")
	}
	row, _, _ := strings.Cut(persistence, "\n")
	requireInOrder(t, row, "`app_type=full_stack`", "](#数据源选择)")
	dataSource := skillSubsection(t, devPath, "### 数据源选择")
	requireInOrder(t, dataSource, "+features", "`database`", "`larkbase`", "`enabled=false`", "lark-apps-db-base.md")

	fullStack := skillSubsection(t, readLocalDevSkillDoc(t), "### full_stack")
	intro, _, _ := strings.Cut(fullStack, "```bash")
	requireInOrder(t, intro, "`+create(full_stack)`", "](../SKILL.md#数据源选择)", "`+init`")
	requireInOrder(t, intro, "只用飞书 Base", "`larkbase`", "lark-apps-db-base.md")
	if strings.Contains(intro, "+feature-enable --feature database") {
		t.Fatal("the generic new-app workflow must not instruct Base-only apps to enable PostgreSQL")
	}
}
