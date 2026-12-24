// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package staging

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/athNdev/carbon-panel/internal/activity"
	"github.com/athNdev/carbon-panel/internal/auth"
	"github.com/athNdev/carbon-panel/internal/config"
	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestDecide(t *testing.T) {
	now := time.Date(2026, 10, 28, 12, 0, 0, 0, time.UTC)
	past := now.Add(-time.Minute)
	future := now.Add(time.Hour)
	shortIdle := now.Add(-5 * time.Minute)
	longIdle := now.Add(-11 * time.Minute)

	if got := Decide(now, storage.ServerUpdateBatch{Window: string(storage.UpdateWindowNextRestart)}, PlayerSample{}); got.Due {
		t.Fatal("next restart is not due from the clock")
	}
	if got := Decide(now, storage.ServerUpdateBatch{Window: string(storage.UpdateWindowAtTime), ApplyAt: &future}, PlayerSample{}); got.Due {
		t.Fatal("a future timestamp is not due")
	}
	if got := Decide(now, storage.ServerUpdateBatch{Window: string(storage.UpdateWindowAtTime), ApplyAt: &past}, PlayerSample{}); !got.Due {
		t.Fatal("a missed timestamp fires once")
	}
	if got := Decide(now, storage.ServerUpdateBatch{Window: string(storage.UpdateWindowIdle), IdleMinutes: 10}, PlayerSample{}); got.Due || got.SetIdle {
		t.Fatal("idle does not start without a player provider")
	}
	reset := Decide(now, storage.ServerUpdateBatch{Window: string(storage.UpdateWindowIdle), IdleMinutes: 10, IdleSince: &shortIdle}, PlayerSample{Known: true, Count: 2})
	if reset.Due || !reset.SetIdle || reset.IdleSince != nil {
		t.Fatalf("a player joining clears idle time, got %+v", reset)
	}
	started := Decide(now, storage.ServerUpdateBatch{Window: string(storage.UpdateWindowIdle), IdleMinutes: 10}, PlayerSample{Known: true, Count: 0})
	if started.Due || !started.SetIdle || started.IdleSince == nil {
		t.Fatalf("the first empty reading starts the idle clock, got %+v", started)
	}
	waiting := Decide(now, storage.ServerUpdateBatch{Window: string(storage.UpdateWindowIdle), IdleMinutes: 10, IdleSince: &shortIdle}, PlayerSample{Known: true, Count: 0})
	if waiting.Due {
		t.Fatal("five minutes of a ten minute window is not enough")
	}
	ready := Decide(now, storage.ServerUpdateBatch{Window: string(storage.UpdateWindowIdle), IdleMinutes: 10, IdleSince: &longIdle}, PlayerSample{Known: true, Count: 0})
	if !ready.Due {
		t.Fatal("idle minutes elapsed")
	}
}

func TestPlanFor(t *testing.T) {
	running := PlanFor(storage.StatusRunning, false)
	if !running.SaveAll || !running.Restart || running.Recreate || !running.StartAfter {
		t.Fatalf("running files restart once, got %+v", running)
	}
	runningCfg := PlanFor(storage.StatusRunning, true)
	if !runningCfg.Recreate || runningCfg.Restart || !runningCfg.StartAfter {
		t.Fatalf("running config recreates, got %+v", runningCfg)
	}
	frozen := PlanFor(storage.StatusPaused, false)
	if frozen.SaveAll || !frozen.Restart || !frozen.StartAfter {
		t.Fatalf("freeze gets a real stop and start, got %+v", frozen)
	}
	asleep := PlanFor(storage.StatusDeepSleep, true)
	if !asleep.Recreate || asleep.StartAfter || asleep.Restart {
		t.Fatalf("deep sleep stays stopped, got %+v", asleep)
	}
	filesOnly := PlanFor(storage.StatusDeepSleep, false)
	if filesOnly.TouchesContainer() {
		t.Fatalf("deep sleep file commit does not start the JVM, got %+v", filesOnly)
	}
}

