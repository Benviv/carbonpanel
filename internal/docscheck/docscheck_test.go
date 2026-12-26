// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package docscheck

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// repoRoot walks up from this file to the module root.
func repoRoot(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot locate the test file")
	}
	dir := filepath.Dir(file)
	for i := 0; i < 6; i++ {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		dir = filepath.Dir(dir)
	}
	t.Fatal("go.mod not found above the test file")
	return ""
}

// TestFeatureMatrixCitesExistingSource is the regression this package exists
// for: a renamed or deleted package must fail here, not silently turn a matrix
// row into a claim with no implementation.
func TestFeatureMatrixCitesExistingSource(t *testing.T) {
	root := repoRoot(t)
	const matrix = "docs/plans/oss-feature-completeness-matrix.md"
	if _, err := os.Stat(filepath.Join(root, matrix)); err != nil {
		t.Skipf("%s is not present in this checkout: %v", matrix, err)
	}

	problems, err := CheckMatrix(root, matrix)
	if err != nil {
		t.Fatalf("CheckMatrix: %v", err)
	}
	for _, problem := range problems {
		t.Errorf("%s", problem)
	}
}

func TestAdminAuditInventoryIsSourceBacked(t *testing.T) {
	root := repoRoot(t)
	const inventory = "docs/plans/oss358-admin-action-audit-inventory.md"
	if _, err := os.Stat(filepath.Join(root, inventory)); err != nil {
		t.Fatalf("%s is not present in this checkout: %v", inventory, err)
	}

	problems, err := CheckAuditInventory(root, inventory)
	if err != nil {
		t.Fatalf("CheckAuditInventory: %v", err)
	}
	for _, problem := range problems {
		t.Errorf("%s", problem)
	}
}

func TestAdminAuditInventoryMissingFileFailsClosed(t *testing.T) {
	root := t.TempDir()
	if _, err := CheckAuditInventory(root, "docs/plans/missing-inventory.md"); err == nil {
		t.Fatal("CheckAuditInventory accepted a missing inventory file")
	}
}

