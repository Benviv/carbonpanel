// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"

	"github.com/athNdev/carbon-panel/internal/activity"
	"github.com/athNdev/carbon-panel/internal/auth"
	"github.com/athNdev/carbon-panel/internal/backupcrypt"
	appconfig "github.com/athNdev/carbon-panel/internal/config"
	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/docker"
	"github.com/athNdev/carbon-panel/internal/nodestorage"
	"github.com/athNdev/carbon-panel/internal/operation"
	"github.com/athNdev/carbon-panel/internal/rbac"
	s3uploader "github.com/athNdev/carbon-panel/internal/s3"
	"github.com/athNdev/carbon-panel/internal/scheduler"
	"github.com/athNdev/carbon-panel/internal/staging"
	"github.com/athNdev/carbon-panel/internal/worldstore"
	"github.com/athNdev/carbon-panel/pkg/files"
	"github.com/athNdev/carbon-panel/pkg/logger"
	v1 "github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1"
	"github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1/carbonpanelv1connect"
	"google.golang.org/protobuf/types/known/timestamppb"
)

var _ carbonpanelv1connect.BackupServiceHandler = (*BackupService)(nil)

// SetStorageResolver supplies the instance-owned node storage resolver.
func (s *BackupService) SetStorageResolver(resolver *nodestorage.Resolver) {
	s.storageResolver = resolver
}

// BackupService manages on-demand backup records (MINE-138).
type BackupService struct {
	store            *storage.Store
	docker           *docker.Client
	pool             *docker.ClientPool
	storageResolver  *nodestorage.Resolver
	s3cfg            appconfig.S3Config
	log              *logger.Logger
	enforcer         *rbac.Enforcer
	restoringMu      sync.Mutex
	restoringServers map[string]bool
	// scheduler runs on-demand backups through the same journaled pipeline
	// as scheduled tasks. Injected by setter to keep the constructor stable.
	scheduler    *scheduler.Scheduler
	worldDataDir string
	// backupKey is the authenticated-encryption key for backup artifacts
	// (OSS-236). Nil is the explicit disabled-encryption state.
	backupKey *backupcrypt.Key
	// remoteDelete overrides the S3 delete in tests. Production leaves it nil.
	remoteDelete func(ctx context.Context, key string) error
}

// deleteRemoteBackup removes the offsite object before the local archive and
// the database row. A recorded object key requires a configured backend.
func (s *BackupService) deleteRemoteBackup(ctx context.Context, key string) error {
	if key == "" {
		return nil
	}
	if s.remoteDelete != nil {
		return s.remoteDelete(ctx, key)
	}
	if !s3uploader.Enabled(s.s3cfg) {
		return errors.New("offsite storage is not configured")
	}
	up, err := s3uploader.NewUploader(s.s3cfg)
	if err != nil {
		return err
	}
	return up.Delete(ctx, key)
}

func NewBackupService(store *storage.Store, dockerCli *docker.Client, pool *docker.ClientPool, s3cfg appconfig.S3Config, log *logger.Logger) *BackupService {
	return &BackupService{
		store:            store,
		docker:           dockerCli,
		pool:             pool,
		s3cfg:            s3cfg,
		log:              log,
		restoringServers: make(map[string]bool),
	}
}

// SetEnforcer injects the RBAC enforcer used for per-server authorization on
// backup records. Kept as a setter so the constructor signature (and therefore
// every existing call site) stays stable.
// SetWorldDataDir configures the world-data seam for manifest'd backups:

// SetBackupEncryption configures the authenticated-encryption key for backup
// artifacts (OSS-236). Empty key material is the explicit disabled state.
func (s *BackupService) SetBackupEncryption(keyID, key string) error {
	resolved, err := backupcrypt.ResolveKey(keyID, key)
	if err != nil {
		return err
	}
	s.backupKey = resolved
	return nil
}

// the controller data directory that owns installation identity and the
// worldstore journal. Production must set it; without it, restores of
// worldstore-format archives are refused rather than silently degraded.
func (s *BackupService) SetWorldDataDir(dataDir string) {
	s.worldDataDir = dataDir
}

// SetScheduler injects the task scheduler used for on-demand backups.
// Without it CreateBackup fails closed instead of running degraded.
func (s *BackupService) SetScheduler(sched *scheduler.Scheduler) {
	s.scheduler = sched
}

func (s *BackupService) SetEnforcer(e *rbac.Enforcer) {
	s.enforcer = e
}

