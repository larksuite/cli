// Copyright (c) 2026 Lark Technologies Pte. Ltd.
// SPDX-License-Identifier: MIT

package sheets

import (
	"strings"
	"testing"

	"github.com/larksuite/cli/errs"
)

// TestAnnotateSheetNameNotFound pins the hint that steers a by-name
// "sheet not found" toward --sheet-id — the failure a caller hits when a sheet
// ID reaches sheet_name, most often via a "<sheetId>!A1" range qualifier that
// range_sheet_prefix.go always reads as a name.
func TestAnnotateSheetNameNotFound(t *testing.T) {
	t.Parallel()

	hintFor := func(t *testing.T, msg string, input map[string]interface{}) string {
		t.Helper()
		p, ok := errs.ProblemOf(errs.NewAPIError(errs.SubtypeServerError, "%s", msg))
		if !ok {
			t.Fatalf("ProblemOf(%q) returned no problem", msg)
		}
		annotateSheetNameNotFound(p, input)
		return p.Hint
	}

	t.Run("a by-name miss is pointed at --sheet-id", func(t *testing.T) {
		t.Parallel()
		h := hintFor(t,
			`tool "get_cell_ranges" failed: [1310215] sheet "0bQ9rX" not found`,
			map[string]interface{}{"sheet_name": "0bQ9rX"})
		if !strings.Contains(h, "--sheet-id") || !strings.Contains(h, "+workbook-info") {
			t.Errorf("hint = %q, want it to name --sheet-id and +workbook-info", h)
		}
	})

	t.Run("silent when the sub-sheet was located by id", func(t *testing.T) {
		t.Parallel()
		if h := hintFor(t, `sheet "0bQ9rX" not found`,
			map[string]interface{}{"sheet_id": "0bQ9rX"}); h != "" {
			t.Errorf("hint = %q, want none when --sheet-id was used", h)
		}
	})

	t.Run("silent on a missing workbook", func(t *testing.T) {
		t.Parallel()
		if h := hintFor(t, "spreadsheet not found",
			map[string]interface{}{"sheet_name": "Sheet1"}); h != "" {
			t.Errorf("hint = %q, want none for a workbook not-found", h)
		}
	})

	t.Run("an existing hint is kept", func(t *testing.T) {
		t.Parallel()
		p, ok := errs.ProblemOf(errs.NewAPIError(errs.SubtypeServerError, `sheet "s" not found`).WithHint("original"))
		if !ok {
			t.Fatal("ProblemOf returned no problem")
		}
		annotateSheetNameNotFound(p, map[string]interface{}{"sheet_name": "s"})
		if p.Hint != "original" {
			t.Errorf("hint = %q, want the original preserved", p.Hint)
		}
	})
}
