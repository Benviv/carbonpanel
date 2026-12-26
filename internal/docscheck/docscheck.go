// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

// Package docscheck keeps the planning documents honest.
//
// docs/plans/oss-feature-completeness-matrix.md is a source-backed inventory:
// every row names the code that is supposed to implement the workflow. Those
// paths rot silently whenever a package moves, and a stale row then reads as
// evidence for a feature nobody can find. CheckMatrix resolves every reference
// and reports the ones that no longer exist, so the matrix cannot drift away
// from the repository without failing a test.
//
// CheckRecordedSeams additionally requires DESIGN.md to cite the five
// architecture seam packages. A rename of locator, transition, idle, PlanFor
// or worldstore fails this package's tests.
package docscheck

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// statusRoots are the claim words the legend defines. A row's status is the
// bold span that starts with one of them; anything else is ambiguous and is
// reported.
var statusRoots = []string{
	"Source-present",
	"Source integration gap",
	"Integration gap",
	"Unqualified",
	"Helper/catalog only",
	"Catalog/helper",
	"Mixed",
	"Not implemented",
	"Unsupported",
}

// pathAliases expand the document's UI shorthand.
var pathAliases = []struct {
	prefix string
	target string
}{
	{"Services/", "internal/rpc/services/"},
	{"Components/", "web/carbon-panel/src/lib/components/"},
	{"routes/", "web/carbon-panel/src/routes/"},
	{"lib/", "web/carbon-panel/src/lib/"},
}

// continuationRoots are tried when a reference is written relative to the
// document's own shorthand rather than from the repository root. The document
// is written for humans, so a reference such as "docker/client.go" inside a
// "Services/..." cell is common; each candidate is tried before reporting.
var continuationRoots = []string{
	"",
	"internal/",
	"internal/rpc/services/",
	"internal/docker/",
	"internal/minecraft/",
	"internal/scheduler/",
	"internal/module/",
	"web/carbon-panel/src/",
	"web/carbon-panel/src/lib/components/",
	"docs/",
}

var (
	// backtick matches a code span inside a table cell.
	backtick = regexp.MustCompile("`([^`]+)`")
	// bold matches a bold claim, which is where the status word lives.
	bold = regexp.MustCompile(`\*\*([^*]+)\*\*`)
	// rowID matches a feature row such as "| O01 — Node registration ...".
	rowID = regexp.MustCompile(`^\|\s*(O\d{2})\s*—`)
)

// RecordedSeam is one architecture package DESIGN.md must name.
type RecordedSeam struct {
	Name string
	Path string
}

// RecordedSeams are the five landed runtime, lifecycle and world-data seams.
var RecordedSeams = []RecordedSeam{
	{Name: "Locator", Path: "internal/docker/locator.go"},
	{Name: "lifecycle handle", Path: "internal/docker/transition.go"},
	{Name: "idle-power module", Path: "internal/docker/idle.go"},
	{Name: "route PlanFor", Path: "internal/proxy/plan.go"},
	{Name: "worldstore", Path: "internal/worldstore"},
}

// Problem is one matrix defect with the row it came from.
type Problem struct {
	Row    string
	Detail string
}

// String renders the problem for a test failure message.
func (p Problem) String() string { return p.Row + ": " + p.Detail }

// CheckRecordedSeams verifies that DESIGN.md cites each architecture seam
// package and that those paths still exist under root.
func CheckRecordedSeams(root, designPath string) ([]Problem, error) {
	body, err := os.ReadFile(filepath.Join(root, designPath))
	if err != nil {
		return nil, err
	}
	text := string(body)
	var problems []Problem
	for _, seam := range RecordedSeams {
		cite := "`" + seam.Path + "`"
		if !strings.Contains(text, cite) {
			problems = append(problems, Problem{
				Row:    "DESIGN.md",
				Detail: fmt.Sprintf("missing citation for %s seam %q", seam.Name, seam.Path),
			})
		}
		if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(seam.Path))); err != nil {
			problems = append(problems, Problem{
				Row:    "DESIGN.md",
				Detail: fmt.Sprintf("cited path %q for %s does not exist", seam.Path, seam.Name),
			})
		}
	}
	sort.SliceStable(problems, func(a, b int) bool { return problems[a].Detail < problems[b].Detail })
	return problems, nil
}

// CheckMatrix reads the matrix and verifies that every path it cites exists
// under root, that feature IDs are unique, and that every row carries a status
// word the legend defines.
func CheckMatrix(root, matrixPath string) ([]Problem, error) {
	body, err := os.ReadFile(filepath.Join(root, matrixPath))
	if err != nil {
		return nil, err
	}
	return CheckMatrixText(root, string(body))
}

// CheckMatrixText is CheckMatrix for an in-memory document.
func CheckMatrixText(root, text string) ([]Problem, error) {
	var problems []Problem
	seenIDs := map[string]int{}
	rows := 0

	for i, line := range strings.Split(text, "\n") {
		line = strings.TrimRight(line, "\r")
		match := rowID.FindStringSubmatch(line)
		if match == nil {
			continue
		}
		rows++
		row := match[1]
		where := fmt.Sprintf("line %d (%s)", i+1, row)

		if first, dup := seenIDs[row]; dup {
			problems = append(problems, Problem{Row: where, Detail: fmt.Sprintf("duplicate feature id, first seen on line %d", first)})
		} else {
			seenIDs[row] = i + 1
		}

		if !hasKnownStatus(line) {
			problems = append(problems, Problem{Row: where, Detail: "no recognised status word (see statusRoots)"})
		}

		lastDir := ""
		for _, cell := range strings.Split(line, "|") {
			for _, span := range backtick.FindAllStringSubmatch(cell, -1) {
				path := referencedPath(span[1])
				if path == "" {
					continue
				}
				resolved, ok := resolveExisting(root, path, lastDir)
				if !ok {
					problems = append(problems, Problem{Row: where, Detail: fmt.Sprintf("cited path %q does not exist", path)})
					continue
				}
				lastDir = filepath.Dir(resolved)
			}
		}
	}

	if rows == 0 {
		return nil, fmt.Errorf("the matrix contains no feature rows")
	}
	sort.SliceStable(problems, func(a, b int) bool { return problems[a].Row < problems[b].Row })
	return problems, nil
}