// authorizeServerBackup enforces that the caller may perform `action` on the
// SERVER that owns the given backup.
//
// Why this exists: DeleteBackup, RestoreBackup and SetBackupLocked carry a
// backup id in their request, not a server id, so the interceptor cannot
// resolve a per-server ObjectIDField and falls back to enforcing against "*".
// That means a caller holding `backups:delete` anywhere could delete or restore
// a backup belonging to a server they have no rights on - a cross-server
// escalation. This resolves the owning server from the record and enforces
// against it, including the same subuser-grant fallback the interceptor applies
// for server-scoped procedures (MINE-139), so a legitimately granted subuser
// still works.
func (s *BackupService) authorizeServerBackup(ctx context.Context, serverID string, action string) error {
	if s.enforcer == nil {
		// Fail closed, matching the interceptor: an unavailable enforcer must
		// not silently skip the check.
		return connect.NewError(connect.CodePermissionDenied,
			errors.New("rbac enforcer unavailable"))
	}
	user := auth.GetUserFromContext(ctx)
	if user == nil {
		return connect.NewError(connect.CodeUnauthenticated, errors.New("authentication required"))
	}
	if serverID == "" {
		return connect.NewError(connect.CodeInternal, errors.New("backup record has no server id"))
	}

	allowed, err := s.enforcer.Enforce(user.Roles, rbac.ResourceBackups, action, serverID)
	if err != nil {
		return connect.NewError(connect.CodeInternal, fmt.Errorf("rbac enforcement error: %w", err))
	}
	if !allowed {
		// Subuser grant fallback, mirroring the interceptor's server_id path.
		want := rbac.ResourceBackups + "." + action
		for _, p := range s.store.SubuserPermissions(ctx, serverID, user.ID) {
			if p == want {
				allowed = true
				break
			}
		}
	}
	if !allowed {
		return connect.NewError(connect.CodePermissionDenied,
			fmt.Errorf("insufficient permissions for %s/%s on this server", rbac.ResourceBackups, action))
	}
	return nil
}

func (s *BackupService) dockerFor(nodeID string) (*docker.Client, error) {
	return docker.NewLocator(s.pool, s.docker, s.store).For(context.Background(), nodeID)
}

func dbBackupToProto(b *storage.BackupRecord) *v1.BackupRecord {
	return &v1.BackupRecord{
		Id: b.ID, ServerId: b.ServerID, Name: b.Name,
		SizeBytes: b.SizeBytes, Sha256: b.SHA256, Locked: b.Locked,
		Status: b.Status, CreatedAt: timestamppb.New(b.CreatedAt),
	}
}

// newBackupDownloadPath creates a private, uniquely named staging directory
// for a remote restore. Do not derive this path from a database-controlled
// backup name: a malformed record must never influence where S3 writes.
func newBackupDownloadPath() (string, func(), error) {
	dir, err := os.MkdirTemp("", "carbon-panel-backup-")
	if err != nil {
		return "", nil, err
	}
	return filepath.Join(dir, "archive.zip"), func() {
		_ = os.RemoveAll(dir)
	}, nil
}

func (s *BackupService) ListBackups(ctx context.Context, req *connect.Request[v1.ListBackupsRequest]) (*connect.Response[v1.ListBackupsResponse], error) {
	recs, err := s.store.ListBackupRecords(ctx, req.Msg.ServerId, clampLimit(int(req.Msg.Limit)))
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to list backups"))
	}
	out := make([]*v1.BackupRecord, 0, len(recs))
	for _, r := range recs {
		out = append(out, dbBackupToProto(r))
	}
	return connect.NewResponse(&v1.ListBackupsResponse{Backups: out}), nil
}

