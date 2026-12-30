// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package services

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/athNdev/carbon-panel/internal/auth"
	appconfig "github.com/athNdev/carbon-panel/internal/config"
	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/rbac"
	"github.com/athNdev/carbon-panel/internal/scheduler"
	"github.com/athNdev/carbon-panel/pkg/files"
	"github.com/athNdev/carbon-panel/pkg/logger"
	v1 "github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func newBackupRecord(id, serverID, path string) *storage.BackupRecord {
	return &storage.BackupRecord{ID: id, ServerID: serverID, Name: id + ".zip", Path: path, Status: "complete"}
}

func TestBackupService_ListDeleteLock(t *testing.T) {
	store := setupTestStore(t)
	defer func() { _ = store.Close() }()
	ctx := context.Background()
	log := logger.New()
	svc := NewBackupService(store, nil, nil, appconfig.S3Config{}, log)
	// Backup delete/lock/restore are authorized against the OWNING server, so
	// the service needs an enforcer and an authenticated user in context.
	enforcer, err := rbac.NewEnforcer(store.DB())
	if err != nil {
		t.Fatalf("NewEnforcer: %v", err)
	}
	if err := enforcer.SeedDefaultPolicies(false); err != nil {
		t.Fatalf("SeedDefaultPolicies: %v", err)
	}
	svc.SetEnforcer(enforcer)
	ctx = auth.WithUser(ctx, &auth.AuthenticatedUser{ID: "u-admin", Username: "admin", Roles: []string{"admin"}})

	dir := t.TempDir()
	serverID := "srv-bak"
	for _, id := range []string{"b1", "b2"} {
		archive := filepath.Join(dir, id+".zip")
		if err := os.WriteFile(archive, []byte("zip"), 0644); err != nil {
			t.Fatal(err)
		}
		if err := store.CreateBackupRecord(ctx, newBackupRecord(id, serverID, archive)); err != nil {
			t.Fatal(err)
		}
	}

	list, err := svc.ListBackups(ctx, connect.NewRequest(&v1.ListBackupsRequest{ServerId: serverID}))
	if err != nil || len(list.Msg.Backups) != 2 {
		t.Fatalf("list: %v %+v", err, list)
	}

	// Lock b1, then delete must fail.
	if _, err := svc.SetBackupLocked(ctx, connect.NewRequest(&v1.SetBackupLockedRequest{Id: "b1", Locked: true})); err != nil {
		t.Fatalf("lock: %v", err)
	}
	if _, err := svc.DeleteBackup(ctx, connect.NewRequest(&v1.DeleteBackupRequest{Id: "b1"})); err == nil {
		t.Fatalf("locked backup deleted")
	}
	// Unlock and delete works, archive removed from disk.
	if _, err := svc.SetBackupLocked(ctx, connect.NewRequest(&v1.SetBackupLockedRequest{Id: "b1", Locked: false})); err != nil {
		t.Fatalf("unlock: %v", err)
	}
	if _, err := svc.DeleteBackup(ctx, connect.NewRequest(&v1.DeleteBackupRequest{Id: "b2"})); err != nil {
		t.Fatalf("delete: %v", err)
	}
	require.NoFileExists(t, filepath.Join(dir, "b2.zip"))
	require.FileExists(t, filepath.Join(dir, "b1.zip"))
	list, err = svc.ListBackups(ctx, connect.NewRequest(&v1.ListBackupsRequest{ServerId: serverID}))
	if err != nil || len(list.Msg.Backups) != 1 {
		t.Fatalf("expected 1 remaining, got %+v err=%v", list, err)
	}
}

