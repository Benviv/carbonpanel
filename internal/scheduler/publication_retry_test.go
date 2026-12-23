// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package scheduler

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/athNdev/carbon-panel/internal/activity"
	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/nodestorage"
	"github.com/athNdev/carbon-panel/internal/operation"
	"github.com/athNdev/carbon-panel/internal/staging"
	"github.com/athNdev/carbon-panel/pkg/logger"
	"github.com/stretchr/testify/require"
)

// A startup pass that leaves a staged publication for review arms a bounded
// retry. The tick may attempt it once per delay and never spins.
func TestPublicationRecoveryRetryIsBoundedAndSpaced(t *testing.T) {
	store := setupTestStore(t)
	t.Cleanup(func() { _ = store.Close() })
	s := NewScheduler(store, nil, nil, nil, nil, logger.New())

	calls := 0
	s.recoverPublications = func(context.Context, *storage.Store, operation.Observer, *logger.Logger, ...*nodestorage.Resolver) (staging.PublicationRecoverySummary, error) {
		calls++
		return staging.PublicationRecoverySummary{Scanned: 1, NeedsReview: 1}, nil
	}

	start := time.Now()
	s.publicationRecoveryRetries = publicationRecoveryMaxRetries
	s.publicationRecoveryNext = start.Add(publicationRecoveryRetryDelay)

	s.retryStagedPublications(context.Background(), start)
	s.retryStagedPublications(context.Background(), start.Add(publicationRecoveryRetryDelay-time.Millisecond))
	if calls != 0 {
		t.Fatalf("retried %d times before the delay elapsed", calls)
	}

	for i := 0; i < publicationRecoveryMaxRetries+2; i++ {
		at := start.Add(publicationRecoveryRetryDelay * time.Duration(i+1))
		s.retryStagedPublications(context.Background(), at)
	}
	if calls != publicationRecoveryMaxRetries {
		t.Fatalf("attempts = %d, want the bounded %d", calls, publicationRecoveryMaxRetries)
	}
	if s.publicationRecoveryRetries != 0 {
		t.Fatalf("remaining retries = %d after the bound", s.publicationRecoveryRetries)
	}
}

// A retry that observes a definite outcome stops immediately instead of
// spending the remaining attempts.
func TestPublicationRecoveryRetryStopsWhenNothingNeedsReview(t *testing.T) {
	store := setupTestStore(t)
	t.Cleanup(func() { _ = store.Close() })
	s := NewScheduler(store, nil, nil, nil, nil, logger.New())

	calls := 0
	s.recoverPublications = func(context.Context, *storage.Store, operation.Observer, *logger.Logger, ...*nodestorage.Resolver) (staging.PublicationRecoverySummary, error) {
		calls++
		return staging.PublicationRecoverySummary{Scanned: 1, Retried: 1}, nil
	}
	start := time.Now()
	s.publicationRecoveryRetries = publicationRecoveryMaxRetries
	s.publicationRecoveryNext = start

	s.retryStagedPublications(context.Background(), start)
	if calls != 1 {
		t.Fatalf("attempts = %d, want 1", calls)
	}
	next := start.Add(publicationRecoveryRetryDelay)
	s.retryStagedPublications(context.Background(), next)
	if calls != 1 {
		t.Fatalf("attempts = %d after the review cleared, want 1", calls)
	}
}

