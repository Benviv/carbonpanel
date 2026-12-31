// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package snapshot

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/athNdev/carbon-panel/internal/command"
	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/docker"
	"github.com/athNdev/carbon-panel/internal/nodestorage"
	"github.com/athNdev/carbon-panel/internal/operation"
	"github.com/athNdev/carbon-panel/internal/serverruntime"
	"github.com/athNdev/carbon-panel/pkg/files"
	"github.com/athNdev/carbon-panel/pkg/logger"
	"github.com/google/uuid"
)

// Engine manages volume snapshots, pre-update backups, and rollbacks for servers (MINE-23)
type Engine struct {
	store           *storage.Store
	docker          *docker.Client
	pool            *docker.ClientPool
	sender          *command.Sender
	backupDir       string
	maxSnapshots    int
	retentionDays   int
	log             *logger.Logger
	storageResolver *nodestorage.Resolver
	admission       *serverruntime.AdmissionCoordinator
	// rollbackMaxBytes is the most a rollback unpacks from one archive on a
	// local or shared-storage node. On a transport-only node the node storage
	// reader unpacks it, under a constant of its own that has the same value.
	rollbackMaxBytes int64
}

// Config holds configuration for the SnapshotEngine
type Config struct {
	BackupDir     string
	MaxSnapshots  int // Max pre-update snapshots to retain per server (default: 5)
	RetentionDays int // Max age in days to retain pre-update snapshots (0 = unlimited age)
	// StorageResolver is the instance-owned node storage resolver. A nil
	// resolver still serves local/shared nodes and refuses remote-only nodes.
	StorageResolver *nodestorage.Resolver
	// Admission is the shared in-process start gate. A rollback restarts a
	// container, so it contends with other starts on the same node. A nil
	// config keeps standalone engines serialised on their own coordinator;
	// the composition root passes the shared one.
	Admission *serverruntime.AdmissionCoordinator
}

// NewEngine creates a new SnapshotEngine
func NewEngine(store *storage.Store, dockerClient *docker.Client, sender *command.Sender, log *logger.Logger, cfg ...Config) *Engine {
	return NewEngineWithPool(store, dockerClient, nil, sender, log, cfg...)
}

// NewEngineWithPool creates a new SnapshotEngine with a multi-node ClientPool.
// If pool is nil and dockerClient is non-nil, a single-node pool wrapping dockerClient is created.
func NewEngineWithPool(store *storage.Store, dockerClient *docker.Client, pool *docker.ClientPool, sender *command.Sender, log *logger.Logger, cfg ...Config) *Engine {
	backupDir := ""
	maxSnapshots := 5
	retentionDays := 0
	if len(cfg) > 0 {
		backupDir = cfg[0].BackupDir
		if cfg[0].MaxSnapshots > 0 {
			maxSnapshots = cfg[0].MaxSnapshots
		}
		if cfg[0].RetentionDays > 0 {
			retentionDays = cfg[0].RetentionDays
		}
	}
	if log == nil {
		log = logger.New()
	}
	if pool == nil && dockerClient != nil {
		pool = docker.NewClientPool(store, dockerClient, log)
	}

	var resolver *nodestorage.Resolver
	admission := serverruntime.NewAdmissionCoordinator()
	if len(cfg) > 0 {
		resolver = cfg[0].StorageResolver
		if cfg[0].Admission != nil {
			admission = cfg[0].Admission
		}
	}
	return &Engine{
		store:           store,
		docker:          dockerClient,
		pool:            pool,
		sender:          sender,
		backupDir:       backupDir,
		maxSnapshots:    maxSnapshots,
		retentionDays:   retentionDays,
		log:             log,
		storageResolver: resolver,
		admission:       admission,
		// The same limit as every other generic extraction. Tests lower it.
		rollbackMaxBytes: files.DefaultMaxExtractedBytes,
	}
}

// resolveDocker returns the Docker client for the given nodeID, preferring a
// strict node-specific client from the pool over the single default client so
// rollback operations for a remote node's server are not silently applied to
// the local Docker daemon.
//
// An unresolvable remote node is an error: rollback mutates a server's data and
// container state, so guessing the daemon is not safe.
func (e *Engine) resolveDocker(nodeID string) (*docker.Client, error) {
	return docker.NewLocator(e.pool, e.docker, e.store).For(context.Background(), nodeID)
}