func TestBackupService_DeleteBackup_RemoteKeyHandled(t *testing.T) {
	store := setupTestStore(t)
	defer func() { _ = store.Close() }()
	ctx := context.Background()
	log := logger.New()

	s3cfg := appconfig.S3Config{
		Enabled:   true,
		Bucket:    "test-bucket",
		AccessKey: "test-ak",
		SecretKey: "test-sk",
	}

	svc := NewBackupService(store, nil, nil, s3cfg, log)
	enforcer, err := rbac.NewEnforcer(store.DB())
	if err != nil {
		t.Fatalf("NewEnforcer: %v", err)
	}
	_ = enforcer.SeedDefaultPolicies(false)
	svc.SetEnforcer(enforcer)
	ctx = auth.WithUser(ctx, &auth.AuthenticatedUser{ID: "u-admin", Username: "admin", Roles: []string{"admin"}})

	dir := t.TempDir()
	archive := filepath.Join(dir, "remote_backup.zip")
	_ = os.WriteFile(archive, []byte("data"), 0644)

	rec := newBackupRecord("b-remote", "srv-1", archive)
	rec.RemoteKey = "srv-1/remote_backup.zip"
	if err := store.CreateBackupRecord(ctx, rec); err != nil {
		t.Fatal(err)
	}

	// A failed remote delete must not report success or drop the row.
	svc.remoteDelete = func(context.Context, string) error { return os.ErrPermission }
	if _, err := svc.DeleteBackup(ctx, connect.NewRequest(&v1.DeleteBackupRequest{Id: "b-remote"})); connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatalf("expected unavailable, got %v", err)
	}
	if _, err := store.GetBackupRecord(ctx, "b-remote"); err != nil {
		t.Fatalf("record should remain after remote failure: %v", err)
	}
	if _, err := os.Stat(archive); err != nil {
		t.Fatalf("archive should remain after remote failure: %v", err)
	}

	svc.remoteDelete = func(context.Context, string) error { return nil }
	resp, err := svc.DeleteBackup(ctx, connect.NewRequest(&v1.DeleteBackupRequest{Id: "b-remote"}))
	if err != nil || !resp.Msg.Success {
		t.Fatalf("expected delete to succeed after remote success, got %v", err)
	}
	if _, err := store.GetBackupRecord(ctx, "b-remote"); err == nil {
		t.Fatalf("record should be deleted from store")
	}
}

func TestBackupService_RestoreBackup_IntegrityVerification(t *testing.T) {
	store := setupTestStore(t)
	defer func() { _ = store.Close() }()
	ctx := context.Background()
	log := logger.New()

	svc := NewBackupService(store, nil, nil, appconfig.S3Config{}, log)
	enforcer, err := rbac.NewEnforcer(store.DB())
	if err != nil {
		t.Fatalf("NewEnforcer: %v", err)
	}
	_ = enforcer.SeedDefaultPolicies(false)
	svc.SetEnforcer(enforcer)
	ctx = auth.WithUser(ctx, &auth.AuthenticatedUser{ID: "u-admin", Username: "admin", Roles: []string{"admin"}})

	serverDataDir := t.TempDir()
	serverID := "srv-restore-test"
	if err := store.CreateServer(ctx, &storage.Server{
		ID:       serverID,
		Name:     "restore-test",
		DataPath: serverDataDir,
		NodeID:   "local",
	}); err != nil {
		t.Fatalf("CreateServer: %v", err)
	}

	backupDir := t.TempDir()

	// Case A: Corrupted zip file
	corruptZip := filepath.Join(backupDir, "corrupt.zip")
	if err := os.WriteFile(corruptZip, []byte("not-a-valid-zip-content"), 0644); err != nil {
		t.Fatal(err)
	}
	recA := newBackupRecord("b-corrupt", serverID, corruptZip)
	if err := store.CreateBackupRecord(ctx, recA); err != nil {
		t.Fatal(err)
	}

	_, err = svc.RestoreBackup(ctx, connect.NewRequest(&v1.RestoreBackupRequest{Id: "b-corrupt"}))
	if err == nil {
		t.Fatal("expected corrupt archive to fail restore, got nil")
	}
	if connect.CodeOf(err) != connect.CodeDataLoss {
		t.Errorf("expected CodeDataLoss for corrupt archive, got %v", connect.CodeOf(err))
	}
	updatedA, err := store.GetBackupRecord(ctx, "b-corrupt")
	if err != nil || updatedA.Status != "failed" {
		t.Errorf("expected status failed, got %v (record: %+v)", err, updatedA)
	}

	// Case B: SHA256 mismatch
	srcDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(srcDir, "server.properties"), []byte("motd=Carbon\n"), 0644); err != nil {
		t.Fatal(err)
	}
	validZip := filepath.Join(backupDir, "valid.zip")
	if _, err := files.CreateZipArchive([]string{"server.properties"}, srcDir, validZip, true); err != nil {
		t.Fatal(err)
	}
	recB := newBackupRecord("b-bad-sha", serverID, validZip)
	recB.SHA256 = "0000000000000000000000000000000000000000000000000000000000000000"
	if err := store.CreateBackupRecord(ctx, recB); err != nil {
		t.Fatal(err)
	}

	_, err = svc.RestoreBackup(ctx, connect.NewRequest(&v1.RestoreBackupRequest{Id: "b-bad-sha"}))
	if err == nil {
		t.Fatal("expected SHA mismatch to fail restore, got nil")
	}
	if connect.CodeOf(err) != connect.CodeDataLoss {
		t.Errorf("expected CodeDataLoss for SHA mismatch, got %v", connect.CodeOf(err))
	}
	updatedB, err := store.GetBackupRecord(ctx, "b-bad-sha")
	if err != nil || updatedB.Status != "failed" {
		t.Errorf("expected status failed, got %v (record: %+v)", err, updatedB)
	}

	// Case C: Valid zip and matching SHA256
	realSum, err := files.SHA256File(validZip)
	if err != nil {
		t.Fatal(err)
	}
	recC := newBackupRecord("b-valid", serverID, validZip)
	recC.SHA256 = realSum
	if err := store.CreateBackupRecord(ctx, recC); err != nil {
		t.Fatal(err)
	}

	resp, err := svc.RestoreBackup(ctx, connect.NewRequest(&v1.RestoreBackupRequest{Id: "b-valid"}))
	if err != nil || !resp.Msg.Success {
		t.Fatalf("expected successful restore, got err=%v resp=%+v", err, resp)
	}
	updatedC, err := store.GetBackupRecord(ctx, "b-valid")
	if err != nil || updatedC.Status != "complete" {
		t.Errorf("expected status complete, got %v (record: %+v)", err, updatedC)
	}
	restoredFile := filepath.Join(serverDataDir, "server.properties")
	content, err := os.ReadFile(restoredFile)
	if err != nil || string(content) != "motd=Carbon\n" {
		t.Errorf("restored content = %q, err=%v", string(content), err)
	}
}