func (s *BackupService) DeleteBackup(ctx context.Context, req *connect.Request[v1.DeleteBackupRequest]) (*connect.Response[v1.DeleteBackupResponse], error) {
	id := req.Msg.GetId()
	rec, err := s.store.GetBackupRecord(ctx, id)
	if err != nil {
		return nil, rowReadError(ctx, s.log, err, "backup", "backup not found")
	}
	serverID := rec.ServerID
	if err := s.authorizeServerBackup(ctx, serverID, rbac.ActionDelete); err != nil {
		return nil, err
	}
	// The retention pass holds the same server transition from backup through
	// pruning. Keep its view of the remaining copies stable.
	transition, err := beginServerLifecycleTransition(serverID)
	if err != nil {
		return nil, err
	}
	defer transition.Release()
	rec, err = s.store.GetBackupRecord(ctx, id)
	if err != nil {
		return nil, rowReadError(ctx, s.log, err, "backup", "backup not found")
	}
	if rec.ServerID != serverID {
		return nil, connect.NewError(connect.CodeAborted, errors.New("backup ownership changed; retry deletion"))
	}
	if err := s.authorizeServerBackup(ctx, rec.ServerID, rbac.ActionDelete); err != nil {
		return nil, err
	}
	if rec.Locked {
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("backup is locked"))
	}
	if rec.Status == storage.BackupStatusRestoring {
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("backup is currently being restored"))
	}
	if rec.RemoteKey != "" && s.remoteDelete == nil && !s3uploader.Enabled(s.s3cfg) {
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("offsite storage is not configured"))
	}
	started, err := s.store.BeginBackupDeletion(ctx, rec.ID, serverID)
	if err != nil {
		if errors.Is(err, storage.ErrBackupSharesArtifact) {
			return nil, connect.NewError(connect.CodeFailedPrecondition, err)
		}
		s.log.Warn("Could not mark backup %s for deletion: %v", rec.ID, err)
		return nil, connect.NewError(connect.CodeInternal, errors.New("failed to start backup deletion"))
	}
	if !started {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("backup changed before deletion; reload and retry"))
	}
	// Remote delete first. A transport or permission error must keep the row
	// and the local archive so the operator can retry (MINE-183). A missing
	// object is success: S3 DeleteObject is idempotent.
	if err := s.deleteRemoteBackup(ctx, rec.RemoteKey); err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, fmt.Errorf("remote deletion incomplete; retry backup deletion: %w", err))
	}
	if rec.Path != "" {
		for _, file := range []string{rec.Path, rec.Path + ".sha256"} {
			if err := os.Remove(file); err != nil && !os.IsNotExist(err) {
				return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to delete archive: %w", err))
			}
		}
	}
	finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := s.store.DeleteBackupRecord(finishCtx, rec.ID); err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to delete backup record"))
	}
	return connect.NewResponse(&v1.DeleteBackupResponse{Success: true}), nil
}

func (s *BackupService) SetBackupLocked(ctx context.Context, req *connect.Request[v1.SetBackupLockedRequest]) (*connect.Response[v1.SetBackupLockedResponse], error) {
	rec, err := s.store.GetBackupRecord(ctx, req.Msg.Id)
	if err != nil {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("backup not found"))
	}
	if err := s.authorizeServerBackup(ctx, rec.ServerID, rbac.ActionUpdate); err != nil {
		return nil, err
	}
	if err := s.store.SetBackupLocked(ctx, req.Msg.Id, req.Msg.Locked); err != nil {
		if errors.Is(err, storage.ErrBackupDeletionInProgress) {
			return nil, connect.NewError(connect.CodeFailedPrecondition, err)
		}
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to update lock"))
	}
	rec, err = s.store.GetBackupRecord(ctx, req.Msg.Id)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to read backup"))
	}
	return connect.NewResponse(&v1.SetBackupLockedResponse{Backup: dbBackupToProto(rec)}), nil
}

// CreateBackup runs an on-demand backup without a schedule, through the same
// journaled pipeline as scheduled backup tasks (hot by default; set
// stop_for_backup for a stopped, strongest-consistency archive).
func (s *BackupService) CreateBackup(ctx context.Context, req *connect.Request[v1.CreateBackupRequest]) (*connect.Response[v1.CreateBackupResponse], error) {
	msg := req.Msg
	server, err := s.store.GetServer(ctx, msg.ServerId)
	if err != nil {
		return nil, serverReadError(ctx, s.log, err)
	}
	if err := s.authorizeServerBackup(ctx, server.ID, rbac.ActionCreate); err != nil {
		return nil, err
	}
	defer s.liftWriteDeadline(ctx)()
	if s.scheduler == nil {
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("backup runner is not configured"))
	}
	name := msg.BackupName
	if name == "" {
		name = "Manual backup"
	}
	output, rec, err := s.scheduler.RunManualBackup(ctx, server, scheduler.BackupTaskConfig{
		BackupName:    name,
		Compress:      true,
		RetentionDays: 7,
		MinBackups:    1,
		StopForBackup: msg.StopForBackup,
	})
	if err != nil {
		if nodestorage.IsUnavailable(err) {
			return nil, connect.NewError(connect.CodeUnavailable, err)
		}
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("backup failed: %w", err))
	}
	resp := &v1.CreateBackupResponse{Success: true, Message: output}
	if rec != nil {
		resp.Backup = dbBackupToProto(rec)
	}
	return connect.NewResponse(resp), nil
}

// Restore refusals that the operator must resolve. They are wrapped in a
// FailedPrecondition connect error so the web layer can render the message.
var (
	ErrRestoreBlockedByOpenBatch        = errors.New("restore refused: the server has an open staged update batch")
	ErrRestoreBlockedByRunningExecution = errors.New("restore refused: a task execution is running for the server")
	ErrRestoreBlockedByDataWrite        = errors.New("restore refused: a panel file write or a staged update is in progress on the server")
)