// hasKnownStatus reports whether the line carries a claim the legend defines.
func hasKnownStatus(line string) bool {
	for _, m := range bold.FindAllStringSubmatch(line, -1) {
		claim := strings.ToLower(strings.TrimSpace(m[1]))
		for _, root := range statusRoots {
			if strings.HasPrefix(claim, strings.ToLower(root)) {
				return true
			}
		}
	}
	return false
}

// referencedPath extracts the path portion of a code span. A span such as
// "internal/docker/client.go:applyContainerHardening:130" yields the file path;
// a span that is not a path (an environment variable, a glob, a phrase) yields
// "".
func referencedPath(span string) string {
	span = strings.TrimSpace(span)
	if span == "" {
		return ""
	}
	if strings.ContainsAny(span, " =,()<>*") {
		return ""
	}
	// Drop a trailing ":identifier" or ":line[:identifier]" suffix.
	if idx := strings.IndexByte(span, ':'); idx >= 0 {
		span = span[:idx]
	}
	span = strings.TrimSpace(span)
	if span == "" {
		return ""
	}
	if !strings.Contains(span, "/") && !strings.HasSuffix(span, ".go") && !strings.Contains(span, ".svelte") && !strings.HasSuffix(span, ".ts") {
		return ""
	}
	// Only relative paths inside the repository are checkable.
	if strings.HasPrefix(span, "/") || strings.HasPrefix(span, "~") || strings.Contains(span, "://") {
		return ""
	}
	return span
}

// resolveExisting tries the document's shorthand against the repository and
// returns the first candidate that exists.
func resolveExisting(root, path, lastDir string) (string, bool) {
	expanded := resolveAlias(path)
	candidates := []string{expanded}
	// A reference is often written relative to the cell's previous path, or to
	// one of its ancestors ("studio/[id]/+page.svelte" after
	// "routes/modpacks/studio/+page.svelte"). Try each ancestor before giving up.
	if lastDir != "" {
		for dir := lastDir; dir != "" && dir != "." && dir != string(filepath.Separator); dir = filepath.Dir(dir) {
			candidates = append(candidates, filepath.ToSlash(filepath.Join(dir, expanded)))
			if filepath.Dir(dir) == dir {
				break
			}
		}
	}
	for _, prefix := range continuationRoots {
		candidates = append(candidates, prefix+expanded)
	}

	seen := map[string]bool{}
	for _, candidate := range candidates {
		if candidate == "" || seen[candidate] {
			continue
		}
		seen[candidate] = true
		if _, err := os.Stat(filepath.Join(root, candidate)); err == nil {
			return candidate, true
		}
	}
	return "", false
}

// resolveAlias expands the document's UI aliases.
func resolveAlias(path string) string {
	for _, alias := range pathAliases {
		if strings.HasPrefix(path, alias.prefix) {
			return alias.target + strings.TrimPrefix(path, alias.prefix)
		}
	}
	return path
}

var (
	auditRowID = regexp.MustCompile(`^\|\s*(A\d{2,3})\s*\|`)
	auditSpan  = regexp.MustCompile("`([^`]+)`")
)

var auditDispositions = []string{"Added", "Covered", "Deferred", "Internal"}

// auditAssertionHelpers assert a stored activity row themselves, so a bare call
// is evidence even when the test does not consume the return value.
var auditAssertionHelpers = map[string]bool{
	"requireOneAdminAuditRow": true,
	"requireAuditRowForActor": true,
}

// auditQueryHelpers read stored activity rows, or count them. Their value must
// feed an assertion: calling one and discarding the result is not coverage.
var auditQueryHelpers = map[string]bool{
	"adminAuditRows":   true,
	"commandAuditRows": true,
	"countAudit":       true,
	"countWorldEvents": true,
	"restoreAuditRows": true,
}

// auditQueryTerminals end a GORM-style query chain and fill their destination.
var auditQueryTerminals = map[string]bool{
	"Find":  true,
	"First": true,
	"Last":  true,
	"Take":  true,
	"Count": true,
	"Scan":  true,
	"Pluck": true,
}

// CheckAuditInventory verifies the OSS-358 admin-action inventory. The
// inventory is required: a missing file is a failure, not a skipped check.
// Every entry-point and audit-write citation must resolve to an existing file
// and symbol, every event literal in the event cell must be declared, and
// every named covering test must exist and assert a stored activity row. An
// Added row additionally requires a declared event, a write site whose function
// contains that event, and a covering test that asserts the row.
func CheckAuditInventory(root, inventoryPath string) ([]Problem, error) {
	body, err := os.ReadFile(filepath.Join(root, inventoryPath))
	if err != nil {
		return nil, err
	}
	return CheckAuditInventoryText(root, string(body))
}

