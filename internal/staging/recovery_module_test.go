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

	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/operation"
	"github.com/stretchr/testify/require"
)

// Only a module change that recreates its container can replace a runtime whose
// identity is not recorded on the server row. An in-place module row is safe to
// restore after an uncertain publication proved the original server container
// stayed put; a recreate case must still retain the batch for review.
func TestRecoverInterruptedPublicationGatesModuleRowsOnNeedsRecreate(t *testing.T) {
	for _, tc := range []struct {
		name          string
		needsRecreate bool
	}{
		{name: "in-place module restores", needsRecreate: false},
		{name: "recreate module retains", needsRecreate: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			store, data := newStageStore(t)
			key := "in-place"
			if tc.needsRecreate {
				key = "recreate"
			}
			moduleID := "module-" + key
			server := &storage.Server{
				ID: "module-gate-" + key, Name: tc.name, DataPath: data,
				Status: storage.StatusRunning, ContainerID: "old",
			}
			require.NoError(t, store.CreateServer(ctx, server))
			require.NoError(t, store.DB().Create(&storage.Module{
				ID: moduleID, Name: "module", ServerID: server.ID, TemplateID: "tpl",
				NodeID: "local", Status: storage.ModuleStatusRunning, Config: "old", Memory: 512,
			}).Error)

			_, err := StageModuleChange(ctx, store, server, moduleID, "config", tc.needsRecreate,
				map[string]ModuleField{"config": {Base: "old", Value: "new"}})
			require.NoError(t, err)
			batch, err := store.OpenUpdateBatch(ctx, server.ID)
			require.NoError(t, err)
			require.NotNil(t, batch)

			// The publisher applied the live module row and then timed out, so
			// recovery must decide from the observed server identity.
			err = ApplyBatch(ctx, store, nil, server, *batch, func(context.Context, *storage.Server, Plan) error {
				return UncertainPublishError(errors.New("docker request timed out after the replacement may have been accepted"))
			})
			require.Error(t, err)
			applied, err := store.GetModule(ctx, moduleID)
			require.NoError(t, err)
			require.Equal(t, "new", applied.Config, "the live row holds the staged value")

			summary, err := RecoverInterruptedPublications(ctx, store, fixedObserve{observed: operation.Observed{
				Exists: true, Running: true, ContainerID: "old",
			}}, nil)
			require.NoError(t, err)

			live, err := store.GetModule(ctx, moduleID)
			require.NoError(t, err)
			rows, err := store.ListBatchContent(ctx, batch.ID)
			require.NoError(t, err)
			open, err := store.OpenUpdateBatch(ctx, server.ID)
			require.NoError(t, err)
			active, err := store.ListActiveServerOperations(ctx)
			require.NoError(t, err)

			if tc.needsRecreate {
				require.Equal(t, 1, summary.NeedsReview)
				require.Zero(t, summary.Retried)
				require.Equal(t, "new", live.Config, "a recreated module runtime must not be restored under it")
				require.Len(t, rows, 1)
				require.Equal(t, storage.StagedStatusStaged, rows[0].Status)
				require.NotNil(t, open, "the recreate batch stays retained")
				require.Len(t, active, 1, "the review lock stays held")
				return
			}

			require.Equal(t, 1, summary.Retried)
			require.Zero(t, summary.NeedsReview)
			require.Equal(t, "old", live.Config, "an in-place module row is safe to restore")
			require.Len(t, rows, 1)
			require.Equal(t, storage.StagedStatusStaged, rows[0].Status)
			require.NotNil(t, open, "the compensated batch remains retryable")
			require.Empty(t, active, "a definite baseline observation releases the journal lock")
		})
	}
}