func TestAdminAuditInventoryReportsMissingCoveringTest(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "internal"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "internal", "x.go"), []byte("package internal\n\nfunc Foo() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "internal", "x_test.go"), []byte("package internal\n\nfunc Present(t *testing.T) {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	text := "| A01 | Test | `internal/x.go:Foo` | `x:y` | `none` | `none` | `internal/x_test.go:Missing` | **Covered** |\n"
	problems, err := CheckAuditInventoryText(root, text)
	if err != nil {
		t.Fatalf("CheckAuditInventoryText: %v", err)
	}
	if len(problems) != 1 || !strings.Contains(problems[0].Detail, `test "Missing" not found`) {
		t.Fatalf("problems = %v, want the missing covering-test defect", problems)
	}
}

// newAuditInventoryFixture builds the smallest repository docscheck can walk:
// an event source, an entry/write source and a test that reads activity rows.
func newAuditInventoryFixture(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	files := map[string]string{
		"internal/activity/activity.go": `package activity

const (
	EventAlpha = "alpha.one"
	EventBeta  = "beta.two"
)
`,
		"internal/rpc/services/admin.go": `package services

func DoBoth() {
	_ = "alpha.one"
	_ = "beta.two"
}

func DoOther() {
	_ = "unrelated.event"
}
`,
		"internal/rpc/services/admin_test.go": `package services

func TestAdminAudit(t *testing.T) {
	rows := adminAuditRows(t)
	if len(rows) != 2 {
		t.Fatalf("rows = %d, want 2", len(rows))
	}
	_ = "alpha.one"
	_ = "beta.two"
}

func TestNotAnAudit(t *testing.T) {
	_ = "alpha.one"
}
`,
	}
	for rel, content := range files {
		writeAuditFixtureFile(t, root, rel, content)
	}
	return root
}

func writeAuditFixtureFile(t *testing.T, root, rel, content string) {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func auditInventoryRowFor(entry, event, write, testRef, disposition string) string {
	return "| A01 | Test | " + entry + " | `x:y` | " +
		event + " | " + write + " | " + testRef + " | **" + disposition + "** |\n"
}

func auditInventoryRow(event, write, testRef, disposition string) string {
	return auditInventoryRowFor("`internal/rpc/services/admin.go:DoBoth`", event, write, testRef, disposition)
}

func auditProblems(t *testing.T, root, text string) []Problem {
	t.Helper()
	problems, err := CheckAuditInventoryText(root, text)
	if err != nil {
		t.Fatalf("CheckAuditInventoryText: %v", err)
	}
	return problems
}

func requireAuditProblem(t *testing.T, problems []Problem, want string) {
	t.Helper()
	for _, problem := range problems {
		if strings.Contains(problem.Detail, want) {
			return
		}
	}
	t.Fatalf("problems = %v, want detail containing %q", problems, want)
}

func TestAdminAuditInventoryAcceptsCompleteAddedRow(t *testing.T) {
	root := newAuditInventoryFixture(t)
	row := auditInventoryRow(
		"`alpha.one` / `beta.two`",
		"`internal/rpc/services/admin.go:DoBoth`",
		"`internal/rpc/services/admin_test.go:TestAdminAudit`",
		"Added",
	)
	if problems := auditProblems(t, root, row); len(problems) != 0 {
		t.Fatalf("complete Added row problems = %v, want none", problems)
	}
}

func TestAdminAuditInventoryAddedRequiresEvent(t *testing.T) {
	root := newAuditInventoryFixture(t)
	row := auditInventoryRow(
		"none",
		"`internal/rpc/services/admin.go:DoBoth`",
		"`internal/rpc/services/admin_test.go:TestAdminAudit`",
		"Added",
	)
	requireAuditProblem(t, auditProblems(t, root, row), "requires a declared activity event literal")
}

func TestAdminAuditInventoryAddedRequiresWrite(t *testing.T) {
	root := newAuditInventoryFixture(t)
	row := auditInventoryRow(
		"`alpha.one`",
		"none",
		"`internal/rpc/services/admin_test.go:TestAdminAudit`",
		"Added",
	)
	requireAuditProblem(t, auditProblems(t, root, row), "requires an audit write location")
}

func TestAdminAuditInventoryAddedRequiresAuditTest(t *testing.T) {
	root := newAuditInventoryFixture(t)
	row := auditInventoryRow(
		"`alpha.one`",
		"`internal/rpc/services/admin.go:DoBoth`",
		"-",
		"Added",
	)
	requireAuditProblem(t, auditProblems(t, root, row), "requires a covering test that asserts the audit row")
}

func TestAdminAuditInventoryChecksEveryEventLiteral(t *testing.T) {
	root := newAuditInventoryFixture(t)
	// Remove the second declaration; the row still names both events.
	path := filepath.Join(root, "internal", "activity", "activity.go")
	if err := os.WriteFile(path, []byte("package activity\n\nconst EventAlpha = \"alpha.one\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	row := auditInventoryRow(
		"`alpha.one` / `beta.two`",
		"`internal/rpc/services/admin.go:DoBoth`",
		"`internal/rpc/services/admin_test.go:TestAdminAudit`",
		"Added",
	)
	requireAuditProblem(t, auditProblems(t, root, row), `event "beta.two" not declared`)
}

func TestAdminAuditInventoryWriteMustContainEvent(t *testing.T) {
	root := newAuditInventoryFixture(t)
	row := auditInventoryRow(
		"`alpha.one`",
		"`internal/rpc/services/admin.go:DoOther`",
		"`internal/rpc/services/admin_test.go:TestAdminAudit`",
		"Added",
	)
	requireAuditProblem(t, auditProblems(t, root, row), `does not reference event "alpha.one"`)
}

func TestAdminAuditInventoryRejectsNonAuditCoveringTest(t *testing.T) {
	root := newAuditInventoryFixture(t)
	row := auditInventoryRow(
		"`alpha.one`",
		"`internal/rpc/services/admin.go:DoBoth`",
		"`internal/rpc/services/admin_test.go:TestNotAnAudit`",
		"Covered",
	)
	requireAuditProblem(t, auditProblems(t, root, row), "does not assert an activity row")
}

// TestAdminAuditInventoryRequiresDeclaredEntrySymbol rejects the false evidence
// where a comment and a call site name a symbol that the file never declares.
func TestAdminAuditInventoryRequiresDeclaredEntrySymbol(t *testing.T) {
	root := newAuditInventoryFixture(t)
	writeAuditFixtureFile(t, root, "internal/rpc/services/ghost.go", `package services

// GhostHandler looks like an entry point, but this is only a comment.
// A call such as GhostHandler() is not a declaration either.

func notAnEntryPoint() {
	GhostHandler()
}
`)
	row := auditInventoryRowFor(
		"`internal/rpc/services/ghost.go:GhostHandler`",
		"none",
		"none",
		"-",
		"Covered",
	)
	requireAuditProblem(t, auditProblems(t, root, row), `symbol "GhostHandler" is not declared`)
}

// TestAdminAuditInventoryAcceptsDeclaredEntrySymbol is the positive control for
// the declaration check: a real function declaration, even with a comment that
// also names it, is accepted.
func TestAdminAuditInventoryAcceptsDeclaredEntrySymbol(t *testing.T) {
	root := newAuditInventoryFixture(t)
	writeAuditFixtureFile(t, root, "internal/rpc/services/ghost.go", `package services

// GhostHandler is mentioned here and declared below.
func GhostHandler() {}
`)
	row := auditInventoryRowFor(
		"`internal/rpc/services/ghost.go:GhostHandler`",
		"none",
		"none",
		"-",
		"Covered",
	)
	if problems := auditProblems(t, root, row); len(problems) != 0 {
		t.Fatalf("declared entry-symbol problems = %v, want none", problems)
	}
}

// TestAdminAuditInventoryRejectsEventLiteralOnlyInComment rejects a removed
// event declaration whose quoted literal survives in a source comment.
func TestAdminAuditInventoryRejectsEventLiteralOnlyInComment(t *testing.T) {
	root := newAuditInventoryFixture(t)
	writeAuditFixtureFile(t, root, "internal/activity/activity.go", `package activity

const EventAlpha = "alpha.one"

// EventBeta was removed; only the old literal "beta.two" survives here.
`)
	row := auditInventoryRow("`beta.two`", "none", "-", "Covered")
	requireAuditProblem(t, auditProblems(t, root, row), `event "beta.two" not declared in internal/activity/activity.go`)
}

// TestAdminAuditInventoryRejectsEventLiteralInUnrelatedExpression rejects a
// quoted literal held by a non-const declaration.
func TestAdminAuditInventoryRejectsEventLiteralInUnrelatedExpression(t *testing.T) {
	root := newAuditInventoryFixture(t)
	writeAuditFixtureFile(t, root, "internal/activity/activity.go", `package activity

const EventAlpha = "alpha.one"

var legacyEventName = "beta.two"
`)
	row := auditInventoryRow("`beta.two`", "none", "-", "Covered")
	requireAuditProblem(t, auditProblems(t, root, row), `event "beta.two" not declared in internal/activity/activity.go`)
}

// TestAdminAuditInventoryAcceptsDeclaredEventConstant is the positive control
// for the event check: a real const declaration is accepted even when a comment
// also quotes the literal.
func TestAdminAuditInventoryAcceptsDeclaredEventConstant(t *testing.T) {
	root := newAuditInventoryFixture(t)
	writeAuditFixtureFile(t, root, "internal/activity/activity.go", `package activity

const EventAlpha = "alpha.one"

// The comment also quotes "beta.two", but the const below is the evidence.
const EventBeta = "beta.two"
`)
	row := auditInventoryRow("`beta.two`", "none", "-", "Covered")
	if problems := auditProblems(t, root, row); len(problems) != 0 {
		t.Fatalf("declared event-constant problems = %v, want none", problems)
	}
}

// TestConstStringDeclarationsHandlesImplicitValues covers const blocks where an
// omitted expression list repeats the previous declaration.
func TestConstStringDeclarationsHandlesImplicitValues(t *testing.T) {
	src := []byte(`package activity

const (
	EventAlpha = "alpha.one"
	EventBeta
	EventGamma = "gamma.three"
	EventDelta
)
`)
	got := map[string]string{}
	for _, decl := range constStringDeclarations("activity.go", src) {
		got[decl.Name] = decl.Value
	}
	want := map[string]string{
		"EventAlpha": "alpha.one",
		"EventBeta":  "alpha.one",
		"EventGamma": "gamma.three",
		"EventDelta": "gamma.three",
	}
	for name, value := range want {
		if got[name] != value {
			t.Errorf("%s = %q, want %q (declarations: %v)", name, got[name], value, got)
		}
	}
}

// TestConstStringDeclarationsSkipsAmbiguousImplicitValues stays fail-closed: an
// implicit const that cannot be tied to a string literal is not evidence.
func TestConstStringDeclarationsSkipsAmbiguousImplicitValues(t *testing.T) {
	src := []byte(`package activity

const (
	EventAlpha = "alpha.one"
	EventBeta  = eventName()
	EventGamma
	EventDelta, EventEpsilon
)
`)
	decls := constStringDeclarations("activity.go", src)
	if len(decls) != 1 || decls[0].Name != "EventAlpha" || decls[0].Value != "alpha.one" {
		t.Fatalf("declarations = %v, want only EventAlpha = alpha.one", decls)
	}
}

// TestAdminAuditInventoryRejectsDiscardedActivityQuery rejects a test that runs
// an activity query but throws the rows away instead of asserting them.
func TestAdminAuditInventoryRejectsDiscardedActivityQuery(t *testing.T) {
	root := newAuditInventoryFixture(t)
	writeAuditFixtureFile(t, root, "internal/rpc/services/discard_test.go", `package services

func TestDiscardedAuditQuery(t *testing.T) {
	var rows []ActivityLog
	_ = store.DB().Where("event = ?", "alpha.one").Find(&rows)
}
`)
	row := auditInventoryRowFor(
		"`internal/rpc/services/admin.go:DoBoth`",
		"`alpha.one`",
		"none",
		"`internal/rpc/services/discard_test.go:TestDiscardedAuditQuery`",
		"Covered",
	)
	requireAuditProblem(t, auditProblems(t, root, row), `test "TestDiscardedAuditQuery" does not assert an activity row`)
}

// TestAdminAuditInventoryRejectsUnrelatedQueryAssertion rejects a test whose
// asserted query reads some other table, not activity rows.
func TestAdminAuditInventoryRejectsUnrelatedQueryAssertion(t *testing.T) {
	root := newAuditInventoryFixture(t)
	writeAuditFixtureFile(t, root, "internal/rpc/services/unrelated_test.go", `package services

func TestUnrelatedQuery(t *testing.T) {
	var users []User
	if err := store.DB().Where("active = ?", true).Find(&users).Error; err != nil {
		t.Fatalf("query: %v", err)
	}
	if len(users) != 1 {
		t.Fatalf("users = %d, want 1", len(users))
	}
}
`)
	row := auditInventoryRowFor(
		"`internal/rpc/services/admin.go:DoBoth`",
		"`alpha.one`",
		"none",
		"`internal/rpc/services/unrelated_test.go:TestUnrelatedQuery`",
		"Covered",
	)
	requireAuditProblem(t, auditProblems(t, root, row), `test "TestUnrelatedQuery" does not assert an activity row`)
}

// TestAdminAuditInventoryAcceptsInlineActivityQuery is the positive control for
// an activity query written directly in the covering test.
func TestAdminAuditInventoryAcceptsInlineActivityQuery(t *testing.T) {
	root := newAuditInventoryFixture(t)
	writeAuditFixtureFile(t, root, "internal/rpc/services/inline_test.go", `package services

func TestInlineAuditQuery(t *testing.T) {
	var rows []ActivityLog
	if err := store.DB().Where("event = ?", "alpha.one").Find(&rows).Error; err != nil {
		t.Fatalf("query: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("rows = %d, want 1", len(rows))
	}
}
`)
	row := auditInventoryRowFor(
		"`internal/rpc/services/admin.go:DoBoth`",
		"`alpha.one`",
		"none",
		"`internal/rpc/services/inline_test.go:TestInlineAuditQuery`",
		"Covered",
	)
	if problems := auditProblems(t, root, row); len(problems) != 0 {
		t.Fatalf("inline activity-query problems = %v, want none", problems)
	}
}

// TestAdminAuditInventoryRecognisesRestoreAuditRowsHelper is the positive
// control for the restore tests' query helper, in the shape
// TestRestoreWritesAuditRows uses: the rows come from the helper and a count and
// a field assertion read them. Helpers are recognised by name and their bodies
// are not read, so the same test with an unlisted helper is not coverage.
func TestAdminAuditInventoryRecognisesRestoreAuditRowsHelper(t *testing.T) {
	cases := []struct {
		name   string
		helper string
		listed bool
	}{
		{"restore_helper", "restoreAuditRows", true},
		{"unlisted_helper", "otherAuditRows", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := newAuditInventoryFixture(t)
			path := "internal/rpc/services/" + tc.name + "_test.go"
			writeAuditFixtureFile(t, root, path, `package services

func TestHelperAuditQuery(t *testing.T) {
	refused := `+tc.helper+`(t, store, serverID, "alpha.one")
	if len(refused) != 1 {
		t.Fatalf("refused rows = %d, want 1", len(refused))
	}
	if refused[0].ActorID != "u-admin" {
		t.Fatalf("actor = %q, want u-admin", refused[0].ActorID)
	}
}
`)
			row := auditInventoryRow(
				"`alpha.one`",
				"none",
				"`"+path+":TestHelperAuditQuery`",
				"Covered",
			)
			problems := auditProblems(t, root, row)
			if !tc.listed {
				requireAuditProblem(t, problems, `test "TestHelperAuditQuery" does not assert an activity row`)
				return
			}
			if len(problems) != 0 {
				t.Fatalf("%s problems = %v, want none", tc.helper, problems)
			}
		})
	}
}

// TestAdminAuditInventoryRejectsInlineQueryOnlyAsserted rejects the false
// evidence where a query runs inside assert.NoError's argument list but only its
// error is asserted; the row contents are never read.
func TestAdminAuditInventoryRejectsInlineQueryOnlyAsserted(t *testing.T) {
	root := newAuditInventoryFixture(t)
	writeAuditFixtureFile(t, root, "internal/rpc/services/inline_assert_test.go", `package services

func TestInlineQueryOnlyAsserted(t *testing.T) {
	var rows []ActivityLog
	assert.NoError(t, store.DB().Where("event = ?", "alpha.one").Find(&rows).Error)
}
`)
	row := auditInventoryRowFor(
		"`internal/rpc/services/admin.go:DoBoth`",
		"`alpha.one`",
		"none",
		"`internal/rpc/services/inline_assert_test.go:TestInlineQueryOnlyAsserted`",
		"Covered",
	)
	requireAuditProblem(t, auditProblems(t, root, row), `test "TestInlineQueryOnlyAsserted" does not assert an activity row`)
}

// TestAdminAuditInventoryRejectsSkipAsAssertion rejects the false evidence where
// an `if` only guards a skip; a skip says nothing about the stored row.
func TestAdminAuditInventoryRejectsSkipAsAssertion(t *testing.T) {
	root := newAuditInventoryFixture(t)
	writeAuditFixtureFile(t, root, "internal/rpc/services/skip_assert_test.go", `package services

func TestSkipIsNotAnAssertion(t *testing.T) {
	rows := adminAuditRows(t)
	if rows == nil {
		t.Skip()
	}
}
`)
	row := auditInventoryRowFor(
		"`internal/rpc/services/admin.go:DoBoth`",
		"`alpha.one`",
		"none",
		"`internal/rpc/services/skip_assert_test.go:TestSkipIsNotAnAssertion`",
		"Covered",
	)
	requireAuditProblem(t, auditProblems(t, root, row), `test "TestSkipIsNotAnAssertion" does not assert an activity row`)
}

// TestAdminAuditInventoryAcceptsRangeLoopAssertion is the positive control for
// asserting a row inside a range loop over the query result.
func TestAdminAuditInventoryAcceptsRangeLoopAssertion(t *testing.T) {
	root := newAuditInventoryFixture(t)
	writeAuditFixtureFile(t, root, "internal/rpc/services/range_loop_test.go", `package services

func TestRangeLoopAuditQuery(t *testing.T) {
	if len(adminAuditRows(t)) == 0 {
		t.Fatal("expected at least one audit row")
	}
	for _, r := range adminAuditRows(t) {
		if r.Event != "alpha.one" {
			t.Fatalf("event = %q, want alpha.one", r.Event)
		}
	}
}
`)
	row := auditInventoryRow(
		"`alpha.one`",
		"`internal/rpc/services/admin.go:DoBoth`",
		"`internal/rpc/services/range_loop_test.go:TestRangeLoopAuditQuery`",
		"Added",
	)
	if problems := auditProblems(t, root, row); len(problems) != 0 {
		t.Fatalf("range-loop assertion problems = %v, want none", problems)
	}
}

// TestAdminAuditInventoryAcceptsRangeVariableAssertion is the positive control
// for ranging over a variable bound to the query result.
func TestAdminAuditInventoryAcceptsRangeVariableAssertion(t *testing.T) {
	root := newAuditInventoryFixture(t)
	writeAuditFixtureFile(t, root, "internal/rpc/services/range_var_test.go", `package services

func TestRangeVariableAuditQuery(t *testing.T) {
	rows := adminAuditRows(t)
	if len(rows) == 0 {
		t.Fatal("expected at least one audit row")
	}
	for _, r := range rows {
		if r.Event != "alpha.one" {
			t.Fatalf("event = %q, want alpha.one", r.Event)
		}
	}
}
`)
	row := auditInventoryRow(
		"`alpha.one`",
		"`internal/rpc/services/admin.go:DoBoth`",
		"`internal/rpc/services/range_var_test.go:TestRangeVariableAuditQuery`",
		"Added",
	)
	if problems := auditProblems(t, root, row); len(problems) != 0 {
		t.Fatalf("range-variable assertion problems = %v, want none", problems)
	}
}

// TestAdminAuditInventoryAcceptsRangeSwitchAssertion is the positive control for
// a switch over the row variable inside a range loop.
func TestAdminAuditInventoryAcceptsRangeSwitchAssertion(t *testing.T) {
	root := newAuditInventoryFixture(t)
	writeAuditFixtureFile(t, root, "internal/rpc/services/range_switch_test.go", `package services

func TestRangeSwitchAuditQuery(t *testing.T) {
	if len(adminAuditRows(t)) == 0 {
		t.Fatal("expected at least one audit row")
	}
	for _, r := range adminAuditRows(t) {
		switch r.Event {
		case "alpha.one":
		default:
			t.Fatalf("unexpected event %q", r.Event)
		}
	}
}
`)
	row := auditInventoryRow(
		"`alpha.one`",
		"`internal/rpc/services/admin.go:DoBoth`",
		"`internal/rpc/services/range_switch_test.go:TestRangeSwitchAuditQuery`",
		"Added",
	)
	if problems := auditProblems(t, root, row); len(problems) != 0 {
		t.Fatalf("range-switch assertion problems = %v, want none", problems)
	}
}

// TestAdminAuditInventoryRejectsRangeLoopWithoutNonEmptyGuard rejects the
// vacuous range assertion: an empty result runs no loop body, so the loop alone
// proves nothing unless the test also rejects an empty result.
func TestAdminAuditInventoryRejectsRangeLoopWithoutNonEmptyGuard(t *testing.T) {
	root := newAuditInventoryFixture(t)
	writeAuditFixtureFile(t, root, "internal/rpc/services/range_unbounded_test.go", `package services

func TestRangeLoopWithoutNonEmptyGuard(t *testing.T) {
	for _, r := range adminAuditRows(t) {
		if r.Event != "alpha.one" {
			t.Fatalf("event = %q, want alpha.one", r.Event)
		}
	}
}
`)
	row := auditInventoryRow(
		"`alpha.one`",
		"none",
		"`internal/rpc/services/range_unbounded_test.go:TestRangeLoopWithoutNonEmptyGuard`",
		"Covered",
	)
	requireAuditProblem(t, auditProblems(t, root, row), `test "TestRangeLoopWithoutNonEmptyGuard" does not assert an activity row`)
}

// TestAdminAuditInventoryRejectsSkipBoundRange rejects a skip guard as the
// non-empty bound: a skipped test asserts nothing.
func TestAdminAuditInventoryRejectsSkipBoundRange(t *testing.T) {
	root := newAuditInventoryFixture(t)
	writeAuditFixtureFile(t, root, "internal/rpc/services/range_skip_test.go", `package services

func TestSkipBoundRange(t *testing.T) {
	rows := adminAuditRows(t)
	if len(rows) == 0 {
		t.Skip()
	}
	for _, r := range rows {
		if r.Event != "alpha.one" {
			t.Fatalf("event = %q, want alpha.one", r.Event)
		}
	}
}
`)
	row := auditInventoryRow(
		"`alpha.one`",
		"none",
		"`internal/rpc/services/range_skip_test.go:TestSkipBoundRange`",
		"Covered",
	)
	requireAuditProblem(t, auditProblems(t, root, row), `test "TestSkipBoundRange" does not assert an activity row`)
}

// TestAdminAuditInventoryAcceptsNotEmptyBoundRange is the positive control for
// the non-empty bound: require.NotEmpty on the collected rows lets the range
// body assert row content.
func TestAdminAuditInventoryAcceptsNotEmptyBoundRange(t *testing.T) {
	root := newAuditInventoryFixture(t)
	writeAuditFixtureFile(t, root, "internal/rpc/services/range_notempty_test.go", `package services

func TestNotEmptyBoundRange(t *testing.T) {
	rows := adminAuditRows(t)
	require.NotEmpty(t, rows)
	for _, r := range rows {
		if r.Event != "alpha.one" {
			t.Fatalf("event = %q, want alpha.one", r.Event)
		}
	}
}
`)
	row := auditInventoryRow(
		"`alpha.one`",
		"none",
		"`internal/rpc/services/range_notempty_test.go:TestNotEmptyBoundRange`",
		"Covered",
	)
	if problems := auditProblems(t, root, row); len(problems) != 0 {
		t.Fatalf("non-empty-bound range problems = %v, want none", problems)
	}
}

// TestAdminAuditInventoryRejectsNotEmptyAsEvidence keeps a standalone
// NotEmpty/NotNil assertion non-evidence: it proves presence, not that a row
// was read. Removing isNonEmptyAssertionCall handling would make it fall back
// to content evidence, so this fixture isolates that path.
func TestAdminAuditInventoryRejectsNotEmptyAsEvidence(t *testing.T) {
	root := newAuditInventoryFixture(t)
	writeAuditFixtureFile(t, root, "internal/rpc/services/notempty_alone_test.go", `package services

func TestNotEmptyAlone(t *testing.T) {
	rows := adminAuditRows(t)
	require.NotEmpty(t, rows)
}
`)
	row := auditInventoryRow(
		"`alpha.one`",
		"none",
		"`internal/rpc/services/notempty_alone_test.go:TestNotEmptyAlone`",
		"Covered",
	)
	requireAuditProblem(t, auditProblems(t, root, row), `test "TestNotEmptyAlone" does not assert an activity row`)
}

// TestAdminAuditInventoryRejectsInvertedPresenceBound rejects guards that run
// their body when the rows are present. `if len(rows) > 0 { t.Fatal }` and
// `if rows != nil { t.Fatal }` fail on non-empty input, so they say nothing
// about the empty case and cannot bound the range that follows.
func TestAdminAuditInventoryRejectsInvertedPresenceBound(t *testing.T) {
	cases := []struct {
		name string
		cond string
	}{
		{"len_greater_than_zero", "len(rows) > 0"},
		{"len_not_equal_zero", "len(rows) != 0"},
		{"len_at_least_one", "len(rows) >= 1"},
		{"rows_not_nil", "rows != nil"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := newAuditInventoryFixture(t)
			path := "internal/rpc/services/inverted_" + tc.name + "_test.go"
			writeAuditFixtureFile(t, root, path, `package services

func TestInvertedPresenceBound(t *testing.T) {
	rows := adminAuditRows(t)
	if `+tc.cond+` {
		t.Fatal("rows must be absent")
	}
	for _, r := range rows {
		if r.Event != "alpha.one" {
			t.Fatalf("event = %q, want alpha.one", r.Event)
		}
	}
}
`)
			row := auditInventoryRow(
				"`alpha.one`",
				"none",
				"`"+path+":TestInvertedPresenceBound`",
				"Covered",
			)
			requireAuditProblem(t, auditProblems(t, root, row), `test "TestInvertedPresenceBound" does not assert an activity row`)
		})
	}
}

// TestAdminAuditInventoryRejectsCompoundPresenceGuard keeps compound presence
// conditions fail-closed: `rows == nil || len(rows) == 0` and
// `rows != nil && len(rows) > 0` check presence only, so they neither bound the
// range nor read a row.
func TestAdminAuditInventoryRejectsCompoundPresenceGuard(t *testing.T) {
	cases := []struct {
		name string
		cond string
	}{
		{"empty_or", "rows == nil || len(rows) == 0"},
		{"present_and", "rows != nil && len(rows) > 0"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := newAuditInventoryFixture(t)
			path := "internal/rpc/services/compound_" + tc.name + "_test.go"
			writeAuditFixtureFile(t, root, path, `package services

func TestCompoundPresenceGuard(t *testing.T) {
	rows := adminAuditRows(t)
	if `+tc.cond+` {
		t.Fatal("expected activity rows")
	}
	for _, r := range rows {
		if r.Event != "alpha.one" {
			t.Fatalf("event = %q, want alpha.one", r.Event)
		}
	}
}
`)
			row := auditInventoryRow(
				"`alpha.one`",
				"none",
				"`"+path+":TestCompoundPresenceGuard`",
				"Covered",
			)
			requireAuditProblem(t, auditProblems(t, root, row), `test "TestCompoundPresenceGuard" does not assert an activity row`)
		})
	}
}