// auditRestore records one activity row for an accepted or refused restore.
// Audit failures are logged and never change the restore result.
func (s *BackupService) auditRestore(ctx context.Context, req connect.AnyRequest, event, serverID, backupID, reason string) {
	actorID, actorName := "", ""
	if user := auth.GetUserFromContext(ctx); user != nil {
		actorID, actorName = user.ID, user.Username
	}
	ip := ""
	if req != nil {
		ip = clientIP(req.Peer().Addr)
	}
	props := map[string]string{"backup_id": backupID}
	if reason != "" {
		props["reason"] = reason
	}
	encoded, _ := json.Marshal(props)
	if err := activity.Log(s.store.DB(), activity.Entry{
		ActorID:    actorID,
		ActorName:  actorName,
		IP:         ip,
		Event:      event,
		SubjectTyp: "server",
		SubjectID:  serverID,
		ServerID:   serverID,
		Properties: string(encoded),
	}); err != nil && s.log != nil {
		s.log.Warn("failed to record restore activity %s for %s: %v", event, serverID, err)
	}
}

// refuseOpenBatch refuses a restore while the server's open update batch holds
// config, content or runtime work. A restore replaces data and restarts the
// server outside that batch, which would invalidate the staged work.
func (s *BackupService) refuseOpenBatch(ctx context.Context, req connect.AnyRequest, serverID, backupID string) error {
	pending, err := s.store.HasPendingStagedBatch(ctx, serverID)
	if err != nil {
		return connect.NewError(connect.CodeInternal,
			fmt.Errorf("cannot verify staged updates before restore: %w", err))
	}
	if pending {
		s.auditRestore(ctx, req, activity.EventBackupRestoreRefused, serverID, backupID, "open_staged_batch")
		return connect.NewError(connect.CodeFailedPrecondition,
			fmt.Errorf("%w; apply or discard it before restoring", ErrRestoreBlockedByOpenBatch))
	}
	return nil
}

// NewBackupHandler returns the path and the HTTP handler of the backup service.
// It lets CreateBackup and RestoreBackup set their own write deadline.
func NewBackupHandler(s *BackupService, opts ...connect.HandlerOption) (string, http.Handler) {
	path, handler := carbonpanelv1connect.NewBackupServiceHandler(s, opts...)
	return path, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case carbonpanelv1connect.BackupServiceCreateBackupProcedure,
			carbonpanelv1connect.BackupServiceRestoreBackupProcedure:
			set := http.NewResponseController(w).SetWriteDeadline
			r = r.WithContext(WithArchiveResponseDeadline(r.Context(), set))
		}
		handler.ServeHTTP(w, r)
	})
}

// backupAnswerTime is how long the answer to a backup or a restore may take to
// send.
const backupAnswerTime = time.Minute

// liftWriteDeadline keeps the HTTP server's write timeout from ending a backup or
// a restore. Past it, HTTP/1.1 loses the answer, and HTTP/2 cancels the request,
// which can leave the server stopped and a restore unfinished. A longer limit
// would do the same to a larger backup, so the work has none. Call the returned
// function when the answer is ready.
func (s *BackupService) liftWriteDeadline(ctx context.Context) (answerReady func()) {
	set := func(deadline time.Time) {
		if err := setArchiveResponseDeadline(ctx, deadline); err != nil {
			s.log.Warn("Set backup response deadline: %v", err)
		}
	}
	set(time.Time{})
	return func() { set(time.Now().Add(backupAnswerTime)) }
}