// A compensation can restore a module row and then fail at a later step. The
// bounded retry must treat the already-restored field as compensated instead of
// refusing, and still finish by releasing the review lock.
func TestRecoverInterruptedPublicationFinishesPartialModuleCompensation(t *testing.T) {
	ctx := context.Background()
	store, data := newStageStore(t)
	server, batch, batchID := seededPublicBatch(t, ctx, store, data, "partial-module", "old")
	moduleID := "partial-module-row"
	require.NoError(t, store.DB().Create(&storage.Module{
		ID: moduleID, Name: "module", ServerID: server.ID, TemplateID: "tpl",
		NodeID: "local", Status: storage.ModuleStatusRunning, Config: "old", Memory: 512,
	}).Error)
	_, err := StageModuleChange(ctx, store, server, moduleID, "config", false,
		map[string]ModuleField{"config": {Base: "old", Value: "new"}})
	require.NoError(t, err)

	// The publisher applied both the module row and the file, then timed out.
	require.Error(t, ApplyBatch(ctx, store, nil, server, *batch, func(context.Context, *storage.Server, Plan) error {
		return UncertainPublishError(errors.New("docker request timed out after the replacement may have been accepted"))
	}))
	applied, err := store.GetModule(ctx, moduleID)
	require.NoError(t, err)
	require.Equal(t, "new", applied.Config)

	// Make the snapshot restore fail after the module row was put back. This is
	// the partial compensation the bounded retry has to finish.
	backup := filepath.Join(data, ".carbon-panel", "undo", batchID, "000000.data")
	require.FileExists(t, backup)
	require.NoError(t, os.Remove(backup))

	observer := fixedObserve{observed: operation.Observed{Exists: true, Running: true, ContainerID: "old"}}
	summary, err := RecoverInterruptedPublications(ctx, store, observer, nil)
	require.NoError(t, err)
	require.Equal(t, 1, summary.NeedsReview)
	restored, err := store.GetModule(ctx, moduleID)
	require.NoError(t, err)
	require.Equal(t, "old", restored.Config, "the first attempt compensated the module row")

	// Repair the snapshot and retry. The module row is already at its base
	// value, so the second compensation must be a no-op for that row and reach
	// the recovery advance instead of demanding manual review.
	require.NoError(t, os.WriteFile(backup, []byte("old"), 0o600))
	summary, err = RecoverInterruptedPublications(ctx, store, observer, nil)
	require.NoError(t, err)
	require.Equal(t, 1, summary.Retried, "the retry must finish the partial compensation instead of refusing")
	require.Zero(t, summary.NeedsReview, "an already-compensated module row is not a manual-review case")

	restored, err = store.GetModule(ctx, moduleID)
	require.NoError(t, err)
	require.Equal(t, "old", restored.Config)
	body, err := os.ReadFile(filepath.Join(data, "keep.txt"))
	require.NoError(t, err)
	require.Equal(t, "old", string(body), "the retry finished the snapshot restore")
	open, err := store.OpenUpdateBatch(ctx, server.ID)
	require.NoError(t, err)
	require.NotNil(t, open, "the compensated batch remains retryable")
	rows, err := store.ListBatchContent(ctx, batchID)
	require.NoError(t, err)
	require.Len(t, rows, 2)
	for _, row := range rows {
		require.Equal(t, storage.StagedStatusStaged, row.Status)
	}
	active, err := store.ListActiveServerOperations(ctx)
	require.NoError(t, err)
	require.Empty(t, active, "the finished compensation releases the review lock")
}