func TestSweepPublishesDueBatchAndLeavesFutureBatch(t *testing.T) {
	ctx := context.Background()
	store, data := newStageStore(t)
	server := &storage.Server{ID: "due", Name: "due", DataPath: data, Status: storage.StatusDeepSleep}
	require.NoError(t, store.CreateServer(ctx, server))
	require.NoError(t, os.WriteFile(filepath.Join(data, "keep.txt"), []byte("old"), 0o644))

	when := time.Now().Add(-time.Minute).UTC()
	batchID := openBatch(t, store, server.ID, storage.UpdateWindowAtTime, &when, 0)
	stageFile(t, store, data, batchID, server.ID, "keep.txt", "new")

	futureServer := &storage.Server{ID: "later", Name: "later", DataPath: t.TempDir(), Status: storage.StatusRunning}
	require.NoError(t, store.CreateServer(ctx, futureServer))
	later := time.Now().Add(time.Hour).UTC()
	futureBatch := openBatch(t, store, futureServer.ID, storage.UpdateWindowAtTime, &later, 0)
	require.NoError(t, os.WriteFile(filepath.Join(futureServer.DataPath, "keep.txt"), []byte("stay"), 0o644))
	stageFile(t, store, futureServer.DataPath, futureBatch, futureServer.ID, "keep.txt", "nope")

	var published []Plan
	err := Sweep(ctx, store, nil, time.Now(), nil, func(_ context.Context, got *storage.Server, plan Plan) error {
		published = append(published, plan)
		require.Equal(t, "due", got.ID)
		return nil
	})
	require.NoError(t, err)
	require.Empty(t, published, "deep sleep does not restart")

	got, err := os.ReadFile(filepath.Join(data, "keep.txt"))
	require.NoError(t, err)
	require.Equal(t, "new", string(got))
	stored, err := store.GetServer(ctx, server.ID)
	require.NoError(t, err)
	require.Equal(t, storage.StatusDeepSleep, stored.Status)
	rows, err := store.ListStagedContent(ctx, server.ID)
	require.NoError(t, err)
	require.Empty(t, rows)
	open, err := store.OpenUpdateBatch(ctx, server.ID)
	require.NoError(t, err)
	require.Nil(t, open)

	untouched, err := os.ReadFile(filepath.Join(futureServer.DataPath, "keep.txt"))
	require.NoError(t, err)
	require.Equal(t, "stay", string(untouched))
	still, err := store.OpenUpdateBatch(ctx, futureServer.ID)
	require.NoError(t, err)
	require.NotNil(t, still)
}

func TestApplyRollsBackWhenPublishFails(t *testing.T) {
	ctx := context.Background()
	store, data := newStageStore(t)
	server := &storage.Server{ID: "run", Name: "run", DataPath: data, Status: storage.StatusRunning, ContainerID: "c1"}
	require.NoError(t, store.CreateServer(ctx, server))
	require.NoError(t, os.WriteFile(filepath.Join(data, "keep.txt"), []byte("old"), 0o644))
	when := time.Now().Add(-time.Minute).UTC()
	batchID := openBatch(t, store, server.ID, storage.UpdateWindowAtTime, &when, 0)
	stageFile(t, store, data, batchID, server.ID, "keep.txt", "new")

	err := Sweep(ctx, store, nil, time.Now(), nil, func(context.Context, *storage.Server, Plan) error {
		return os.ErrClosed
	})
	require.Error(t, err)
	got, readErr := os.ReadFile(filepath.Join(data, "keep.txt"))
	require.NoError(t, readErr)
	require.Equal(t, "old", string(got))
	open, err := store.OpenUpdateBatch(ctx, server.ID)
	require.NoError(t, err)
	require.NotNil(t, open)
	rows, err := store.ListStagedContent(ctx, server.ID)
	require.NoError(t, err)
	require.Len(t, rows, 1)
}