// A retry that returns an error spends exactly one armed attempt: the remaining
// bounded retries stay armed, the next slot advances by a full delay, and the
// arm is not cleared as if the pass had succeeded.
func TestPublicationRecoveryRetryConsumesOneAttemptOnError(t *testing.T) {
	store := setupTestStore(t)
	t.Cleanup(func() { _ = store.Close() })
	s := NewScheduler(store, nil, nil, nil, nil, logger.New())

	calls := 0
	s.recoverPublications = func(context.Context, *storage.Store, operation.Observer, *logger.Logger, ...*nodestorage.Resolver) (staging.PublicationRecoverySummary, error) {
		calls++
		return staging.PublicationRecoverySummary{Scanned: 1, NeedsReview: 1}, errors.New("daemon unreachable")
	}
	start := time.Now()
	s.publicationRecoveryRetries = publicationRecoveryMaxRetries
	s.publicationRecoveryNext = start

	s.retryStagedPublications(context.Background(), start)
	if calls != 1 {
		t.Fatalf("attempts = %d, want 1", calls)
	}
	if s.publicationRecoveryRetries != publicationRecoveryMaxRetries-1 {
		t.Fatalf("remaining retries = %d, want %d", s.publicationRecoveryRetries, publicationRecoveryMaxRetries-1)
	}
	wantNext := start.Add(publicationRecoveryRetryDelay)
	if !s.publicationRecoveryNext.Equal(wantNext) {
		t.Fatalf("next retry = %v, want %v", s.publicationRecoveryNext, wantNext)
	}

	// The next slot is still armed and spaced by a full delay.
	s.retryStagedPublications(context.Background(), start.Add(time.Millisecond))
	if calls != 1 {
		t.Fatalf("attempts = %d before the next delay, want 1", calls)
	}
	s.retryStagedPublications(context.Background(), wantNext)
	if calls != 2 {
		t.Fatalf("attempts = %d after the next delay, want 2", calls)
	}
	if s.publicationRecoveryRetries != publicationRecoveryMaxRetries-2 {
		t.Fatalf("remaining retries = %d, want %d", s.publicationRecoveryRetries, publicationRecoveryMaxRetries-2)
	}
}

// Startup arms the retry only when the one-shot pass failed or left work for
// review; a clean pass spends no later attempts.
func TestArmPublicationRecoveryRetryOnlyAfterUnresolvedStartupPass(t *testing.T) {
	s := NewScheduler(nil, nil, nil, nil, nil, logger.New())

	s.publicationRecoveryRetries = 99
	s.armPublicationRecoveryRetry(staging.PublicationRecoverySummary{Scanned: 1, Completed: 1}, nil)
	if s.publicationRecoveryRetries != 0 {
		t.Fatalf("clean startup armed %d retries", s.publicationRecoveryRetries)
	}

	before := time.Now()
	s.armPublicationRecoveryRetry(staging.PublicationRecoverySummary{Scanned: 1, NeedsReview: 1}, nil)
	if s.publicationRecoveryRetries != publicationRecoveryMaxRetries {
		t.Fatalf("review startup armed %d retries, want %d", s.publicationRecoveryRetries, publicationRecoveryMaxRetries)
	}
	if s.publicationRecoveryNext.Before(before.Add(publicationRecoveryRetryDelay)) {
		t.Fatalf("retry scheduled too early: %v", s.publicationRecoveryNext)
	}
}

// The due-task tick is the retry clock, and it runs recovery before the sweep
// so a compensated batch is retryable in the same pass.
func TestDueTickDrivesOnePublicationRecoveryRetry(t *testing.T) {
	store := setupTestStore(t)
	t.Cleanup(func() { _ = store.Close() })
	s := NewScheduler(store, nil, nil, nil, nil, logger.New())

	calls := 0
	s.recoverPublications = func(context.Context, *storage.Store, operation.Observer, *logger.Logger, ...*nodestorage.Resolver) (staging.PublicationRecoverySummary, error) {
		calls++
		return staging.PublicationRecoverySummary{Scanned: 1, NeedsReview: 1}, nil
	}
	s.publicationRecoveryRetries = 1
	s.publicationRecoveryNext = time.Now().Add(-time.Second)

	s.checkAndRunDueTasks()
	if calls != 1 {
		t.Fatalf("tick attempts = %d, want 1", calls)
	}
}

type publicationBaselineObserver struct{}

func (publicationBaselineObserver) Observe(context.Context, string, string) (operation.Observed, error) {
	return operation.Observed{Exists: true, Running: true, ContainerID: "baseline"}, nil
}

