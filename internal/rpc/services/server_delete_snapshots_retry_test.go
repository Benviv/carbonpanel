// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package services

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/athNdev/carbon-panel/internal/activity"
	"github.com/athNdev/carbon-panel/internal/db"
	v1 "github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1"
	"gorm.io/gorm"
)

// refuseRowDelete makes every server row impossible to delete until the
// returned function is called.
func refuseRowDelete(t *testing.T, svc *ServerService) func() {
	t.Helper()
	if err := svc.store.DB().Exec(`CREATE TRIGGER refuse_server_delete BEFORE DELETE ON servers
		BEGIN SELECT RAISE(ABORT, 'row delete refused'); END`).Error; err != nil {
		t.Fatal(err)
	}
	return func() {
		t.Helper()
		if err := svc.store.DB().Exec(`DROP TRIGGER refuse_server_delete`).Error; err != nil {
			t.Fatal(err)
		}
	}
}

func holdPortLease(t *testing.T, svc *ServerService, server *db.Server) {
	t.Helper()
	if err := svc.store.DB().Create(&db.BackendPortLease{NodeID: server.NodeID, Port: server.Port, ServerID: server.ID}).Error; err != nil {
		t.Fatal(err)
	}
}

func portLeaseCount(t *testing.T, svc *ServerService, serverID string) int {
	t.Helper()
	var leases []db.BackendPortLease
	if err := svc.store.DB().Where("server_id = ?", serverID).Find(&leases).Error; err != nil {
		t.Fatal(err)
	}
	return len(leases)
}

// requireDeleteAudit checks the one audit entry of a finished delete.
func requireDeleteAudit(t *testing.T, svc *ServerService, serverID string, keepData, detach bool) {
	t.Helper()
	var logs []db.ActivityLog
	if err := svc.store.DB().Where("subject_id = ? AND event = ?", serverID, activity.EventServerDelete).Find(&logs).Error; err != nil {
		t.Fatal(err)
	}
	if len(logs) != 1 {
		t.Fatalf("delete audit count = %d, want 1", len(logs))
	}
	var props map[string]any
	if err := json.Unmarshal([]byte(logs[0].Properties), &props); err != nil {
		t.Fatal(err)
	}
	if props["keep_data"] != keepData || props["detach"] != detach {
		t.Fatalf("delete audit properties = %s, want keep_data %v detach %v", logs[0].Properties, keepData, detach)
	}
}

func requireRowGone(t *testing.T, svc *ServerService, serverID string) {
	t.Helper()
	if _, err := svc.store.GetServer(context.Background(), serverID); err == nil {
		t.Fatal("server row still exists")
	}
}

func requireSnapshotsKept(t *testing.T, svc *ServerService, serverID, archive string) {
	t.Helper()
	requireSnapshotFiles(t, archive, true)
	if ids := snapshotRecordIDs(t, svc, serverID); len(ids) != 1 {
		t.Fatalf("snapshot records = %v, want the one kept", ids)
	}
}

func requireSnapshotsRemoved(t *testing.T, svc *ServerService, serverID, archive string) {
	t.Helper()
	requireSnapshotFiles(t, archive, false)
	if ids := snapshotRecordIDs(t, svc, serverID); len(ids) != 0 {
		t.Fatalf("snapshot records = %v, want none", ids)
	}
}