func TestBackupService_RestoreBackup_ConcurrencyAndRestoringStatus(t *testing.T) {
	store := setupTestStore(t)
	defer func() { _ = store.Close() }()
	ctx := context.Background()
	log := logger.New()

	svc := NewBackupService(store, nil, nil, appconfig.S3Config{}, log)
	enforcer, err := rbac.NewEnforcer(store.DB())
	if err != nil {
		t.Fatalf("NewEnforcer: %v", err)
	}
	_ = enforcer.SeedDefaultPolicies(false)
	svc.SetEnforcer(enforcer)
	ctx = auth.WithUser(ctx, &auth.AuthenticatedUser{ID: "u-admin", Username: "admin", Roles: []string{"admin"}})

	serverDataDir := t.TempDir()
	serverID := "srv-concurrency-test"
	if err := store.CreateServer(ctx, &storage.Server{
		ID:       serverID,
		Name:     "concurrency-test",
		DataPath: serverDataDir,
		NodeID:   "local",
	}); err != nil {
		t.Fatalf("CreateServer: %v", err)
	}

	backupDir := t.TempDir()
	srcDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(srcDir, "server.properties"), []byte("motd=Carbon\n"), 0644); err != nil {
		t.Fatal(err)
	}
	validZip := filepath.Join(backupDir, "valid.zip")
	if _, err := files.CreateZipArchive([]string{"server.properties"}, srcDir, validZip, true); err != nil {
		t.Fatal(err)
	}
	realSum, err := files.SHA256File(validZip)
	if err != nil {
		t.Fatal(err)
	}

	rec := newBackupRecord("b-restoring", serverID, validZip)
	rec.SHA256 = realSum
	rec.Status = "restoring"
	if err := store.CreateBackupRecord(ctx, rec); err != nil {
		t.Fatal(err)
	}

	// 1. Attempting to restore a backup that has Status == "restoring" should fail with CodeFailedPrecondition
	_, err = svc.RestoreBackup(ctx, connect.NewRequest(&v1.RestoreBackupRequest{Id: "b-restoring"}))
	if err == nil {
		t.Fatal("expected restore of 'restoring' backup to fail, got nil")
	}
	if connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Errorf("expected CodeFailedPrecondition, got %v", connect.CodeOf(err))
	}

	// 2. Attempting to delete a backup that has Status == "restoring" should fail with CodeFailedPrecondition
	_, err = svc.DeleteBackup(ctx, connect.NewRequest(&v1.DeleteBackupRequest{Id: "b-restoring"}))
	if err == nil {
		t.Fatal("expected delete of 'restoring' backup to fail, got nil")
	}
	if connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Errorf("expected CodeFailedPrecondition, got %v", connect.CodeOf(err))
	}

	// 3. Concurrent restore simulation: if another restore is actively in progress for serverID
	svc.restoringMu.Lock()
	svc.restoringServers[serverID] = true
	svc.restoringMu.Unlock()

	rec2 := newBackupRecord("b-concurrent", serverID, validZip)
	rec2.SHA256 = realSum
	rec2.Status = "complete"
	if err := store.CreateBackupRecord(ctx, rec2); err != nil {
		t.Fatal(err)
	}

	_, err = svc.RestoreBackup(ctx, connect.NewRequest(&v1.RestoreBackupRequest{Id: "b-concurrent"}))
	if err == nil {
		t.Fatal("expected concurrent restore to fail, got nil")
	}
	if connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Errorf("expected CodeFailedPrecondition, got %v", connect.CodeOf(err))
	}

	svc.restoringMu.Lock()
	delete(svc.restoringServers, serverID)
	svc.restoringMu.Unlock()

	// Once unlocked, restore should succeed
	resp, err := svc.RestoreBackup(ctx, connect.NewRequest(&v1.RestoreBackupRequest{Id: "b-concurrent"}))
	if err != nil || !resp.Msg.Success {
		t.Fatalf("expected restore to succeed after release, got err=%v", err)
	}
}