// CheckAuditInventoryText is CheckAuditInventory for an in-memory document.
func CheckAuditInventoryText(root, text string) ([]Problem, error) {
	var problems []Problem
	seen := map[string]bool{}
	rows := 0

	for i, line := range strings.Split(text, "\n") {
		line = strings.TrimRight(line, "\r")
		match := auditRowID.FindStringSubmatch(line)
		if match == nil {
			continue
		}
		rows++
		id := match[1]
		where := fmt.Sprintf("line %d (%s)", i+1, id)
		if seen[id] {
			problems = append(problems, Problem{Row: where, Detail: "duplicate admin-audit id"})
		}
		seen[id] = true

		cells := strings.Split(line, "|")
		if len(cells) < 10 {
			problems = append(problems, Problem{Row: where, Detail: fmt.Sprintf("row has %d cells, want 10", len(cells))})
			continue
		}

		disposition := strings.Trim(strings.TrimSpace(cells[8]), "*")
		recognised := false
		for _, want := range auditDispositions {
			if disposition == want {
				recognised = true
				break
			}
		}
		if !recognised {
			problems = append(problems, Problem{Row: where, Detail: fmt.Sprintf("unknown disposition %q", disposition)})
		}
		added := disposition == "Added"

		entries := auditSpans(cells[3])
		if len(entries) == 0 {
			problems = append(problems, Problem{Row: where, Detail: "entry point has no code span"})
		}
		for _, entry := range entries {
			if detail := checkAuditPathSymbol(root, entry); detail != "" {
				problems = append(problems, Problem{Row: where, Detail: "entry point: " + detail})
			}
		}

		eventCell := strings.TrimSpace(cells[5])
		eventNone := eventCell == "`none`" || eventCell == "none"
		events := auditSpans(cells[5])
		if eventNone {
			events = nil
		} else if len(events) == 0 {
			problems = append(problems, Problem{Row: where, Detail: "activity event has no code span"})
		}
		for _, literal := range events {
			if detail := checkAuditEvent(root, literal); detail != "" {
				problems = append(problems, Problem{Row: where, Detail: detail})
			}
		}

		writeCell := strings.TrimSpace(cells[6])
		writeNone := writeCell == "" || writeCell == "`none`" || writeCell == "none"
		writes := auditSpans(cells[6])
		if !writeNone {
			if len(writes) == 0 {
				problems = append(problems, Problem{Row: where, Detail: "audit write has no code span"})
			}
			for _, write := range writes {
				if detail := checkAuditPathSymbol(root, write); detail != "" {
					problems = append(problems, Problem{Row: where, Detail: "audit write: " + detail})
				}
			}
		}

		testCell := strings.TrimSpace(cells[7])
		testNone := testCell == "" || testCell == "-" || testCell == "—" || testCell == "`-`" || testCell == "`—`"
		tests := auditSpans(cells[7])
		if !testNone {
			if len(tests) == 0 {
				problems = append(problems, Problem{Row: where, Detail: "covering test has no code span"})
			}
			for _, ref := range tests {
				if detail := checkAuditTest(root, ref); detail != "" {
					problems = append(problems, Problem{Row: where, Detail: "covering test: " + detail})
				} else if detail := checkAuditTestAsserts(root, ref, events, added); detail != "" {
					problems = append(problems, Problem{Row: where, Detail: "covering test: " + detail})
				}
			}
		}

		if added {
			if len(events) == 0 {
				problems = append(problems, Problem{Row: where, Detail: "Added requires a declared activity event literal"})
			}
			if writeNone || len(writes) == 0 {
				problems = append(problems, Problem{Row: where, Detail: "Added requires an audit write location"})
			} else {
				for _, write := range writes {
					if detail := checkAuditWriteContainsEvents(root, write, events); detail != "" {
						problems = append(problems, Problem{Row: where, Detail: "audit write: " + detail})
					}
				}
			}
			if testNone || len(tests) == 0 {
				problems = append(problems, Problem{Row: where, Detail: "Added requires a covering test that asserts the audit row"})
			}
		}
	}

	if rows == 0 {
		return nil, fmt.Errorf("the admin audit inventory contains no rows")
	}
	sort.SliceStable(problems, func(a, b int) bool { return problems[a].Row < problems[b].Row })
	return problems, nil
}

// auditSpans returns every code span in a cell. Some cells name two event
// literals (for example player.op / player.deop); all of them are checked.
func auditSpans(cell string) []string {
	matches := auditSpan.FindAllStringSubmatch(cell, -1)
	spans := make([]string, 0, len(matches))
	for _, match := range matches {
		if span := strings.TrimSpace(match[1]); span != "" {
			spans = append(spans, span)
		}
	}
	return spans
}

func splitAuditReference(ref string) (string, string) {
	ref = strings.TrimSpace(ref)
	if idx := strings.LastIndexByte(ref, ':'); idx >= 0 {
		return ref[:idx], ref[idx+1:]
	}
	return ref, ""
}

func checkAuditPathSymbol(root, ref string) string {
	path, symbol := splitAuditReference(ref)
	if path == "" {
		return fmt.Sprintf("reference %q has no path", ref)
	}
	if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(path))); err != nil {
		return fmt.Sprintf("path %q does not exist", path)
	}
	if symbol == "" {
		return ""
	}
	if !goDeclarationExists(root, path, symbol) {
		return fmt.Sprintf("symbol %q is not declared in %s", symbol, path)
	}
	return ""
}

func checkAuditEvent(root, literal string) string {
	path := eventSourcePath(literal)
	filename := filepath.Join(root, filepath.FromSlash(path))
	body, err := os.ReadFile(filename)
	if err != nil {
		return fmt.Sprintf("event source %q does not exist", path)
	}
	for _, decl := range constStringDeclarations(filename, body) {
		if decl.Value == literal {
			return ""
		}
	}
	return fmt.Sprintf("event %q not declared in %s", literal, path)
}

func checkAuditTest(root, ref string) string {
	path, testName := splitAuditReference(ref)
	if path == "" || testName == "" {
		return fmt.Sprintf("reference %q must be a _test.go path plus test name", ref)
	}
	if !strings.HasSuffix(path, "_test.go") {
		return fmt.Sprintf("covering test path %q is not a _test.go file", path)
	}
	body, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(path)))
	if err != nil {
		return fmt.Sprintf("test file %q does not exist", path)
	}
	if !strings.Contains(string(body), "func "+testName+"(") {
		return fmt.Sprintf("test %q not found in %s", testName, path)
	}
	return ""
}

// checkAuditTestAsserts requires the cited test function to read an activity
// row and feed the result into an assertion. Naming a query, calling one and
// discarding it, or asserting an unrelated row is not audit coverage. Added
// rows must also name the row's event.
func checkAuditTestAsserts(root, ref string, events []string, requireEvent bool) string {
	path, testName := splitAuditReference(ref)
	body, fn, ok := goFunction(root, path, testName)
	if !ok {
		return fmt.Sprintf("test %q not found in %s", testName, path)
	}
	if requireEvent {
		for _, literal := range events {
			if !containsAny(body, eventTokens(root, literal)) {
				return fmt.Sprintf("test %q does not assert event %q", testName, literal)
			}
		}
	}
	if !goFunctionAssertsAuditRow(fn) {
		return fmt.Sprintf("test %q does not assert an activity row", testName)
	}
	return ""
}

// checkAuditWriteContainsEvents requires the cited write function to reference
// every event it claims to record. A symbol that exists but records a
// different event is not a valid audit location for this row.
func checkAuditWriteContainsEvents(root, ref string, events []string) string {
	path, symbol := splitAuditReference(ref)
	if path == "" || symbol == "" {
		return fmt.Sprintf("reference %q must be a path plus write symbol", ref)
	}
	body, _, ok := goFunction(root, path, symbol)
	if !ok {
		return fmt.Sprintf("symbol %q not found in %s", symbol, path)
	}
	for _, literal := range events {
		if !containsAny(body, eventTokens(root, literal)) {
			return fmt.Sprintf("write site %s does not reference event %q", ref, literal)
		}
	}
	return ""
}