// TestAdminAuditInventoryRejectsHelperPresenceGuard keeps a helper-form
// presence check fail-closed: `isEmpty(rows)` passes the slice to a helper, so
// it is a presence check, not row-content evidence and not a bound.
func TestAdminAuditInventoryRejectsHelperPresenceGuard(t *testing.T) {
	root := newAuditInventoryFixture(t)
	writeAuditFixtureFile(t, root, "internal/rpc/services/helper_presence_test.go", `package services

func TestHelperPresenceGuard(t *testing.T) {
	rows := adminAuditRows(t)
	if isEmpty(rows) {
		t.Fatal("expected activity rows")
	}
	for _, r := range rows {
		if r.Event != "alpha.one" {
			t.Fatalf("event = %q, want alpha.one", r.Event)
		}
	}
}
`)
	row := auditInventoryRow(
		"`alpha.one`",
		"none",
		"`internal/rpc/services/helper_presence_test.go:TestHelperPresenceGuard`",
		"Covered",
	)
	requireAuditProblem(t, auditProblems(t, root, row), `test "TestHelperPresenceGuard" does not assert an activity row`)
}

// TestAdminAuditInventoryRejectsNestedPresenceGuard keeps a guard nested in
// another conditional fail-closed: the outer condition may be false, so the
// inner non-empty guard need not run and cannot bound the range.
func TestAdminAuditInventoryRejectsNestedPresenceGuard(t *testing.T) {
	root := newAuditInventoryFixture(t)
	writeAuditFixtureFile(t, root, "internal/rpc/services/nested_presence_test.go", `package services

func TestNestedPresenceGuard(t *testing.T) {
	rows := adminAuditRows(t)
	if testing.Short() {
		if len(rows) == 0 {
			t.Fatal("expected activity rows")
		}
	}
	for _, r := range rows {
		if r.Event != "alpha.one" {
			t.Fatalf("event = %q, want alpha.one", r.Event)
		}
	}
}
`)
	row := auditInventoryRow(
		"`alpha.one`",
		"none",
		"`internal/rpc/services/nested_presence_test.go:TestNestedPresenceGuard`",
		"Covered",
	)
	requireAuditProblem(t, auditProblems(t, root, row), `test "TestNestedPresenceGuard" does not assert an activity row`)
}

