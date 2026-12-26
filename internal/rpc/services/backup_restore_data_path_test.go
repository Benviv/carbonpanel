// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package services

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/athNdev/carbon-panel/internal/activity"
	"github.com/athNdev/carbon-panel/internal/config"
	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/module"
	"github.com/athNdev/carbon-panel/internal/staging"
	"github.com/athNdev/carbon-panel/pkg/logger"
	v1 "github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1"
	"github.com/athNdev/carbon-panel/pkg/upload"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// beforeFirstCreate runs fn once, right before the store's first insert into
// table. The transaction that records a staged content row begins with an
// insert into server_update_batches, and the step has written its file by
// then. So fn runs between the file and the row, without timing.
func beforeFirstCreate(t *testing.T, store *storage.Store, table string, fn func()) {
	t.Helper()
	var done atomic.Bool
	require.NoError(t, store.DB().Callback().Create().Before("gorm:create").Register("test:first-create-"+table, func(tx *gorm.DB) {
		if tx.Statement.Table == table && done.CompareAndSwap(false, true) {
			fn()
		}
	}))
}

// TestRestoreRefusedWhileAStagingStepHoldsItsFile runs a restore from inside
// five staging steps that write a file before their row: after the file is
// written and before the row is recorded. No batch check can see that step. The
// restore must be refused and leave the file, so the row the step then records
// still has it. A datapack installed from a provider is staged by the call the
// upload uses. A reviewed mod update is not here: it holds the server's
// operation while it stages, and that refuses a restore already.
func TestRestoreRefusedWhileAStagingStepHoldsItsFile(t *testing.T) {
	uploads := func(t *testing.T) *upload.Manager {
		um := upload.NewManager(t.TempDir(), time.Minute, 10<<20, logger.New())
		t.Cleanup(um.Stop)
		return um
	}
	steps := []struct {
		name  string
		stage func(*testing.T, context.Context, *storage.Store, *storage.Server) error
	}{
		{"mod upload", func(t *testing.T, ctx context.Context, store *storage.Store, server *storage.Server) error {
			um := uploads(t)
			jar := zipArchiveBytes(t, map[string]string{"fabric.mod.json": `{"environment": "*"}`})
			_, err := NewModService(store, nil, um, logger.New()).ImportUploadedMod(ctx, connect.NewRequest(&v1.ImportUploadedModRequest{
				ServerId: server.ID, UploadSessionId: uploadSession(t, um, "sodium.jar", jar), Stage: true,
			}))
			return err
		}},
		{"datapack upload", func(t *testing.T, ctx context.Context, store *storage.Store, server *storage.Server) error {
			um := uploads(t)
			pack := zipArchiveBytes(t, map[string]string{"pack.mcmeta": `{"pack":{"pack_format":48,"description":"test"}}`})
			_, err := NewDatapackService(store, nil, um, logger.New()).UploadDatapack(ctx, connect.NewRequest(&v1.UploadDatapackRequest{
				ServerId: server.ID, UploadSessionId: uploadSession(t, um, "pack.zip", pack), Stage: true,
			}))
			return err
		}},
		{"file edit", func(t *testing.T, ctx context.Context, store *storage.Store, server *storage.Server) error {
			_, err := NewFileService(store, nil, nil, nil, logger.New()).UpdateFile(ctx, connect.NewRequest(&v1.UpdateFileRequest{
				ServerId: server.ID, Path: "ops.json", Content: []byte("[]"), Stage: true,
			}))
			return err
		}},
		// The scheduler calls this from a modpack task. The test calls it
		// directly, so no task attempt refuses the restore first.
		{"modpack tree", func(t *testing.T, ctx context.Context, store *storage.Store, server *storage.Server) error {
			src := t.TempDir()
			if err := os.MkdirAll(filepath.Join(src, "config"), 0o755); err != nil {
				return err
			}
			if err := os.WriteFile(filepath.Join(src, "config", "pack.toml"), []byte("version = 2\n"), 0o644); err != nil {
				return err
			}
			_, err := staging.StageModpackTree(ctx, store, server, src, "modpack")
			return err
		}},
		{"module change", func(t *testing.T, ctx context.Context, store *storage.Store, server *storage.Server) error {
			if err := store.CreateModuleTemplate(ctx, &storage.ModuleTemplate{ID: "tpl-mid-stage", Name: "Baseline", DockerImage: "alpine:latest"}); err != nil {
				return err
			}
			if err := store.DB().Create(&storage.Module{
				ID: "map-mid-stage", Name: "map", ServerID: server.ID, TemplateID: "tpl-mid-stage", Status: "stopped", Config: "old",
			}).Error; err != nil {
				return err
			}
			next := "new"
			_, err := NewModuleService(store, nil, nil, nil, nil, nil, nil, logger.New()).UpdateModule(ctx, connect.NewRequest(&v1.UpdateModuleRequest{
				Id: "map-mid-stage", Config: &next, Stage: true,
			}))
			return err
		}},
	}
	for _, tc := range steps {
		t.Run(tc.name, func(t *testing.T) {
			svc, store, serverID, dataDir := restoreFixture(t)
			ctx := restoreContext(t)
			server, err := store.GetServer(ctx, serverID)
			require.NoError(t, err)
			server.ModLoader, server.MCVersion = storage.ModLoaderFabric, "1.21.1"
			require.NoError(t, store.UpdateServer(ctx, server))
			restoreBackupRecord(t, store, ctx, "b-mid-stage", serverID, "motd=Restored\n")
			restore := func() error {
				_, err := svc.RestoreBackup(ctx, connect.NewRequest(&v1.RestoreBackupRequest{Id: "b-mid-stage"}))
				return err
			}

			restoreErr := errors.New("the step never recorded a row")
			filesAtRestore, rowsAtRestore := -1, -1
			beforeFirstCreate(t, store, "server_update_batches", func() {
				filesAtRestore = len(stagedFiles(t, dataDir))
				if rows, err := store.ListStagedContent(ctx, serverID); err == nil {
					rowsAtRestore = len(rows)
				}
				restoreErr = restore()
			})
			require.NoError(t, tc.stage(t, ctx, store, server))
			require.Equal(t, 1, filesAtRestore, "the restore must run after the step wrote its file")
			require.Zero(t, rowsAtRestore, "the restore must run before the step recorded its row")

			require.ErrorIs(t, restoreErr, ErrRestoreBlockedByDataWrite)
			require.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(restoreErr))
			require.NoFileExists(t, filepath.Join(dataDir, "server.properties"), "a refused restore replaced the data")
			rows, err := store.ListStagedContent(ctx, serverID)
			require.NoError(t, err)
			require.Len(t, rows, 1)
			_, statErr := os.Stat(filepath.Join(dataDir, filepath.FromSlash(rows[0].StagePath)))
			require.NoError(t, statErr, "the recorded row must still have its file")
			rec, err := store.GetBackupRecord(ctx, "b-mid-stage")
			require.NoError(t, err)
			require.Equal(t, "complete", rec.Status)
			require.NoError(t, store.AssertNoServerOperation(ctx, serverID))
			refused := restoreAuditRows(t, store, serverID, activity.EventBackupRestoreRefused)
			require.Len(t, refused, 1)
			require.Equal(t, "data_write_in_progress", decodeRestoreAuditProps(t, refused[0])["reason"])

			// The step has ended, so its row is what refuses a restore now.
			require.ErrorIs(t, restore(), ErrRestoreBlockedByOpenBatch)
		})
	}
}

