// SPDX-License-Identifier: MPL-2.0

package services

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	appconfig "github.com/athNdev/carbon-panel/internal/config"
	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/rbac"
	"github.com/athNdev/carbon-panel/internal/scheduler"
	"github.com/athNdev/carbon-panel/pkg/logger"
	v1 "github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1"
)

func TestBackupRecoversAcceptedOffsiteUploadAfterStoreRestart(t *testing.T) {
	s3cfg, observer := newOffsiteFixture(t)
	ctx, cancel := context.WithTimeout(restoreContext(t), 45*time.Second)
	defer cancel()
	upstream, err := url.Parse(s3cfg.Endpoint)
	require.NoError(t, err)
	root := t.TempDir()
	cfg := &appconfig.Config{
		Database: appconfig.DatabaseConfig{Path: filepath.Join(root, "catalog.db"), AutoMigrate: true, MaxConnections: 5},
		Storage:  appconfig.StorageConfig{DataDir: filepath.Join(root, "data"), BackupDir: filepath.Join(root, "backups")},
	}
	var activeStore atomic.Pointer[storage.Store]
	var intentBeforePUT, denyPUT, denyGET atomic.Bool
	var absentKey atomic.Value
	absentKey.Store("")
	var checkedAbsent atomic.Bool
	var reads, deletes atomic.Int32
	proxy := httputil.NewSingleHostReverseProxy(upstream)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPut:
			if denyPUT.Load() {
				w.Header().Set("Content-Type", "application/xml")
				w.WriteHeader(http.StatusForbidden)
				_, _ = io.WriteString(w, "<Error><Code>AccessDenied</Code></Error>")
				return
			}
			var pending storage.BackupUploadAttempt
			key := strings.TrimPrefix(r.URL.Path, "/"+s3cfg.Bucket+"/")
			store := activeStore.Load()
			if err := store.DB().Where("object_key = ?", key).First(&pending).Error; err == nil {
				backup, err := store.GetBackupRecord(r.Context(), pending.BackupID)
				intentBeforePUT.Store(err == nil && pending.Backend != "" && pending.ServerID == backup.ServerID &&
					pending.SizeBytes == backup.SizeBytes && pending.SHA256 == backup.SHA256 && backup.RemoteKey == "" && backup.Path != "")
			}
		case http.MethodGet:
			reads.Add(1)
			if denyGET.Load() {
				w.Header().Set("Content-Type", "application/xml")
				w.WriteHeader(http.StatusForbidden)
				_, _ = io.WriteString(w, "<Error><Code>AccessDenied</Code></Error>")
				return
			}
			if key := absentKey.Load().(string); key != "" && r.URL.Path == "/"+s3cfg.Bucket+"/"+key {
				checkedAbsent.Store(true)
			}
		case http.MethodDelete:
			deletes.Add(1)
		}
		proxy.ServeHTTP(w, r)
	})
	edge := httptest.NewServer(handler)
	t.Cleanup(edge.Close)
	alternate := httptest.NewServer(handler)
	t.Cleanup(alternate.Close)
	s3cfg.Endpoint = edge.URL
	s3cfg.DeleteLocalCopy = true
	open := func(cfgS3 appconfig.S3Config) (*BackupService, *storage.Store) {
		t.Helper()
		store, err := storage.NewSQLiteStore(cfg)
		require.NoError(t, err)
		activeStore.Store(store)
		app := *cfg
		app.Storage.S3 = cfgS3
		svc := NewBackupService(store, nil, nil, cfgS3, logger.New())
		svc.SetWorldDataDir(app.Storage.DataDir)
		enforcer, err := rbac.NewEnforcer(store.DB())
		require.NoError(t, err)
		require.NoError(t, enforcer.SeedDefaultPolicies(false))
		svc.SetEnforcer(enforcer)
		svc.SetScheduler(scheduler.NewScheduler(store, nil, nil, &app, nil, logger.New()))
		return svc, store
	}
	_, store := open(s3cfg)
	t.Cleanup(func() { _ = activeStore.Load().Close() })
	// Start from the preceding schema and migrate a concrete legacy row.
	require.NoError(t, store.DB().Migrator().DropTable(&storage.BackupUploadAttempt{}))
	require.NoError(t, store.DB().Exec(`INSERT INTO backup_records(id, server_id, name, path, status, remote_key)
		VALUES ('legacy', 'legacy-server', 'legacy.zip', '', 'complete', 'already-verified')`).Error)
	require.NoError(t, store.Close())
	svc, store := open(s3cfg)
	legacy, err := store.GetBackupRecord(ctx, "legacy")
	require.NoError(t, err)
	require.Equal(t, "already-verified", legacy.RemoteKey)
	require.True(t, store.DB().Migrator().HasTable(&storage.BackupUploadAttempt{}))
	const serverID = "offsite-recovery-fixture"
	world := filepath.Join(cfg.Storage.DataDir, "servers", serverID)
	require.NoError(t, os.MkdirAll(world, 0o700))
	marker := filepath.Join(world, "server.properties")
	require.NoError(t, os.WriteFile(marker, []byte("motd=verified-local-before-upload"), 0o600))
	require.NoError(t, store.CreateServer(ctx, &storage.Server{ID: serverID, Name: serverID, DataPath: world, NodeID: "local"}))
	create := func(svc *BackupService, name string) *v1.CreateBackupResponse {
		t.Helper()
		response, err := svc.CreateBackup(ctx, connect.NewRequest(&v1.CreateBackupRequest{ServerId: serverID, BackupName: name}))
		require.NoError(t, err)
		require.True(t, response.Msg.Success)
		require.NotNil(t, response.Msg.Backup)
		return response.Msg
	}
	getAttempt := func(id string) storage.BackupUploadAttempt {
		t.Helper()
		var attempt storage.BackupUploadAttempt
		require.NoError(t, store.DB().Where("backup_id = ?", id).First(&attempt).Error)
		return attempt
	}
	require.NoError(t, store.DB().Exec(`CREATE TRIGGER refuse_offsite_settlement
		BEFORE UPDATE OF remote_key ON backup_records WHEN NEW.remote_key <> ''
		BEGIN SELECT RAISE(ABORT, 'catalog settlement unavailable'); END`).Error)
	response := create(svc, "interrupted")
	require.Contains(t, response.Message, "catalog update FAILED after S3 upload")
	require.True(t, intentBeforePUT.Load(), "provider must observe durable intent before PUT")
	prior, err := store.GetBackupRecord(ctx, response.Backup.Id)
	require.NoError(t, err)
	require.Empty(t, prior.RemoteKey)
	pending := getAttempt(prior.ID)
	require.NotEmpty(t, pending.ObjectKey)
	require.NotEmpty(t, pending.Backend)
	archive, err := os.ReadFile(prior.Path)
	require.NoError(t, err)
	object, err := observer.GetObject(ctx, &awss3.GetObjectInput{Bucket: &s3cfg.Bucket, Key: &pending.ObjectKey})
	require.NoError(t, err)
	accepted, err := io.ReadAll(object.Body)
	require.NoError(t, err)
	require.NoError(t, object.Body.Close())
	require.Equal(t, archive, accepted)

	hold := prior.Path + ".held-by-fixture"
	require.NoError(t, os.Rename(prior.Path, hold))
	_, err = svc.RestoreBackup(ctx, connect.NewRequest(&v1.RestoreBackupRequest{Id: prior.ID}))
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
	require.NoError(t, os.Rename(hold, prior.Path))
	require.NoError(t, os.WriteFile(marker, []byte("motd=changed"), 0o600))
	_, err = svc.RestoreBackup(ctx, connect.NewRequest(&v1.RestoreBackupRequest{Id: prior.ID}))
	require.NoError(t, err)
	restored, err := os.ReadFile(marker)
	require.NoError(t, err)
	require.Equal(t, "motd=verified-local-before-upload", string(restored))
	require.Zero(t, reads.Load(), "restore must use only the existing local copy")
	retired := create(svc, "retired-while-unsettled")
	retiredAttempt := getAttempt(retired.Backup.Id)
	_, err = svc.DeleteBackup(ctx, connect.NewRequest(&v1.DeleteBackupRequest{Id: retired.Backup.Id}))
	require.NoError(t, err)
	require.Equal(t, retiredAttempt.ObjectKey, getAttempt(retired.Backup.Id).ObjectKey)
	_, err = observer.HeadObject(ctx, &awss3.HeadObjectInput{Bucket: &s3cfg.Bucket, Key: &retiredAttempt.ObjectKey})
	require.NoError(t, err, "a catalog deletion must leave the unsettled object alone")
	require.Zero(t, deletes.Load())
	readsBeforeBackendChange := reads.Load()

	require.NoError(t, store.DB().Exec(`DROP TRIGGER refuse_offsite_settlement`).Error)
	require.NoError(t, store.Close())
	denyPUT.Store(true)
	otherBackend := s3cfg
	otherBackend.Endpoint = alternate.URL
	svc, store = open(otherBackend)
	create(svc, "other-backend")
	require.Equal(t, readsBeforeBackendChange, reads.Load(), "changed backend must not read the pending key")
	reopened, err := store.GetBackupRecord(ctx, prior.ID)
	require.NoError(t, err)
	require.Empty(t, reopened.RemoteKey)
	require.Equal(t, pending.ObjectKey, getAttempt(prior.ID).ObjectKey)
	require.NoError(t, store.Close())
	svc, store = open(s3cfg)
	denyGET.Store(true)
	blocked := create(svc, "read-permission-denied")
	require.Contains(t, blocked.Message, "offsite recovery pending")
	unchanged, err := store.GetBackupRecord(ctx, prior.ID)
	require.NoError(t, err)
	require.Empty(t, unchanged.RemoteKey)
	require.Equal(t, pending.ObjectKey, getAttempt(prior.ID).ObjectKey)
	missing := getAttempt(blocked.Backup.Id)
	absentKey.Store(missing.ObjectKey)
	denyGET.Store(false)

	replaceObject := func(content []byte) {
		t.Helper()
		_, err := observer.PutObject(ctx, &awss3.PutObjectInput{
			Bucket: &s3cfg.Bucket, Key: &pending.ObjectKey, Body: bytes.NewReader(content),
		})
		require.NoError(t, err)
	}
	wrong := bytes.Clone(archive)
	wrong[0] ^= 1
	replaceObject(wrong)
	refused := create(svc, "same-length-wrong-bytes")
	require.Contains(t, refused.Message, "offsite recovery pending")
	unverified, err := store.GetBackupRecord(ctx, prior.ID)
	require.NoError(t, err)
	require.Empty(t, unverified.RemoteKey)
	require.Equal(t, pending.ObjectKey, getAttempt(prior.ID).ObjectKey)
	require.True(t, checkedAbsent.Load())
	require.Equal(t, missing.ObjectKey, getAttempt(missing.BackupID).ObjectKey)

	replaceObject(archive)
	recovered := create(svc, "verified-retry")
	require.Contains(t, recovered.Message, "offsite recovery: verified ("+pending.ObjectKey+")")
	settled, err := store.GetBackupRecord(ctx, prior.ID)
	require.NoError(t, err)
	require.Equal(t, pending.ObjectKey, settled.RemoteKey)
	require.ErrorIs(t, store.DB().Where("backup_id = ?", prior.ID).First(&storage.BackupUploadAttempt{}).Error, gorm.ErrRecordNotFound)
	require.Equal(t, prior.Path, settled.Path)
	require.FileExists(t, settled.Path)
	require.FileExists(t, settled.Path+".sha256")

	// An accepted new PUT remains sufficient for the ordinary upload path,
	// even when the configured credentials cannot read unresolved objects.
	denyPUT.Store(false)
	denyGET.Store(true)
	writeOnly := create(svc, "write-only-provider")
	require.Contains(t, writeOnly.Message, "offsite: S3 (")
	acceptedRow, err := store.GetBackupRecord(ctx, writeOnly.Backup.Id)
	require.NoError(t, err)
	require.NotEmpty(t, acceptedRow.RemoteKey)
	require.Empty(t, acceptedRow.Path)
	_, err = observer.HeadObject(ctx, &awss3.HeadObjectInput{Bucket: &s3cfg.Bucket, Key: &acceptedRow.RemoteKey})
	require.NoError(t, err)
	require.ErrorIs(t, store.DB().First(&storage.BackupUploadAttempt{}, "backup_id = ?", acceptedRow.ID).Error, gorm.ErrRecordNotFound)
	require.Zero(t, deletes.Load(), "recovery must not delete uncertain objects")
}