// TestAdminAuditInventoryRejectsAssertionLibraryNilGuardBody rejects a nil
// guard whose body only calls the assertion library: `assert.Error(t, err)`
// can pass and never reads the guarded rows, so it is not condition-tied
// evidence and cannot bound the range.
func TestAdminAuditInventoryRejectsAssertionLibraryNilGuardBody(t *testing.T) {
	root := newAuditInventoryFixture(t)
	writeAuditFixtureFile(t, root, "internal/rpc/services/guard_assert_error_test.go", `package services

func TestAssertionLibraryNilGuardBody(t *testing.T) {
	rows := adminAuditRows(t)
	var err error
	if rows == nil {
		assert.Error(t, err)
	}
	for _, r := range rows {
		if r.Event != "alpha.one" {
			t.Fatalf("event = %q, want alpha.one", r.Event)
		}
	}
}
`)
	row := auditInventoryRow(
		"`alpha.one`",
		"none",
		"`internal/rpc/services/guard_assert_error_test.go:TestAssertionLibraryNilGuardBody`",
		"Covered",
	)
	requireAuditProblem(t, auditProblems(t, root, row), `test "TestAssertionLibraryNilGuardBody" does not assert an activity row`)
}

// TestAdminAuditInventoryRejectsUnrelatedGuardBodyAssertion rejects a guard
// whose body asserts an unrelated value; the condition would otherwise be
// treated as reading the rows.
func TestAdminAuditInventoryRejectsUnrelatedGuardBodyAssertion(t *testing.T) {
	root := newAuditInventoryFixture(t)
	writeAuditFixtureFile(t, root, "internal/rpc/services/guard_unrelated_test.go", `package services

func TestUnrelatedGuardBodyAssertion(t *testing.T) {
	rows := adminAuditRows(t)
	var err error
	if len(rows) != 1 {
		assert.NoError(t, err)
	}
}
`)
	row := auditInventoryRow(
		"`alpha.one`",
		"none",
		"`internal/rpc/services/guard_unrelated_test.go:TestUnrelatedGuardBodyAssertion`",
		"Covered",
	)
	requireAuditProblem(t, auditProblems(t, root, row), `test "TestUnrelatedGuardBodyAssertion" does not assert an activity row`)
}