// TestRestoreRefusedWhileTheDataPathIsOwned holds the two claims a restore can
// meet when its archive is ready. Releasing the claim is all it takes to
// restore.
func TestRestoreRefusedWhileTheDataPathIsOwned(t *testing.T) {
	for _, tc := range []struct {
		name string
		hold func(string) (func(), error)
	}{
		{"panel file write", func(id string) (func(), error) {
			claim, err := module.TryBeginServerDataWrite(id)
			if err != nil {
				return nil, err
			}
			return claim.Release, nil
		}},
		{"staged publication", func(id string) (func(), error) {
			claim, err := module.TryBeginServerStagedPublication(id)
			if err != nil {
				return nil, err
			}
			return claim.Release, nil
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, store, serverID, dataDir := restoreFixture(t)
			ctx := restoreContext(t)
			restoreBackupRecord(t, store, ctx, "b-owned-path", serverID, "motd=Restored\n")
			release, err := tc.hold(serverID)
			require.NoError(t, err)
			t.Cleanup(release)

			_, err = svc.RestoreBackup(ctx, connect.NewRequest(&v1.RestoreBackupRequest{Id: "b-owned-path"}))
			require.ErrorIs(t, err, ErrRestoreBlockedByDataWrite)
			require.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
			require.NoFileExists(t, filepath.Join(dataDir, "server.properties"), "a refused restore replaced the data")
			rec, err := store.GetBackupRecord(ctx, "b-owned-path")
			require.NoError(t, err)
			require.Equal(t, "complete", rec.Status)
			require.NoError(t, store.AssertNoServerOperation(ctx, serverID))
			refused := restoreAuditRows(t, store, serverID, activity.EventBackupRestoreRefused)
			require.Len(t, refused, 1)
			require.Equal(t, "data_write_in_progress", decodeRestoreAuditProps(t, refused[0])["reason"])

			release()
			resp, err := svc.RestoreBackup(ctx, connect.NewRequest(&v1.RestoreBackupRequest{Id: "b-owned-path"}))
			require.NoError(t, err)
			require.True(t, resp.Msg.Success)
			got, err := os.ReadFile(filepath.Join(dataDir, "server.properties"))
			require.NoError(t, err)
			require.Equal(t, "motd=Restored\n", string(got))
		})
	}
}