// A delete that kept the world stops on the row. The retry does not repeat
// the flag. It must finish what was recorded, not start a full delete. In the
// last case the kept world was moved away before the retry.
func TestDeleteServerRetryFollowsTheRecordedOutcomeForAKeptWorld(t *testing.T) {
	for _, tc := range []struct {
		name, mode string
		port       int
		leases     int
		moved      bool
	}{
		{"keep_data", db.DispositionKeepData, 25616, 0, false},
		{"detach", db.DispositionDetach, 25617, 1, false},
		{"keep_data, world moved away", db.DispositionKeepData, 25628, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, _ := newDockerPrivilegeTestService(t)
			ctx := context.Background()
			server := newSnapshotDeleteServer(t, svc, "snap-retry-"+tc.mode, tc.port)
			holdPortLease(t, svc, server)
			archive := addSnapshotRecord(t, svc, t.TempDir(), server.ID, "snap-of-kept-world", time.Hour)
			svc.removeData = func(string) error {
				t.Fatal("removed a world the delete kept")
				return nil
			}
			detach := tc.mode == db.DispositionDetach

			allow := refuseRowDelete(t, svc)
			if _, err := svc.DeleteServer(ctx, connect.NewRequest(&v1.DeleteServerRequest{
				Id: server.ID, KeepData: !detach, Detach: detach,
			})); err == nil {
				t.Fatal("DeleteServer succeeded while the row could not be removed")
			}
			requireDisposition(t, svc, server.ID, tc.mode, db.DispositionDataSettled, server.DataPath)
			allow()
			world := server.DataPath
			if tc.moved {
				world = filepath.Join(t.TempDir(), "moved")
				if err := os.Rename(server.DataPath, world); err != nil {
					t.Fatal(err)
				}
			}

			if _, err := svc.DeleteServer(ctx, connect.NewRequest(&v1.DeleteServerRequest{Id: server.ID})); err != nil {
				t.Fatal(err)
			}
			requireRowGone(t, svc, server.ID)
			if _, err := os.Stat(filepath.Join(world, "world.dat")); err != nil {
				t.Fatalf("kept world: %v", err)
			}
			requireSnapshotsKept(t, svc, server.ID, archive)
			requireDisposition(t, svc, server.ID, tc.mode, db.DispositionSettled, server.DataPath)
			if got := portLeaseCount(t, svc, server.ID); got != tc.leases {
				t.Fatalf("port leases = %d, want %d", got, tc.leases)
			}
			requireDeleteAudit(t, svc, server.ID, true, detach)
		})
	}
}

func TestDeleteServerRetryAfterARefusedRowDeleteRemovesTheSnapshots(t *testing.T) {
	svc, _ := newDockerPrivilegeTestService(t)
	ctx := context.Background()
	server := newSnapshotDeleteServer(t, svc, "snap-retry-delete", 25618)
	archive := addSnapshotRecord(t, svc, t.TempDir(), server.ID, "snap-of-removed-world", time.Hour)

	allow := refuseRowDelete(t, svc)
	if _, err := svc.DeleteServer(ctx, connect.NewRequest(&v1.DeleteServerRequest{Id: server.ID})); err == nil {
		t.Fatal("DeleteServer succeeded while the row could not be removed")
	}
	requireDisposition(t, svc, server.ID, db.DispositionDelete, db.DispositionDataSettled, server.DataPath)
	requireSnapshotsKept(t, svc, server.ID, archive)
	allow()

	if _, err := svc.DeleteServer(ctx, connect.NewRequest(&v1.DeleteServerRequest{Id: server.ID})); err != nil {
		t.Fatal(err)
	}
	requireRowGone(t, svc, server.ID)
	requireSnapshotsRemoved(t, svc, server.ID, archive)
	requireDisposition(t, svc, server.ID, db.DispositionDelete, db.DispositionSettled, server.DataPath)
	requireDeleteAudit(t, svc, server.ID, false, false)
}

// The world is already removed when a retry asks to keep the data. The
// snapshots are what is left to keep. In the second case that retry stops on
// the row as well, and startup finishes the delete.
func TestDeleteServerRetryThatAsksToKeepDataKeepsTheSnapshots(t *testing.T) {
	for _, tc := range []struct {
		name    string
		port    int
		startup bool
	}{
		{"the retry finishes", 25619, false},
		{"startup finishes", 25629, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, _ := newDockerPrivilegeTestService(t)
			ctx := context.Background()
			server := newSnapshotDeleteServer(t, svc, "snap-retry-keep", tc.port)
			holdPortLease(t, svc, server)
			archive := addSnapshotRecord(t, svc, t.TempDir(), server.ID, "snap-of-removed-world", time.Hour)
			keep := connect.NewRequest(&v1.DeleteServerRequest{Id: server.ID, KeepData: true})

			allow := refuseRowDelete(t, svc)
			if _, err := svc.DeleteServer(ctx, connect.NewRequest(&v1.DeleteServerRequest{Id: server.ID})); err == nil {
				t.Fatal("DeleteServer succeeded while the row could not be removed")
			}
			if _, err := os.Stat(server.DataPath); !os.IsNotExist(err) {
				t.Fatalf("world stat = %v, want removed", err)
			}
			if tc.startup {
				if _, err := svc.DeleteServer(ctx, keep); err == nil {
					t.Fatal("the keep_data retry succeeded while the row could not be removed")
				}
				allow()
				if finished, err := svc.ResumeUnsettledDispositions(ctx); err != nil || finished != 1 {
					t.Fatalf("resume = %d %v, want 1", finished, err)
				}
			} else {
				allow()
				if _, err := svc.DeleteServer(ctx, keep); err != nil {
					t.Fatal(err)
				}
			}
			requireRowGone(t, svc, server.ID)
			requireSnapshotsKept(t, svc, server.ID, archive)
			requireDisposition(t, svc, server.ID, db.DispositionKeepData, db.DispositionSettled, server.DataPath)
			if got := portLeaseCount(t, svc, server.ID); got != 0 {
				t.Fatalf("port leases = %d, want none", got)
			}
			requireDeleteAudit(t, svc, server.ID, true, false)
		})
	}
}