// A live module field that matches neither the staged value nor the recorded
// base is an unrelated later change. Compensation must keep refusing instead of
// overwriting it, and the review lock must stay held.
func TestRecoverInterruptedPublicationRefusesUnknownModuleField(t *testing.T) {
	ctx := context.Background()
	store, data := newStageStore(t)
	server, batch, batchID := seededPublicBatch(t, ctx, store, data, "unknown-module", "old")
	moduleID := "unknown-module-row"
	require.NoError(t, store.DB().Create(&storage.Module{
		ID: moduleID, Name: "module", ServerID: server.ID, TemplateID: "tpl",
		NodeID: "local", Status: storage.ModuleStatusRunning, Config: "old", Memory: 512,
	}).Error)
	_, err := StageModuleChange(ctx, store, server, moduleID, "config", false,
		map[string]ModuleField{"config": {Base: "old", Value: "new"}})
	require.NoError(t, err)
	require.Error(t, ApplyBatch(ctx, store, nil, server, *batch, func(context.Context, *storage.Server, Plan) error {
		return UncertainPublishError(errors.New("docker request timed out after the replacement may have been accepted"))
	}))

	// An operator changed the live row after the uncertain publication.
	changed, err := store.GetModule(ctx, moduleID)
	require.NoError(t, err)
	changed.Config = "manual"
	require.NoError(t, store.UpdateModule(ctx, changed))

	summary, err := RecoverInterruptedPublications(ctx, store, fixedObserve{observed: operation.Observed{
		Exists: true, Running: true, ContainerID: "old",
	}}, nil)
	require.NoError(t, err)
	require.Equal(t, 1, summary.NeedsReview)
	require.Zero(t, summary.Retried)
	live, err := store.GetModule(ctx, moduleID)
	require.NoError(t, err)
	require.Equal(t, "manual", live.Config, "an unrelated later change must not be overwritten")
	open, err := store.OpenUpdateBatch(ctx, server.ID)
	require.NoError(t, err)
	require.NotNil(t, open, "the batch stays retained for review")
	rows, err := store.ListBatchContent(ctx, batchID)
	require.NoError(t, err)
	require.Len(t, rows, 2)
	for _, row := range rows {
		require.Equal(t, storage.StagedStatusStaged, row.Status)
	}
	active, err := store.ListActiveServerOperations(ctx)
	require.NoError(t, err)
	require.Len(t, active, 1, "the review lock stays held")
}

// The normal recovery entry point reads every staged module payload before it
// decides whether compensation is safe. A payload that cannot be read while the
// module only needs an in-place change must fail closed there: nothing live is
// restored, the snapshot and batch are retained, and the journal row stays
// active instead of being advanced. Reading the row back by id makes the lock
// assertion meaningful, because the sweep does write this table on the error
// path (it records the review note).
func TestRecoverInterruptedPublicationsFailsClosedOnUnreadableModulePayload(t *testing.T) {
	for _, tc := range []struct {
		name      string
		damage    func(*testing.T, string)
		wantInErr string
	}{
		{name: "missing", damage: func(t *testing.T, path string) {
			require.NoError(t, os.Remove(path))
		}, wantInErr: "module.json"},
		{name: "corrupt", damage: func(t *testing.T, path string) {
			require.NoError(t, os.WriteFile(path, []byte("{"), 0o600))
		}, wantInErr: "JSON"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			store, data := newStageStore(t)
			server, batch, batchID := seededPublicBatch(t, ctx, store, data, "entry-payload-"+tc.name, "old")
			moduleID := "entry-payload-module-" + tc.name
			require.NoError(t, store.DB().Create(&storage.Module{
				ID: moduleID, Name: "module", ServerID: server.ID, TemplateID: "tpl",
				NodeID: "local", Status: storage.ModuleStatusRunning, Config: "old", Memory: 512,
			}).Error)
			_, err := StageModuleChange(ctx, store, server, moduleID, "config", false,
				map[string]ModuleField{"config": {Base: "old", Value: "new"}})
			require.NoError(t, err)
			require.Error(t, ApplyBatch(ctx, store, nil, server, *batch, func(context.Context, *storage.Server, Plan) error {
				return UncertainPublishError(errors.New("docker request timed out after the replacement may have been accepted"))
			}))

			rows, err := store.ListBatchContent(ctx, batchID)
			require.NoError(t, err)
			var stagePath string
			for _, row := range rows {
				if row.Kind == storage.StagedKindModule {
					stagePath = row.StagePath
				}
			}
			require.NotEmpty(t, stagePath)
			tc.damage(t, filepath.Join(data, filepath.FromSlash(stagePath)))

			before, err := store.ListActiveServerOperations(ctx)
			require.NoError(t, err)
			require.Len(t, before, 1)
			require.Equal(t, storage.ServerOperationExecuting, before[0].Phase)

			summary, err := RecoverInterruptedPublications(ctx, store, fixedObserve{observed: operation.Observed{
				Exists: true, Running: true, ContainerID: "old",
			}}, nil)
			require.NoError(t, err)
			require.Equal(t, 1, summary.Scanned)
			require.Equal(t, 1, summary.NeedsReview, "the unreadable payload must surface as a review error")
			require.Zero(t, summary.Retried)
			require.Zero(t, summary.Completed)

			live, err := store.GetModule(ctx, moduleID)
			require.NoError(t, err)
			require.Equal(t, "new", live.Config, "an unreadable payload must not restore the row")
			body, err := os.ReadFile(filepath.Join(data, "keep.txt"))
			require.NoError(t, err)
			require.Equal(t, "new", string(body), "an unreadable payload must not restore live files")
			require.DirExists(t, filepath.Join(data, ".carbon-panel", "undo", batchID), "the snapshot is retained")
			open, err := store.OpenUpdateBatch(ctx, server.ID)
			require.NoError(t, err)
			require.NotNil(t, open, "the batch stays open")
			rows, err = store.ListBatchContent(ctx, batchID)
			require.NoError(t, err)
			require.Len(t, rows, 2)
			for _, row := range rows {
				require.Equal(t, storage.StagedStatusStaged, row.Status)
			}

			after, err := store.GetServerOperation(ctx, before[0].ID)
			require.NoError(t, err, "the journal row is genuinely read back")
			require.NotNil(t, after.ActiveServer, "the journal lock stays held")
			require.Equal(t, before[0].Phase, after.Phase, "the failed recovery does not advance the phase")
			require.Equal(t, storage.ServerOperationExecuting, after.Phase)
			require.Equal(t, before[0].ContainerID, after.ContainerID)
			require.Contains(t, after.LastError, operation.UncertainOutcomeMarker,
				"the normal entry reviewed and retained the journal row")
			require.Contains(t, after.LastError, tc.wantInErr,
				"the review note records the payload read failure, not a later compensation error")
		})
	}
}