// goDeclarationExists reports whether path declares name as a function, method,
// const, var or type. A comment or a call site that merely mentions the name is
// not a declaration.
func goDeclarationExists(root, path, name string) bool {
	file, _, _, ok := parseGoFile(root, path)
	if !ok {
		return false
	}
	for _, decl := range file.Decls {
		switch node := decl.(type) {
		case *ast.FuncDecl:
			if node.Name != nil && node.Name.Name == name {
				return true
			}
		case *ast.GenDecl:
			for _, spec := range node.Specs {
				switch item := spec.(type) {
				case *ast.TypeSpec:
					if item.Name != nil && item.Name.Name == name {
						return true
					}
				case *ast.ValueSpec:
					for _, ident := range item.Names {
						if ident.Name == name {
							return true
						}
					}
				}
			}
		}
	}
	return false
}

// parseGoFile parses a repository file and keeps its source bytes so callers
// can slice exact declarations without a second read.
func parseGoFile(root, path string) (*ast.File, *token.FileSet, []byte, bool) {
	filename := filepath.Join(root, filepath.FromSlash(path))
	src, err := os.ReadFile(filename)
	if err != nil {
		return nil, nil, nil, false
	}
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, filename, src, 0)
	if err != nil {
		return nil, nil, nil, false
	}
	return file, fset, src, true
}

// goFunction returns the exact source of the named function or method together
// with its AST node. Braces in strings and comments cannot confuse the
// boundary because the parser supplies it.
func goFunction(root, path, name string) (string, *ast.FuncDecl, bool) {
	fn, fset, src, ok := goFunctionDecl(root, path, name)
	if !ok {
		return "", nil, false
	}
	start := fset.Position(fn.Pos()).Offset
	end := fset.Position(fn.End()).Offset
	if start < 0 || end > len(src) || start >= end {
		return "", nil, false
	}
	return string(src[start:end]), fn, true
}

func goFunctionDecl(root, path, name string) (*ast.FuncDecl, *token.FileSet, []byte, bool) {
	file, fset, src, ok := parseGoFile(root, path)
	if !ok {
		return nil, nil, nil, false
	}
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Name == nil || fn.Name.Name != name {
			continue
		}
		return fn, fset, src, true
	}
	return nil, nil, nil, false
}