func TestDeleteBackupKeepsRecordWhenRemoteDeleteFails(t *testing.T) {
	store := setupTestStore(t)
	defer func() { _ = store.Close() }()
	log := logger.New()
	svc := NewBackupService(store, nil, nil, appconfig.S3Config{}, log)
	enforcer, err := rbac.NewEnforcer(store.DB())
	if err != nil {
		t.Fatal(err)
	}
	if err := enforcer.SeedDefaultPolicies(false); err != nil {
		t.Fatal(err)
	}
	svc.SetEnforcer(enforcer)
	ctx := auth.WithUser(context.Background(), &auth.AuthenticatedUser{ID: "u-admin", Username: "admin", Roles: []string{"admin"}})

	dir := t.TempDir()
	archive := filepath.Join(dir, "world.zip")
	if err := os.WriteFile(archive, []byte("zip"), 0o644); err != nil {
		t.Fatal(err)
	}
	rec := newBackupRecord("b-remote", "srv-bak", archive)
	rec.RemoteKey = "backups/world.zip"
	if err := store.CreateBackupRecord(ctx, rec); err != nil {
		t.Fatal(err)
	}
	_, err = svc.DeleteBackup(ctx, connect.NewRequest(&v1.DeleteBackupRequest{Id: rec.ID}))
	if connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatalf("an unconfigured offsite backend must keep the record: %v", err)
	}
	if _, statErr := os.Stat(archive); statErr != nil {
		t.Fatalf("local archive removed without offsite access: %v", statErr)
	}
	if _, getErr := store.GetBackupRecord(ctx, rec.ID); getErr != nil {
		t.Fatalf("record dropped without offsite access: %v", getErr)
	}

	svc.remoteDelete = func(context.Context, string) error {
		return os.ErrPermission
	}

	_, err = svc.DeleteBackup(ctx, connect.NewRequest(&v1.DeleteBackupRequest{Id: rec.ID}))
	if connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatalf("code = %v, err = %v", connect.CodeOf(err), err)
	}
	if _, statErr := os.Stat(archive); statErr != nil {
		t.Fatalf("local archive removed on remote failure: %v", statErr)
	}
	if _, getErr := store.GetBackupRecord(ctx, rec.ID); getErr != nil {
		t.Fatalf("record dropped on remote failure: %v", getErr)
	}

	svc.remoteDelete = func(context.Context, string) error { return nil }
	if _, err := svc.DeleteBackup(ctx, connect.NewRequest(&v1.DeleteBackupRequest{Id: rec.ID})); err != nil {
		t.Fatalf("retry after remote success: %v", err)
	}
	if _, statErr := os.Stat(archive); !os.IsNotExist(statErr) {
		t.Fatalf("archive still present after successful remote delete: %v", statErr)
	}
	if _, getErr := store.GetBackupRecord(ctx, rec.ID); getErr == nil {
		t.Fatal("record still present after successful delete")
	}
}