// One staged field can still need restoring while another is already at its
// recorded base (so compensation passes a partial map to assignModuleFields)
// and an unrelated operator change sits in the same row. Only the field that
// still holds the staged value may be written.
func TestRecoverInterruptedPublicationRestoresOnlyMovedModuleFields(t *testing.T) {
	ctx := context.Background()
	store, data := newStageStore(t)
	server, batch, batchID := seededPublicBatch(t, ctx, store, data, "mixed-module", "old")
	moduleID := "mixed-module-row"
	require.NoError(t, store.DB().Create(&storage.Module{
		ID: moduleID, Name: "module", ServerID: server.ID, TemplateID: "tpl",
		NodeID: "local", Status: storage.ModuleStatusRunning,
		Config: "old", EnvOverrides: "env-old", Memory: 512,
	}).Error)
	_, err := StageModuleChange(ctx, store, server, moduleID, "config", false,
		map[string]ModuleField{
			"config":        {Base: "old", Value: "new"},
			"env_overrides": {Base: "env-old", Value: "env-new"},
		})
	require.NoError(t, err)
	require.Error(t, ApplyBatch(ctx, store, nil, server, *batch, func(context.Context, *storage.Server, Plan) error {
		return UncertainPublishError(errors.New("docker request timed out after the replacement may have been accepted"))
	}))
	applied, err := store.GetModule(ctx, moduleID)
	require.NoError(t, err)
	require.Equal(t, "new", applied.Config)
	require.Equal(t, "env-new", applied.EnvOverrides)

	// A previous interruption restored env_overrides but not config. An operator
	// changed an unrelated column after the uncertain publication.
	applied.EnvOverrides = "env-old"
	applied.Memory = 1024
	require.NoError(t, store.UpdateModule(ctx, applied))

	summary, err := RecoverInterruptedPublications(ctx, store, fixedObserve{observed: operation.Observed{
		Exists: true, Running: true, ContainerID: "old",
	}}, nil)
	require.NoError(t, err)
	require.Equal(t, 1, summary.Retried)
	require.Zero(t, summary.NeedsReview)

	live, err := store.GetModule(ctx, moduleID)
	require.NoError(t, err)
	require.Equal(t, "old", live.Config, "the field still at its staged value is restored")
	require.Equal(t, "env-old", live.EnvOverrides, "a field already at its recorded base is skipped")
	require.Equal(t, 1024, live.Memory, "an unrelated operator change is preserved untouched")
	body, err := os.ReadFile(filepath.Join(data, "keep.txt"))
	require.NoError(t, err)
	require.Equal(t, "old", string(body))
	open, err := store.OpenUpdateBatch(ctx, server.ID)
	require.NoError(t, err)
	require.NotNil(t, open, "the compensated batch remains retryable")
	rows, err := store.ListBatchContent(ctx, batchID)
	require.NoError(t, err)
	require.Len(t, rows, 2)
	for _, row := range rows {
		require.Equal(t, storage.StagedStatusStaged, row.Status)
	}
	active, err := store.ListActiveServerOperations(ctx)
	require.NoError(t, err)
	require.Empty(t, active, "the finished compensation releases the journal lock")
}

