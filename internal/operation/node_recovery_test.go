// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package operation

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/athNdev/carbon-panel/internal/config"
	"github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/docker"
	"github.com/athNdev/carbon-panel/pkg/logger"
)

func newRealOperationStore(t *testing.T) *db.Store {
	t.Helper()
	store, err := db.NewSQLiteStore(&config.Config{
		Database: config.DatabaseConfig{
			Path:        filepath.Join(t.TempDir(), "operations.db"),
			AutoMigrate: true,
		},
	})
	if err != nil {
		t.Fatalf("create real store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func beginInterruptedOperation(t *testing.T, store *db.Store, serverID, nodeID string) db.ServerOperation {
	t.Helper()
	ctx := context.Background()
	op, _, err := store.BeginServerOperation(ctx, serverID, nodeID, "container-1", "request-"+serverID, "start", "digest-"+serverID)
	if err != nil {
		t.Fatalf("BeginServerOperation: %v", err)
	}
	if err := store.AdvanceServerOperation(ctx, op.ID, db.ServerOperationPrepared, db.ServerOperationExecuting, ""); err != nil {
		t.Fatalf("AdvanceServerOperation: %v", err)
	}
	return *op
}

// nodeLookupErrorStore injects one genuine node-lookup failure into a real
// store, so recovery is judged against the same journal and server rows it
// sees in production.
type nodeLookupErrorStore struct {
	*db.Store
	err error
}

func (s nodeLookupErrorStore) GetNode(context.Context, string) (*db.Node, error) {
	return nil, s.err
}

type oss545Store struct {
	ops     []db.ServerOperation
	servers map[string]*db.Server
	nodes   map[string]*db.Node

	advances []string
	notes    []string

	failServerReads int
	serverReads     int
}

func (s *oss545Store) ListActiveServerOperations(context.Context) ([]db.ServerOperation, error) {
	return append([]db.ServerOperation(nil), s.ops...), nil
}

func (s *oss545Store) GetServerOperation(_ context.Context, id string) (*db.ServerOperation, error) {
	for _, op := range s.ops {
		if op.ID == id {
			op := op
			return &op, nil
		}
	}
	return nil, nil
}

func (s *oss545Store) AdvanceServerOperation(_ context.Context, id, _, _, detail string) error {
	s.advances = append(s.advances, id+": "+detail)
	return nil
}

func (s *oss545Store) RecoverServerOperation(_ context.Context, id, _, detail string, _ db.ServerBinding) error {
	s.advances = append(s.advances, id+": "+detail)
	return nil
}

func (s *oss545Store) NoteActiveServerOperation(_ context.Context, id, detail string) error {
	s.notes = append(s.notes, id+": "+detail)
	return nil
}

func (s *oss545Store) GetServer(_ context.Context, id string) (*db.Server, error) {
	s.serverReads++
	if s.serverReads <= s.failServerReads {
		return nil, errors.New("database is locked")
	}
	if server, ok := s.servers[id]; ok {
		return server, nil
	}
	return nil, nil
}

func (s *oss545Store) GetNode(_ context.Context, id string) (*db.Node, error) {
	if node, ok := s.nodes[id]; ok {
		return node, nil
	}
	return nil, nil
}

type oss545Observer struct {
	calls int
}

func (o *oss545Observer) Observe(context.Context, string, string) (Observed, error) {
	o.calls++
	return Observed{}, nil
}

func TestNodeDockerObserverFailsClosedOnResolveError(t *testing.T) {
	resolveErr := errors.New("node daemon is unreachable")
	observer := NewNodeDockerObserver(func(context.Context, string) (*docker.Client, error) {
		return nil, resolveErr
	})

	_, err := observer.Observe(context.Background(), "server-1", "container-1")
	if !errors.Is(err, resolveErr) {
		t.Fatalf("Observe error = %v, want %v", err, resolveErr)
	}
}

func TestRecoverInterruptedRemoteServerIsNotReleasedByLocalAbsence(t *testing.T) {
	store := &oss545Store{
		ops: []db.ServerOperation{{
			ID: "op-remote", ServerID: "server-remote", NodeID: "node-remote",
			EndpointGeneration: 3, DaemonID: "daemon-remote", Kind: "start", Phase: db.ServerOperationExecuting,
		}},
		servers: map[string]*db.Server{"server-remote": {ID: "server-remote", NodeID: "node-remote"}},
		nodes:   map[string]*db.Node{"node-remote": {ID: "node-remote", EndpointGeneration: 3, DaemonID: "daemon-remote"}},
	}
	remoteUnavailable := func(context.Context, string) (*docker.Client, error) {
		return nil, errors.New("remote node is unavailable; local daemon cannot observe it")
	}

	summary, err := RecoverInterrupted(context.Background(), store, NewNodeDockerObserver(remoteUnavailable), logger.New())
	if err != nil {
		t.Fatalf("RecoverInterrupted: %v", err)
	}
	if summary.Recovered != 0 || summary.NeedsReview != 1 {
		t.Fatalf("summary = %+v, want one review and no recovery", summary)
	}
	if len(store.advances) != 0 {
		t.Fatalf("operation was advanced: %v", store.advances)
	}
	if len(summary.ReviewIDs) != 1 || summary.ReviewIDs[0] != "op-remote" {
		t.Fatalf("ReviewIDs = %v, want the remote operation retained for review", summary.ReviewIDs)
	}
}

func TestRecoverInterruptedRefusesChangedGeneration(t *testing.T) {
	store := &oss545Store{
		ops: []db.ServerOperation{{
			ID: "op-generation", ServerID: "server-1", NodeID: "node-1",
			EndpointGeneration: 1, DaemonID: "daemon-a", Kind: "start", Phase: db.ServerOperationExecuting,
		}},
		servers: map[string]*db.Server{"server-1": {ID: "server-1", NodeID: "node-1"}},
		nodes:   map[string]*db.Node{"node-1": {ID: "node-1", EndpointGeneration: 2, DaemonID: "daemon-a"}},
	}
	observer := &oss545Observer{}

	summary, err := RecoverInterrupted(context.Background(), store, observer, logger.New())
	if err != nil {
		t.Fatalf("RecoverInterrupted: %v", err)
	}
	if observer.calls != 0 {
		t.Fatalf("observer called %d times for a changed endpoint generation", observer.calls)
	}
	if summary.Recovered != 0 || summary.NeedsReview != 1 {
		t.Fatalf("summary = %+v, want one review and no recovery", summary)
	}
	if len(store.advances) != 0 {
		t.Fatalf("operation was advanced: %v", store.advances)
	}
	if len(store.notes) != 1 || !strings.Contains(store.notes[0], "endpoint generation") {
		t.Fatalf("notes = %v, want endpoint-generation reason", store.notes)
	}
}

func TestRecoverInterruptedRefusesChangedDaemonID(t *testing.T) {
	store := &oss545Store{
		ops: []db.ServerOperation{{
			ID: "op-daemon", ServerID: "server-1", NodeID: "node-1",
			EndpointGeneration: 2, DaemonID: "daemon-a", Kind: "start", Phase: db.ServerOperationExecuting,
		}},
		servers: map[string]*db.Server{"server-1": {ID: "server-1", NodeID: "node-1"}},
		nodes:   map[string]*db.Node{"node-1": {ID: "node-1", EndpointGeneration: 2, DaemonID: "daemon-b"}},
	}
	observer := &oss545Observer{}

	summary, err := RecoverInterrupted(context.Background(), store, observer, logger.New())
	if err != nil {
		t.Fatalf("RecoverInterrupted: %v", err)
	}
	if observer.calls != 0 {
		t.Fatalf("observer called %d times for a changed daemon", observer.calls)
	}
	if summary.Recovered != 0 || summary.NeedsReview != 1 {
		t.Fatalf("summary = %+v, want one review and no recovery", summary)
	}
	if len(store.advances) != 0 {
		t.Fatalf("operation was advanced: %v", store.advances)
	}
	if len(store.notes) != 1 || !strings.Contains(store.notes[0], "daemon") {
		t.Fatalf("notes = %v, want daemon reason", store.notes)
	}
}

// TestRecoverInterruptedRealStoreLegacyLocalAliasIsRecovered covers the store's
// actual not-found errors. A legacy local server with no node row and an
// operation recorded against an equivalent local alias must still be observed
// and released; the error checks must not depend on gorm.ErrRecordNotFound.
func TestRecoverInterruptedRealStoreLegacyLocalAliasIsRecovered(t *testing.T) {
	ctx := context.Background()
	store := newRealOperationStore(t)
	if err := store.CreateServer(ctx, &db.Server{ID: "server-local", Name: "local alias", NodeID: "local"}); err != nil {
		t.Fatalf("CreateServer: %v", err)
	}
	if _, err := store.GetNode(ctx, "default"); !errors.Is(err, db.ErrNodeNotFound) {
		t.Fatalf("GetNode missing error = %v, want db.ErrNodeNotFound", err)
	}

	op := beginInterruptedOperation(t, store, "server-local", "default")
	observer := &oss545Observer{}

	summary, err := RecoverInterrupted(ctx, store, observer, logger.New())
	if err != nil {
		t.Fatalf("RecoverInterrupted: %v", err)
	}
	if observer.calls != 1 {
		t.Fatalf("observer called %d times, want the legacy local operation observed", observer.calls)
	}
	if summary.Recovered != 1 || summary.NeedsReview != 0 {
		t.Fatalf("summary = %+v, want the legacy local operation recovered", summary)
	}

	got, err := store.GetServerOperation(ctx, op.ID)
	if err != nil {
		t.Fatalf("GetServerOperation: %v", err)
	}
	if got.Phase != db.ServerOperationRecovered || got.ActiveServer != nil {
		t.Fatalf("operation = phase %q, active %v; want recovered with the lock released", got.Phase, got.ActiveServer)
	}
}

// TestRecoverInterruptedGenuineBindingErrorKeepsLock proves a real store lookup
// failure is not confused with a missing row: the daemon is not observed and
// the lock stays in place.
func TestRecoverInterruptedGenuineBindingErrorKeepsLock(t *testing.T) {
	ctx := context.Background()
	store := newRealOperationStore(t)
	if err := store.CreateServer(ctx, &db.Server{ID: "server-remote", Name: "remote", NodeID: "node-remote"}); err != nil {
		t.Fatalf("CreateServer: %v", err)
	}
	op := beginInterruptedOperation(t, store, "server-remote", "node-remote")

	genuine := errors.New("database is locked")
	observer := &oss545Observer{}
	summary, err := RecoverInterrupted(ctx, nodeLookupErrorStore{Store: store, err: genuine}, observer, logger.New())
	if err != nil {
		t.Fatalf("RecoverInterrupted: %v", err)
	}
	if observer.calls != 0 {
		t.Fatalf("observer called %d times after a genuine store error", observer.calls)
	}
	if summary.Recovered != 0 || summary.NeedsReview != 1 {
		t.Fatalf("summary = %+v, want the lock kept for review", summary)
	}

	got, err := store.GetServerOperation(ctx, op.ID)
	if err != nil {
		t.Fatalf("GetServerOperation: %v", err)
	}
	if got.Phase != db.ServerOperationExecuting || got.ActiveServer == nil {
		t.Fatalf("operation = phase %q, active %v; want executing with the lock held", got.Phase, got.ActiveServer)
	}
	if !strings.Contains(got.LastError, "could not be read") {
		t.Fatalf("LastError = %q, want the genuine lookup failure recorded", got.LastError)
	}
	if strings.Contains(got.LastError, "node-remote") {
		t.Fatalf("LastError = %q, want no raw node id persisted", got.LastError)
	}
}

// TestRecoverInterruptedApplyBatchChangedNodeIsHeld proves a staged
// publication recovers its batch only after the server still points at the
// node the operation recorded. The staging branch used to run before the
// binding review, so a moved server was reported as "container absent" and
// the batch, staged rows and lock stayed unresolved with the wrong reason.
func TestRecoverInterruptedApplyBatchChangedNodeIsHeld(t *testing.T) {
	store := &oss545Store{
		ops: []db.ServerOperation{{
			ID: "op-apply-moved", ServerID: "server-1", NodeID: "node-old",
			ContainerID: "container-1", Kind: "apply-batch", Phase: db.ServerOperationExecuting,
		}},
		servers: map[string]*db.Server{"server-1": {ID: "server-1", NodeID: "node-new"}},
		nodes:   map[string]*db.Node{"node-new": {ID: "node-new"}},
	}
	observer := &oss545Observer{}

	summary, err := RecoverInterrupted(context.Background(), store, observer, logger.New())
	if err != nil {
		t.Fatalf("RecoverInterrupted: %v", err)
	}
	if summary.Recovered != 0 || summary.NeedsReview != 1 {
		t.Fatalf("summary = %+v, want one review and no recovery", summary)
	}
	if len(store.advances) != 0 {
		t.Fatalf("operation was advanced: %v", store.advances)
	}
	if observer.calls != 0 {
		t.Fatalf("observer called %d times for a moved staged publication", observer.calls)
	}
	if len(store.notes) != 1 {
		t.Fatalf("notes = %v, want one held reason", store.notes)
	}
	if !strings.Contains(store.notes[0], "different node") {
		t.Fatalf("notes = %v, want the node change named", store.notes)
	}
}

// TestRecoverInterruptedRealStoreApplyBatchChangedNodePersistsReason proves the
// node-change reason reaches the durable operation row, so the batch and staged
// rows can be resolved from evidence instead of a generic container-absent
// error repeated on every recovery attempt.
func TestRecoverInterruptedRealStoreApplyBatchChangedNodePersistsReason(t *testing.T) {
	ctx := context.Background()
	store := newRealOperationStore(t)
	if err := store.CreateNode(ctx, &db.Node{ID: "node-new", Name: "new node"}); err != nil {
		t.Fatalf("CreateNode: %v", err)
	}
	if err := store.CreateServer(ctx, &db.Server{ID: "server-1", Name: "moved", NodeID: "node-new"}); err != nil {
		t.Fatalf("CreateServer: %v", err)
	}
	op, _, err := store.BeginServerOperation(ctx, "server-1", "node-old", "container-1", "request-apply", "apply-batch", "digest-apply")
	if err != nil {
		t.Fatalf("BeginServerOperation: %v", err)
	}
	if err := store.AdvanceServerOperation(ctx, op.ID, db.ServerOperationPrepared, db.ServerOperationExecuting, ""); err != nil {
		t.Fatalf("AdvanceServerOperation: %v", err)
	}

	observer := &oss545Observer{}
	summary, err := RecoverInterrupted(ctx, store, observer, logger.New())
	if err != nil {
		t.Fatalf("RecoverInterrupted: %v", err)
	}
	if summary.Recovered != 0 || summary.NeedsReview != 1 {
		t.Fatalf("summary = %+v, want one review and no recovery", summary)
	}
	if observer.calls != 0 {
		t.Fatalf("observer called %d times for a moved staged publication", observer.calls)
	}

	got, err := store.GetServerOperation(ctx, op.ID)
	if err != nil {
		t.Fatalf("GetServerOperation: %v", err)
	}
	if got.Phase != db.ServerOperationExecuting || got.ActiveServer == nil {
		t.Fatalf("operation = phase %q, active %v; want executing with the lock held", got.Phase, got.ActiveServer)
	}
	if !strings.Contains(got.LastError, "different node") {
		t.Fatalf("LastError = %q, want the node change persisted", got.LastError)
	}
}

// A failed binding read proves nothing about the daemon, so startup recovery
// must keep the operation eligible for a later review instead of leaving the
// lock held until restart.
func TestRecoverInterruptedKeepsUnreadableBindingForRetry(t *testing.T) {
	ctx := context.Background()
	serverID := "server-unreadable"
	store := &oss545Store{
		ops: []db.ServerOperation{{
			ID: "op-unreadable", ServerID: serverID, NodeID: "default",
			Kind: "start", Phase: db.ServerOperationExecuting, ActiveServer: &serverID,
		}},
		servers:         map[string]*db.Server{"server-unreadable": {ID: serverID, NodeID: "default"}},
		nodes:           map[string]*db.Node{"default": {ID: "default"}},
		failServerReads: 1,
	}
	observer := &oss545Observer{}

	summary, err := RecoverInterrupted(ctx, store, observer, logger.New())
	if err != nil {
		t.Fatalf("RecoverInterrupted: %v", err)
	}
	if summary.NeedsReview != 1 || summary.Recovered != 0 {
		t.Fatalf("summary = %+v, want one review and no recovery", summary)
	}
	if observer.calls != 0 {
		t.Fatalf("observer called %d times while the binding was unreadable", observer.calls)
	}
	if len(summary.ReviewIDs) != 1 || summary.ReviewIDs[0] != "op-unreadable" {
		t.Fatalf("ReviewIDs = %v, want the unreadable operation retained for retry", summary.ReviewIDs)
	}

	still := retryOnce(ctx, store, observer, logger.New(), summary.ReviewIDs)
	if len(still) != 0 {
		t.Fatalf("retry still = %v, want the operation released once the binding reads", still)
	}
	if observer.calls != 1 {
		t.Fatalf("observer called %d times after the binding became readable, want 1", observer.calls)
	}
}

// A transient binding read failure during RetryReview must keep the id so the
// next pass rechecks it, while a confirmed mismatch stops the retries.
func TestRetryOnceKeepsUnreadableBinding(t *testing.T) {
	ctx := context.Background()
	serverID := "server-unreadable"
	store := &oss545Store{
		ops: []db.ServerOperation{{
			ID: "op-unreadable", ServerID: serverID, NodeID: "default",
			Kind: "start", Phase: db.ServerOperationExecuting, ActiveServer: &serverID,
		}},
		failServerReads: 1,
	}
	observer := &oss545Observer{}

	still := retryOnce(ctx, store, observer, logger.New(), []string{"op-unreadable"})
	if len(still) != 1 || still[0] != "op-unreadable" {
		t.Fatalf("retry still = %v, want the unreadable operation kept", still)
	}
	if observer.calls != 0 {
		t.Fatalf("observer called %d times while the binding was unreadable", observer.calls)
	}
	if len(store.notes) == 0 || !strings.Contains(store.notes[len(store.notes)-1], "could not be read") {
		t.Fatalf("notes = %v, want the unreadable binding recorded", store.notes)
	}
}

// A legacy local alias and a canonical controller-local node row address the
// same daemon, so the alias upgrade alone must not hold the operation.
func TestRecoverInterruptedAcceptsCanonicalLocalNodeForLegacyAlias(t *testing.T) {
	ctx := context.Background()
	serverID := "server-local"
	store := &oss545Store{
		ops: []db.ServerOperation{{
			ID: "op-local", ServerID: serverID, NodeID: "local",
			Kind: "start", Phase: db.ServerOperationExecuting, ActiveServer: &serverID,
		}},
		servers: map[string]*db.Server{"server-local": {ID: serverID, NodeID: "node-canonical-local"}},
		nodes:   map[string]*db.Node{"node-canonical-local": {ID: "node-canonical-local", IsLocal: true}},
	}
	observer := &oss545Observer{}

	summary, err := RecoverInterrupted(ctx, store, observer, logger.New())
	if err != nil {
		t.Fatalf("RecoverInterrupted: %v", err)
	}
	if summary.Recovered != 1 || summary.NeedsReview != 0 {
		t.Fatalf("summary = %+v, want the legacy alias observed on the local daemon", summary)
	}
	if observer.calls != 1 {
		t.Fatalf("observer called %d times, want 1", observer.calls)
	}
}

// A staged publication whose binding could not be read must stay with the
// staging recovery, which reconciles the batch before releasing the lock.
func TestRecoverInterruptedUnreadableStagedBatchIsLeftToStaging(t *testing.T) {
	ctx := context.Background()
	serverID := "server-staged"
	store := &oss545Store{
		ops: []db.ServerOperation{{
			ID: "op-staged", ServerID: serverID, NodeID: "default",
			Kind: "apply-batch", Phase: db.ServerOperationExecuting, ActiveServer: &serverID,
		}},
		servers:         map[string]*db.Server{"server-staged": {ID: serverID, NodeID: "default"}},
		nodes:           map[string]*db.Node{"default": {ID: "default"}},
		failServerReads: 1,
	}
	observer := &oss545Observer{}

	summary, err := RecoverInterrupted(ctx, store, observer, logger.New())
	if err != nil {
		t.Fatalf("RecoverInterrupted: %v", err)
	}
	if summary.NeedsReview != 1 || summary.Recovered != 0 {
		t.Fatalf("summary = %+v, want one review and no recovery", summary)
	}
	if len(summary.ReviewIDs) != 0 {
		t.Fatalf("ReviewIDs = %v, want staged recovery left to internal/staging", summary.ReviewIDs)
	}
	if observer.calls != 0 {
		t.Fatalf("observer called %d times for a staged publication", observer.calls)
	}
}

// RetryReview must never finalize a staged publication by observing its
// container: that would release the lock without reconciling the batch.
func TestRetryOnceNeverReleasesStagedBatch(t *testing.T) {
	ctx := context.Background()
	serverID := "server-staged"
	store := &oss545Store{
		ops: []db.ServerOperation{{
			ID: "op-staged", ServerID: serverID, NodeID: "default",
			Kind: "apply-batch", Phase: db.ServerOperationExecuting, ActiveServer: &serverID,
		}},
		servers: map[string]*db.Server{"server-staged": {ID: serverID, NodeID: "default"}},
		nodes:   map[string]*db.Node{"default": {ID: "default"}},
	}
	observer := &oss545Observer{}

	still := retryOnce(ctx, store, observer, logger.New(), []string{"op-staged"})
	if len(still) != 0 {
		t.Fatalf("retry still = %v, want the staged publication dropped from operation review", still)
	}
	if observer.calls != 0 {
		t.Fatalf("observer called %d times, want the staged publication untouched", observer.calls)
	}
	if len(store.advances) != 0 {
		t.Fatalf("advances = %v, want no recovery advance for a staged publication", store.advances)
	}
}

// beginUnboundOperation journals an interrupted operation that recorded no
// node, on a server that is now assigned to nodeID.
func beginUnboundOperation(t *testing.T, store *db.Store, serverID, nodeID string) db.ServerOperation {
	t.Helper()
	if err := store.CreateServer(context.Background(), &db.Server{ID: serverID, Name: serverID, NodeID: nodeID}); err != nil {
		t.Fatalf("CreateServer: %v", err)
	}
	return beginInterruptedOperation(t, store, serverID, "")
}

// A journal with no recorded node was written on the controller's own daemon.
// A canonical node row marked local addresses that same daemon, so recovery
// must read the row before it decides that the server has moved.
func TestRecoverInterruptedUnboundJournalReadsTheNode(t *testing.T) {
	cases := []struct {
		name      string
		node      *db.Node
		recorded  map[string]any
		recovered bool
		held      string
	}{
		{name: "canonical local node", node: &db.Node{ID: "node-1", Name: "node-1", IsLocal: true}, recovered: true},
		{name: "remote node", node: &db.Node{ID: "node-1", Name: "node-1"}, held: "different node"},
		{name: "missing node row", held: "different node"},
		{
			name:     "local node at another recorded generation",
			node:     &db.Node{ID: "node-1", Name: "node-1", IsLocal: true, EndpointGeneration: 2},
			recorded: map[string]any{"endpoint_generation": 1}, held: "endpoint generation",
		},
		{
			name:     "local node with another recorded daemon",
			node:     &db.Node{ID: "node-1", Name: "node-1", IsLocal: true, DaemonID: "daemon-b"},
			recorded: map[string]any{"daemon_id": "daemon-a"}, held: "daemon identity",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			store := newRealOperationStore(t)
			if tc.node != nil {
				if err := store.CreateNode(ctx, tc.node); err != nil {
					t.Fatalf("CreateNode: %v", err)
				}
			}
			op := beginUnboundOperation(t, store, "server-1", "node-1")
			if tc.recorded != nil {
				if err := store.DB().Model(&db.ServerOperation{}).Where("id = ?", op.ID).Updates(tc.recorded).Error; err != nil {
					t.Fatalf("record identity: %v", err)
				}
			}

			observer := &oss545Observer{}
			summary, err := RecoverInterrupted(ctx, store, observer, logger.New())
			if err != nil {
				t.Fatalf("RecoverInterrupted: %v", err)
			}
			got, err := store.GetServerOperation(ctx, op.ID)
			if err != nil {
				t.Fatalf("GetServerOperation: %v", err)
			}

			if tc.recovered {
				if summary.Recovered != 1 || summary.NeedsReview != 0 || observer.calls != 1 {
					t.Fatalf("summary = %+v, observer calls = %d; want the local daemon observed and the operation recovered", summary, observer.calls)
				}
				if got.Phase != db.ServerOperationRecovered || got.ActiveServer != nil {
					t.Fatalf("operation = phase %q, active %v; want recovered with the lock released", got.Phase, got.ActiveServer)
				}
				return
			}
			if summary.Recovered != 0 || summary.NeedsReview != 1 || observer.calls != 0 {
				t.Fatalf("summary = %+v, observer calls = %d; want the operation held without an observation", summary, observer.calls)
			}
			if len(summary.ReviewIDs) != 0 {
				t.Fatalf("ReviewIDs = %v, want a confirmed mismatch left to an operator", summary.ReviewIDs)
			}
			if got.ActiveServer == nil || !strings.Contains(got.LastError, tc.held) {
				t.Fatalf("operation = active %v, LastError %q; want the lock held for %q", got.ActiveServer, got.LastError, tc.held)
			}
		})
	}
}

// A node row that cannot be read says nothing about where an unbound journal
// belongs, so the lock stays and a later pass decides.
func TestRecoverInterruptedUnboundJournalRetriesAnUnreadableNode(t *testing.T) {
	ctx := context.Background()
	store := newRealOperationStore(t)
	if err := store.CreateNode(ctx, &db.Node{ID: "node-1", Name: "node-1", IsLocal: true}); err != nil {
		t.Fatalf("CreateNode: %v", err)
	}
	op := beginUnboundOperation(t, store, "server-1", "node-1")

	observer := &oss545Observer{}
	unreadable := nodeLookupErrorStore{Store: store, err: errors.New("database is locked")}
	summary, err := RecoverInterrupted(ctx, unreadable, observer, logger.New())
	if err != nil {
		t.Fatalf("RecoverInterrupted: %v", err)
	}
	if summary.Recovered != 0 || observer.calls != 0 {
		t.Fatalf("summary = %+v, observer calls = %d; want the lock kept without an observation", summary, observer.calls)
	}
	if len(summary.ReviewIDs) != 1 || summary.ReviewIDs[0] != op.ID {
		t.Fatalf("ReviewIDs = %v, want the operation kept for a later pass", summary.ReviewIDs)
	}
	held, err := store.GetServerOperation(ctx, op.ID)
	if err != nil {
		t.Fatalf("GetServerOperation: %v", err)
	}
	if held.Phase != db.ServerOperationExecuting || held.ActiveServer == nil {
		t.Fatalf("operation = phase %q, active %v; want executing with the lock held", held.Phase, held.ActiveServer)
	}

	if still := retryOnce(ctx, store, observer, logger.New(), summary.ReviewIDs); len(still) != 0 {
		t.Fatalf("retry still = %v, want the operation released once the node reads", still)
	}
	if observer.calls != 1 {
		t.Fatalf("observer called %d times after the node became readable, want 1", observer.calls)
	}
	released, err := store.GetServerOperation(ctx, op.ID)
	if err != nil {
		t.Fatalf("GetServerOperation: %v", err)
	}
	if released.Phase != db.ServerOperationRecovered || released.ActiveServer != nil {
		t.Fatalf("operation = phase %q, active %v; want recovered with the lock released", released.Phase, released.ActiveServer)
	}
}