func (s *BackupService) RestoreBackup(ctx context.Context, req *connect.Request[v1.RestoreBackupRequest]) (*connect.Response[v1.RestoreBackupResponse], error) {
	rec, err := s.store.GetBackupRecord(ctx, req.Msg.Id)
	if err != nil {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("backup not found"))
	}
	// Authorize against the owning server before starting a restore, which
	// overwrites that server's data.
	if err := s.authorizeServerBackup(ctx, rec.ServerID, rbac.ActionUpdate); err != nil {
		s.auditRestore(ctx, req, activity.EventBackupRestoreRefused, rec.ServerID, rec.ID, "authorization_denied")
		return nil, err
	}
	if rec.Status == storage.BackupStatusDeleting {
		return nil, connect.NewError(connect.CodeFailedPrecondition, storage.ErrBackupDeletionInProgress)
	}
	defer s.liftWriteDeadline(ctx)()
	server, err := s.store.GetServer(ctx, rec.ServerID)
	if err != nil {
		return nil, serverReadError(ctx, s.log, err)
	}
	// Refuse a server with staged work before resolving storage or recording an
	// operation. The check that decides is repeated below, once the restore
	// owns the server.
	if err := s.refuseOpenBatch(ctx, req, server.ID, rec.ID); err != nil {
		return nil, err
	}
	// The same lock check the scheduler uses for a task's running execution:
	// stopping the container under an active execution would race its work.
	running, err := s.store.HasRunningExecutionForServer(ctx, server.ID)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal,
			fmt.Errorf("cannot verify running task executions before restore: %w", err))
	}
	if running {
		s.auditRestore(ctx, req, activity.EventBackupRestoreRefused, server.ID, rec.ID, "task_execution_running")
		return nil, connect.NewError(connect.CodeFailedPrecondition,
			fmt.Errorf("%w; wait for it to finish before restoring", ErrRestoreBlockedByRunningExecution))
	}
	nodeInfo, err := storageNodeInfo(ctx, s.store, server.NodeID)
	if err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, err)
	}
	var worldDataPath string
	var acc nodestorage.Accessor
	if nodestorage.RequiresRemoteTransport(nodeInfo) {
		acc, err = s.storageResolver.ForNode(ctx, nodeInfo, server.DataPath)
		if err != nil {
			return nil, connect.NewError(connect.CodeUnavailable, err)
		}
		defer func() { _ = acc.Close() }()
	} else {
		if err := requireLocalRestoreStorage(ctx, s.store, server.NodeID); err != nil {
			return nil, connect.NewError(connect.CodeUnavailable, err)
		}
		// Restores land in the server's data root on the owning node; map it to the
		// controller-side path for nodes on shared storage (ADR 0005).
		worldDataPath, err = nodestorage.EnsureDataRoot(nodeInfo, server.DataPath, s.storageResolver)
		if err != nil {
			return nil, connect.NewError(connect.CodeUnavailable, err)
		}
	}
	transition, err := docker.TryBeginServerTransition(server.ID)
	if err != nil {
		return nil, connect.NewError(connect.CodeAborted, err)
	}
	defer transition.Release()

	rec, err = s.store.GetBackupRecord(ctx, req.Msg.GetId())
	if err != nil {
		return nil, rowReadError(ctx, s.log, err, "backup", "backup not found")
	}
	if rec.ServerID != server.ID {
		return nil, connect.NewError(connect.CodeAborted, errors.New("backup ownership changed; retry restore"))
	}
	if rec.Status == storage.BackupStatusDeleting {
		return nil, connect.NewError(connect.CodeFailedPrecondition, storage.ErrBackupDeletionInProgress)
	}

	s.restoringMu.Lock()
	if s.restoringServers == nil {
		s.restoringServers = make(map[string]bool)
	}
	if s.restoringServers[rec.ServerID] || rec.Status == "restoring" {
		s.restoringMu.Unlock()
		s.auditRestore(ctx, req, activity.EventBackupRestoreRefused, rec.ServerID, rec.ID, "restore_in_progress")
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("a backup restore is already in progress for server %s", rec.ServerID))
	}
	s.restoringServers[rec.ServerID] = true
	s.restoringMu.Unlock()

	defer func() {
		s.restoringMu.Lock()
		delete(s.restoringServers, rec.ServerID)
		s.restoringMu.Unlock()
	}()

	// Check bindings and perform the restore under the same per-server lock
	// used by World Library bind and unbind.
	var restoreResp *v1.RestoreBackupResponse
	err = operation.RunJournaled(ctx, s.store, s.log, server, "restore", "", func() error {
		// Work staged since the first check is committed by now, and staging is
		// refused while this operation is active, so this is the answer the
		// restore acts on.
		if batchErr := s.refuseOpenBatch(ctx, req, server.ID, rec.ID); batchErr != nil {
			return batchErr
		}
		// A backup restore replaces whole level families outside the World
		// Library binder. WorldBinding is authoritative for which world is
		// live (ADR 0016): restoring while a binding is active would leave a
		// row claiming the old revision over newly written bytes. Check under
		// the journaled lock, before the container stop or the first byte
		// mutation, and fail closed if the binding state cannot be read.
		bindings, bindErr := s.store.ListWorldBindings(ctx, server.ID, "")
		if bindErr != nil {
			return connect.NewError(connect.CodeInternal,
				fmt.Errorf("cannot verify world bindings before restore: %w", bindErr))
		}
		if len(bindings) > 0 {
			levels := make([]string, 0, len(bindings))
			for _, binding := range bindings {
				levels = append(levels, binding.LevelName)
			}
			s.auditRestore(ctx, req, activity.EventBackupRestoreRefused, server.ID, rec.ID, "world_binding_active")
			return connect.NewError(connect.CodeFailedPrecondition,
				fmt.Errorf("restore refused: server %s has active World Library binding(s) for level(s) %s; open the World Library and use Unbind for each level before restoring",
					server.ID, strings.Join(levels, ", ")))
		}
		var restoreErr error
		restoreResp, restoreErr = s.restoreBackup(ctx, server, rec, worldDataPath, acc)
		return restoreErr
	})
	if err != nil {
		if errors.Is(err, storage.ErrActiveOperation) || errors.Is(err, operation.ErrInProgress) {
			s.auditRestore(ctx, req, activity.EventBackupRestoreRefused, server.ID, rec.ID, "operation_in_progress")
			return nil, connect.NewError(connect.CodeAborted, fmt.Errorf("restore refused while another operation owns the server: %w", err))
		}
		if errors.Is(err, operation.ErrDataInUse) {
			s.auditRestore(ctx, req, activity.EventBackupRestoreRefused, server.ID, rec.ID, "task_execution_running")
			return nil, connect.NewError(connect.CodeFailedPrecondition,
				fmt.Errorf("%w; wait for it to finish before restoring", ErrRestoreBlockedByRunningExecution))
		}
		if errors.Is(err, ErrRestoreBlockedByDataWrite) {
			s.auditRestore(ctx, req, activity.EventBackupRestoreRefused, server.ID, rec.ID, "data_write_in_progress")
			return nil, connect.NewError(connect.CodeFailedPrecondition,
				fmt.Errorf("%w; wait for it to finish before restoring", ErrRestoreBlockedByDataWrite))
		}
		return nil, err
	}
	s.auditRestore(ctx, req, activity.EventBackupRestore, server.ID, rec.ID, "")
	return connect.NewResponse(restoreResp), nil
}