// Compensation can restore every live value and then fail to advance the
// journal. The gate and lock must stay held for the bounded retry: this pass
// consumes one attempt and the next attempt must be able to finish without
// touching the already-restored module row, file or snapshot.
func TestRecoverInterruptedPublicationKeepsLockWhenAdvanceFails(t *testing.T) {
	ctx := context.Background()
	store, data := newStageStore(t)
	server, batch, batchID := seededPublicBatch(t, ctx, store, data, "advance-failure", "old")
	moduleID := "advance-failure-row"
	require.NoError(t, store.DB().Create(&storage.Module{
		ID: moduleID, Name: "module", ServerID: server.ID, TemplateID: "tpl",
		NodeID: "local", Status: storage.ModuleStatusRunning, Config: "old", Memory: 512,
	}).Error)
	_, err := StageModuleChange(ctx, store, server, moduleID, "config", false,
		map[string]ModuleField{"config": {Base: "old", Value: "new"}})
	require.NoError(t, err)
	require.Error(t, ApplyBatch(ctx, store, nil, server, *batch, func(context.Context, *storage.Server, Plan) error {
		return UncertainPublishError(errors.New("docker request timed out after the replacement may have been accepted"))
	}))

	// Fail only the journal advance that follows a successful compensation.
	require.NoError(t, store.DB().Exec(`CREATE TRIGGER refuse_publication_advance BEFORE UPDATE ON server_operations
		WHEN NEW.phase = 'recovered' BEGIN SELECT RAISE(ABORT, 'injected advance failure'); END`).Error)

	observer := fixedObserve{observed: operation.Observed{Exists: true, Running: true, ContainerID: "old"}}
	summary, err := RecoverInterruptedPublications(ctx, store, observer, nil)
	require.NoError(t, err)
	require.Equal(t, 1, summary.NeedsReview, "the failed advance spends exactly one retry attempt")
	require.Zero(t, summary.Retried)
	require.Zero(t, summary.Completed)

	// The compensation itself succeeded, but the gate and lock are still held.
	restored, err := store.GetModule(ctx, moduleID)
	require.NoError(t, err)
	require.Equal(t, "old", restored.Config)
	body, err := os.ReadFile(filepath.Join(data, "keep.txt"))
	require.NoError(t, err)
	require.Equal(t, "old", string(body))
	require.NoDirExists(t, filepath.Join(data, ".carbon-panel", "undo", batchID))
	open, err := store.OpenUpdateBatch(ctx, server.ID)
	require.NoError(t, err)
	require.NotNil(t, open, "the batch stays retryable")
	active, err := store.ListActiveServerOperations(ctx)
	require.NoError(t, err)
	require.Len(t, active, 1, "the failed advance leaves the gate held for the bounded retry")
	require.Equal(t, storage.ServerOperationExecuting, active[0].Phase)
	require.Contains(t, active[0].LastError, operation.UncertainOutcomeMarker)

	// Drop the injected failure. The next attempt finishes; the module row is
	// already at its base, so the retry must skip it and reach the advance.
	require.NoError(t, store.DB().Exec(`DROP TRIGGER refuse_publication_advance`).Error)
	summary, err = RecoverInterruptedPublications(ctx, store, observer, nil)
	require.NoError(t, err)
	require.Equal(t, 1, summary.Retried, "the later retry completes the interrupted advance")
	require.Zero(t, summary.NeedsReview)
	active, err = store.ListActiveServerOperations(ctx)
	require.NoError(t, err)
	require.Empty(t, active, "the finished retry releases the lock")
	restored, err = store.GetModule(ctx, moduleID)
	require.NoError(t, err)
	require.Equal(t, "old", restored.Config)
	body, err = os.ReadFile(filepath.Join(data, "keep.txt"))
	require.NoError(t, err)
	require.Equal(t, "old", string(body), "the retry leaves the already-restored file in place")
	open, err = store.OpenUpdateBatch(ctx, server.ID)
	require.NoError(t, err)
	require.NotNil(t, open, "the compensated batch remains retryable")
	rows, err := store.ListBatchContent(ctx, batchID)
	require.NoError(t, err)
	require.Len(t, rows, 2)
	for _, row := range rows {
		require.Equal(t, storage.StagedStatusStaged, row.Status)
	}
}

