// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package services

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	appconfig "github.com/athNdev/carbon-panel/internal/config"
	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/operation"
	"github.com/athNdev/carbon-panel/internal/rbac"
	"github.com/athNdev/carbon-panel/pkg/files"
	"github.com/athNdev/carbon-panel/pkg/logger"
	v1 "github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1"
)

func TestRestoreProcessExitDuringRemoteDownload(t *testing.T) {
	const (
		databaseEnv = "CARBON_TEST_RESTORE_PROCESS_DB"
		endpointEnv = "CARBON_TEST_RESTORE_PROCESS_S3"
		backupID    = "b-restore-crash"
		serverID    = "srv-restore-crash"
		remoteKey   = "srv-restore-crash/world.zip"
	)
	ctx := restoreContext(t)
	request := func() *connect.Request[v1.RestoreBackupRequest] {
		return connect.NewRequest(&v1.RestoreBackupRequest{Id: backupID})
	}
	if database := os.Getenv(databaseEnv); database != "" {
		store := openRestoreProcessStore(t, database)
		defer func() { _ = store.Close() }()
		service := newRestoreProcessService(t, store, os.Getenv(endpointEnv))
		_, err := service.RestoreBackup(ctx, request())
		t.Fatalf("restore returned before the simulated process exit: %v", err)
	}

	root := t.TempDir()
	database := filepath.Join(root, "restore.sqlite")
	live, staged := t.TempDir(), t.TempDir()
	liveFile := filepath.Join(live, "server.properties")
	if err := os.WriteFile(liveFile, []byte("motd=Live world\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(staged, "server.properties"), []byte("motd=Restored world\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	archivePath := filepath.Join(root, "remote.zip")
	if _, err := files.CreateZipArchive([]string{"server.properties"}, staged, archivePath, true); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(archivePath)
	if err != nil {
		t.Fatal(err)
	}
	sum, err := files.SHA256File(archivePath)
	if err != nil {
		t.Fatal(err)
	}

	store := openRestoreProcessStore(t, database)
	if err := store.CreateServer(ctx, &storage.Server{
		ID: serverID, Name: serverID, DataPath: live, NodeID: "local",
	}); err != nil {
		t.Fatal(err)
	}
	record := newBackupRecord(backupID, serverID, filepath.Join(root, "no-local-copy.zip"))
	record.RemoteKey, record.SHA256 = remoteKey, sum
	if err := store.CreateBackupRecord(ctx, record); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	downloading := make(chan struct{}, 1)
	retryReady := atomic.Bool{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/restore-fixture/"+remoteKey {
			http.NotFound(w, r)
			return
		}
		if r.Method == http.MethodGet && !retryReady.Load() {
			select {
			case downloading <- struct{}{}:
			default:
			}
			<-r.Context().Done()
			return
		}
		http.ServeContent(w, r, "world.zip", time.Time{}, bytes.NewReader(body))
	}))
	defer server.Close()
	endpoint := server.URL

	childTemp := t.TempDir()
	childCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	child := exec.CommandContext(childCtx, os.Args[0], "-test.run=^TestRestoreProcessExitDuringRemoteDownload$")
	child.Env = append(os.Environ(), databaseEnv+"="+database, endpointEnv+"="+endpoint,
		"TMP="+childTemp, "TEMP="+childTemp, "TMPDIR="+childTemp)
	var output bytes.Buffer
	child.Stdout, child.Stderr = &output, &output
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	finished := make(chan error, 1)
	go func() { finished <- child.Wait() }()
	select {
	case <-downloading:
		if err := child.Process.Kill(); err != nil {
			t.Fatalf("stop the disposable restore process: %v", err)
		}
		var exit *exec.ExitError
		if err := <-finished; !errors.As(err, &exit) {
			t.Fatalf("disposable restore process did not exit abnormally: %v", err)
		}
	case err := <-finished:
		t.Fatalf("restore exited before remote download: %v\n%s", err, output.String())
	case <-childCtx.Done():
		<-finished
		t.Fatalf("restore never reached remote download: %v\n%s", childCtx.Err(), output.String())
	}

	store = openRestoreProcessStore(t, database)
	defer func() { _ = store.Close() }()
	assertStatus := func(want string) {
		t.Helper()
		got, err := store.GetBackupRecord(ctx, backupID)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != want || got.RemoteKey != remoteKey || got.SHA256 != sum {
			t.Fatalf("backup after process exit: status=%q, remote key=%q, checksum=%q", got.Status, got.RemoteKey, got.SHA256)
		}
	}
	assertWorld := func(want string) {
		t.Helper()
		got, err := os.ReadFile(liveFile)
		if err != nil || string(got) != want {
			t.Fatalf("world contents = %q, want %q, error = %v", got, want, err)
		}
	}
	assertStatus("restoring")
	assertWorld("motd=Live world\n")
	operations, err := store.ListActiveServerOperations(ctx)
	if err != nil || len(operations) != 1 || operations[0].Kind != "restore" || operations[0].ServerID != serverID {
		t.Fatalf("process exit did not retain the restore lock: operations=%v, error=%v", operations, err)
	}
	interrupted := operations[0]
	t.Log("remote download started with restoring status committed and the world lock held")

	reopened := newRestoreProcessService(t, store, endpoint)
	operator := NewOperationService(store, logger.New())
	resolve := func() error {
		_, err := operator.ResolveOperation(ctx, connect.NewRequest(&v1.ResolveOperationRequest{
			ServerId: serverID, OperationId: interrupted.ID, Note: "Fixture verified unchanged live world",
		}))
		return err
	}
	if err := resolve(); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("an unobserved restore must not be released: %v", err)
	}
	summary, err := operation.RecoverInterrupted(ctx, store, stoppedRestoreObserver{}, logger.New())
	if err != nil || summary.NeedsReview != 1 || summary.Recovered != 0 {
		t.Fatalf("startup recovery should retain the world lock for review: %+v, error=%v", summary, err)
	}
	review, err := operator.GetOperation(ctx, connect.NewRequest(&v1.GetOperationRequest{
		ServerId: serverID, OperationId: interrupted.ID,
	}))
	if err != nil || review.Msg.GetOperation().GetNextAction() != string(operation.ActionResolve) {
		t.Fatalf("interrupted restore should immediately offer operator resolution: %+v, error=%v", review, err)
	}
	if recovered, err := reopened.ReconcileInterruptedRestores(ctx); err != nil || recovered != 0 {
		t.Fatalf("startup must leave the locked restore unsettled: recovered=%d, error=%v", recovered, err)
	}
	assertStatus("restoring")
	assertWorld("motd=Live world\n")
	if _, err := reopened.RestoreBackup(ctx, request()); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("retry must refuse an unresolved restore: %v", err)
	}
	stillActive, err := store.GetServerOperation(ctx, interrupted.ID)
	if err != nil || stillActive.ActiveServer == nil {
		t.Fatalf("startup or retry released the original world lock: %v, error=%v", stillActive, err)
	}
	if audits := interruptedRestoreAudits(t, store); len(audits) != 0 {
		t.Fatalf("locked backup was prematurely settled: %+v", audits)
	}

	if err := store.DB().Exec(`CREATE TRIGGER fixture_refuse_interruption_audit
		BEFORE INSERT ON activity_logs WHEN NEW.event = 'backup.restore.interrupted'
		BEGIN SELECT RAISE(ABORT, 'fixture interruption audit failed'); END`).Error; err != nil {
		t.Fatal(err)
	}
	if err := resolve(); connect.CodeOf(err) != connect.CodeInternal {
		t.Fatalf("expected operator resolution to fail when its audit cannot commit: %v", err)
	}
	assertStatus("restoring")
	stillActive, err = store.GetServerOperation(ctx, interrupted.ID)
	if err != nil || stillActive.ActiveServer == nil || len(interruptedRestoreAudits(t, store)) != 0 {
		t.Fatalf("failed resolution changed the lock or audit: %v, error=%v", stillActive, err)
	}
	if err := store.DB().Exec("DROP TRIGGER fixture_refuse_interruption_audit").Error; err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := resolve(); err != nil {
			t.Fatalf("operator could not resolve the interrupted restore: %v", err)
		}
	}
	assertStatus("failed")
	if err := store.AssertNoServerOperation(ctx, serverID); err != nil {
		t.Fatalf("successful resolution retained the world lock: %v", err)
	}
	if recovered, err := reopened.ReconcileInterruptedRestores(ctx); err != nil || recovered != 0 {
		t.Fatalf("startup should find no unsettled restore after resolution: recovered=%d, error=%v", recovered, err)
	}
	assertStatus("failed")
	assertWorld("motd=Live world\n")
	audits := interruptedRestoreAudits(t, store)
	if len(audits) != 1 || audits[0].SubjectID != backupID || audits[0].ServerID != serverID {
		t.Fatalf("expected one associated interrupted-restore audit, got %+v", audits)
	}
	t.Log("failed commit preserved the lock, then repeated resolution settled the backup with one audit")

	retryReady.Store(true)
	reply, err := reopened.RestoreBackup(ctx, request())
	if err != nil || !reply.Msg.Success {
		t.Fatalf("retry from the retained remote object failed: %v", err)
	}
	assertStatus("complete")
	assertWorld("motd=Restored world\n")
	t.Log("retry restored the retained remote archive through the normal RPC")
}

type stoppedRestoreObserver struct{}

func (stoppedRestoreObserver) Observe(context.Context, string, string) (operation.Observed, error) {
	return operation.Observed{Exists: true, Running: false}, nil
}

func openRestoreProcessStore(t *testing.T, database string) *storage.Store {
	t.Helper()
	store, err := storage.NewSQLiteStore(&appconfig.Config{Database: appconfig.DatabaseConfig{
		Path: database, AutoMigrate: true, MaxConnections: 5,
	}})
	if err != nil {
		t.Fatalf("open fixture database: %v", err)
	}
	return store
}

func newRestoreProcessService(t *testing.T, store *storage.Store, endpoint string) *BackupService {
	t.Helper()
	service := NewBackupService(store, nil, nil, appconfig.S3Config{
		Enabled: true, Endpoint: endpoint, ForcePathStyle: true, Bucket: "restore-fixture",
		AccessKey: "fixture", SecretKey: "fixture",
	}, logger.New())
	enforcer, err := rbac.NewEnforcer(store.DB())
	if err != nil {
		t.Fatal(err)
	}
	if err := enforcer.SeedDefaultPolicies(false); err != nil {
		t.Fatal(err)
	}
	service.SetEnforcer(enforcer)
	return service
}