// recordSaveLimit is how long the save of a snapshot's record goes on without
// its caller. It is a variable for the tests.
var recordSaveLimit = 5 * time.Second

// recordSaveContext lets the record of a finished archive be saved after the
// caller has gone or its time has run out. The limit counts from then: a caller
// who stays waits for the save as long as before.
func recordSaveContext(ctx context.Context) (context.Context, context.CancelFunc) {
	limit := recordSaveLimit
	saveCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	stop := context.AfterFunc(ctx, func() { time.AfterFunc(limit, cancel) })
	return saveCtx, func() { stop(); cancel() }
}

// CreatePreUpdateSnapshot creates an atomic volume snapshot before updating modpacks or configs
func (e *Engine) CreatePreUpdateSnapshot(ctx context.Context, server *storage.Server, reason string) (*storage.ServerSnapshot, error) {
	if server == nil || server.DataPath == "" {
		return nil, fmt.Errorf("server data path cannot be empty")
	}
	info, err := e.storageInfo(ctx, server)
	if err != nil {
		return nil, err
	}
	transportOnly := nodestorage.RequiresRemoteTransport(info)

	var worldRoot string
	if !transportOnly {
		worldRoot, err = e.worldRoot(ctx, server, false)
		if err != nil {
			return nil, err
		}
	}

	// Determine snapshot storage directory. The archive of a remote world is
	// taken from the mapped root. When no backup directory is configured, the
	// archive stays inside that same root. Transport-only nodes must keep the
	// archive on the controller (never mkdir under a phantom node root).
	baseSnapshotsDir := ""
	if e.backupDir != "" {
		baseSnapshotsDir = filepath.Join(e.backupDir, filepath.Base(server.DataPath), "snapshots")
	} else if transportOnly {
		return nil, fmt.Errorf("%w: snapshot archive directory is not configured for transport-only node %q", nodestorage.ErrUnavailable, info.Name)
	} else {
		baseSnapshotsDir = filepath.Join(worldRoot, ".carbon-panel_snapshots")
	}

	if err := os.MkdirAll(baseSnapshotsDir, 0755); err != nil {
		return nil, fmt.Errorf("failed to create snapshots directory: %w", err)
	}

	timestamp := time.Now().UTC().Format("20060102-150405")
	snapshotID := "snap-" + uuid.New().String()
	name := fmt.Sprintf("pre-update-%s", timestamp)
	archivePath := filepath.Join(baseSnapshotsDir, fmt.Sprintf("%s.zip", snapshotID))

	// Freeze world saves through the shared quiesce rules; the consistency
	// level says what this snapshot may claim, and a failed resume is
	// recorded because a world left in save-off stops persisting progress.
	resumeSaves, consistency := e.pauseWorldSaves(ctx, server)
	defer func() {
		if rerr := resumeSaves(); rerr != nil {
			e.log.Error("%v", rerr)
		}
	}()

	var count int
	if transportOnly {
		acc, aerr := e.storageResolver.ForNode(ctx, info, server.DataPath)
		if aerr != nil {
			return nil, aerr
		}
		defer func() { _ = acc.Close() }()
		paths, gerr := gatherAccessorPaths(acc)
		if gerr != nil {
			return nil, fmt.Errorf("failed to gather volume files for snapshot: %w", gerr)
		}
		e.log.Info("Creating pre-update snapshot for server %s (%d paths, consistency: %s) -> %s", server.Name, len(paths), consistency, archivePath)
		out, oerr := os.OpenFile(archivePath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if oerr != nil {
			return nil, fmt.Errorf("failed to create snapshot archive: %w", oerr)
		}
		count, err = nodestorage.WriteZip(ctx, acc, paths, out, true)
		cerr := out.Close()
		if err != nil {
			_ = os.Remove(archivePath)
			return nil, fmt.Errorf("failed to create snapshot archive: %w", err)
		}
		if cerr != nil {
			_ = os.Remove(archivePath)
			return nil, fmt.Errorf("failed to create snapshot archive: %w", cerr)
		}
	} else {
		paths, gerr := gatherVolumePaths(worldRoot)
		if gerr != nil {
			return nil, fmt.Errorf("failed to gather volume files for snapshot: %w", gerr)
		}

		e.log.Info("Creating pre-update snapshot for server %s (%d paths, consistency: %s) -> %s", server.Name, len(paths), consistency, archivePath)
		count, err = files.CreateZipArchive(paths, worldRoot, archivePath, true)
		if err != nil {
			return nil, fmt.Errorf("failed to create snapshot archive: %w", err)
		}
	}

	// Verify archive integrity before writing checksum or saving record
	if err := files.VerifyZipArchive(archivePath); err != nil {
		_ = os.Remove(archivePath)
		return nil, fmt.Errorf("snapshot archive failed verification: %w", err)
	}

	// Write SHA256 checksum sidecar
	sum, sumErr := files.SHA256File(archivePath)
	if sumErr != nil {
		_ = os.Remove(archivePath)
		return nil, fmt.Errorf("failed to checksum snapshot archive: %w", sumErr)
	}
	if err := os.WriteFile(archivePath+".sha256", []byte(sum+"  "+filepath.Base(archivePath)+"\n"), 0644); err != nil {
		_ = os.Remove(archivePath)
		return nil, fmt.Errorf("failed to write snapshot checksum: %w", err)
	}

	var size int64
	if info, err := os.Stat(archivePath); err == nil {
		size = info.Size()
	}

	snapshot := &storage.ServerSnapshot{
		ID:        snapshotID,
		ServerID:  server.ID,
		Name:      name,
		Reason:    reason,
		FilePath:  archivePath,
		SizeBytes: size,
		FileCount: count,
		CreatedAt: time.Now().UTC(),
	}

	if e.store != nil {
		// The archive is finished, so its record is saved even when the caller
		// has gone meanwhile. Without the record nothing could roll back to the
		// archive or remove it.
		saveCtx, cancel := recordSaveContext(ctx)
		saveErr := e.store.CreateSnapshot(saveCtx, snapshot)
		cancel()
		if saveErr != nil {
			// The archive is kept and returned as before: the caller goes on to
			// change the data folder, and an archive that only a person can
			// unpack is more than none.
			e.log.Warn("Pre-update snapshot %s for server %s was archived but its record could not be saved: %v. A rollback finds a snapshot by its record, so an automatic rollback cannot restore this server if the update fails, and retention will not remove the archive. The archive is kept, can be unpacked by hand and has to be removed by hand: %s",
				snapshot.ID, server.Name, saveErr, archivePath)
		}
		// Prune older snapshots according to retention policy
		_, _ = e.PruneSnapshots(ctx, server.ID)
	}

	e.log.Info("Successfully created pre-update snapshot %s (%s, %d bytes) for server %s",
		snapshot.ID, snapshot.Name, snapshot.SizeBytes, server.Name)
	e.warnIfRollbackCannotUnpack(snapshot, server.Name)
	return snapshot, nil
}

// warnIfRollbackCannotUnpack logs a warning when a rollback would refuse the
// archive for its size. The snapshot is kept either way: the caller goes on to
// change the data folder, and an archive that only a person can unpack is more
// than none. The warning is logged before that change. Nothing else says, until
// a rollback is refused, that an automatic rollback cannot restore this server.
func (e *Engine) warnIfRollbackCannotUnpack(snapshot *storage.ServerSnapshot, serverName string) {
	unpacked, err := unpackedBytes(snapshot.FilePath)
	if err != nil {
		e.log.Warn("Could not read how much pre-update snapshot %s for server %s unpacks to, so it is not known whether a rollback can unpack it: %v",
			snapshot.ID, serverName, err)
	} else if unpacked > e.rollbackMaxBytes {
		e.log.Warn("Pre-update snapshot %s for server %s unpacks to %d bytes and a rollback unpacks at most %d bytes: a rollback to this snapshot will be refused, so an automatic rollback cannot restore this server if the update fails. The archive is kept and can be unpacked by hand: %s",
			snapshot.ID, serverName, unpacked, e.rollbackMaxBytes, snapshot.FilePath)
	}
}

// unpackedBytes adds up the sizes of an archive's entries as its listing states
// them. A rollback counts the bytes it reads from each file against its limit,
// and for an archive that passed verification those are the listed sizes.
//
// A listing can state any size. A size or a sum above the largest int64 is
// returned as that largest value, so that it never turns negative and passes
// for a small archive.
func unpackedBytes(archivePath string) (int64, error) {
	zr, err := zip.OpenReader(archivePath)
	if err != nil {
		return 0, err
	}
	defer func() { _ = zr.Close() }()
	var total uint64
	for _, f := range zr.File {
		total += f.UncompressedSize64
		if total < f.UncompressedSize64 || total > math.MaxInt64 {
			return math.MaxInt64, nil
		}
	}
	return int64(total), nil
}

// Rollback restores a server to the specified snapshot state
func (e *Engine) Rollback(ctx context.Context, server *storage.Server, snapshotID string) error {
	if server == nil || server.DataPath == "" {
		return fmt.Errorf("server or data path cannot be empty")
	}

	var snapshot *storage.ServerSnapshot
	var err error

	if snapshotID == "latest" || snapshotID == "" {
		if e.store != nil {
			snaps, err := e.store.ListSnapshots(ctx, server.ID)
			if err != nil || len(snaps) == 0 {
				return fmt.Errorf("no snapshots found for server %s: %w", server.ID, err)
			}
			snapshot = snaps[0]
		} else {
			return fmt.Errorf("store required to resolve latest snapshot")
		}
	} else {
		if e.store != nil {
			snapshot, err = e.store.GetSnapshot(ctx, snapshotID)
			if err != nil {
				return fmt.Errorf("failed to get snapshot %s: %w", snapshotID, err)
			}
		} else {
			return fmt.Errorf("store required to find snapshot %s", snapshotID)
		}
	}

	if _, err := os.Stat(snapshot.FilePath); err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("snapshot archive not found on disk at: %s", snapshot.FilePath)
		}
		return fmt.Errorf("failed to stat snapshot archive %s: %w", snapshot.FilePath, err)
	}

	// Verify checksum sidecar if present
	sidecarPath := snapshot.FilePath + ".sha256"
	if sidecarBytes, err := os.ReadFile(sidecarPath); err == nil {
		parts := strings.Fields(string(sidecarBytes))
		if len(parts) > 0 {
			expectedSum := parts[0]
			actualSum, err := files.SHA256File(snapshot.FilePath)
			if err != nil {
				return fmt.Errorf("failed to checksum snapshot archive: %w", err)
			}
			if !strings.EqualFold(actualSum, expectedSum) {
				return fmt.Errorf("cannot safely rollback: snapshot archive checksum mismatch (expected %s, got %s)", expectedSum, actualSum)
			}
		}
	}

	// Verify zip archive integrity before stopping container or modifying filesystem
	if err := files.VerifyZipArchive(snapshot.FilePath); err != nil {
		return fmt.Errorf("cannot safely rollback: snapshot archive failed integrity verification: %w", err)
	}

	info, err := e.storageInfo(ctx, server)
	if err != nil {
		return fmt.Errorf("cannot safely rollback: %w", err)
	}
	transportOnly := nodestorage.RequiresRemoteTransport(info)
	var worldRoot string
	if !transportOnly {
		worldRoot, err = e.worldRoot(ctx, server, true)
		if err != nil {
			return fmt.Errorf("cannot safely rollback: %w", err)
		}
	}

	// Journal the mutation window (OSS-229/OSS-235): the per-server active
	// lock keeps this rollback from interleaving with other lifecycle
	// writers of the same world, and startup recovery observes interrupted
	// rollbacks instead of letting a retry guess.
	return operation.RunJournaled(ctx, e.store, e.log, server, "snapshot-rollback", "", func() error {
		// Lifecycle concurrency guard (prevent racing with user/reconciler operations)
		transition, err := docker.TryBeginServerTransition(server.ID)
		if err != nil {
			return fmt.Errorf("cannot safely rollback: server %s is currently undergoing another transition", server.ID)
		}
		defer transition.Release()

		// A rollback restarts the container if it was running before the
		// snapshot, so it must contend with other starts on that node (OSS-405).
		release, err := e.admission.Acquire(ctx, server.NodeID)
		if err != nil {
			return fmt.Errorf("cannot safely rollback: node %s start admission: %w", server.NodeID, err)
		}
		defer release()

		dockerCli, err := e.resolveDocker(server.NodeID)
		if err != nil {
			if errors.Is(err, docker.ErrNoClient) && server.ContainerID != "" {
				return fmt.Errorf("cannot safely rollback: container %s exists but docker client is unavailable", server.ContainerID)
			}
			if errors.Is(err, docker.ErrNoClient) && server.ContainerID == "" {
				dockerCli = nil
			} else {
				// Abort before stopping the container or touching files: the
				// snapshot must not be applied while the server's node cannot be
				// reached.
				return fmt.Errorf("cannot safely rollback: %w", err)
			}
		}

		// Establish the live container state before any write: the database
		// status is not evidence of what the daemon is doing (OSS-235).
		wasRunning := false
		if server.ContainerID != "" {
			if dockerCli == nil {
				return fmt.Errorf("cannot safely rollback: container %s exists but docker client is unavailable", server.ContainerID)
			}
			status, serr := dockerCli.GetContainerStatus(ctx, server.ContainerID)
			if serr != nil {
				return fmt.Errorf("cannot safely rollback: cannot verify server state: %w", serr)
			}
			if status == storage.StatusError {
				return fmt.Errorf("cannot safely rollback: server state is unknown")
			}
			if status == storage.StatusRunning || status == storage.StatusUnhealthy || status == storage.StatusStarting || status == storage.StatusPaused {
				wasRunning = true
				e.log.Info("Stopping container %s before rollback...", server.ContainerID)
				if _, err := dockerCli.StopContainer(ctx, server.ContainerID); err != nil {
					return fmt.Errorf("cannot safely rollback: failed to stop running container %s: %w", server.ContainerID, err)
				}
			}
		}

		e.log.Info("Rolling back server %s to snapshot %s (%s)...", server.Name, snapshot.ID, snapshot.Name)

		var extracted int
		if transportOnly {
			acc, aerr := e.storageResolver.ForNode(ctx, info, server.DataPath)
			if aerr != nil {
				return aerr
			}
			defer func() { _ = acc.Close() }()
			extracted, err = nodestorage.ReplaceTreeFromZipFile(ctx, acc, snapshot.FilePath)
			if err != nil {
				return fmt.Errorf("failed to extract snapshot archive: %w", err)
			}
			e.log.Info("Restored %d files through node storage from snapshot %s", extracted, snapshot.ID)
		} else {
			// Restore through a clean staged swap: stale files from the current
			// tree never survive the rollback, and a failed extract leaves it
			// untouched (OSS-235).
			extracted, err = files.ExtractArchiveAtomicLimit(ctx, snapshot.FilePath, worldRoot, e.rollbackMaxBytes)
			if err != nil {
				return fmt.Errorf("failed to extract snapshot archive: %w", err)
			}
			e.log.Info("Restored %d files to %s from snapshot %s", extracted, worldRoot, snapshot.ID)
		}

		// Restart container if it was running before rollback
		if wasRunning && dockerCli != nil && server.ContainerID != "" {
			e.log.Info("Restarting container %s following snapshot rollback...", server.ContainerID)
			if err := dockerCli.StartContainer(ctx, server.ContainerID); err != nil {
				return fmt.Errorf("rollback succeeded but failed to restart container %s: %w", server.ContainerID, err)
			}
			server.Status = storage.StatusStarting
			now := time.Now().UTC()
			server.LastStarted = &now
			if e.store != nil {
				// The caller read server before the transition was held, so its
				// other columns can be older than the row.
				_ = e.store.UpdateServerFields(ctx, server.ID, map[string]any{"status": server.Status, "last_started": now})
			}
		}

		return nil
	})
}