// A staged module payload that cannot be read or parsed came from the same
// uncertain publication. Compensation must fail closed: no live state is
// restored and the journal lock is neither released nor advanced.
func TestCompensateRecoveredPublicationFailsClosedOnUnreadableModulePayload(t *testing.T) {
	for _, tc := range []struct {
		name   string
		damage func(*testing.T, string)
	}{
		{name: "missing", damage: func(t *testing.T, path string) {
			require.NoError(t, os.Remove(path))
		}},
		{name: "corrupt", damage: func(t *testing.T, path string) {
			require.NoError(t, os.WriteFile(path, []byte("{"), 0o600))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			store, data := newStageStore(t)
			server, batch, batchID := seededPublicBatch(t, ctx, store, data, "payload-"+tc.name, "old")
			moduleID := "payload-module-" + tc.name
			require.NoError(t, store.DB().Create(&storage.Module{
				ID: moduleID, Name: "module", ServerID: server.ID, TemplateID: "tpl",
				NodeID: "local", Status: storage.ModuleStatusRunning, Config: "old", Memory: 512,
			}).Error)
			_, err := StageModuleChange(ctx, store, server, moduleID, "config", false,
				map[string]ModuleField{"config": {Base: "old", Value: "new"}})
			require.NoError(t, err)
			require.Error(t, ApplyBatch(ctx, store, nil, server, *batch, func(context.Context, *storage.Server, Plan) error {
				return UncertainPublishError(errors.New("docker request timed out after the replacement may have been accepted"))
			}))

			rows, err := store.ListBatchContent(ctx, batchID)
			require.NoError(t, err)
			var stagePath string
			for _, row := range rows {
				if row.Kind == storage.StagedKindModule {
					stagePath = row.StagePath
				}
			}
			require.NotEmpty(t, stagePath)
			tc.damage(t, filepath.Join(data, filepath.FromSlash(stagePath)))

			before, err := store.ListActiveServerOperations(ctx)
			require.NoError(t, err)
			require.Len(t, before, 1)

			acc, err := openAccessor(ctx, store, server, nil)
			require.NoError(t, err)
			defer func() { _ = acc.Close() }()
			require.Error(t, compensateRecoveredPublication(ctx, store, server, batch, acc))

			live, err := store.GetModule(ctx, moduleID)
			require.NoError(t, err)
			require.Equal(t, "new", live.Config, "an unreadable payload must not restore the row")
			body, err := os.ReadFile(filepath.Join(data, "keep.txt"))
			require.NoError(t, err)
			require.Equal(t, "new", string(body), "an unreadable payload must not restore live files")
			require.DirExists(t, filepath.Join(data, ".carbon-panel", "undo", batchID), "the snapshot is retained")
			open, err := store.OpenUpdateBatch(ctx, server.ID)
			require.NoError(t, err)
			require.NotNil(t, open, "the batch stays open")
			after, err := store.ListActiveServerOperations(ctx)
			require.NoError(t, err)
			require.Len(t, after, 1, "the journal lock stays held")
			require.Equal(t, before[0].ID, after[0].ID)
			require.Equal(t, before[0].Phase, after[0].Phase)
		})
	}
}