func TestApplyStopsBeforeRestartWhenConfigMoved(t *testing.T) {
	ctx := context.Background()
	store, data := newStageStore(t)
	server := &storage.Server{ID: "moved", Name: "moved", DataPath: data, Status: storage.StatusRunning, ContainerID: "c1"}
	require.NoError(t, store.CreateServer(ctx, server))
	require.NoError(t, store.DB().Create(&storage.ServerConfig{ID: server.ID, ServerID: server.ID}).Error)
	when := time.Now().Add(-time.Minute).UTC()
	_, err := store.StageServerConfigUpdate(ctx, server.ID, map[string]any{"motd": "staged"}, storage.UpdateWindowAtTime, &when, 0)
	require.NoError(t, err)
	require.NoError(t, store.DB().Model(&storage.ServerConfig{}).Where("server_id = ?", server.ID).Update("motd", "someone-else").Error)
	require.NoError(t, os.WriteFile(filepath.Join(data, "keep.txt"), []byte("old"), 0o644))
	batch, err := store.OpenUpdateBatch(ctx, server.ID)
	require.NoError(t, err)
	stageFile(t, store, data, batch.ID, server.ID, "keep.txt", "new")

	published := false
	err = Sweep(ctx, store, nil, time.Now(), nil, func(context.Context, *storage.Server, Plan) error {
		published = true
		return nil
	})
	require.ErrorIs(t, err, storage.ErrStagedConfigMoved)
	require.False(t, published)
	var activityCount int64
	require.NoError(t, store.DB().Model(&storage.ActivityLog{}).Where("server_id = ?", server.ID).Count(&activityCount).Error)
	require.Zero(t, activityCount, "a conflict before the first write has no config mutation to audit")
	got, readErr := os.ReadFile(filepath.Join(data, "keep.txt"))
	require.NoError(t, readErr)
	require.Equal(t, "old", string(got))
}

func TestApplyBatchKeepsConfigRetryableAfterPublishFailure(t *testing.T) {
	ctx := context.Background()
	store, data := newStageStore(t)
	server := &storage.Server{ID: "retry", Name: "retry", DataPath: data, Status: storage.StatusRunning, ContainerID: "c1"}
	require.NoError(t, store.CreateServer(ctx, server))
	require.NoError(t, store.DB().Create(&storage.ServerConfig{ID: server.ID, ServerID: server.ID}).Error)
	require.NoError(t, os.WriteFile(filepath.Join(data, "keep.txt"), []byte("old"), 0o644))
	when := time.Now().Add(-time.Minute).UTC()
	_, err := store.StageServerConfigUpdate(ctx, server.ID, map[string]any{"motd": "new"}, storage.UpdateWindowAtTime, &when, 0)
	require.NoError(t, err)
	batch, err := store.OpenUpdateBatch(ctx, server.ID)
	require.NoError(t, err)
	require.NotNil(t, batch)
	stageFile(t, store, data, batch.ID, server.ID, "keep.txt", "new")

	err = Sweep(ctx, store, nil, time.Now(), nil, func(context.Context, *storage.Server, Plan) error {
		return os.ErrClosed
	})
	require.Error(t, err)

	body, readErr := os.ReadFile(filepath.Join(data, "keep.txt"))
	require.NoError(t, readErr)
	require.Equal(t, "old", string(body))
	cfg, err := store.GetServerConfig(ctx, server.ID)
	require.NoError(t, err)
	if cfg.MOTD != nil {
		require.NotEqual(t, "new", *cfg.MOTD)
	}
	open, err := store.OpenUpdateBatch(ctx, server.ID)
	require.NoError(t, err)
	require.NotNil(t, open)
	configs, err := store.ListBatchConfig(ctx, open.ID)
	require.NoError(t, err)
	require.Len(t, configs, 1)
	require.Equal(t, storage.StagedStatusStaged, configs[0].Status)
	rows, err := store.ListStagedContent(ctx, server.ID)
	require.NoError(t, err)
	require.Len(t, rows, 1)

	require.NoError(t, Sweep(ctx, store, nil, time.Now(), nil, func(context.Context, *storage.Server, Plan) error {
		return nil
	}))
	cfg, err = store.GetServerConfig(ctx, server.ID)
	require.NoError(t, err)
	require.NotNil(t, cfg.MOTD)
	require.Equal(t, "new", *cfg.MOTD)
	body, err = os.ReadFile(filepath.Join(data, "keep.txt"))
	require.NoError(t, err)
	require.Equal(t, "new", string(body))
	open, err = store.OpenUpdateBatch(ctx, server.ID)
	require.NoError(t, err)
	require.Nil(t, open)
}

