// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package operation

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/athNdev/carbon-panel/internal/db"
)

func op(phase string) *db.ServerOperation {
	return &db.ServerOperation{
		ID:        "op-1",
		ServerID:  "srv-1",
		Kind:      "backup",
		Phase:     phase,
		CreatedAt: time.Date(2026, 11, 4, 10, 0, 0, 0, time.UTC),
		UpdatedAt: time.Date(2026, 11, 4, 10, 1, 0, 0, time.UTC),
	}
}

// atRow is the instant just after the fixture row was last advanced, so the
// table below exercises the "still in flight" branch deliberately.
var atRow = time.Date(2026, 11, 4, 10, 1, 30, 0, time.UTC)

func TestDescribeSeparatesTheOutcomes(t *testing.T) {
	cases := []struct {
		phase  string
		state  Outcome
		action NextAction
	}{
		{db.ServerOperationComplete, OutcomeSuccess, ActionNone},
		{db.ServerOperationFailed, OutcomeFailed, ActionRetryNewRequestID},
		{db.ServerOperationRecovered, OutcomeUnknown, ActionNone},
		{db.ServerOperationExecuting, OutcomeRunning, ActionWait},
		{db.ServerOperationPrepared, OutcomeUnknown, ActionWait},
		{"something-new", OutcomeUnknown, ActionContactOperator},
	}
	for _, tc := range cases {
		t.Run(tc.phase, func(t *testing.T) {
			view := DescribeAt(op(tc.phase), atRow)
			if view.Outcome != tc.state {
				t.Errorf("outcome = %s, want %s", view.Outcome, tc.state)
			}
			if view.NextAction != tc.action {
				t.Errorf("next action = %s, want %s", view.NextAction, tc.action)
			}
			if view.Reason == "" {
				t.Error("reason is empty; every outcome must explain itself")
			}
		})
	}
}

func TestAStaleExecutingOperationBecomesUnknownWithAnEscapeHatch(t *testing.T) {
	o := op(db.ServerOperationExecuting)
	view := DescribeAt(o, o.UpdatedAt.Add(ExecutionStaleAfter+time.Second))

	if view.Outcome != OutcomeUnknown {
		t.Fatalf("outcome = %s, want unknown once the attempt stops reporting", view.Outcome)
	}
	if view.NextAction != ActionResolve {
		t.Fatalf("next action = %s, want resolve_operation", view.NextAction)
	}
	if view.HoldsLock != (o.ActiveServer != nil) {
		t.Errorf("holds lock = %v, want %v", view.HoldsLock, o.ActiveServer != nil)
	}
}

func TestAnExecutingOperationInsideTheWindowIsRunning(t *testing.T) {
	o := op(db.ServerOperationExecuting)
	view := DescribeAt(o, o.UpdatedAt.Add(ExecutionStaleAfter))

	if view.Outcome != OutcomeRunning {
		t.Fatalf("outcome = %s, want running at the edge of the window", view.Outcome)
	}
	if view.NextAction != ActionWait {
		t.Fatalf("next action = %s, want wait", view.NextAction)
	}
}

func TestActiveRestoreOffersResolutionOnlyAfterStartupMarksInterruption(t *testing.T) {
	o := op(db.ServerOperationExecuting)
	o.Kind = "restore"
	o.ActiveServer = &o.ServerID
	stale := o.UpdatedAt.Add(ExecutionStaleAfter + time.Second)

	for _, tc := range []struct {
		name   string
		now    time.Time
		note   string
		action NextAction
	}{
		{"in progress", o.UpdatedAt, "", ActionWait},
		{"stale without startup observation", stale, "", ActionContactOperator},
		{"uncertain without startup observation", o.UpdatedAt, UncertainOutcomeMarker, ActionContactOperator},
		{"retained by startup", o.UpdatedAt, db.RestoreInterruptedNote + " container stopped", ActionResolve},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o.LastError = tc.note
			if view := DescribeAt(o, tc.now); view.NextAction != tc.action {
				t.Errorf("next action = %s, want %s", view.NextAction, tc.action)
			}
		})
	}
}

func TestAFutureTimestampIsNotMistakenForAnAbandonedOperation(t *testing.T) {
	// A clock that jumped backwards must not turn a live mutation into an
	// orphaned one: acting on "resolve" while the panel is mid-call is the
	// dangerous direction.
	o := op(db.ServerOperationExecuting)
	view := DescribeAt(o, o.UpdatedAt.Add(-time.Hour))

	if view.Outcome != OutcomeRunning {
		t.Fatalf("outcome = %s, want running for a row stamped in the future", view.Outcome)
	}
}