func TestDeleteBackupCannotRemoveTheReplacementDuringRetention(t *testing.T) {
	svc, store, serverID, world := restoreFixture(t)
	ctx, cancel := context.WithTimeout(restoreContext(t), 20*time.Second)
	defer cancel()

	oldDeleteStarted := make(chan struct{})
	proceed := make(chan struct{})
	var releaseOnce, startOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(proceed) }) }
	defer release()
	var replacementDeletes atomic.Int32
	var replacementSize atomic.Int64
	bucket := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPut:
			replacementSize.Store(backupFixtureContentSize(r))
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodHead:
			w.Header().Set("Content-Length", strconv.FormatInt(replacementSize.Load(), 10))
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodDelete && r.URL.Path == "/backups/old-offsite":
			startOnce.Do(func() { close(oldDeleteStarted) })
			select {
			case <-proceed:
				w.WriteHeader(http.StatusNoContent)
			case <-r.Context().Done():
			}
		case r.Method == http.MethodDelete:
			replacementDeletes.Add(1)
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	// The blocked DELETE must be released before the HTTP fixture closes.
	t.Cleanup(bucket.Close)
	cfg := appconfig.S3Config{
		Enabled: true, Bucket: "backups", Endpoint: bucket.URL, ForcePathStyle: true,
		AccessKey: "fixture", SecretKey: "fixture",
	}
	backupDir := t.TempDir()
	dir := filepath.Join(backupDir, filepath.Base(world))
	require.NoError(t, os.MkdirAll(dir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(world, "server.properties"), []byte("motd=fixture"), 0o600))
	old := newBackupRecord("old-catalog", serverID, filepath.Join(dir, "nightly_old.zip"))
	old.Name = "nightly_old.zip"
	old.RemoteKey = "old-offsite"
	old.CreatedAt = time.Now().AddDate(0, 0, -30)
	require.NoError(t, os.WriteFile(old.Path, []byte("older archive"), 0o600))
	require.NoError(t, store.CreateBackupRecord(ctx, old))

	svc.s3cfg = cfg
	runner := scheduler.NewScheduler(store, nil, nil, &appconfig.Config{
		Storage: appconfig.StorageConfig{DataDir: t.TempDir(), BackupDir: backupDir, S3: cfg},
	}, nil, logger.New())
	server, err := store.GetServer(ctx, serverID)
	require.NoError(t, err)
	done := make(chan struct{})
	var runErr error
	go func() {
		defer close(done)
		_, _, runErr = runner.RunManualBackup(ctx, server, scheduler.BackupTaskConfig{BackupName: "nightly", MaxBackups: 1})
	}()
	t.Cleanup(func() {
		release()
		select {
		case <-done:
		case <-ctx.Done():
		}
	})
	select {
	case <-oldDeleteStarted:
	case <-done:
		t.Fatalf("backup ended before pruning the old offsite copy: %v", runErr)
	case <-ctx.Done():
		t.Fatal("retention did not reach the old offsite copy")
	}
	records, err := store.ListAllBackupRecords(ctx, serverID)
	require.NoError(t, err)
	require.Len(t, records, 2)
	replacement := records[0]
	require.NotEmpty(t, replacement.RemoteKey)
	require.NotEqual(t, old.ID, replacement.ID)

	_, err = svc.DeleteBackup(ctx, connect.NewRequest(&v1.DeleteBackupRequest{Id: replacement.ID}))
	require.Equal(t, connect.CodeAborted, connect.CodeOf(err))
	require.Zero(t, replacementDeletes.Load())
	_, err = store.GetBackupRecord(ctx, replacement.ID)
	require.NoError(t, err)

	release()
	select {
	case <-done:
		require.NoError(t, runErr)
	case <-ctx.Done():
		t.Fatal("backup did not finish after retention resumed")
	}
	records, err = store.ListAllBackupRecords(ctx, serverID)
	require.NoError(t, err)
	require.Len(t, records, 1)
	require.Equal(t, replacement.ID, records[0].ID)
}