func TestStagedConfigApplyWritesAuditRow(t *testing.T) {
	ctx := context.Background()
	store, data := newStageStore(t)
	server := &storage.Server{ID: "config-audit", Name: "config-audit", DataPath: data, Status: storage.StatusRunning, ContainerID: "c1"}
	require.NoError(t, store.CreateServer(ctx, server))
	require.NoError(t, store.DB().Create(&storage.ServerConfig{ID: server.ID, ServerID: server.ID}).Error)
	when := time.Now().Add(-time.Minute).UTC()
	staged, err := store.StageServerConfigUpdate(ctx, server.ID, map[string]any{"motd": "new value"}, storage.UpdateWindowAtTime, &when, 0)
	require.NoError(t, err)

	// The background sweep commits the configuration, then compensates a
	// definite publication failure. Neither transition has a human actor.
	publishErr := errors.New("container publish failed")
	err = Sweep(ctx, store, nil, time.Now(), nil, func(context.Context, *storage.Server, Plan) error { return publishErr })
	require.ErrorIs(t, err, publishErr)
	var rows []storage.ActivityLog
	readActivity := func() {
		t.Helper()
		require.NoError(t, store.DB().Where("server_id = ?", server.ID).Order("rowid").Find(&rows).Error)
	}
	readActivity()
	require.Len(t, rows, 2)
	require.Equal(t, activity.EventStagedConfigApply, rows[0].Event)
	require.Equal(t, activity.EventStagedConfigRevert, rows[1].Event)
	for _, row := range rows {
		require.Empty(t, row.ActorID)
		require.Empty(t, row.ActorName)
	}

	// A successful retry preserves its own execution identity. A later sweep
	// over the closed batch must not emit any additional rows.
	ctx = auth.WithUser(ctx, &auth.AuthenticatedUser{ID: "operator-id", Username: "operator"})
	publish := func(context.Context, *storage.Server, Plan) error { return nil }
	require.NoError(t, Sweep(ctx, store, nil, time.Now(), nil, publish))
	require.NoError(t, Sweep(ctx, store, nil, time.Now(), nil, publish))
	readActivity()
	require.Len(t, rows, 3)
	require.Equal(t, activity.EventStagedConfigApply, rows[2].Event)
	require.Equal(t, "operator-id", rows[2].ActorID)
	require.Equal(t, "operator", rows[2].ActorName)
	for _, row := range rows {
		require.Equal(t, "staged_config", row.SubjectTyp)
		require.Equal(t, staged.ID, row.SubjectID)
		require.JSONEq(t, `{"batch_id":"`+staged.BatchID+`"}`, row.Properties)
	}
}

func TestSweepRetryAfterPartialSuccessDoesNotRepublish(t *testing.T) {
	ctx := context.Background()
	store, data := newStageStore(t)
	server := &storage.Server{ID: "partial", Name: "partial", DataPath: data, Status: storage.StatusRunning, ContainerID: "c1"}
	require.NoError(t, store.CreateServer(ctx, server))
	require.NoError(t, store.DB().Create(&storage.ServerConfig{ID: server.ID, ServerID: server.ID}).Error)
	require.NoError(t, os.WriteFile(filepath.Join(data, "keep.txt"), []byte("old"), 0o644))
	when := time.Now().Add(-time.Minute).UTC()
	_, err := store.StageServerConfigUpdate(ctx, server.ID, map[string]any{"motd": "new"}, storage.UpdateWindowAtTime, &when, 0)
	require.NoError(t, err)
	batch, err := store.OpenUpdateBatch(ctx, server.ID)
	require.NoError(t, err)
	require.NotNil(t, batch)
	stageFile(t, store, data, batch.ID, server.ID, "keep.txt", "new")
	stagedPath := filepath.Join(data, ".carbon-panel", "staged", server.ID+"-keep.txt", "keep.txt")
	require.FileExists(t, stagedPath)

	// Publication succeeds, but the first attempt's final bookkeeping fails,
	// leaving the batch open after a completed restart/recreate.
	closeFailures := 1
	require.NoError(t, store.DB().Callback().Update().Before("gorm:update").Register("oss282-close-once", func(tx *gorm.DB) {
		if _, ok := tx.Statement.Model.(*storage.ServerUpdateBatch); !ok || closeFailures == 0 {
			return
		}
		closeFailures--
		_ = tx.AddError(errors.New("injected batch close failure"))
	}))

	publishes := 0
	publish := func(context.Context, *storage.Server, Plan) error {
		publishes++
		return nil
	}
	require.Error(t, Sweep(ctx, store, nil, time.Now(), nil, publish))
	require.Equal(t, 1, publishes)
	open, err := store.OpenUpdateBatch(ctx, server.ID)
	require.NoError(t, err)
	require.NotNil(t, open, "failed finalization leaves the batch open")

	// The real retry entry point must finish bookkeeping without publishing again.
	require.NoError(t, Sweep(ctx, store, nil, time.Now(), nil, publish))
	require.Equal(t, 1, publishes, "completed publication must not be repeated")

	cfg, err := store.GetServerConfig(ctx, server.ID)
	require.NoError(t, err)
	require.NotNil(t, cfg.MOTD)
	require.Equal(t, "new", *cfg.MOTD)
	body, err := os.ReadFile(filepath.Join(data, "keep.txt"))
	require.NoError(t, err)
	require.Equal(t, "new", string(body))
	require.FileExists(t, stagedPath, "staged bytes survive partial success and retry")
	open, err = store.OpenUpdateBatch(ctx, server.ID)
	require.NoError(t, err)
	require.Nil(t, open)
	require.NoDirExists(t, filepath.Join(data, ".carbon-panel", "undo", batch.ID))
}