func TestARecoveredRowIsSettledNotUnrecognised(t *testing.T) {
	view := DescribeAt(op(db.ServerOperationRecovered), atRow)
	if view.NextAction != ActionNone {
		t.Fatalf("next action = %s, want none: a released lock needs no action", view.NextAction)
	}
	if strings.Contains(view.Reason, "not one this panel recognises") {
		t.Fatalf("recovered reported as an unknown phase: %s", view.Reason)
	}
}

func TestAnUncertainOutcomeIsNotReportedAsFailureOrSuccess(t *testing.T) {
	for _, phase := range []string{
		db.ServerOperationPrepared,
		db.ServerOperationExecuting,
		db.ServerOperationRecovered,
	} {
		view := DescribeAt(op(phase), atRow)
		if view.Outcome == OutcomeSuccess || view.Outcome == OutcomeFailed {
			t.Fatalf("phase %s reported as %s, want unknown or running", phase, view.Outcome)
		}
	}
}

func TestDescribeCarriesTheEvidenceAnOperatorNeeds(t *testing.T) {
	o := op(db.ServerOperationExecuting)
	o.EndpointGeneration = 7
	o.ContainerID = "container-1"
	o.LastError = "daemon did not answer"
	view := DescribeAt(o, atRow)

	if view.ID != "op-1" || view.ServerID != "srv-1" || view.Kind != "backup" {
		t.Errorf("identity lost: %+v", view)
	}
	if view.EndpointGeneration != 7 {
		t.Errorf("endpoint generation = %d, want 7", view.EndpointGeneration)
	}
	if !view.HasContainer {
		t.Error("HasContainer = false, want true")
	}
	if view.HoldsLock {
		t.Error("HoldsLock = true, want false for a row without an active lock")
	}
	if view.StartedAt.IsZero() || view.UpdatedAt.IsZero() {
		t.Error("timestamps lost")
	}
	if view.LastError != "daemon did not answer" {
		t.Errorf("last error = %q", view.LastError)
	}
}

func TestCorrelateDerivesANonSecretEndpointState(t *testing.T) {
	o := op(db.ServerOperationExecuting)
	o.NodeID = "node-1"
	o.EndpointGeneration = 3
	o.DaemonID = "raw-daemon-a"
	node := &db.Node{ID: "node-1", EndpointGeneration: 3, DaemonID: "raw-daemon-a"}

	if got := Correlate(o, node); got != CorrelationMatched {
		t.Errorf("matching endpoint = %q, want matched", got)
	}
	changedGeneration := *node
	changedGeneration.EndpointGeneration = 4
	if got := Correlate(o, &changedGeneration); got != CorrelationUnmatched {
		t.Errorf("changed generation = %q, want unmatched", got)
	}
	changedDaemon := *node
	changedDaemon.DaemonID = "raw-daemon-b"
	if got := Correlate(o, &changedDaemon); got != CorrelationUnmatched {
		t.Errorf("changed daemon = %q, want unmatched", got)
	}
	unobserved := *node
	unobserved.DaemonID = ""
	if got := Correlate(o, &unobserved); got != CorrelationUnknown {
		t.Errorf("missing daemon identity = %q, want unknown", got)
	}
	if got := Correlate(o, nil); got != CorrelationUnknown {
		t.Errorf("missing node = %q, want unknown", got)
	}
}

func TestDescribeDoesNotExposeTheDaemonID(t *testing.T) {
	o := op(db.ServerOperationExecuting)
	o.NodeID = "node-1"
	o.EndpointGeneration = 2
	o.DaemonID = "raw-daemon-fingerprint"
	node := &db.Node{ID: "node-1", EndpointGeneration: 2, DaemonID: "raw-daemon-fingerprint"}
	view := DescribeAtForNode(o, node, atRow)

	if view.Correlation != CorrelationMatched {
		t.Fatalf("correlation = %q, want matched", view.Correlation)
	}
	if view.NodeID != "node-1" || view.EndpointGeneration != 2 {
		t.Fatalf("correlation fields = (%q, %d), want node-1 and 2", view.NodeID, view.EndpointGeneration)
	}
	for _, field := range []string{view.Reason, view.LastError, string(view.Correlation), view.NodeID} {
		if strings.Contains(field, "raw-daemon-fingerprint") {
			t.Fatalf("raw daemon id leaked in %q", field)
		}
	}

	// The persisted review reason comes from bindingReview. A regression that
	// puts the node or daemon identifiers back into that text would surface in
	// LastError here.
	changed := *o
	store := &oss545Store{
		servers: map[string]*db.Server{"srv-1": {ID: "srv-1", NodeID: "node-1"}},
		nodes: map[string]*db.Node{"node-1": {
			ID: "node-1", EndpointGeneration: 2, DaemonID: "replacement-daemon-fingerprint",
		}},
	}
	verdict := bindingReview(context.Background(), store, changed)
	if !verdict.changed {
		t.Fatalf("bindingReview = %q, false; want the changed daemon held", verdict.reason)
	}
	reason := verdict.reason
	changed.LastError = bindingHeldDetail(changed, reason)
	view = DescribeAtForNode(&changed, node, atRow)
	if view.LastError == "" {
		t.Fatal("LastError is empty; the persisted reason was not covered")
	}
	for _, field := range []string{view.Reason, view.LastError} {
		for _, raw := range []string{"raw-daemon-fingerprint", "replacement-daemon-fingerprint", "node-1"} {
			if strings.Contains(field, raw) {
				t.Fatalf("raw identifier %q leaked in %q", raw, field)
			}
		}
	}
}