// goFunctionAssertsAuditRow reports whether the function reads an activity row
// and uses the result in an assertion. Recognised assertion helpers assert on
// their own; every other query must feed an assertion that reads the rows, such
// as an `if`/`switch` condition, a range loop over the rows, or a test assertion
// argument. Merely running a query inside an assertion's argument is not enough:
// `assert.NoError(t, query.Find(&rows).Error)` only checks the error.
func goFunctionAssertsAuditRow(fn *ast.FuncDecl) bool {
	if fn == nil || fn.Body == nil {
		return false
	}

	activityVars := map[string]bool{}
	rowContainers := map[string]bool{}
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		spec, ok := n.(*ast.ValueSpec)
		if !ok || spec.Type == nil {
			return true
		}
		for _, name := range spec.Names {
			if exprMentions(spec.Type, "ActivityLog") {
				activityVars[name.Name] = true
				rowContainers[name.Name] = true
			}
		}
		return true
	})
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.ValueSpec:
			if len(node.Values) == 1 && isAuditQueryExpr(node.Values[0], activityVars) {
				for _, name := range node.Names {
					rowContainers[name.Name] = true
				}
			}
		case *ast.AssignStmt:
			if len(node.Rhs) == 1 && isAuditQueryExpr(node.Rhs[0], activityVars) {
				for _, lhs := range node.Lhs {
					if ident, ok := lhs.(*ast.Ident); ok {
						rowContainers[ident.Name] = true
					}
				}
			}
		}
		return true
	})

	assertVars := map[string]bool{}
	nonEmptyVars := map[string]bool{}
	nonEmptyCalls := map[ast.Node]bool{}
	nonEmptyQueryNames := map[string]bool{}
	var assertionRanges [][2]token.Pos
	var ignoredRanges [][2]token.Pos
	conditionalDepth := map[*ast.IfStmt]int{}
	var controlStack []bool
	controlDepth := 0

	ast.Inspect(fn.Body, func(n ast.Node) bool {
		if n == nil {
			if controlStack[len(controlStack)-1] {
				controlDepth--
			}
			controlStack = controlStack[:len(controlStack)-1]
			return true
		}
		control := false
		switch n.(type) {
		case *ast.IfStmt, *ast.SwitchStmt, *ast.TypeSwitchStmt, *ast.SelectStmt,
			*ast.ForStmt, *ast.RangeStmt, *ast.CaseClause, *ast.CommClause:
			control = true
		}
		if stmt, ok := n.(*ast.IfStmt); ok {
			conditionalDepth[stmt] = controlDepth
		}
		controlStack = append(controlStack, control)
		if control {
			controlDepth++
		}
		if withinAny(n, ignoredRanges) {
			return true
		}
		switch node := n.(type) {
		case *ast.IfStmt:
			switch presenceGuardKind(node.Cond) {
			case emptyPresenceGuard:
				// `if rows == nil` or `if len(rows) == 0` proves only that
				// the result is non-empty/non-nil, not that a row was read.
				// Treat it as a bound, and only when it is unconditional and
				// its body actually fails the test; a skip-only body bounds
				// nothing and a nested guard may never run.
				ignoredRanges = append(ignoredRanges, [2]token.Pos{node.Body.Pos(), node.Body.End()})
				if conditionalDepth[node] == 0 && guardBodyAsserts(node.Body.List, node.Cond, activityVars) {
					collectAssertionNodeIdentifiers(node.Cond, activityVars, nonEmptyVars)
					collectNonEmptyQueryCalls(node.Cond, activityVars, nonEmptyCalls, nonEmptyQueryNames)
				}
				return true
			case presentPresenceGuard:
				// `if rows != nil` or `if len(rows) > 0` is true when the
				// rows are present. Its body runs on the non-empty case, so
				// a failure there does not show the empty case was rejected;
				// it reads no row value either. It is neither a bound nor
				// content evidence.
				ignoredRanges = append(ignoredRanges, [2]token.Pos{node.Body.Pos(), node.Body.End()})
				return true
			}
			if isCompoundPresenceCondition(node.Cond) && rowPresenceOnly(node.Cond, rowContainers, activityVars) {
				// Compound (`rows == nil || len(rows) == 0`) and helper
				// (`isEmpty(rows)`) conditions only test presence. They
				// neither bound a range nor read a row, so their bodies are
				// not evidence either.
				ignoredRanges = append(ignoredRanges, [2]token.Pos{node.Body.Pos(), node.Body.End()})
				return true
			}
			// A body that only asserts an unrelated value is not evidence:
			// `if rows == nil { assert.NoError(t, err) }` says nothing about
			// the rows. A skip-only body is likewise not evidence.
			if !guardBodyAsserts(node.Body.List, node.Cond, activityVars) {
				return true
			}
			assertionRanges = append(assertionRanges, [2]token.Pos{node.Cond.Pos(), node.Cond.End()})
			collectAssertionIdentifiers(node.Cond, activityVars, assertVars)
		case *ast.SwitchStmt:
			if !switchCasesAssert(node.Body) {
				break
			}
			if node.Tag != nil {
				assertionRanges = append(assertionRanges, [2]token.Pos{node.Tag.Pos(), node.Tag.End()})
				collectAssertionIdentifiers(node.Tag, activityVars, assertVars)
				break
			}
			// A tagless switch's case expressions are conditions.
			for _, item := range node.Body.List {
				clause, ok := item.(*ast.CaseClause)
				if !ok || !statementsAssert(clause.Body) {
					continue
				}
				for _, expr := range clause.List {
					assertionRanges = append(assertionRanges, [2]token.Pos{expr.Pos(), expr.End()})
					collectAssertionIdentifiers(expr, activityVars, assertVars)
				}
			}
		case *ast.TypeSwitchStmt:
			if !switchCasesAssert(node.Body) {
				break
			}
			collectAssertionNodeIdentifiers(node.Assign, activityVars, assertVars)
		case *ast.CallExpr:
			if isNonEmptyAssertionCall(node) {
				// NotEmpty/NotNil prove presence, not row content. They can
				// bound a range loop but are not assertion evidence alone.
				for _, arg := range node.Args {
					collectAssertionNodeIdentifiers(arg, activityVars, nonEmptyVars)
				}
				collectNonEmptyQueryCalls(node, activityVars, nonEmptyCalls, nonEmptyQueryNames)
				break
			}
			if isTestAssertionCall(node) {
				assertionRanges = append(assertionRanges, [2]token.Pos{node.Pos(), node.End()})
				for _, arg := range node.Args {
					collectAssertionIdentifiers(arg, activityVars, assertVars)
				}
			}
		}
		return true
	})

	// Map the value expression of each assignment to the names it is bound to,
	// so a query result can be traced to the variable an assertion reads. A
	// range loop over a query binds its value variable to the row.
	assigned := map[ast.Node][]string{}
	direct := map[ast.Node]map[string]bool{}
	markDirect := func(node ast.Node, name string) {
		if direct[node] == nil {
			direct[node] = map[string]bool{}
		}
		direct[node][name] = true
	}
	bare := map[ast.Node]bool{}
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.AssignStmt:
			if len(node.Rhs) == 1 {
				for _, lhs := range node.Lhs {
					if ident, ok := lhs.(*ast.Ident); ok {
						assigned[node.Rhs[0]] = append(assigned[node.Rhs[0]], ident.Name)
						markDirect(node.Rhs[0], ident.Name)
					}
				}
			}
		case *ast.ValueSpec:
			if len(node.Values) == 1 {
				for _, name := range node.Names {
					assigned[node.Values[0]] = append(assigned[node.Values[0]], name.Name)
					markDirect(node.Values[0], name.Name)
				}
			}
		case *ast.RangeStmt:
			call, ok := node.X.(*ast.CallExpr)
			if !ok || !isAuditQueryCall(call, activityVars) {
				break
			}
			if ident, ok := node.Value.(*ast.Ident); ok {
				assigned[call] = append(assigned[call], ident.Name)
			}
		case *ast.ExprStmt:
			if call, ok := node.X.(*ast.CallExpr); ok {
				bare[call] = true
			}
		}
		return true
	})

	// A range over a variable bound to an audit query also binds the loop value
	// to the row, so `rows := adminAuditRows(t); for _, r := range rows { ... }`
	// can assert through r.
	for changed := true; changed; {
		changed = false
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			rng, ok := n.(*ast.RangeStmt)
			if !ok {
				return true
			}
			columns, ok := rng.X.(*ast.Ident)
			if !ok {
				return true
			}
			value, ok := rng.Value.(*ast.Ident)
			if !ok {
				return true
			}
			for node, dests := range assigned {
				call, ok := node.(*ast.CallExpr)
				if !ok || !isAuditQueryCall(call, activityVars) {
					continue
				}
				if containsName(dests, columns.Name) && !containsName(dests, value.Name) {
					assigned[node] = append(dests, value.Name)
					changed = true
				}
			}
			return true
		})
	}

	// A range loop that asserts the loop value proves something about the rows
	// only when it cannot pass on an empty result. Record which loop variables
	// come from audit rows and whether the same function asserts that those
	// rows are non-empty/non-nil.
	queryNames := map[string]bool{}
	for node, dests := range assigned {
		call, ok := node.(*ast.CallExpr)
		if !ok || !isAuditQueryCall(call, activityVars) {
			continue
		}
		for _, name := range dests {
			queryNames[name] = true
		}
	}
	rangeNames := map[string]bool{}
	rangeBounded := map[string]bool{}
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		rng, ok := n.(*ast.RangeStmt)
		if !ok {
			return true
		}
		value, ok := rng.Value.(*ast.Ident)
		if !ok || value.Name == "_" {
			return true
		}
		bounded := false
		switch x := rng.X.(type) {
		case *ast.Ident:
			if !queryNames[x.Name] {
				return true
			}
			bounded = nonEmptyVars[x.Name]
		case *ast.CallExpr:
			if !isAuditQueryCall(x, activityVars) {
				return true
			}
			bounded = nonEmptyCalls[x] || nonEmptyQueryNames[auditQueryCallName(x)]
			for _, dest := range assigned[x] {
				if nonEmptyVars[dest] {
					bounded = true
				}
			}
		default:
			return true
		}
		rangeNames[value.Name] = true
		if bounded {
			rangeBounded[value.Name] = true
		}
		return true
	})

	found, content, rangeOK := false, false, false
	assertedName := func(name string) bool {
		return name != "" && name != "_" && name != "err" && assertVars[name]
	}
	mark := func(node ast.Node, names []string, directNames map[string]bool) {
		for _, name := range names {
			if !assertedName(name) {
				continue
			}
			if directNames[name] || direct[node][name] || !rangeNames[name] {
				content = true
				continue
			}
			if rangeBounded[name] {
				rangeOK = true
			}
		}
	}
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		if withinAny(n, ignoredRanges) {
			return false
		}
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		switch {
		case isAuditAssertionHelper(call):
			found = true
			if bare[call] {
				content = true
			}
			for _, name := range assigned[call] {
				if assertedName(name) {
					content = true
				}
			}
		case isAuditQueryHelper(call):
			found = true
			// A query helper returns rows or a count, so passing it directly
			// to an assertion is evidence.
			if withinAssertion(call, assertionRanges) {
				content = true
			}
			mark(call, assigned[call], nil)
		default:
			dests, activity := inlineAuditQuery(call, activityVars)
			if !activity {
				return true
			}
			found = true
			// An inline GORM query returns a DB handle and fills its
			// destination. Only an assertion that reads that destination is
			// evidence; being an argument of assert.NoError is not.
			directNames := map[string]bool{}
			for _, name := range dests {
				directNames[name] = true
				if assertedName(name) {
					content = true
				}
			}
			mark(call, assigned[call], directNames)
		}
		return true
	})
	return found && (content || rangeOK)
}

