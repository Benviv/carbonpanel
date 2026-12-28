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
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/snapshot"
	"github.com/athNdev/carbon-panel/pkg/logger"
	v1 "github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1"
)

func newSnapshotDeleteServer(t *testing.T, svc *ServerService, id string, port int) *db.Server {
	t.Helper()
	dataPath := filepath.Join(t.TempDir(), "world")
	writeServerMarker(t, dataPath)
	server := &db.Server{
		ID: id, Name: id, NodeID: "test-node",
		MCVersion: "1.20.1", ModLoader: db.ModLoaderVanilla,
		Port: port, Memory: 2048, Status: db.StatusStopped, DataPath: dataPath,
	}
	if err := svc.store.CreateServer(context.Background(), server); err != nil {
		t.Fatal(err)
	}
	return server
}

// addSnapshotRecord writes an archive and its checksum file under dir and
// records them the way the snapshot engine does. age orders the records.
func addSnapshotRecord(t *testing.T, svc *ServerService, dir, serverID, id string, age time.Duration) string {
	t.Helper()
	archive := filepath.Join(dir, id+".zip")
	for _, path := range []string{archive, archive + ".sha256"} {
		if err := os.WriteFile(path, []byte("snapshot"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := svc.store.CreateSnapshot(context.Background(), &db.ServerSnapshot{
		ID: id, ServerID: serverID, Name: id, FilePath: archive, CreatedAt: time.Now().Add(-age),
	}); err != nil {
		t.Fatal(err)
	}
	return archive
}

func snapshotRecordIDs(t *testing.T, svc *ServerService, serverID string) []string {
	t.Helper()
	snaps, err := svc.store.ListSnapshots(context.Background(), serverID)
	if err != nil {
		t.Fatal(err)
	}
	ids := make([]string, 0, len(snaps))
	for _, snap := range snaps {
		ids = append(ids, snap.ID)
	}
	return ids
}

func requireSnapshotFiles(t *testing.T, archive string, want bool) {
	t.Helper()
	for _, path := range []string{archive, archive + ".sha256"} {
		_, err := os.Stat(path)
		if want && err != nil {
			t.Fatalf("%s: %v, want it kept", path, err)
		}
		if !want && !os.IsNotExist(err) {
			t.Fatalf("%s: stat = %v, want it removed", path, err)
		}
	}
}

func TestDeleteServerRemovesItsSnapshotArchives(t *testing.T) {
	svc, _ := newDockerPrivilegeTestService(t)
	ctx := context.Background()
	server := newSnapshotDeleteServer(t, svc, "snap-delete", 25610)
	neighbour := newSnapshotDeleteServer(t, svc, "snap-neighbour", 25611)

	// The archive is made and recorded as the panel makes it, under the
	// backup directory and not inside the world.
	engine := snapshot.NewEngine(svc.store, nil, nil, logger.New(), snapshot.Config{BackupDir: t.TempDir()})
	taken, err := engine.CreatePreUpdateSnapshot(ctx, server, "pre-update: test")
	if err != nil {
		t.Fatal(err)
	}
	requireSnapshotFiles(t, taken.FilePath, true)
	dir := t.TempDir()
	older := addSnapshotRecord(t, svc, dir, server.ID, "snap-older", time.Hour)
	kept := addSnapshotRecord(t, svc, dir, neighbour.ID, "snap-of-neighbour", time.Hour)

	if _, err := svc.DeleteServer(ctx, connect.NewRequest(&v1.DeleteServerRequest{Id: server.ID})); err != nil {
		t.Fatal(err)
	}
	requireSnapshotFiles(t, taken.FilePath, false)
	requireSnapshotFiles(t, older, false)
	if ids := snapshotRecordIDs(t, svc, server.ID); len(ids) != 0 {
		t.Fatalf("snapshot records of the deleted server = %v, want none", ids)
	}
	requireSnapshotFiles(t, kept, true)
	if ids := snapshotRecordIDs(t, svc, neighbour.ID); len(ids) != 1 {
		t.Fatalf("snapshot records of the other server = %v, want one", ids)
	}
	requireDisposition(t, svc, server.ID, db.DispositionDelete, db.DispositionSettled, server.DataPath)
}

func TestDeleteServerThatKeepsTheWorldKeepsItsSnapshots(t *testing.T) {
	for name, req := range map[string]*v1.DeleteServerRequest{
		"keep_data": {Id: "snap-keep", KeepData: true},
		"detach":    {Id: "snap-detach", Detach: true},
	} {
		t.Run(name, func(t *testing.T) {
			svc, _ := newDockerPrivilegeTestService(t)
			server := newSnapshotDeleteServer(t, svc, req.Id, 25612)
			archive := addSnapshotRecord(t, svc, t.TempDir(), server.ID, "snap-kept", time.Hour)

			if _, err := svc.DeleteServer(context.Background(), connect.NewRequest(req)); err != nil {
				t.Fatal(err)
			}
			if _, err := svc.store.GetServer(context.Background(), server.ID); err == nil {
				t.Fatal("server row still exists")
			}
			requireSnapshotFiles(t, archive, true)
			if ids := snapshotRecordIDs(t, svc, server.ID); len(ids) != 1 {
				t.Fatalf("snapshot records = %v, want the one kept", ids)
			}
		})
	}
}

func TestDeleteServerKeepsTheSnapshotsWhileTheServerSurvives(t *testing.T) {
	svc, _ := newDockerPrivilegeTestService(t)
	ctx := context.Background()
	server := newSnapshotDeleteServer(t, svc, "snap-survivor", 25613)
	archive := addSnapshotRecord(t, svc, t.TempDir(), server.ID, "snap-survives", time.Hour)
	requireKept := func(step string) {
		t.Helper()
		if _, err := svc.store.GetServer(ctx, server.ID); err != nil {
			t.Fatalf("%s: server row was removed: %v", step, err)
		}
		requireSnapshotFiles(t, archive, true)
		if ids := snapshotRecordIDs(t, svc, server.ID); len(ids) != 1 {
			t.Fatalf("%s: snapshot records = %v, want the one kept", step, ids)
		}
	}

	// The world cannot be removed: the delete stops with the world in place.
	svc.removeData = func(string) error { return errors.New("disk full") }
	if _, err := svc.DeleteServer(ctx, connect.NewRequest(&v1.DeleteServerRequest{Id: server.ID})); err == nil {
		t.Fatal("DeleteServer succeeded while data removal failed")
	}
	requireKept("world removal failed")

	// The world is removed and recorded, and then the row cannot be.
	svc.removeData = nil
	if err := svc.store.DB().Exec(`CREATE TRIGGER refuse_server_delete BEFORE DELETE ON servers
		BEGIN SELECT RAISE(ABORT, 'row delete refused'); END`).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := svc.DeleteServer(ctx, connect.NewRequest(&v1.DeleteServerRequest{Id: server.ID})); err == nil {
		t.Fatal("DeleteServer succeeded while the row could not be removed")
	}
	requireDisposition(t, svc, server.ID, db.DispositionDelete, db.DispositionDataSettled, server.DataPath)
	requireKept("row removal failed")

	// Startup finishes that delete. Only now do the snapshots go.
	if err := svc.store.DB().Exec(`DROP TRIGGER refuse_server_delete`).Error; err != nil {
		t.Fatal(err)
	}
	if finished, err := svc.ResumeUnsettledDispositions(ctx); err != nil || finished != 1 {
		t.Fatalf("resume = %d %v, want 1", finished, err)
	}
	if _, err := svc.store.GetServer(ctx, server.ID); err == nil {
		t.Fatal("server row still exists")
	}
	requireSnapshotFiles(t, archive, false)
	if ids := snapshotRecordIDs(t, svc, server.ID); len(ids) != 0 {
		t.Fatalf("snapshot records after the resumed delete = %v, want none", ids)
	}
	requireDisposition(t, svc, server.ID, db.DispositionDelete, db.DispositionSettled, server.DataPath)
}

func TestDeleteServerFinishesWhenASnapshotCannotBeRemoved(t *testing.T) {
	svc, _ := newDockerPrivilegeTestService(t)
	ctx := context.Background()
	server := newSnapshotDeleteServer(t, svc, "snap-stuck", 25614)
	dir := t.TempDir()

	// A directory with something in it cannot be removed as a file. It is the
	// newest record, so the ones after it show that the loop went on.
	stuck := filepath.Join(dir, "snap-stuck.zip")
	inside := filepath.Join(stuck, "held")
	if err := os.MkdirAll(stuck, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{inside, stuck + ".sha256"} {
		if err := os.WriteFile(path, []byte("held"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := svc.store.CreateSnapshot(ctx, &db.ServerSnapshot{
		ID: "snap-stuck", ServerID: server.ID, Name: "stuck", FilePath: stuck, CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	// This archive is already gone; its checksum file and record are not.
	gone := addSnapshotRecord(t, svc, dir, server.ID, "snap-gone", time.Hour)
	if err := os.Remove(gone); err != nil {
		t.Fatal(err)
	}
	// So is this checksum file.
	bare := addSnapshotRecord(t, svc, dir, server.ID, "snap-bare", 2*time.Hour)
	if err := os.Remove(bare + ".sha256"); err != nil {
		t.Fatal(err)
	}
	whole := addSnapshotRecord(t, svc, dir, server.ID, "snap-whole", 3*time.Hour)

	if _, err := svc.DeleteServer(ctx, connect.NewRequest(&v1.DeleteServerRequest{Id: server.ID})); err != nil {
		t.Fatalf("a snapshot that cannot be removed failed the delete: %v", err)
	}
	if _, err := svc.store.GetServer(ctx, server.ID); err == nil {
		t.Fatal("server row still exists")
	}
	requireDisposition(t, svc, server.ID, db.DispositionDelete, db.DispositionSettled, server.DataPath)

	for _, path := range []string{inside, stuck + ".sha256"} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("%s: %v, want it left as it was", path, err)
		}
	}
	requireSnapshotFiles(t, gone, false)
	requireSnapshotFiles(t, bare, false)
	requireSnapshotFiles(t, whole, false)
	if ids := snapshotRecordIDs(t, svc, server.ID); len(ids) != 1 || ids[0] != "snap-stuck" {
		t.Fatalf("snapshot records = %v, want only the one whose archive is still there", ids)
	}
}

func TestDeleteServerSkipsTheFilesOfASnapshotWithNoPath(t *testing.T) {
	svc, _ := newDockerPrivilegeTestService(t)
	ctx := context.Background()
	server := newSnapshotDeleteServer(t, svc, "snap-no-path", 25615)

	// With no archive path, the checksum path is ".sha256" in the working
	// directory. A file of that name there is not this server's.
	t.Chdir(t.TempDir())
	if err := os.WriteFile(".sha256", []byte("not a snapshot"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := svc.store.CreateSnapshot(ctx, &db.ServerSnapshot{
		ID: "snap-no-path", ServerID: server.ID, Name: "no path",
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := svc.DeleteServer(ctx, connect.NewRequest(&v1.DeleteServerRequest{Id: server.ID})); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(".sha256"); err != nil {
		t.Fatalf("a file outside the snapshots was removed: %v", err)
	}
	if ids := snapshotRecordIDs(t, svc, server.ID); len(ids) != 0 {
		t.Fatalf("snapshot records = %v, want none", ids)
	}
}