// TestAdminAuditInventoryRejectsNilGuardBodyAssertion is the exact F3 shape: a
// nil guard whose body only asserts an error is not activity-row evidence.
func TestAdminAuditInventoryRejectsNilGuardBodyAssertion(t *testing.T) {
	root := newAuditInventoryFixture(t)
	writeAuditFixtureFile(t, root, "internal/rpc/services/guard_nil_test.go", `package services

func TestNilGuardBodyAssertion(t *testing.T) {
	rows := adminAuditRows(t)
	var err error
	if rows == nil {
		assert.NoError(t, err)
	}
}
`)
	row := auditInventoryRow(
		"`alpha.one`",
		"none",
		"`internal/rpc/services/guard_nil_test.go:TestNilGuardBodyAssertion`",
		"Covered",
	)
	requireAuditProblem(t, auditProblems(t, root, row), `test "TestNilGuardBodyAssertion" does not assert an activity row`)
}

// TestAdminAuditInventoryRejectsNilGuardAsEvidence keeps a genuine fatal guard
// non-evidence: `if rows == nil { t.Fatal(...) }` can bound a range loop but
// does not itself read a row.
func TestAdminAuditInventoryRejectsNilGuardAsEvidence(t *testing.T) {
	root := newAuditInventoryFixture(t)
	writeAuditFixtureFile(t, root, "internal/rpc/services/guard_nil_fatal_test.go", `package services

func TestNilGuardIsNotEvidence(t *testing.T) {
	rows := adminAuditRows(t)
	if rows == nil {
		t.Fatal("expected activity rows")
	}
}
`)
	row := auditInventoryRow(
		"`alpha.one`",
		"none",
		"`internal/rpc/services/guard_nil_fatal_test.go:TestNilGuardIsNotEvidence`",
		"Covered",
	)
	requireAuditProblem(t, auditProblems(t, root, row), `test "TestNilGuardIsNotEvidence" does not assert an activity row`)
}