func TestDueTickArmsRecoveryAfterIncompleteCompensation(t *testing.T) {
	ctx := context.Background()
	store := setupTestStore(t)
	t.Cleanup(func() { _ = store.Close() })
	server := &storage.Server{
		ID: "revert-audit-recovery", Name: "fixture", NodeID: "local",
		ContainerID: "baseline", Status: storage.StatusRunning, DataPath: t.TempDir(),
	}
	require.NoError(t, store.CreateServer(ctx, server))
	config := store.CreateDefaultServerConfig(server.ID)
	old := "old"
	config.MOTD = &old
	require.NoError(t, store.SaveServerConfig(ctx, config))
	when := time.Now().Add(-time.Minute)
	_, err := store.StageServerConfigUpdate(ctx, server.ID, map[string]any{"motd": "new"}, storage.UpdateWindowAtTime, &when, 0)
	require.NoError(t, err)

	// A constraint error containing UNIQUE must still notify the scheduler
	// about incomplete compensation, instead of being treated as a held lease.
	require.NoError(t, store.DB().Exec(`CREATE TRIGGER reject_revert BEFORE INSERT ON activity_logs
		WHEN NEW.event = 'staged_config.revert' BEGIN SELECT RAISE(ABORT, 'UNIQUE: revert audit unavailable'); END`).Error)
	scheduler := NewScheduler(store, nil, nil, nil, nil, logger.New())
	scheduler.armPublicationRecoveryRetry(staging.PublicationRecoverySummary{}, nil)
	recoveries := 0
	scheduler.recoverPublications = func(ctx context.Context, store *storage.Store, _ operation.Observer, log *logger.Logger, resolvers ...*nodestorage.Resolver) (staging.PublicationRecoverySummary, error) {
		recoveries++
		return staging.RecoverInterruptedPublications(ctx, store, publicationBaselineObserver{}, log, resolvers...)
	}

	assertState := func(motd string, activeCount int, events ...string) {
		t.Helper()
		live, err := store.GetServerConfig(ctx, server.ID)
		require.NoError(t, err)
		require.NotNil(t, live.MOTD)
		require.Equal(t, motd, *live.MOTD)
		active, err := store.ListActiveServerOperations(ctx)
		require.NoError(t, err)
		require.Len(t, active, activeCount)
		var actual []string
		require.NoError(t, store.DB().Model(&storage.ActivityLog{}).
			Where("server_id = ? AND subject_type = ?", server.ID, "staged_config").
			Order("rowid").Pluck("event", &actual).Error)
		require.Equal(t, events, actual)
	}

	// Docker is unavailable, so the normal due tick rejects publication
	// before any external mutation. The compensating audit insert also fails.
	scheduler.checkAndRunDueTasks()
	assertState("new", 1, activity.EventStagedConfigApply)
	require.Equal(t, publicationRecoveryMaxRetries, scheduler.publicationRecoveryRetries)
	firstRetry := scheduler.publicationRecoveryNext

	// A failure still unresolved at the first recovery attempt consumes
	// one retry. Sweeping the same retained batch must leave that budget alone.
	scheduler.retryStagedPublications(ctx, firstRetry)
	require.Equal(t, 1, recoveries)
	require.Equal(t, publicationRecoveryMaxRetries-1, scheduler.publicationRecoveryRetries)
	nextRetry := scheduler.publicationRecoveryNext
	scheduler.applyDueStagedConfigs(ctx)
	require.Equal(t, publicationRecoveryMaxRetries-1, scheduler.publicationRecoveryRetries)
	require.Equal(t, nextRetry, scheduler.publicationRecoveryNext)
	assertState("new", 1, activity.EventStagedConfigApply)

	require.NoError(t, store.DB().Exec("DROP TRIGGER reject_revert").Error)
	scheduler.retryStagedPublications(ctx, nextRetry)
	require.Equal(t, 2, recoveries)
	require.Zero(t, scheduler.publicationRecoveryRetries)
	assertState("old", 0, activity.EventStagedConfigApply, activity.EventStagedConfigRevert)

	published := 0
	publish := func(context.Context, *storage.Server, staging.Plan) error {
		published++
		return nil
	}
	require.NoError(t, staging.Sweep(ctx, store, nil, time.Now(), nil, publish))
	require.NoError(t, staging.Sweep(ctx, store, nil, time.Now(), nil, publish))
	require.Equal(t, 1, published, "the compensated batch is applied once")
	assertState("new", 0, activity.EventStagedConfigApply, activity.EventStagedConfigRevert, activity.EventStagedConfigApply)
}