func TestApplyBatchReconcilesExistingRolledBackConfig(t *testing.T) {
	ctx := context.Background()
	store, data := newStageStore(t)
	server := &storage.Server{ID: "reconcile", Name: "reconcile", DataPath: data, Status: storage.StatusDeepSleep}
	require.NoError(t, store.CreateServer(ctx, server))
	require.NoError(t, store.DB().Create(&storage.ServerConfig{ID: server.ID, ServerID: server.ID}).Error)
	when := time.Now().Add(-time.Minute).UTC()
	staged, err := store.StageServerConfigUpdate(ctx, server.ID, map[string]any{"motd": "new"}, storage.UpdateWindowAtTime, &when, 0)
	require.NoError(t, err)
	batch, err := store.OpenUpdateBatch(ctx, server.ID)
	require.NoError(t, err)
	require.NotNil(t, batch)
	require.NoError(t, store.DB().Model(&storage.StagedConfigChange{}).Where("id = ?", staged.ID).
		Updates(map[string]any{"status": string(storage.StagedStatusRolledBack), "rolled_back_at": time.Now()}).Error)

	require.NoError(t, Sweep(ctx, store, nil, time.Now(), nil, func(context.Context, *storage.Server, Plan) error { return nil }))
	cfg, err := store.GetServerConfig(ctx, server.ID)
	require.NoError(t, err)
	require.NotNil(t, cfg.MOTD)
	require.Equal(t, "new", *cfg.MOTD)
	open, err := store.OpenUpdateBatch(ctx, server.ID)
	require.NoError(t, err)
	require.Nil(t, open)
}

func TestIdleClockSurvivesAndDoesNotFireEarly(t *testing.T) {
	ctx := context.Background()
	store, data := newStageStore(t)
	server := &storage.Server{ID: "idle", Name: "idle", DataPath: data, Status: storage.StatusPaused, ContainerID: "c1"}
	require.NoError(t, store.CreateServer(ctx, server))
	batch := openBatch(t, store, server.ID, storage.UpdateWindowIdle, nil, 10)
	stageFile(t, store, data, batch, server.ID, "keep.txt", "later")

	now := time.Now().UTC()
	require.NoError(t, Sweep(ctx, store, nil, now, func(string) (int, bool) { return 0, true }, nil))
	stored, err := store.OpenUpdateBatch(ctx, server.ID)
	require.NoError(t, err)
	require.NotNil(t, stored.IdleSince)
	require.NoFileExists(t, filepath.Join(data, "keep.txt"))

	require.NoError(t, Sweep(ctx, store, nil, now.Add(9*time.Minute), func(string) (int, bool) { return 0, true }, func(context.Context, *storage.Server, Plan) error {
		t.Fatal("idle window fired early")
		return nil
	}))

	var plan Plan
	require.NoError(t, Sweep(ctx, store, nil, now.Add(10*time.Minute), func(string) (int, bool) { return 0, true }, func(_ context.Context, _ *storage.Server, got Plan) error {
		plan = got
		return nil
	}))
	require.True(t, plan.Restart)
	require.True(t, plan.StartAfter)
	require.False(t, plan.SaveAll)
	body, err := os.ReadFile(filepath.Join(data, "keep.txt"))
	require.NoError(t, err)
	require.Equal(t, "later", string(body))
}