// isAuditQueryCall reports whether a call reads activity rows, either through a
// recognised helper or an inline GORM-style chain.
func isAuditQueryCall(call *ast.CallExpr, activityVars map[string]bool) bool {
	if isAuditQueryHelper(call) {
		return true
	}
	_, activity := inlineAuditQuery(call, activityVars)
	return activity
}

// statementsAssert reports whether any statement can fail the test. A body
// containing only skips (or no statements) is not assertion evidence.
func statementsAssert(stmts []ast.Stmt) bool {
	found := false
	for _, stmt := range stmts {
		ast.Inspect(stmt, func(n ast.Node) bool {
			if found {
				return false
			}
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			if isTestAssertionCall(call) || isAuditAssertionHelper(call) {
				found = true
				return false
			}
			return true
		})
	}
	return found
}

// switchCasesAssert reports whether any case body can fail the test.
func switchCasesAssert(body *ast.BlockStmt) bool {
	if body == nil {
		return false
	}
	for _, item := range body.List {
		clause, ok := item.(*ast.CaseClause)
		if ok && statementsAssert(clause.Body) {
			return true
		}
	}
	return false
}

// presenceGuard classifies an `if` condition that tests whether collected
// activity rows are absent or present. Only a guard whose body runs when the
// rows are absent can prove that a range loop cannot pass on an empty result.
type presenceGuard int

const (
	notPresenceGuard presenceGuard = iota
	emptyPresenceGuard
	presentPresenceGuard
)

// presenceGuardKind reports how expr tests the presence of a collected value.
// `x == nil`, `len(x) == 0`, `len(x) < 1` and `len(x) <= 0` are true when the
// value is empty; their inverted forms are true when it is present. Exact
// counts such as `len(rows) == 2` stay content assertions.
func presenceGuardKind(expr ast.Expr) presenceGuard {
	for {
		paren, ok := expr.(*ast.ParenExpr)
		if !ok {
			break
		}
		expr = paren.X
	}
	bin, ok := expr.(*ast.BinaryExpr)
	if !ok {
		return notPresenceGuard
	}
	if bin.Op == token.EQL || bin.Op == token.NEQ {
		if (isNilExpr(bin.X) && isNamedIdent(bin.Y)) || (isNilExpr(bin.Y) && isNamedIdent(bin.X)) {
			if bin.Op == token.EQL {
				return emptyPresenceGuard
			}
			return presentPresenceGuard
		}
	}
	if _, ok := lenArgument(bin.X); ok {
		return countGuardKind(bin.Op, bin.Y)
	}
	if _, ok := lenArgument(bin.Y); ok {
		return countGuardKind(flipComparison(bin.Op), bin.X)
	}
	return notPresenceGuard
}

// isNilExpr reports whether expr is the nil identifier.
func isNilExpr(expr ast.Expr) bool {
	ident, ok := expr.(*ast.Ident)
	return ok && ident.Name == "nil"
}

// isNamedIdent reports whether expr is a plain identifier other than nil.
func isNamedIdent(expr ast.Expr) bool {
	ident, ok := expr.(*ast.Ident)
	return ok && ident.Name != "" && ident.Name != "_" && ident.Name != "nil"
}

// lenArgument returns the argument of a len(x) call.
func lenArgument(expr ast.Expr) (ast.Expr, bool) {
	call, ok := expr.(*ast.CallExpr)
	if !ok || len(call.Args) != 1 {
		return nil, false
	}
	fn, ok := call.Fun.(*ast.Ident)
	if !ok || fn.Name != "len" {
		return nil, false
	}
	return call.Args[0], true
}

// countGuardKind classifies `len(x) op value`. Only a zero/one bound is a
// presence guard; an exact count such as `len(rows) != 1` reads content.
func countGuardKind(op token.Token, expr ast.Expr) presenceGuard {
	lit, ok := expr.(*ast.BasicLit)
	if !ok || lit.Kind != token.INT {
		return notPresenceGuard
	}
	value, err := strconv.Atoi(lit.Value)
	if err != nil {
		return notPresenceGuard
	}
	switch {
	case (op == token.EQL || op == token.LEQ) && value == 0:
		return emptyPresenceGuard
	case op == token.LSS && value == 1:
		return emptyPresenceGuard
	case (op == token.NEQ || op == token.GTR) && value == 0:
		return presentPresenceGuard
	case op == token.GEQ && value == 1:
		return presentPresenceGuard
	}
	return notPresenceGuard
}

// presenceLenComparison reports whether a len comparison is a presence check
// rather than an exact-count assertion.
func presenceLenComparison(op token.Token, expr ast.Expr) bool {
	return countGuardKind(op, expr) != notPresenceGuard
}

// isCompoundPresenceCondition reports whether expr is a compound (&&/||) or
// helper-call condition, as opposed to a single nil or len check that
// presenceGuardKind classifies directly.
func isCompoundPresenceCondition(expr ast.Expr) bool {
	switch node := expr.(type) {
	case *ast.BinaryExpr:
		return node.Op == token.LAND || node.Op == token.LOR
	case *ast.UnaryExpr:
		return node.Op == token.NOT && isCompoundPresenceCondition(node.X)
	case *ast.ParenExpr:
		return isCompoundPresenceCondition(node.X)
	case *ast.CallExpr:
		return true
	}
	return false
}