// TestAdminAuditInventoryAcceptsFatalGuardBodyAssertion is the positive control
// for a count assertion whose body fails the test unconditionally.
func TestAdminAuditInventoryAcceptsFatalGuardBodyAssertion(t *testing.T) {
	root := newAuditInventoryFixture(t)
	writeAuditFixtureFile(t, root, "internal/rpc/services/guard_fatal_test.go", `package services

func TestFatalGuardBodyAssertion(t *testing.T) {
	rows := adminAuditRows(t)
	if len(rows) != 1 {
		t.Fatal("expected exactly one activity row")
	}
}
`)
	row := auditInventoryRow(
		"`alpha.one`",
		"none",
		"`internal/rpc/services/guard_fatal_test.go:TestFatalGuardBodyAssertion`",
		"Covered",
	)
	if problems := auditProblems(t, root, row); len(problems) != 0 {
		t.Fatalf("fatal-guard problems = %v, want none", problems)
	}
}

// TestAdminAuditInventoryAcceptsTypeSwitchAssertion covers the TypeSwitchStmt
// path: the query result is asserted through the type-switch assign.
func TestAdminAuditInventoryAcceptsTypeSwitchAssertion(t *testing.T) {
	root := newAuditInventoryFixture(t)
	writeAuditFixtureFile(t, root, "internal/rpc/services/type_switch_test.go", `package services

func TestTypeSwitchAuditQuery(t *testing.T) {
	rows := adminAuditRows(t)
	switch v := any(rows).(type) {
	case []ActivityLog:
		if len(v) != 1 {
			t.Fatalf("rows = %d, want 1", len(v))
		}
	default:
		t.Fatalf("unexpected rows type %T", v)
	}
}
`)
	row := auditInventoryRow(
		"`alpha.one`",
		"none",
		"`internal/rpc/services/type_switch_test.go:TestTypeSwitchAuditQuery`",
		"Covered",
	)
	if problems := auditProblems(t, root, row); len(problems) != 0 {
		t.Fatalf("type-switch problems = %v, want none", problems)
	}
}