func TestNextRestartContentIsNotAppliedByTheSweep(t *testing.T) {
	ctx := context.Background()
	store, data := newStageStore(t)
	server := &storage.Server{ID: "next", Name: "next", DataPath: data, Status: storage.StatusRunning, ContainerID: "c1"}
	require.NoError(t, store.CreateServer(ctx, server))
	batch := openBatch(t, store, server.ID, storage.UpdateWindowNextRestart, nil, 0)
	stageFile(t, store, data, batch, server.ID, "mod.jar", "bytes")

	require.NoError(t, Sweep(ctx, store, nil, time.Now(), nil, func(context.Context, *storage.Server, Plan) error {
		t.Fatal("sweep published a next-restart batch")
		return nil
	}))
	require.NoFileExists(t, filepath.Join(data, "mod.jar"))

	undo, err := CommitNextRestartFiles(ctx, store, server, nil, nil)
	require.NoError(t, err)
	require.NotNil(t, undo)
	body, err := os.ReadFile(filepath.Join(data, "mod.jar"))
	require.NoError(t, err)
	require.Equal(t, "bytes", string(body))
	require.NoError(t, undo.Undo())
	require.NoFileExists(t, filepath.Join(data, "mod.jar"))
	rows, err := store.ListStagedContent(ctx, server.ID)
	require.NoError(t, err)
	require.Len(t, rows, 1)
}

// CommitNextRestartFiles must decide the staged module recreates on the exact
// batch content it commits, not on an earlier batch load. A module staged
// between those loads would otherwise be written by commitFiles and
// applyStagedModules and only refused by the later recreate callback, which
// reintroduces the undo dependency. A nil preflight keeps the commit behavior.
func TestCommitNextRestartFilesPreflightsExactBatchContent(t *testing.T) {
	ctx := context.Background()
	store, data := newStageStore(t)
	server := &storage.Server{ID: "commit-preflight", Name: "commit-preflight", DataPath: data, Status: storage.StatusRunning}
	require.NoError(t, store.CreateServer(ctx, server))
	cfg := store.CreateDefaultServerConfig(server.ID)
	old := "old"
	cfg.MOTD = &old
	require.NoError(t, store.SaveServerConfig(ctx, cfg))
	require.NoError(t, os.WriteFile(filepath.Join(data, "keep.txt"), []byte("old"), 0o644))
	batchID := openBatch(t, store, server.ID, storage.UpdateWindowNextRestart, nil, 0)
	require.NoError(t, store.DB().Create(&storage.Module{
		ID: "mod-commit", Name: "extension", ServerID: server.ID, TemplateID: "tpl",
		NodeID: "local", Status: storage.ModuleStatusRunning, Memory: 512,
	}).Error)
	_, err := StageModuleChange(ctx, store, server, "mod-commit", "restart", true,
		map[string]ModuleField{"memory": {Base: 512, Value: 1024}})
	require.NoError(t, err)
	_, err = store.StageConfigChange(ctx, server.ID, map[string]any{"motd": "staged"}, storage.StagedApplyOnRestart, "")
	require.NoError(t, err)
	stageFile(t, store, data, batchID, server.ID, "keep.txt", "new")

	denial := errors.New("host-extension approval is missing")
	var checked []string
	recreates := 0
	undo, err := CommitNextRestartFiles(ctx, store, server, func(context.Context, string) error {
		recreates++
		return nil
	}, func(_ context.Context, moduleID string) error {
		checked = append(checked, moduleID)
		return denial
	})
	require.Nil(t, undo)
	require.ErrorIs(t, err, denial)
	require.Equal(t, []string{"mod-commit"}, checked, "the preflight inspects the content this call commits")
	require.Zero(t, recreates, "a denial must stop before the recreate callback")

	body, readErr := os.ReadFile(filepath.Join(data, "keep.txt"))
	require.NoError(t, readErr)
	require.Equal(t, "old", string(body), "a denial happens before the first live file write")
	live, modErr := store.GetModule(ctx, "mod-commit")
	require.NoError(t, modErr)
	require.Equal(t, 512, live.Memory, "a denial leaves the live module row untouched")
	liveCfg, cfgErr := store.GetServerConfig(ctx, server.ID)
	require.NoError(t, cfgErr)
	require.NotNil(t, liveCfg.MOTD)
	require.Equal(t, "old", *liveCfg.MOTD, "a denial leaves the live config row untouched")
	open, openErr := store.OpenUpdateBatch(ctx, server.ID)
	require.NoError(t, openErr)
	require.NotNil(t, open, "the batch stays open for a later grant or retry")
	configs, configErr := store.ListBatchConfig(ctx, open.ID)
	require.NoError(t, configErr)
	require.Len(t, configs, 1)
	require.Equal(t, storage.StagedStatusStaged, configs[0].Status)
	stagedRows, listErr := store.ListStagedContent(ctx, server.ID)
	require.NoError(t, listErr)
	require.Len(t, stagedRows, 2, "file and module rows stay staged")

	// Control: the same batch commits when the caller has no preflight.
	undo, err = CommitNextRestartFiles(ctx, store, server, func(context.Context, string) error { return nil }, nil)
	require.NoError(t, err)
	require.NotNil(t, undo)
	body, readErr = os.ReadFile(filepath.Join(data, "keep.txt"))
	require.NoError(t, readErr)
	require.Equal(t, "new", string(body))
	live, modErr = store.GetModule(ctx, "mod-commit")
	require.NoError(t, modErr)
	require.Equal(t, 1024, live.Memory)
}