// rowPresenceOnly reports whether expr only checks whether activity rows are
// present. Indexing a row (`rows[0]`), dereferencing a row pointer, or
// asserting an exact count (`len(rows) != 1`) reads content instead.
func rowPresenceOnly(expr ast.Expr, rowContainers, activityVars map[string]bool) bool {
	mentioned, content := false, false
	ast.Inspect(expr, func(n ast.Node) bool {
		if content {
			return false
		}
		switch node := n.(type) {
		case *ast.Ident:
			if rowContainers[node.Name] {
				mentioned = true
			}
		case *ast.CallExpr:
			if isAuditQueryCall(node, activityVars) {
				mentioned = true
			}
		case *ast.IndexExpr:
			if mentionsRows(node.X, rowContainers, activityVars) {
				content = true
			}
		case *ast.StarExpr:
			if mentionsRows(node.X, rowContainers, activityVars) {
				content = true
			}
		case *ast.BinaryExpr:
			if arg, ok := lenArgument(node.X); ok && mentionsRows(arg, rowContainers, activityVars) &&
				!presenceLenComparison(node.Op, node.Y) {
				content = true
			}
			if arg, ok := lenArgument(node.Y); ok && mentionsRows(arg, rowContainers, activityVars) &&
				!presenceLenComparison(flipComparison(node.Op), node.X) {
				content = true
			}
		}
		return !content
	})
	return mentioned && !content
}

// mentionsRows reports whether expr names an activity-row container, either
// directly or through an audit query call.
func mentionsRows(expr ast.Expr, rowContainers, activityVars map[string]bool) bool {
	mentioned := false
	ast.Inspect(expr, func(n ast.Node) bool {
		if mentioned {
			return false
		}
		switch node := n.(type) {
		case *ast.Ident:
			mentioned = rowContainers[node.Name]
		case *ast.CallExpr:
			mentioned = isAuditQueryCall(node, activityVars)
		}
		return !mentioned
	})
	return mentioned
}

// isAuditQueryExpr reports whether expr is an audit query call.
func isAuditQueryExpr(expr ast.Expr, activityVars map[string]bool) bool {
	call, ok := expr.(*ast.CallExpr)
	return ok && isAuditQueryCall(call, activityVars)
}

// flipComparison swaps the sides of a comparison.
func flipComparison(op token.Token) token.Token {
	switch op {
	case token.LSS:
		return token.GTR
	case token.GTR:
		return token.LSS
	case token.LEQ:
		return token.GEQ
	case token.GEQ:
		return token.LEQ
	}
	return op
}

// guardBodyAsserts reports whether an `if` body fails the test for a reason tied
// to the condition. An unconditional failure (t.Fatal and friends) counts; a
// require/assert helper must read one of the condition's identifiers. A body
// that only asserts an unrelated value, such as
// `if rows == nil { assert.NoError(t, err) }`, is not evidence.
func guardBodyAsserts(stmts []ast.Stmt, cond ast.Expr, activityVars map[string]bool) bool {
	condIdents := map[string]bool{}
	collectAssertionNodeIdentifiers(cond, activityVars, condIdents)
	found := false
	for _, stmt := range stmts {
		ast.Inspect(stmt, func(n ast.Node) bool {
			if found {
				return false
			}
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			if isUnconditionalFailureCall(call) || isAuditAssertionHelper(call) {
				found = true
				return false
			}
			if isTestAssertionCall(call) && callArgumentsMention(call, condIdents) {
				found = true
				return false
			}
			return true
		})
	}
	return found
}

// isUnconditionalFailureCall reports a test-handle call that fails the test
// regardless of its arguments. Calls on the assertion library are excluded:
// `assert.Error(t, err)` can pass and `fmt.Errorf(...)` only builds an error,
// so neither is tied to the guard's condition.
func isUnconditionalFailureCall(call *ast.CallExpr) bool {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel == nil {
		return false
	}
	recv, ok := sel.X.(*ast.Ident)
	if !ok {
		return false
	}
	switch recv.Name {
	case "t":
		switch sel.Sel.Name {
		case "Fatal", "Fatalf", "FailNow", "Fail", "Error", "Errorf":
			return true
		}
	case "require":
		switch sel.Sel.Name {
		case "Fail", "Failf", "FailNow", "FailNowf":
			return true
		}
	}
	return false
}

// callArgumentsMention reports whether a call argument reads one of names.
func callArgumentsMention(call *ast.CallExpr, names map[string]bool) bool {
	for _, arg := range call.Args {
		found := false
		ast.Inspect(arg, func(n ast.Node) bool {
			if found {
				return false
			}
			if ident, ok := n.(*ast.Ident); ok && names[ident.Name] {
				found = true
				return false
			}
			return true
		})
		if found {
			return true
		}
	}
	return false
}

// isNonEmptyAssertionCall reports a NotEmpty/NotNil assertion, which proves
// presence rather than row content.
func isNonEmptyAssertionCall(call *ast.CallExpr) bool {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel == nil {
		return false
	}
	id, ok := sel.X.(*ast.Ident)
	if !ok || (id.Name != "require" && id.Name != "assert") {
		return false
	}
	switch sel.Sel.Name {
	case "NotEmpty", "NotNil":
		return true
	}
	return false
}

// collectNonEmptyQueryCalls records audit query calls used in a presence check,
// so a direct range over the same helper can be bounded.
func collectNonEmptyQueryCalls(expr ast.Expr, activityVars map[string]bool, calls map[ast.Node]bool, names map[string]bool) {
	ast.Inspect(expr, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || !isAuditQueryCall(call, activityVars) {
			return true
		}
		calls[call] = true
		if name := auditQueryCallName(call); name != "" {
			names[name] = true
		}
		return true
	})
}

// auditQueryCallName names the callee of an audit query call.
func auditQueryCallName(call *ast.CallExpr) string {
	switch fn := call.Fun.(type) {
	case *ast.Ident:
		return fn.Name
	case *ast.SelectorExpr:
		if fn.Sel != nil {
			return fn.Sel.Name
		}
	}
	return ""
}

// containsName reports whether names includes want.
func containsName(names []string, want string) bool {
	for _, name := range names {
		if name == want {
			return true
		}
	}
	return false
}

// isAuditAssertionHelper reports a helper whose call asserts an activity row by
// itself.
func isAuditAssertionHelper(call *ast.CallExpr) bool {
	switch fn := call.Fun.(type) {
	case *ast.Ident:
		return auditAssertionHelpers[fn.Name]
	}
	return false
}