// restoreBackup prepares and verifies the archive before changing server data.
// The caller holds the durable per-server operation lock.
func (s *BackupService) restoreBackup(ctx context.Context, server *storage.Server, rec *storage.BackupRecord, worldDataPath string, acc nodestorage.Accessor) (*v1.RestoreBackupResponse, error) {
	if err := s.store.SetBackupStatus(ctx, rec.ID, "restoring"); err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to mark restoring"))
	}
	done := func(status string) {
		if err := s.store.SetBackupStatus(context.Background(), rec.ID, status); err != nil {
			s.log.Error("Backup restore: failed to set status: %v", err)
		}
	}

	// S3 round-trip (MINE-138 slice 2): fetch the archive when only the
	// remote copy remains (e.g. DeleteLocalCopy was enabled).
	archivePath := rec.Path
	var cleanupDownloaded func()
	if _, err := os.Stat(archivePath); err != nil {
		if rec.RemoteKey == "" || !s3uploader.Enabled(s.s3cfg) {
			done("failed")
			return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("backup archive not found locally and no remote copy"))
		}
		up, err := s3uploader.NewUploader(s.s3cfg)
		if err != nil {
			done("failed")
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("s3 unavailable: %w", err))
		}
		tmp, cleanup, err := newBackupDownloadPath()
		if err != nil {
			done("failed")
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to create secure backup staging path: %w", err))
		}
		if err := up.Download(ctx, rec.RemoteKey, tmp); err != nil {
			cleanup()
			done("failed")
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("s3 download failed: %w", err))
		}
		archivePath = tmp
		cleanupDownloaded = cleanup
	}

	defer func() {
		if cleanupDownloaded != nil {
			cleanupDownloaded()
			_ = os.Remove(archivePath + ".sha256")
		}
	}()

	// Verify archive integrity before taking down container or touching data files
	if rec.SHA256 != "" {
		sum, err := files.SHA256File(archivePath)
		if err != nil {
			done("failed")
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to compute backup checksum: %w", err))
		}
		if !strings.EqualFold(sum, rec.SHA256) {
			done("failed")
			return nil, connect.NewError(connect.CodeDataLoss, fmt.Errorf("backup archive checksum mismatch: expected %s, got %s", rec.SHA256, sum))
		}
	}

	// Authenticated-encrypted artifacts decrypt and authenticate before any
	// world mutation (OSS-236). Wrong or missing keys are refused up front and
	// plaintext only ever lands in secure staging.
	if isEnc, _ := backupcrypt.IsEncrypted(archivePath); isEnc {
		if s.backupKey == nil {
			done("failed")
			return nil, connect.NewError(connect.CodeFailedPrecondition, backupcrypt.ErrKeyMissing)
		}
		plainPath, cleanupPlain, perr := newBackupDownloadPath()
		if perr != nil {
			done("failed")
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to create secure backup staging path: %w", perr))
		}
		if derr := backupcrypt.DecryptFile(archivePath, plainPath, s.backupKey); derr != nil {
			cleanupPlain()
			done("failed")
			return nil, connect.NewError(connect.CodeDataLoss, fmt.Errorf("cannot decrypt backup: %w", derr))
		}
		previousCleanup := cleanupDownloaded
		cleanupDownloaded = func() {
			if previousCleanup != nil {
				previousCleanup()
			}
			cleanupPlain()
		}
		archivePath = plainPath
	}

	if err := files.VerifyZipArchive(archivePath); err != nil {
		done("failed")
		return nil, connect.NewError(connect.CodeDataLoss, fmt.Errorf("backup archive corrupt or invalid: %w", err))
	}

	return s.restoreBackupNow(ctx, server, rec, archivePath, worldDataPath, acc, done)
}