// ListSnapshots returns all snapshots for a server
func (e *Engine) ListSnapshots(ctx context.Context, serverID string) ([]*storage.ServerSnapshot, error) {
	if e.store == nil {
		return nil, fmt.Errorf("store not available")
	}
	return e.store.ListSnapshots(ctx, serverID)
}

// RemoveFiles removes a snapshot's archive and then its checksum file, and
// returns the error that left one of them in place. A file that is already
// gone is no error. On an error the caller keeps the snapshot's record:
// retention works from the records, so a file without one is never tried
// again. An empty path names no archive, and its checksum path would be a file
// in the working directory.
func RemoveFiles(archivePath string) error {
	if archivePath == "" {
		return nil
	}
	err := os.Remove(archivePath)
	if err == nil || errors.Is(err, os.ErrNotExist) {
		err = os.Remove(archivePath + ".sha256")
	}
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// DeleteSnapshot removes a snapshot from disk and then from the DB. A snapshot
// whose files could not both be removed keeps its record.
func (e *Engine) DeleteSnapshot(ctx context.Context, snapshotID string) error {
	if e.store == nil {
		return fmt.Errorf("store not available")
	}
	snap, err := e.store.GetSnapshot(ctx, snapshotID)
	if err != nil {
		return err
	}

	if err := RemoveFiles(snap.FilePath); err != nil {
		return fmt.Errorf("snapshot %s keeps its record because its files could not be removed: %w", snapshotID, err)
	}
	return e.store.DeleteSnapshot(ctx, snapshotID)
}

// PruneSnapshots enforces retention limits (max count and age) for a server.
// A snapshot whose files could not both be removed keeps its record, so the
// next prune tries again. That is logged, once for each such snapshot, and is
// not returned as an error.
func (e *Engine) PruneSnapshots(ctx context.Context, serverID string) (int, error) {
	if e.store == nil || (e.maxSnapshots <= 0 && e.retentionDays <= 0) {
		return 0, nil
	}
	snaps, err := e.store.ListSnapshots(ctx, serverID)
	if err != nil {
		return 0, err
	}
	if len(snaps) == 0 {
		return 0, nil
	}

	toDelete := make(map[string]*storage.ServerSnapshot)

	// Count-based pruning: keep newest maxSnapshots
	if e.maxSnapshots > 0 && len(snaps) > e.maxSnapshots {
		for _, s := range snaps[e.maxSnapshots:] {
			toDelete[s.ID] = s
		}
	}

	// Age-based pruning: keep at least 1 most recent snapshot regardless of age
	if e.retentionDays > 0 {
		cutoff := time.Now().AddDate(0, 0, -e.retentionDays)
		for _, s := range snaps[1:] {
			if s.CreatedAt.Before(cutoff) {
				toDelete[s.ID] = s
			}
		}
	}

	pruned := 0
	var firstErr error
	for _, s := range toDelete {
		if err := RemoveFiles(s.FilePath); err != nil {
			e.log.Error("Expired snapshot %s (%s) of server %s keeps its record because its files could not be removed; the next prune tries again: %v", s.ID, s.Name, serverID, err)
			continue
		}
		e.log.Info("Pruning expired snapshot %s (%s)", s.ID, s.Name)
		if err := e.store.DeleteSnapshot(ctx, s.ID); err != nil {
			if firstErr == nil {
				firstErr = err
			}
		} else {
			pruned++
		}
	}
	return pruned, firstErr
}

// pruneSnapshots is an internal helper retained for compatibility.
func (e *Engine) pruneSnapshots(ctx context.Context, serverID string) {
	_, _ = e.PruneSnapshots(ctx, serverID)
}

// PruneAllSnapshots runs retention pruning across all registered servers.
func (e *Engine) PruneAllSnapshots(ctx context.Context) (int, error) {
	if e.store == nil || (e.maxSnapshots <= 0 && e.retentionDays <= 0) {
		return 0, nil
	}
	servers, err := e.store.ListServers(ctx)
	if err != nil {
		return 0, err
	}
	totalPruned := 0
	var firstErr error
	for _, srv := range servers {
		pruned, err := e.PruneSnapshots(ctx, srv.ID)
		totalPruned += pruned
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return totalPruned, firstErr
}

// worldRoot is the controller-side directory that holds this server's files.
// Local nodes keep DataPath. Remote nodes use the shared-storage mount, and
// a remote node with no reachable storage is refused.
func (e *Engine) worldRoot(ctx context.Context, server *storage.Server, write bool) (string, error) {
	if nodestorage.IsLegacyLocalNodeID(server.NodeID) {
		return server.DataPath, nil
	}
	info, err := e.storageInfo(ctx, server)
	if err != nil {
		return "", err
	}
	if write {
		return nodestorage.EnsureDataRoot(info, server.DataPath, e.storageResolver)
	}
	return nodestorage.MapDataPath(info, server.DataPath, e.storageResolver)
}

func (e *Engine) storageInfo(ctx context.Context, server *storage.Server) (nodestorage.NodeInfo, error) {
	if nodestorage.IsLegacyLocalNodeID(server.NodeID) {
		return nodestorage.LocalNode(), nil
	}
	if e.store == nil {
		return nodestorage.NodeInfo{}, fmt.Errorf("store is required to resolve node storage")
	}
	node, err := e.store.GetNode(ctx, server.NodeID)
	if err != nil {
		return nodestorage.NodeInfo{}, fmt.Errorf("resolve storage node %q: %w", server.NodeID, err)
	}
	return node.StorageInfo(), nil
}

func gatherAccessorPaths(acc nodestorage.Accessor) ([]string, error) {
	var paths []string
	var walk func(rel string) error
	walk = func(rel string) error {
		entries, err := acc.ReadDir(rel)
		if err != nil {
			return err
		}
		for _, d := range entries {
			name := d.Name()
			if d.IsDir() && (name == ".git" || name == ".carbon-panel_modpack_git" ||
				name == ".carbon-panel_modpack_staged" || name == ".carbon-panel_snapshots" ||
				name == "logs" || name == "crash-reports" ||
				name == ".carbon-restore-stage" || name == ".carbon-restore-old") {
				continue
			}
			child := name
			if rel != "." && rel != "" {
				child = path.Join(rel, name)
			}
			// The archiver takes a listed directory with everything below it,
			// so a path below the top level is not listed again: that would
			// write it once more for each directory above it. The archiver
			// does not enter a directory that IsWriteStaging names, though,
			// so what is in one is still listed, as it was.
			if rel == "." || nodestorage.IsWriteStaging(rel) {
				paths = append(paths, child)
			}
			if d.IsDir() {
				if err := walk(child); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if err := walk("."); err != nil {
		return nil, err
	}
	if len(paths) == 0 {
		paths = []string{"."}
	}
	return paths, nil
}

// gatherVolumePaths lists, relative to dataDir, the paths a snapshot gives the
// archiver.
//
// The archiver takes a listed directory with everything below it. So the
// entries at the top of dataDir are listed, without the caches, git repos and
// temp dirs named below, and the files and directories further down are not:
// listing one again writes it once more for each directory above it.
//
// A link further down that leaves dataDir is still listed, unless the walk
// skipped a directory above it for its name. The archiver passes over such a
// link when it walks the directory. Given the link's own path, it stops the
// snapshot when the link points to a file: left out of the archive, the link
// would be removed by a rollback. (One that points to a directory is passed
// over either way, as it was.) A link that stays inside dataDir is met by the
// walk, which archives it when it points to a file and stops the snapshot
// when it does not, so listing it too would only write the file twice.
func gatherVolumePaths(dataDir string) ([]string, error) {
	var paths []string

	err := filepath.WalkDir(dataDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if path == dataDir {
			return nil
		}

		name := d.Name()
		// Skip internal caches, git repos, temp dirs
		if d.IsDir() {
			if name == ".git" || name == ".carbon-panel_modpack_git" ||
				name == ".carbon-panel_modpack_staged" || name == ".carbon-panel_snapshots" ||
				name == "logs" || name == "crash-reports" {
				return fs.SkipDir
			}
		}

		rel, err := filepath.Rel(dataDir, path)
		if err != nil {
			return nil
		}
		if filepath.Dir(rel) != "." && (d.IsDir() || d.Type().IsRegular() || files.WithinReal(dataDir, path)) {
			return nil
		}
		paths = append(paths, rel)
		return nil
	})

	return paths, err
}

// pauseWorldSaves freezes world saves through the shared quiesce rules
// (QuiesceWorld); the consistency level says what the snapshot may claim.
func (e *Engine) pauseWorldSaves(ctx context.Context, server *storage.Server) (func() error, Consistency) {
	return QuiesceWorld(ctx, e.sender, e.log, server)
}