// A detach retry leaves whatever container is there, so it keeps the port
// lease, whatever the first attempt recorded.
func TestDeleteServerDetachRetryKeepsThePortLease(t *testing.T) {
	svc, _ := newDockerPrivilegeTestService(t)
	ctx := context.Background()
	server := newSnapshotDeleteServer(t, svc, "snap-retry-detach", 25630)
	holdPortLease(t, svc, server)
	archive := addSnapshotRecord(t, svc, t.TempDir(), server.ID, "snap-retry-detach", time.Hour)

	allow := refuseRowDelete(t, svc)
	if _, err := svc.DeleteServer(ctx, connect.NewRequest(&v1.DeleteServerRequest{
		Id: server.ID, KeepData: true,
	})); err == nil {
		t.Fatal("DeleteServer succeeded while the row could not be removed")
	}
	allow()

	if _, err := svc.DeleteServer(ctx, connect.NewRequest(&v1.DeleteServerRequest{
		Id: server.ID, Detach: true,
	})); err != nil {
		t.Fatal(err)
	}
	requireRowGone(t, svc, server.ID)
	requireSnapshotsKept(t, svc, server.ID, archive)
	requireDisposition(t, svc, server.ID, db.DispositionDetach, db.DispositionSettled, server.DataPath)
	if got := portLeaseCount(t, svc, server.ID); got != 1 {
		t.Fatalf("port leases = %d, want the one kept", got)
	}
	requireDeleteAudit(t, svc, server.ID, true, true)
}

// Nothing is at the world's path when the full delete runs, as when its
// volume is not mounted. The delete finishes, and removed no world.
func TestDeleteServerKeepsTheSnapshotsWhenNoWorldWasThereToRemove(t *testing.T) {
	svc, _ := newDockerPrivilegeTestService(t)
	ctx := context.Background()
	server := newSnapshotDeleteServer(t, svc, "snap-no-world", 25631)
	archive := addSnapshotRecord(t, svc, t.TempDir(), server.ID, "snap-no-world", time.Hour)
	if err := os.RemoveAll(server.DataPath); err != nil {
		t.Fatal(err)
	}

	if _, err := svc.DeleteServer(ctx, connect.NewRequest(&v1.DeleteServerRequest{Id: server.ID})); err != nil {
		t.Fatal(err)
	}
	requireRowGone(t, svc, server.ID)
	requireSnapshotsKept(t, svc, server.ID, archive)
	requireDisposition(t, svc, server.ID, db.DispositionDelete, db.DispositionSettled, server.DataPath)
}