// restoreBackupNow runs the journaled mutation window of a restore: verify
// the server is stopped, restore the world through the world-data seam or a
// clean staged swap, restart per the preserved intent, and verify players can
// join before calling the restore successful.
func (s *BackupService) restoreBackupNow(ctx context.Context, server *storage.Server, rec *storage.BackupRecord, archivePath, worldDataPath string, acc nodestorage.Accessor, done func(string)) (*v1.RestoreBackupResponse, error) {
	dockerCli, dockerErr := s.dockerFor(server.NodeID)
	if server.ContainerID != "" && dockerErr != nil {
		done("failed")
		return nil, connect.NewError(connect.CodeUnavailable, fmt.Errorf("docker node %q is unavailable for restore: %w", server.NodeID, dockerErr))
	}
	if server.ContainerID != "" && dockerCli == nil {
		done("failed")
		return nil, connect.NewError(connect.CodeUnavailable, fmt.Errorf("docker node %q is unavailable for restore", server.NodeID))
	}
	wasRunning := false
	if server.ContainerID != "" && dockerCli != nil {
		status, err := dockerCli.GetContainerStatus(ctx, server.ContainerID)
		if err != nil {
			done("failed")
			return nil, connect.NewError(connect.CodeUnavailable, fmt.Errorf("cannot verify server is stopped before restore: %w", err))
		}
		if status == storage.StatusError {
			done("failed")
			return nil, connect.NewError(connect.CodeUnavailable, fmt.Errorf("cannot verify server state before restore"))
		}
		if status == storage.StatusRunning || status == storage.StatusUnhealthy || status == storage.StatusStarting || status == storage.StatusPaused {
			wasRunning = true
		}
	}

	// A task may have started since the check at the start of the restore. From
	// here until the data is replaced, and a server that ran is started again,
	// none may work on the server.
	endReplacement, err := operation.BeginDataReplacement(server.ID)
	if err != nil {
		done(rec.Status)
		return nil, err
	}
	defer endReplacement()
	// A staging step writes its file under the data root and then records its
	// row, and holds a data-write claim across both. The batch check cannot see
	// a step that is between the two. So the restore owns the data path as a
	// staged publication does: a write in flight refuses the restore, and a
	// write that asks for its claim before the data is replaced is refused.
	// A claim kept for a failed publication is adopted and kept again after.
	endDataPath, err := staging.BeginRestoreDataPath(server.ID)
	if err != nil {
		done(rec.Status)
		return nil, fmt.Errorf("%w: %w", ErrRestoreBlockedByDataWrite, err)
	}
	defer endDataPath()
	if wasRunning {
		// The restore refuses an archive for its manifest only after the
		// server is stopped. The same check, made first, costs it no stop.
		if worldstore.HasWorldstoreManifest(archivePath) {
			if err := worldstore.CheckArchive(archivePath); err != nil {
				done("failed")
				return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to restore backup: %w", err))
			}
		}
		if _, err := dockerCli.StopContainer(ctx, server.ContainerID); err != nil {
			done("failed")
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to stop server: %w", err))
		}
		status, err := dockerCli.GetContainerStatus(ctx, server.ContainerID)
		if err != nil || status != storage.StatusStopped {
			done("failed")
			if err != nil {
				return nil, connect.NewError(connect.CodeUnavailable, fmt.Errorf("cannot confirm server stopped before restore: %w", err))
			}
			return nil, connect.NewError(connect.CodeUnavailable, fmt.Errorf("server state is %q after stop; refusing to restore", status))
		}
	}

	// Manifest'd archives are restored through the world-data seam
	// (worldstore): verified contents and one journaled atomic swap shared
	// with the CLI. Legacy zips get a clean staged swap (ADR 0004/OSS-235).
	// Transport-only nodes stream through the accessor; the controller never
	// extracts onto a local data tree.
	var verifyNote string
	if acc != nil {
		if worldstore.HasWorldstoreManifest(archivePath) {
			if rerr := worldstore.RestoreFromAccessorContext(ctx, acc, archivePath); rerr != nil {
				done("failed")
				return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to restore backup: %w", rerr))
			}
			verifyNote = "world verified against the archive's per-file sha256"
		} else {
			count, xerr := nodestorage.ReplaceTreeFromZipFile(ctx, acc, archivePath)
			if xerr != nil {
				done("failed")
				return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to extract backup: %w", xerr))
			}
			verifyNote = fmt.Sprintf("world verified: %d files extracted with matching CRC and swapped in cleanly", count)
		}
	} else if worldstore.HasWorldstoreManifest(archivePath) {
		if s.worldDataDir == "" {
			done("failed")
			return nil, connect.NewError(connect.CodeInternal, errors.New("world-data seam is not configured"))
		}
		owner, oerr := docker.LoadOrCreateInstallationID(s.worldDataDir)
		if oerr != nil {
			done("failed")
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("installation identity: %w", oerr))
		}
		ws, werr := worldstore.OpenServerWorlds(owner, server.ID, server.NodeID,
			filepath.Join(s.worldDataDir, "worldstore-journal"), worldDataPath)
		if werr != nil {
			done("failed")
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("open world store: %w", werr))
		}
		defer func() { _ = ws.Close() }()
		if rerr := ws.Recover(); rerr != nil {
			done("failed")
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("world store recovery: %w", rerr))
		}
		if rerr := ws.RestoreFrom(ws.Identity(), archivePath); rerr != nil {
			done("failed")
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to restore backup: %w", rerr))
		}
		verifyNote = "world verified against the archive's per-file sha256"
	} else {
		// Legacy archives restore through a clean staged swap: stale files
		// never survive a successful restore, and a failed extract leaves the
		// current world untouched.
		count, xerr := files.ExtractArchiveAtomic(ctx, archivePath, worldDataPath)
		if xerr != nil {
			done("failed")
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to extract backup: %w", xerr))
		}
		verifyNote = fmt.Sprintf("world verified: %d files extracted with matching CRC and swapped in cleanly", count)
	}

	if wasRunning && server.ContainerID != "" && dockerCli != nil {
		if err := dockerCli.StartContainer(ctx, server.ContainerID); err != nil {
			done("failed")
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("backup restored but restart failed: %w", err))
		}
		// The restore restart owns only the status it established; it never set
		// last_started. A whole-row save would roll back a routing claim made
		// while the archive was being restored (OSS-508).
		server.Status = storage.StatusStarting
		_ = s.store.UpdateServerFields(ctx, server.ID, map[string]interface{}{
			"status": storage.StatusStarting,
		})
	}

	endReplacement()
	endDataPath()

	// Recovery evidence, not just a checksum: report how the world data was
	// verified and whether players can join the restored server (OSS-235).
	msg := "backup restored; " + verifyNote
	if wasRunning && server.ContainerID != "" {
		node, _ := s.store.GetNode(ctx, server.NodeID)
		if node == nil {
			node = &storage.Node{}
		}
		endpoint := gameEndpoint(server, node, 0)
		if perr := waitForPlayable(ctx, endpoint, restorePlayabilityTimeout); perr != nil {
			msg += fmt.Sprintf("; player connections not yet verified on %s (server may still be starting)", endpoint)
		} else {
			msg += "; accepting player connections on " + endpoint
		}
	}
	done("complete")
	return &v1.RestoreBackupResponse{Success: true, Message: msg}, nil
}

// requireLocalRestoreStorage prevents a controller-local archive extraction
// from being mistaken for a restore on a remote Docker host without reachable
// storage. Local nodes and remote nodes on shared storage (ADR 0005) pass;
// other remote nodes need their storage adapter wired first.
func requireLocalRestoreStorage(ctx context.Context, store *storage.Store, nodeID string) error {
	// Preserve the explicit legacy aliases accepted by getDockerClientStrict.
	// They designate the configured local daemon, whose storage is the
	// controller's DataPath on the standalone/local deployment path.
	if nodeID == "local" || nodeID == "default" {
		return nil
	}
	if store == nil || nodeID == "" {
		return fmt.Errorf("cannot identify owning storage for node %q; restore refused", nodeID)
	}
	node, err := store.GetNode(ctx, nodeID)
	if err != nil {
		return fmt.Errorf("cannot identify owning storage for node %q: %w", nodeID, err)
	}
	if !node.IsLocal && node.StorageRoot == "" && node.ControllerStorageRoot == "" {
		return fmt.Errorf("backup restore for remote node %q is unavailable until node-aware storage is configured", nodeID)
	}
	return nil
}