// isAuditQueryHelper reports a helper that returns activity rows or a count.
func isAuditQueryHelper(call *ast.CallExpr) bool {
	switch fn := call.Fun.(type) {
	case *ast.Ident:
		return auditQueryHelpers[fn.Name]
	case *ast.SelectorExpr:
		if fn.Sel == nil {
			return false
		}
		switch fn.Sel.Name {
		case "List":
			id, ok := fn.X.(*ast.Ident)
			return ok && id.Name == "activity"
		case "ListActivityLogs":
			return true
		case "all":
			recv, ok := fn.X.(*ast.SelectorExpr)
			return ok && recv.Sel != nil && recv.Sel.Name == "auditor"
		}
	}
	return false
}

// inlineAuditQuery reports the destination variables of a GORM-style activity
// query written directly in the test, and whether the chain is about activity
// rows. A query of some other table is not audit evidence.
func inlineAuditQuery(call *ast.CallExpr, activityVars map[string]bool) ([]string, bool) {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel == nil || !auditQueryTerminals[sel.Sel.Name] {
		return nil, false
	}
	var dests []string
	for _, arg := range call.Args {
		if name := destinationName(arg); name != "" {
			dests = append(dests, name)
		}
	}
	activity := exprMentions(call, "ActivityLog")
	for _, dest := range dests {
		if activityVars[dest] {
			activity = true
		}
	}
	return dests, activity
}

// destinationName returns the identifier a query fills, either `x` or `&x`.
func destinationName(expr ast.Expr) string {
	switch node := expr.(type) {
	case *ast.Ident:
		return node.Name
	case *ast.UnaryExpr:
		if node.Op == token.AND {
			if ident, ok := node.X.(*ast.Ident); ok {
				return ident.Name
			}
		}
	}
	return ""
}

// withinAssertion reports whether node sits inside an assertion context such as
// an `if` condition or the arguments of a test assertion call.
func withinAssertion(node ast.Node, ranges [][2]token.Pos) bool {
	return withinAny(node, ranges)
}

// withinAny reports whether node sits inside one of the source spans.
func withinAny(node ast.Node, ranges [][2]token.Pos) bool {
	if node == nil {
		return false
	}
	for _, span := range ranges {
		if node.Pos() >= span[0] && node.End() <= span[1] {
			return true
		}
	}
	return false
}

// isTestAssertionCall reports a call that fails the test or belongs to a
// require/assert helper family.
func isTestAssertionCall(call *ast.CallExpr) bool {
	switch fn := call.Fun.(type) {
	case *ast.Ident:
		return isAssertionName(fn.Name)
	case *ast.SelectorExpr:
		if fn.Sel == nil {
			return false
		}
		if isAssertionName(fn.Sel.Name) {
			return true
		}
		if id, ok := fn.X.(*ast.Ident); ok && (id.Name == "require" || id.Name == "assert") {
			return true
		}
	}
	return false
}

func isAssertionName(name string) bool {
	switch name {
	case "Fatal", "Fatalf", "Error", "Errorf", "Fail", "FailNow":
		return true
	}
	return strings.HasPrefix(name, "require") || strings.HasPrefix(name, "assert")
}

// collectAssertionIdentifiers records every identifier the assertion reads from
// expr. Identifiers inside an audit query call are excluded: the destination
// passed to Find(&rows) is query input, not proof that an assertion read rows.
func collectAssertionIdentifiers(expr ast.Expr, activityVars, into map[string]bool) {
	if expr == nil {
		return
	}
	collectAssertionNodeIdentifiers(expr, activityVars, into)
}

func collectAssertionNodeIdentifiers(node ast.Node, activityVars, into map[string]bool) {
	if node == nil {
		return
	}
	ast.Inspect(node, func(n ast.Node) bool {
		if call, ok := n.(*ast.CallExpr); ok && isAuditQueryCall(call, activityVars) {
			return false
		}
		if ident, ok := n.(*ast.Ident); ok {
			into[ident.Name] = true
		}
		return true
	})
}

// exprMentions reports whether expr names the given identifier.
func exprMentions(expr ast.Expr, name string) bool {
	found := false
	ast.Inspect(expr, func(n ast.Node) bool {
		if found {
			return false
		}
		switch node := n.(type) {
		case *ast.Ident:
			found = node.Name == name
		case *ast.SelectorExpr:
			found = node.Sel != nil && node.Sel.Name == name
		}
		return !found
	})
	return found
}

// eventDeclaration is one string constant declared by an event source.
type eventDeclaration struct {
	Name  string
	Value string
}

// eventSourcePath is the file that declares an event literal's constant.
func eventSourcePath(literal string) string {
	if strings.HasPrefix(literal, "world_view.") {
		return "internal/worldview/service.go"
	}
	return "internal/activity/activity.go"
}

// constStringDeclarations parses const declarations and returns their string
// values. A quoted literal in a comment or a non-const expression is not a
// declaration.
func constStringDeclarations(filename string, src []byte) []eventDeclaration {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, filename, src, 0)
	if err != nil {
		return nil
	}
	var decls []eventDeclaration
	for _, decl := range file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.CONST {
			continue
		}
		var inherited []ast.Expr
		for _, spec := range gen.Specs {
			value, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			values := value.Values
			if len(values) == 0 {
				// An empty const spec repeats the previous non-empty
				// expression list. Only inherit when the arity matches so
				// malformed or ambiguous declarations are skipped.
				if len(inherited) != len(value.Names) {
					continue
				}
				values = inherited
			} else {
				inherited = values
			}
			for i, name := range value.Names {
				if i >= len(values) {
					continue
				}
				lit, ok := values[i].(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					continue
				}
				decoded, err := strconv.Unquote(lit.Value)
				if err != nil {
					continue
				}
				decls = append(decls, eventDeclaration{Name: name.Name, Value: decoded})
			}
		}
	}
	return decls
}

// eventTokens returns the quoted literal plus any declared constant name for an
// event. Source normally uses the constant (activity.EventNodeCreate), while
// fixture tests may use the literal string.
func eventTokens(root, literal string) []string {
	tokens := []string{`"` + literal + `"`}
	path := eventSourcePath(literal)
	filename := filepath.Join(root, filepath.FromSlash(path))
	body, err := os.ReadFile(filename)
	if err != nil {
		return tokens
	}
	for _, decl := range constStringDeclarations(filename, body) {
		if decl.Value == literal {
			tokens = append(tokens, decl.Name)
		}
	}
	return tokens
}

func containsAny(body string, tokens []string) bool {
	for _, token := range tokens {
		if token != "" && strings.Contains(body, token) {
			return true
		}
	}
	return false
}