// A panel can hold a row that says delete and data_settled from before the
// row recorded whether the world was removed. A changed retry could set that
// mode over a world that was kept, so such a row never removes snapshots.
func TestStartupKeepsTheSnapshotsOfARowThatDoesNotRecordTheWorldRemoved(t *testing.T) {
	for _, tc := range []struct {
		name      string
		port      int
		worldGone bool
	}{
		{"world still present", 25620, false},
		{"world gone", 25621, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, _ := newDockerPrivilegeTestService(t)
			ctx := context.Background()
			server := newSnapshotDeleteServer(t, svc, "snap-old-row", tc.port)
			archive := addSnapshotRecord(t, svc, t.TempDir(), server.ID, "snap-of-old-row", time.Hour)
			svc.removeData = func(string) error {
				t.Fatal("startup deleted a world whose disposition was already recorded")
				return nil
			}
			disp, err := svc.store.BeginServerDisposition(ctx, &db.ServerDisposition{
				ServerID: server.ID, Name: server.Name, NodeID: server.NodeID,
				DataPath: server.DataPath, Port: server.Port, Mode: db.DispositionDelete,
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := svc.store.SetServerDispositionPhase(ctx, disp.ID, db.DispositionDataSettled); err != nil {
				t.Fatal(err)
			}
			nullWorldRemoved(t, svc, disp.ID)
			if tc.worldGone {
				if err := os.RemoveAll(server.DataPath); err != nil {
					t.Fatal(err)
				}
			}

			if finished, err := svc.ResumeUnsettledDispositions(ctx); err != nil || finished != 1 {
				t.Fatalf("resume = %d %v, want 1", finished, err)
			}
			requireRowGone(t, svc, server.ID)
			if _, err := os.Stat(server.DataPath); tc.worldGone != os.IsNotExist(err) {
				t.Fatalf("world stat = %v, want gone %v", err, tc.worldGone)
			}
			requireSnapshotsKept(t, svc, server.ID, archive)
			requireDisposition(t, svc, server.ID, db.DispositionDelete, db.DispositionSettled, server.DataPath)
		})
	}
}

// nullWorldRemoved leaves the column as a schema upgrade leaves it on a row
// that was written before the column existed.
func nullWorldRemoved(t *testing.T, svc *ServerService, dispositionID string) {
	t.Helper()
	if err := svc.store.DB().Exec(`UPDATE server_dispositions SET world_removed = NULL WHERE id = ?`, dispositionID).Error; err != nil {
		t.Fatal(err)
	}
}

func TestDeleteServerRetryOfAPendingDeleteTakesTheNewMode(t *testing.T) {
	t.Run("delete then keep_data", func(t *testing.T) {
		svc, _ := newDockerPrivilegeTestService(t)
		ctx := context.Background()
		server := newSnapshotDeleteServer(t, svc, "snap-pending-keep", 25622)
		archive := addSnapshotRecord(t, svc, t.TempDir(), server.ID, "snap-pending-keep", time.Hour)

		svc.removeData = func(string) error { return errors.New("disk full") }
		if _, err := svc.DeleteServer(ctx, connect.NewRequest(&v1.DeleteServerRequest{Id: server.ID})); err == nil {
			t.Fatal("DeleteServer succeeded while data removal failed")
		}
		requireDisposition(t, svc, server.ID, db.DispositionDelete, db.DispositionPending, server.DataPath)

		svc.removeData = func(string) error {
			t.Fatal("removed a world the retry asked to keep")
			return nil
		}
		if _, err := svc.DeleteServer(ctx, connect.NewRequest(&v1.DeleteServerRequest{
			Id: server.ID, KeepData: true,
		})); err != nil {
			t.Fatal(err)
		}
		requireRowGone(t, svc, server.ID)
		requireSnapshotsKept(t, svc, server.ID, archive)
		requireDisposition(t, svc, server.ID, db.DispositionKeepData, db.DispositionSettled, server.DataPath)
		requireDeleteAudit(t, svc, server.ID, true, false)
	})

	t.Run("keep_data then delete", func(t *testing.T) {
		svc, _ := newDockerPrivilegeTestService(t)
		ctx := context.Background()
		server := newSnapshotDeleteServer(t, svc, "snap-pending-delete", 25623)
		archive := addSnapshotRecord(t, svc, t.TempDir(), server.ID, "snap-pending-delete", time.Hour)
		if _, err := svc.store.BeginServerDisposition(ctx, &db.ServerDisposition{
			ServerID: server.ID, Name: server.Name, NodeID: server.NodeID,
			DataPath: server.DataPath, Port: server.Port, Mode: db.DispositionKeepData,
		}); err != nil {
			t.Fatal(err)
		}

		if _, err := svc.DeleteServer(ctx, connect.NewRequest(&v1.DeleteServerRequest{Id: server.ID})); err != nil {
			t.Fatal(err)
		}
		requireRowGone(t, svc, server.ID)
		if _, err := os.Stat(server.DataPath); !os.IsNotExist(err) {
			t.Fatalf("world stat = %v, want removed", err)
		}
		requireSnapshotsRemoved(t, svc, server.ID, archive)
		requireDisposition(t, svc, server.ID, db.DispositionDelete, db.DispositionSettled, server.DataPath)
		requireDeleteAudit(t, svc, server.ID, false, false)
	})
}

// A full delete removed the world and stopped on the row. Before the delete
// is finished, a world directory is at that path again.
func TestStartupKeepsTheSnapshotsWhenAWorldDirectoryIsThereAgain(t *testing.T) {
	svc, _ := newDockerPrivilegeTestService(t)
	ctx := context.Background()
	server := newSnapshotDeleteServer(t, svc, "snap-world-again", 25625)
	archive := addSnapshotRecord(t, svc, t.TempDir(), server.ID, "snap-world-again", time.Hour)

	allow := refuseRowDelete(t, svc)
	if _, err := svc.DeleteServer(ctx, connect.NewRequest(&v1.DeleteServerRequest{Id: server.ID})); err == nil {
		t.Fatal("DeleteServer succeeded while the row could not be removed")
	}
	allow()
	marker := writeServerMarker(t, server.DataPath)
	svc.removeData = func(string) error {
		t.Fatal("startup deleted a world whose disposition was already recorded")
		return nil
	}

	if finished, err := svc.ResumeUnsettledDispositions(ctx); err != nil || finished != 1 {
		t.Fatalf("resume = %d %v, want 1", finished, err)
	}
	requireRowGone(t, svc, server.ID)
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("the world that is there again: %v", err)
	}
	requireSnapshotsKept(t, svc, server.ID, archive)
	requireDisposition(t, svc, server.ID, db.DispositionDelete, db.DispositionSettled, server.DataPath)
}