// tryDataWrite takes and releases the claim every panel write and staging step
// takes first.
func tryDataWrite(serverID string) error {
	claim, err := module.TryBeginServerDataWrite(serverID)
	if err == nil {
		claim.Release()
	}
	return err
}

// TestPanelWritesAroundTheReplacedData asks for the data-write claim at four
// points of one restore. Only the two between the stop and the end of the
// restart are refused. A file edit made after the stop is refused by the claim,
// so a direct one leaves no file in the data that is about to be replaced.
func TestPanelWritesAroundTheReplacedData(t *testing.T) {
	daemon := &restoreTaskDaemon{}
	svc, store, serverID, _ := restoreTaskFixture(t, daemon)
	ctx := restoreContext(t)
	restoreBackupRecord(t, store, ctx, "b-writes", serverID, "motd=Restored\n")
	server, err := store.GetServer(ctx, serverID)
	require.NoError(t, err)
	files := NewFileService(store, nil, nil, nil, logger.New())
	edit := func(stage bool) error {
		_, err := files.UpdateFile(ctx, connect.NewRequest(&v1.UpdateFileRequest{
			ServerId: serverID, Path: "ops.json", Content: []byte("[]"), Stage: stage,
		}))
		return err
	}

	unreached := errors.New("not reached")
	preparing, stopped, restarting, playable := unreached, unreached, unreached, unreached
	staged, direct, written := unreached, unreached, unreached
	whilePreparing(t, store, func() { preparing = tryDataWrite(serverID) })
	daemon.onStop = func() {
		stopped = tryDataWrite(serverID)
		staged, direct = edit(true), edit(false)
		_, written = os.Stat(filepath.Join(server.DataPath, "ops.json"))
	}
	daemon.onStart = func() {
		restarting = tryDataWrite(serverID)
		// Once the server is up again, the restore reads its node to find where
		// players connect.
		beforeFirstQuery(t, store, "nodes", func() { playable = tryDataWrite(serverID) })
	}
	resp, err := svc.RestoreBackup(ctx, connect.NewRequest(&v1.RestoreBackupRequest{Id: "b-writes"}))
	require.NoError(t, err)
	require.True(t, resp.Msg.Success)

	require.NoError(t, preparing, "while the archive is prepared")
	require.ErrorIs(t, stopped, module.ErrStagedPublication, "after the stop")
	require.ErrorContains(t, stopped, "a backup restore")
	require.ErrorIs(t, restarting, module.ErrStagedPublication, "during the restart")
	require.NoError(t, playable, "after the restart")
	for name, refused := range map[string]error{"staged file edit": staged, "direct file edit": direct} {
		require.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(refused), name)
		require.ErrorContains(t, refused, "a backup restore is replacing its data", name)
	}
	require.ErrorIs(t, written, os.ErrNotExist, "the refused direct edit wrote its file")
}

// TestFailedRestoreLetsPanelWritesBackIn fails the stop. The restore ends
// without replacing anything, so a later write must be admitted.
func TestFailedRestoreLetsPanelWritesBackIn(t *testing.T) {
	daemon := &restoreTaskDaemon{failStop: true}
	svc, store, serverID, _ := restoreTaskFixture(t, daemon)
	ctx := restoreContext(t)
	restoreBackupRecord(t, store, ctx, "b-failed-write", serverID, "motd=Restored\n")
	stopping := errors.New("not reached")
	var once sync.Once
	daemon.onStop = func() { once.Do(func() { stopping = tryDataWrite(serverID) }) }
	_, err := svc.RestoreBackup(ctx, connect.NewRequest(&v1.RestoreBackupRequest{Id: "b-failed-write"}))
	require.Error(t, err)
	require.ErrorIs(t, stopping, module.ErrStagedPublication)
	require.NoError(t, tryDataWrite(serverID))
}