func backupFixtureContentSize(r *http.Request) int64 {
	if size, err := strconv.ParseInt(r.Header.Get("X-Amz-Decoded-Content-Length"), 10, 64); err == nil {
		return size
	}
	return r.ContentLength
}

func TestBackupDeletionWithAnUnfinishedCatalogWriteDoesNotCountAsAnOffsiteCopy(t *testing.T) {
	for _, mode := range []string{"manual", "retention"} {
		t.Run(mode, func(t *testing.T) {
			svc, store, serverID, world := restoreFixture(t)
			ctx, cancel := context.WithTimeout(restoreContext(t), 30*time.Second)
			defer cancel()
			var rejectPUT atomic.Bool
			var objectsMu sync.Mutex
			objects := map[string]int64{"/backups/older-verified": 1, "/backups/target-verified": 1}
			bucket := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				objectsMu.Lock()
				defer objectsMu.Unlock()
				switch r.Method {
				case http.MethodPut:
					if rejectPUT.Load() {
						w.WriteHeader(http.StatusForbidden)
						return
					}
					objects[r.URL.Path] = backupFixtureContentSize(r)
					w.WriteHeader(http.StatusOK)
				case http.MethodDelete:
					delete(objects, r.URL.Path)
					w.WriteHeader(http.StatusNoContent)
				case http.MethodHead:
					if size, ok := objects[r.URL.Path]; ok {
						w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
						w.WriteHeader(http.StatusOK)
						return
					}
					w.WriteHeader(http.StatusNotFound)
				default:
					w.WriteHeader(http.StatusMethodNotAllowed)
				}
			}))
			t.Cleanup(bucket.Close)
			checkObject := func(key string, status int) {
				t.Helper()
				request, err := http.NewRequestWithContext(ctx, http.MethodHead, bucket.URL+"/backups/"+key, nil)
				require.NoError(t, err)
				response, err := bucket.Client().Do(request)
				require.NoError(t, err)
				defer func() { _ = response.Body.Close() }()
				require.Equal(t, status, response.StatusCode, key)
			}
			cfg := appconfig.S3Config{
				Enabled: true, Bucket: "backups", Endpoint: bucket.URL, ForcePathStyle: true,
				AccessKey: "fixture", SecretKey: "fixture",
			}
			svc.s3cfg = cfg
			backupDir := t.TempDir()
			dir := filepath.Join(backupDir, filepath.Base(world))
			require.NoError(t, os.MkdirAll(dir, 0o700))
			require.NoError(t, os.WriteFile(filepath.Join(world, "server.properties"), []byte("motd=fixture"), 0o600))
			seed := func(id, remoteKey string, age int, locked bool) *storage.BackupRecord {
				t.Helper()
				name := "nightly_" + id + ".zip"
				record := newBackupRecord(id, serverID, filepath.Join(dir, name))
				record.Name = name
				record.RemoteKey = remoteKey
				record.CreatedAt = time.Now().AddDate(0, 0, -age)
				record.Locked = locked
				require.NoError(t, os.WriteFile(record.Path, []byte("existing archive"), 0o600))
				require.NoError(t, store.CreateBackupRecord(ctx, record))
				return record
			}
			older := seed("older", "older-verified", 50, mode == "retention")
			target := seed("target", "target-verified", 30, false)
			require.NoError(t, store.DB().Exec(`CREATE TRIGGER refuse_target_backup_delete
				BEFORE DELETE ON backup_records WHEN OLD.id = 'target'
				BEGIN SELECT RAISE(ABORT, 'catalog unavailable'); END`).Error)
			server, err := store.GetServer(ctx, serverID)
			require.NoError(t, err)
			runner := scheduler.NewScheduler(store, nil, nil, &appconfig.Config{
				Storage: appconfig.StorageConfig{DataDir: t.TempDir(), BackupDir: backupDir, S3: cfg},
			}, nil, logger.New())
			backupConfig := scheduler.BackupTaskConfig{BackupName: "nightly", MaxBackups: 1}
			deleteRequest := func(id string) *connect.Request[v1.DeleteBackupRequest] {
				return connect.NewRequest(&v1.DeleteBackupRequest{Id: id})
			}
			if mode == "manual" {
				_, err = svc.DeleteBackup(ctx, deleteRequest(target.ID))
				require.Equal(t, connect.CodeInternal, connect.CodeOf(err))
			} else {
				output, replacement, err := runner.RunManualBackup(ctx, server, backupConfig)
				require.NoError(t, err)
				require.Contains(t, output, "failed to delete backup record")
				require.NotEmpty(t, replacement.RemoteKey)
				_, err = svc.DeleteBackup(ctx, deleteRequest(replacement.ID))
				require.NoError(t, err)
				_, err = svc.SetBackupLocked(ctx, connect.NewRequest(&v1.SetBackupLockedRequest{Id: older.ID}))
				require.NoError(t, err)
			}
			checkObject(target.RemoteKey, http.StatusNotFound)
			checkObject(older.RemoteKey, http.StatusOK)

			rejectPUT.Store(true)
			output, localOnly, err := runner.RunManualBackup(ctx, server, backupConfig)
			require.NoError(t, err)
			require.Contains(t, output, "Backup is local-only")
			require.NotNil(t, localOnly)
			require.Empty(t, localOnly.RemoteKey)
			checkObject(older.RemoteKey, http.StatusOK)
			require.Contains(t, localOnly.Name, "_"+localOnly.ID+".zip")
			pending, err := store.GetBackupRecord(ctx, target.ID)
			require.NoError(t, err)
			require.Equal(t, "deleting", pending.Status)
			_, err = svc.RestoreBackup(ctx, connect.NewRequest(&v1.RestoreBackupRequest{Id: target.ID}))
			require.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
			_, err = svc.SetBackupLocked(ctx, connect.NewRequest(&v1.SetBackupLockedRequest{Id: target.ID, Locked: true}))
			require.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
			_, err = store.GetBackupRecord(ctx, older.ID)
			require.NoError(t, err)

			require.NoError(t, store.DB().Exec(`DROP TRIGGER refuse_target_backup_delete`).Error)
			_, err = svc.DeleteBackup(ctx, deleteRequest(target.ID))
			require.NoError(t, err)
			_, err = store.GetBackupRecord(ctx, target.ID)
			require.ErrorIs(t, err, gorm.ErrRecordNotFound)
			checkObject(older.RemoteKey, http.StatusOK)
		})
	}
}