// TestAdminAuditInventoryRejectsTypeSwitchWithoutCaseAssertion keeps the type
// switch fail-closed: without an asserting case body the assign is not evidence.
func TestAdminAuditInventoryRejectsTypeSwitchWithoutCaseAssertion(t *testing.T) {
	root := newAuditInventoryFixture(t)
	writeAuditFixtureFile(t, root, "internal/rpc/services/type_switch_quiet_test.go", `package services

func TestTypeSwitchWithoutCaseAssertion(t *testing.T) {
	rows := adminAuditRows(t)
	switch v := any(rows).(type) {
	case []ActivityLog:
		_ = v
	}
}
`)
	row := auditInventoryRow(
		"`alpha.one`",
		"none",
		"`internal/rpc/services/type_switch_quiet_test.go:TestTypeSwitchWithoutCaseAssertion`",
		"Covered",
	)
	requireAuditProblem(t, auditProblems(t, root, row), `test "TestTypeSwitchWithoutCaseAssertion" does not assert an activity row`)
}

// TestAdminAuditInventoryAcceptsLiteralOnlySwitchAssertion isolates the switch
// path: the row variable appears only in the switch tag, so the test fails if
// switch handling is removed.
func TestAdminAuditInventoryAcceptsLiteralOnlySwitchAssertion(t *testing.T) {
	root := newAuditInventoryFixture(t)
	writeAuditFixtureFile(t, root, "internal/rpc/services/switch_literal_test.go", `package services

func TestLiteralOnlySwitchAuditQuery(t *testing.T) {
	rows := adminAuditRows(t)
	if len(rows) == 0 {
		t.Fatal("expected at least one audit row")
	}
	for _, r := range rows {
		switch r.Event {
		case "alpha.one":
		default:
			t.Fatal("unexpected event")
		}
	}
}
`)
	row := auditInventoryRow(
		"`alpha.one`",
		"none",
		"`internal/rpc/services/switch_literal_test.go:TestLiteralOnlySwitchAuditQuery`",
		"Covered",
	)
	if problems := auditProblems(t, root, row); len(problems) != 0 {
		t.Fatalf("literal-only switch problems = %v, want none", problems)
	}
}