// Whether the removed world is still gone has no clear answer: the path
// cannot be mapped, or it cannot be read.
func TestStartupKeepsTheSnapshotsWhenTheWorldCannotBeChecked(t *testing.T) {
	for _, tc := range []struct {
		name, dataPath string
		port           int
	}{
		{"no data path", "", 25626},
		{"unreadable path", "world\x00name", 25627},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, _ := newDockerPrivilegeTestService(t)
			ctx := context.Background()
			server := newSnapshotDeleteServer(t, svc, "snap-unchecked", tc.port)
			archive := addSnapshotRecord(t, svc, t.TempDir(), server.ID, "snap-unchecked", time.Hour)

			allow := refuseRowDelete(t, svc)
			if _, err := svc.DeleteServer(ctx, connect.NewRequest(&v1.DeleteServerRequest{Id: server.ID})); err == nil {
				t.Fatal("DeleteServer succeeded while the row could not be removed")
			}
			allow()
			if err := svc.store.DB().Model(&db.Server{}).Where("id = ?", server.ID).Update("data_path", tc.dataPath).Error; err != nil {
				t.Fatal(err)
			}

			if finished, err := svc.ResumeUnsettledDispositions(ctx); err != nil || finished != 1 {
				t.Fatalf("resume = %d %v, want 1", finished, err)
			}
			requireRowGone(t, svc, server.ID)
			requireSnapshotsKept(t, svc, server.ID, archive)
			requireDisposition(t, svc, server.ID, db.DispositionDelete, db.DispositionSettled, tc.dataPath)
		})
	}
}

// The request is cancelled once the row is gone. A retry would only settle
// the record, so the snapshots have to go in this call.
func TestDeleteServerCancelledAfterTheRowStillRemovesTheSnapshots(t *testing.T) {
	svc, _ := newDockerPrivilegeTestService(t)
	server := newSnapshotDeleteServer(t, svc, "snap-cancelled", 25624)
	archive := addSnapshotRecord(t, svc, t.TempDir(), server.ID, "snap-cancelled", time.Hour)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// The first read of the snapshots is the first step after the row delete.
	if err := svc.store.DB().Callback().Query().Before("gorm:query").Register("test:cancel_request", func(tx *gorm.DB) {
		if tx.Statement.Table == "server_snapshots" {
			cancel()
		}
	}); err != nil {
		t.Fatal(err)
	}

	// The settle write still runs on the request, as before, and fails with it.
	if _, err := svc.DeleteServer(ctx, connect.NewRequest(&v1.DeleteServerRequest{Id: server.ID})); err == nil {
		t.Fatal("DeleteServer reported success for a cancelled request")
	}
	requireRowGone(t, svc, server.ID)
	requireSnapshotsRemoved(t, svc, server.ID, archive)
	requireDisposition(t, svc, server.ID, db.DispositionDelete, db.DispositionDataSettled, server.DataPath)

	if _, err := svc.DeleteServer(context.Background(), connect.NewRequest(&v1.DeleteServerRequest{Id: server.ID})); err != nil {
		t.Fatalf("retry of the cancelled delete: %v", err)
	}
	requireDisposition(t, svc, server.ID, db.DispositionDelete, db.DispositionSettled, server.DataPath)
}