func TestRedactErrorRemovesCredentials(t *testing.T) {
	cases := map[string]string{
		"dial tcp://admin:hunter2@10.0.0.5:2376: connection refused": "dial tcp://<redacted>@10.0.0.5:2376: connection refused",
		"https://user:token@registry.example/v2/ failed":             "https://<redacted>@registry.example/v2/ failed",
		"Authorization: Bearer abcdefghijklmnop failed":              "Authorization: Bearer <redacted> failed",
		"dial tcp://user:pass@10.0.0.9:2375?token=abc failed":        "dial tcp://<redacted>@10.0.0.9:2375?token=<redacted> failed",
		"pull https://registry.example/v2/?access_token=xyz failed":  "pull https://registry.example/v2/?access_token=<redacted> failed",
		"plain message with no secret":                               "plain message with no secret",
		"":                                                           "",
	}
	for input, want := range cases {
		if got := RedactError(input); got != want {
			t.Errorf("RedactError(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestRedactErrorKeepsTheEvidence(t *testing.T) {
	got := RedactError("failed to remove server container abc123 on unix:///var/run/docker.sock: permission denied")
	for _, want := range []string{"abc123", "/var/run/docker.sock", "permission denied"} {
		if !strings.Contains(got, want) {
			t.Errorf("RedactError removed %q: %s", want, got)
		}
	}
}

func TestDescribeAllAndCountByOutcome(t *testing.T) {
	ops := []db.ServerOperation{
		*op(db.ServerOperationComplete),
		*op(db.ServerOperationFailed),
		*op(db.ServerOperationExecuting),
		*op(db.ServerOperationExecuting),
	}
	views := DescribeAllAt(ops, atRow)

	if len(views) != 4 {
		t.Fatalf("views = %d, want 4", len(views))
	}
	counts := CountByOutcome(views)
	if counts[OutcomeSuccess] != 1 || counts[OutcomeFailed] != 1 || counts[OutcomeRunning] != 2 {
		t.Fatalf("counts = %+v, want 1 success, 1 failed, 2 running", counts)
	}
	if got := len(FilterOutcome(views, OutcomeRunning)); got != 2 {
		t.Errorf("running views = %d, want 2", got)
	}
}

func TestValidOutcomeRejectsAnUnknownFilter(t *testing.T) {
	for _, ok := range []string{"", "success", "failed", "running", "unknown"} {
		if !ValidOutcome(ok) && ok != "" {
			t.Errorf("ValidOutcome(%q) = false, want true", ok)
		}
	}
	for _, bad := range []string{"done", "SUCCESS", "pending"} {
		if ValidOutcome(bad) {
			t.Errorf("ValidOutcome(%q) = true, want false", bad)
		}
	}
}

func TestDescribeHandlesAnEmptyOperation(t *testing.T) {
	if view := Describe(nil); view.ID != "" {
		t.Fatalf("Describe(nil) = %+v, want the zero view", view)
	}
}

func TestDescribeExposesTheClientRequestID(t *testing.T) {
	o := op(db.ServerOperationComplete)
	o.RequestKey = StorageKey("client-req", o.Kind)
	view := DescribeAt(o, atRow)
	if view.RequestID != "client-req" {
		t.Fatalf("request id = %q, want client-req so activity can join the journal row", view.RequestID)
	}

	generated := op(db.ServerOperationFailed)
	generated.RequestKey = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	if got := DescribeAt(generated, atRow).RequestID; got != generated.RequestKey {
		t.Fatalf("generated key = %q, want the stored key", got)
	}
}

func TestTrimRequestKey(t *testing.T) {
	if got := TrimRequestKey("short"); got != "short" {
		t.Errorf("TrimRequestKey(short) = %q", got)
	}
	long := strings.Repeat("a", 40)
	if got := TrimRequestKey(long); len([]rune(got)) > 13 {
		t.Errorf("TrimRequestKey(long) = %q, want it shortened", got)
	}
}