// TestAdminAuditInventoryRejectsSwitchWithoutCaseAssertion keeps the switch
// path fail-closed: a case body that only skips is not evidence.
func TestAdminAuditInventoryRejectsSwitchWithoutCaseAssertion(t *testing.T) {
	root := newAuditInventoryFixture(t)
	writeAuditFixtureFile(t, root, "internal/rpc/services/switch_skip_test.go", `package services

func TestSwitchWithoutCaseAssertion(t *testing.T) {
	rows := adminAuditRows(t)
	if len(rows) == 0 {
		t.Fatal("expected at least one audit row")
	}
	for _, r := range rows {
		switch r.Event {
		case "alpha.one":
		default:
			t.Skip()
		}
	}
}
`)
	row := auditInventoryRow(
		"`alpha.one`",
		"none",
		"`internal/rpc/services/switch_skip_test.go:TestSwitchWithoutCaseAssertion`",
		"Covered",
	)
	requireAuditProblem(t, auditProblems(t, root, row), `test "TestSwitchWithoutCaseAssertion" does not assert an activity row`)
}

func TestArchitectureSeamsAreCitedAndExist(t *testing.T) {
	root := repoRoot(t)
	const design = "DESIGN.md"
	if _, err := os.Stat(filepath.Join(root, design)); err != nil {
		t.Skipf("%s is not present in this checkout: %v", design, err)
	}

	problems, err := CheckRecordedSeams(root, design)
	if err != nil {
		t.Fatalf("CheckRecordedSeams: %v", err)
	}
	for _, problem := range problems {
		t.Errorf("%s", problem)
	}
}

func TestCheckRecordedSeamsReportsAMissingCitation(t *testing.T) {
	root := t.TempDir()
	for _, seam := range RecordedSeams {
		path := filepath.Join(root, filepath.FromSlash(seam.Path))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if filepath.Ext(path) == "" {
			if err := os.MkdirAll(path, 0o755); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if err := os.WriteFile(path, []byte("package docker\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "DESIGN.md"), []byte("# empty\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	problems, err := CheckRecordedSeams(root, "DESIGN.md")
	if err != nil {
		t.Fatalf("CheckRecordedSeams: %v", err)
	}
	if len(problems) != len(RecordedSeams) {
		t.Fatalf("problems = %v, want one missing citation per seam", problems)
	}
}

func TestCheckRecordedSeamsReportsAMissingPath(t *testing.T) {
	root := t.TempDir()
	var cites []string
	for _, seam := range RecordedSeams {
		cites = append(cites, "`"+seam.Path+"`")
	}
	if err := os.WriteFile(filepath.Join(root, "DESIGN.md"), []byte(strings.Join(cites, " ")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	problems, err := CheckRecordedSeams(root, "DESIGN.md")
	if err != nil {
		t.Fatalf("CheckRecordedSeams: %v", err)
	}
	if len(problems) != len(RecordedSeams) {
		t.Fatalf("problems = %v, want one missing path per seam", problems)
	}
}

func TestCheckMatrixReportsAMissingPath(t *testing.T) {
	problems, err := CheckMatrixText(t.TempDir(), "| O01 — Example | UI | `Services/gone.go` | **Source-present.** text |")
	if err != nil {
		t.Fatalf("CheckMatrixText: %v", err)
	}
	if len(problems) != 1 {
		t.Fatalf("problems = %v, want one missing path", problems)
	}
	if !strings.Contains(problems[0].Detail, "does not exist") {
		t.Errorf("detail = %q, want it to name the missing path", problems[0].Detail)
	}
}

func TestCheckMatrixReportsAnUnknownStatus(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "internal", "rpc", "services"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "internal", "rpc", "services", "server.go"), []byte("package services"), 0o644); err != nil {
		t.Fatal(err)
	}

	problems, err := CheckMatrixText(root, "| O01 — Example | UI | `Services/server.go` | looks fine to me |")
	if err != nil {
		t.Fatalf("CheckMatrixText: %v", err)
	}
	if len(problems) != 1 || !strings.Contains(problems[0].Detail, "status") {
		t.Fatalf("problems = %v, want one unknown-status problem", problems)
	}
}

func TestCheckMatrixReportsADuplicateID(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "internal"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "internal", "x.go"), []byte("package internal"), 0o644); err != nil {
		t.Fatal(err)
	}
	text := strings.Join([]string{
		"| O01 — First | UI | `internal/x.go` | **Source-present.** |",
		"| O01 — Second | UI | `internal/x.go` | **Source-present.** |",
	}, "\n")

	problems, err := CheckMatrixText(root, text)
	if err != nil {
		t.Fatalf("CheckMatrixText: %v", err)
	}
	var found bool
	for _, problem := range problems {
		if strings.Contains(problem.Detail, "duplicate feature id") {
			found = true
		}
	}
	if !found {
		t.Fatalf("problems = %v, want a duplicate-id problem", problems)
	}
}

func TestReferencedPathStripsIdentifiers(t *testing.T) {
	cases := map[string]string{
		"internal/docker/client.go:applyContainerHardening:130": "internal/docker/client.go",
		"Services/server.go":    "Services/server.go",
		"EULA=TRUE":             "",
		"Source-present":        "",
		"https://example.com/x": "",
		"":                      "",
	}
	for input, want := range cases {
		if got := referencedPath(input); got != want {
			t.Errorf("referencedPath(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestResolveAlias(t *testing.T) {
	cases := map[string]string{
		"Services/server.go":      "internal/rpc/services/server.go",
		"Components/foo.svelte":   "web/carbon-panel/src/lib/components/foo.svelte",
		"routes/servers/+page.ts": "web/carbon-panel/src/routes/servers/+page.ts",
		"lib/utils/foo.ts":        "web/carbon-panel/src/lib/utils/foo.ts",
		"internal/docker":         "internal/docker",
	}
	for input, want := range cases {
		if got := resolveAlias(input); got != want {
			t.Errorf("resolveAlias(%q) = %q, want %q", input, got, want)
		}
	}
}