// TestRestoreAfterAFailedPublicationIsDiscarded builds what a next-restart
// publication leaves when it fails with its files half applied: the rows are
// still staged, the batch is sealed, the publication record says applying, and
// the publication claim is kept so that panel writes stay refused. The open
// batch refuses a restore there, and the sealed batch cannot be discarded
// whole. Its items can be, one at a time, and that does not release the kept
// claim. So the restore adopts it, replaces the data and keeps it again: panel
// writes are refused after the restore as they were before it.
func TestRestoreAfterAFailedPublicationIsDiscarded(t *testing.T) {
	svc, store, _, _ := restoreFixture(t)
	ctx := restoreContext(t)
	// The kept claim outlives the test, so this server has an id of its own.
	serverID := "srv-kept-claim-" + uuid.NewString()
	data := t.TempDir()
	require.NoError(t, store.CreateServer(ctx, &storage.Server{ID: serverID, Name: serverID, DataPath: data, NodeID: "local"}))
	require.NoError(t, store.SaveServerConfig(ctx, store.CreateDefaultServerConfig(serverID)))
	server, err := store.GetServer(ctx, serverID)
	require.NoError(t, err)
	var staged []*storage.StagedContentChange
	for _, name := range []string{"first.txt", "second.txt"} {
		require.NoError(t, os.WriteFile(filepath.Join(data, name), []byte("old"), 0o644))
		row, stageErr := stageContentBytes(ctx, store, server, nil, storage.StagedKindFile, storage.StagedActionReplace, name, name, []byte("new"))
		require.NoError(t, stageErr)
		staged = append(staged, row)
	}
	require.NoError(t, os.Remove(filepath.Join(data, filepath.FromSlash(staged[1].StagePath))))
	_, err = staging.CommitNextRestartFiles(ctx, store, server, nil, nil)
	require.Error(t, err, "the publication must fail at the second file")
	batch, err := store.OpenUpdateBatch(ctx, serverID)
	require.NoError(t, err)
	require.NotNil(t, batch)
	record, err := store.GetUpdatePublication(ctx, batch.ID)
	require.NoError(t, err)
	require.Equal(t, storage.PublicationApplying, record.Phase)
	applied, err := os.ReadFile(filepath.Join(data, "first.txt"))
	require.NoError(t, err)
	require.Equal(t, "new", string(applied), "the first file is applied")
	require.ErrorIs(t, tryDataWrite(serverID), module.ErrStagedPublication, "the claim is kept for the recovery")

	restoreBackupRecord(t, store, ctx, "b-kept-claim", serverID, "motd=Restored\n")
	restore := func() (*connect.Response[v1.RestoreBackupResponse], error) {
		return svc.RestoreBackup(ctx, connect.NewRequest(&v1.RestoreBackupRequest{Id: "b-kept-claim"}))
	}
	_, err = restore()
	require.ErrorIs(t, err, ErrRestoreBlockedByOpenBatch, "the rows are still staged")

	batches := NewConfigService(store, &config.Config{}, nil, nil, logger.New())
	discard := func(itemID string) error {
		open, openErr := store.OpenUpdateBatch(ctx, serverID)
		require.NoError(t, openErr)
		require.NotNil(t, open)
		_, discardErr := batches.DiscardUpdateBatch(ctx, connect.NewRequest(&v1.DiscardUpdateBatchRequest{
			ServerId: serverID, ItemId: itemID, ExpectedBatchId: open.ID, ExpectedBatchRevision: open.Revision,
		}))
		return discardErr
	}
	require.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(discard("")), "a sealed batch is not discarded whole")
	for _, row := range staged {
		require.NoError(t, discard(row.ID))
	}
	require.ErrorIs(t, tryDataWrite(serverID), module.ErrStagedPublication, "the discards do not release the kept claim")

	resp, err := restore()
	require.NoError(t, err, "the kept claim must not refuse the restore")
	require.True(t, resp.Msg.Success)
	restored, err := os.ReadFile(filepath.Join(data, "server.properties"))
	require.NoError(t, err)
	require.Equal(t, "motd=Restored\n", string(restored))
	require.NoFileExists(t, filepath.Join(data, "first.txt"), "the half-applied file is replaced with the rest of the data")
	require.ErrorIs(t, tryDataWrite(serverID), module.ErrStagedPublication, "the claim is kept again after the restore")
}