func TestDeleteBackupRefusesHistoricallySharedArtifacts(t *testing.T) {
	svc, store, serverID, _ := restoreFixture(t)
	ctx := restoreContext(t)
	archive := filepath.Join(t.TempDir(), "unique-local.zip")
	require.NoError(t, os.WriteFile(archive, []byte("existing verified local archive"), 0o600))
	row := newBackupRecord("first", serverID, archive)
	row.RemoteKey = "historically-shared"
	require.NoError(t, store.CreateBackupRecord(ctx, row))
	alias := newBackupRecord("second", serverID, "")
	alias.RemoteKey = row.RemoteKey
	require.NoError(t, store.CreateBackupRecord(ctx, alias))
	svc.remoteDelete = func(context.Context, string) error {
		t.Error("a shared object must never reach the offsite delete")
		return nil
	}

	_, err := svc.DeleteBackup(ctx, connect.NewRequest(&v1.DeleteBackupRequest{Id: row.ID}))
	require.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
	require.ErrorContains(t, err, "another backup record references the same archive")
	require.FileExists(t, archive)
	unchanged, err := store.GetBackupRecord(ctx, row.ID)
	require.NoError(t, err)
	require.Equal(t, "complete", unchanged.Status)
	_, err = store.GetBackupRecord(ctx, alias.ID)
	require.NoError(t, err)
}