func newStageStore(t *testing.T) (*storage.Store, string) {
	t.Helper()
	dir := t.TempDir()
	store, err := storage.NewSQLiteStore(&config.Config{
		Database: config.DatabaseConfig{Path: filepath.Join(t.TempDir(), "panel.sqlite")},
	})
	require.NoError(t, err)
	require.NoError(t, store.Migrate())
	t.Cleanup(func() { _ = store.Close() })
	return store, dir
}

func openBatch(t *testing.T, store *storage.Store, serverID string, window storage.UpdateWindow, at *time.Time, idle int) string {
	t.Helper()
	batch, err := store.AddStagedContent(context.Background(), &storage.StagedContentChange{
		ServerID:   serverID,
		Kind:       storage.StagedKindFile,
		Action:     storage.StagedActionInstall,
		TargetPath: "placeholder",
		StagePath:  ".carbon-panel/staged/placeholder/placeholder",
		FileName:   "placeholder",
	})
	require.NoError(t, err)
	require.NoError(t, store.DB().Where("id = ?", batch.ID).Delete(&storage.StagedContentChange{}).Error)
	require.NoError(t, store.DB().Model(&storage.ServerUpdateBatch{}).Where("id = ?", batch.BatchID).Updates(map[string]any{
		"window":       string(window),
		"apply_at":     at,
		"idle_minutes": idle,
	}).Error)
	return batch.BatchID
}

func stageFile(t *testing.T, store *storage.Store, dataRoot, batchID, serverID, name, body string) {
	t.Helper()
	id := serverID + "-" + name
	stageRel := ".carbon-panel/staged/" + id + "/" + name
	require.NoError(t, os.MkdirAll(filepath.Join(dataRoot, ".carbon-panel", "staged", id), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dataRoot, ".carbon-panel", "staged", id, name), []byte(body), 0o644))
	require.NoError(t, store.DB().Create(&storage.StagedContentChange{
		ID:         id,
		ServerID:   serverID,
		BatchID:    batchID,
		Kind:       storage.StagedKindFile,
		Action:     storage.StagedActionInstall,
		TargetPath: name,
		StagePath:  stageRel,
		FileName:   name,
		Status:     storage.StagedStatusStaged,
	}).Error)
}
