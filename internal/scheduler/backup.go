// SPDX-License-Identifier: MIT AND MPL-2.0
// This file includes DiscoPanel material under the MIT License,
// Copyright (c) 2025 Nicholas W. Heyer. The MIT license text is in LICENSE
// and still applies to that inherited material.
// Maintainer changes are licensed under the Mozilla Public License, v. 2.0.
// If a copy of the MPL was not distributed with this file, You can obtain
// one at https://mozilla.org/MPL/2.0/.

package scheduler

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/athNdev/carbon-panel/internal/backupcrypt"
	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/docker"
	"github.com/athNdev/carbon-panel/internal/nodestorage"
	"github.com/athNdev/carbon-panel/internal/operation"
	s3uploader "github.com/athNdev/carbon-panel/internal/s3"
	"github.com/athNdev/carbon-panel/internal/snapshot"
	"github.com/athNdev/carbon-panel/internal/worldstore"
	"github.com/athNdev/carbon-panel/pkg/files"
	"github.com/google/uuid"
)

// BackupTaskConfig represents configuration for backup tasks
type BackupTaskConfig struct {
	BackupName    string   `json:"backup_name"`
	Paths         []string `json:"paths"`
	Compress      bool     `json:"compress"`
	RetentionDays int      `json:"retention_days"`
	MaxBackups    int      `json:"max_backups"`
	MinBackups    int      `json:"min_backups"`
	// Exclude is extra globs on top of defaultBackupExcludes.
	Exclude []string `json:"exclude"`
	// StopForBackup stops a running, starting or unhealthy server for the archive
	// and starts it again afterwards, including when the archive fails. A failed
	// restart is returned with the backup error so the server is not left
	// stopped silently.
	StopForBackup bool `json:"stop_for_backup"`
}

func secureBackupArtifact(path string) error {
	return os.Chmod(path, 0600)
}

// defaultBackupExcludes drops lock files, rotated logs, map tiles,
// profiler temp files, and the server work-temp directory from every
// scheduled archive. .tmp holds modpack downloads and extracted native
// libraries, not world data.
var defaultBackupExcludes = []string{
	"session.lock",
	"logs/*.gz",
	"dynmap/web/tiles",
	"spark/tmp",
	".tmp",
}

// modpackCloneDir is the clone that a server's modpack tasks keep in its data
// folder. A backup of the whole folder leaves it out: a modpack run changes it
// while a backup reads it, and a run makes it again when it is not there.
const modpackCloneDir = ".carbon-panel_modpack_git"

// leftOutOfFolderBackup reports whether a backup of the whole data folder
// leaves rel out. rel is separated by slashes.
func leftOutOfFolderBackup(rel string, excludes []string) bool {
	return rel == modpackCloneDir || strings.HasPrefix(rel, modpackCloneDir+"/") || files.PathExcluded(rel, excludes)
}

// beforeBackupArchive, when set, runs after the backup journal row is
// executing and before world saves are paused or the archive is written.
// Tests use it to observe that a crash at that point would leave the row
// active.
var beforeBackupArchive func() error

// Archives server data into the configured backup directory.
// The archive holds the server's lifecycle transition for its whole window,
// including save pause, an optional stop, and the restart. Restore and
// wake take the same transition, so they cannot mutate this world until
// the backup releases it.
func (s *Scheduler) executeBackupTask(ctx context.Context, server *storage.Server, task *storage.ScheduledTask) (output string, err error) {
	var config BackupTaskConfig
	if task.Config != "" {
		if err := json.Unmarshal([]byte(task.Config), &config); err != nil {
			return "", fmt.Errorf("invalid backup config: %w", err)
		}
	}
	displayName := config.BackupName
	if displayName == "" {
		displayName = task.Name
	}
	output, _, err = s.runBackupArchive(ctx, server, displayName, config)
	return output, err
}

// RunManualBackup runs an on-demand backup without a schedule, through the
// same journaled pipeline as scheduled tasks. It returns the scheduler output
// and the stored backup record.
func (s *Scheduler) RunManualBackup(ctx context.Context, server *storage.Server, config BackupTaskConfig) (string, *storage.BackupRecord, error) {
	displayName := config.BackupName
	if displayName == "" {
		displayName = "Manual backup"
	}
	return s.runBackupArchive(ctx, server, displayName, config)
}

// runBackupArchive executes the journaled backup pipeline shared by scheduled
// tasks and on-demand backups: node-aware paths, save quiescing, manifest
// archive, verification, encryption, offsite upload and retention.
func (s *Scheduler) runBackupArchive(ctx context.Context, server *storage.Server, displayName string, config BackupTaskConfig) (output string, created *storage.BackupRecord, err error) {

	if s.appConfig == nil || s.appConfig.Storage.BackupDir == "" {
		return "", nil, fmt.Errorf("backup directory is not configured")
	}
	if server.DataPath == "" {
		return "", nil, fmt.Errorf("server has no data directory")
	}

	// Server data lives on the owning node; resolve the controller-side root
	// once for both the world-data seam and the legacy zip pipeline (ADR 0005).
	// Nodes without reachable storage fail the task rather than archiving a
	// controller-local path that is not the server's data. Transport-only
	// nodes stream through nodestorage.ForNode and never map a local tree.
	worldDataPath := server.DataPath
	var nodeInfo nodestorage.NodeInfo
	if !nodestorage.IsLegacyLocalNodeID(server.NodeID) {
		node, nerr := s.store.GetNode(ctx, server.NodeID)
		if nerr != nil {
			return "", nil, fmt.Errorf("resolve storage node %q: %w", server.NodeID, nerr)
		}
		nodeInfo = node.StorageInfo()
		if !nodestorage.RequiresRemoteTransport(nodeInfo) {
			mapped, merr := nodestorage.MapDataPath(nodeInfo, server.DataPath)
			if merr != nil {
				return "", nil, merr
			}
			worldDataPath = mapped
		}
	}

	// Explicit path requests validate their configured paths up front; the
	// default backup covers the full state tree through the world-data seam.
	// Transport-only nodes resolve paths through the accessor after it opens.
	var paths, missing []string
	if len(config.Paths) > 0 && !nodestorage.RequiresRemoteTransport(nodeInfo) {
		var pathErr error
		paths, missing, pathErr = resolveBackupPaths(worldDataPath, config.Paths)
		if pathErr != nil {
			return "", nil, pathErr
		}
	}

	// Backups are grouped per server using the unique server data directory name
	destDir := filepath.Join(s.appConfig.Storage.BackupDir, filepath.Base(server.DataPath))
	if err := os.MkdirAll(destDir, 0700); err != nil {
		return "", nil, fmt.Errorf("failed to create backup directory: %w", err)
	}
	if err := os.Chmod(destDir, 0700); err != nil {
		return "", nil, fmt.Errorf("failed to secure backup directory: %w", err)
	}

	prefix := files.SanitizePathName(displayName)
	archivePrefix := boundedBackupPrefix(prefix)
	backupID := uuid.NewString()
	destPath := filepath.Join(destDir, fmt.Sprintf("%s_%s_%s.zip", archivePrefix, time.Now().UTC().Format("20060102-150405"), backupID))

	transition, terr := docker.TryBeginServerTransition(server.ID)
	if terr != nil {
		return "", nil, fmt.Errorf("backup refused while another lifecycle operation owns the server: %w", terr)
	}
	defer transition.Release()

	// The journal row is the crash record. It is written before saves are
	// paused or the archive is created, and an empty request id keeps this
	// run distinct from the previous backup. A failure to store the intent
	// returns before either of those mutations.
	err = operation.RunJournaled(ctx, s.store, s.log, server, "backup", "", func() (runErr error) {
		if beforeBackupArchive != nil {
			if hookErr := beforeBackupArchive(); hookErr != nil {
				return hookErr
			}
		}
		// Recover older accepted uploads before quiescing the game. The same
		// server transition also admits backup deletion and world restore.
		recoveryNote := s.recoverBackupOffsite(ctx, server.ID)

		restart := false
		resumeSaves, consistency := s.pauseWorldSaves(ctx, server)
		defer func() {
			if restart {
				// The server was stopped for the archive; save state resets on
				// its next boot and save-on would target a stopped server.
				return
			}
			if rerr := resumeSaves(); rerr != nil {
				s.log.Error("%v", rerr)
				output += "; WARNING: " + rerr.Error()
			}
		}()

		if config.StopForBackup {
			var down bool
			var stopErr error
			restart, down, stopErr = s.stopServerForBackup(ctx, server)
			if stopErr != nil {
				return stopErr
			}
			if down {
				// A stopped server is the strongest consistency claim an
				// archive can make.
				consistency = snapshot.ConsistencyVerifiedStopped
			} else if consistency == snapshot.ConsistencyVerifiedStopped {
				// That was the recorded status. The container says otherwise.
				consistency = snapshot.ConsistencyCrashConsistent
			}
		}
		if restart {
			defer func() {
				restartCtx, done := s.restartContext(ctx)
				defer done()
				if startErr := s.startServerAfterBackup(restartCtx, server); startErr != nil {
					if runErr != nil {
						runErr = fmt.Errorf("%w; restart after backup failed: %v", runErr, startErr)
						return
					}
					runErr = fmt.Errorf("backup written but restart failed: %w", startErr)
				} else if runErr == nil && ctx.Err() != nil {
					// The run is recorded as cancelled or timed out, not as completed.
					runErr = fmt.Errorf("backup written and server started, but the run had ended: %w", ctx.Err())
				}
			}()
		}

		start := time.Now()
		excludes := append(append([]string{}, defaultBackupExcludes...), config.Exclude...)
		var count int
		if nodestorage.RequiresRemoteTransport(nodeInfo) {
			var cerr error
			count, cerr = s.archiveWorldViaAccessor(ctx, server, nodeInfo, destPath, config, excludes)
			if cerr != nil {
				return fmt.Errorf("failed to create backup archive: %w", cerr)
			}
		} else if len(config.Paths) == 0 {
			// Default backups run through the world-data seam (worldstore): a
			// deterministic manifest archive covering the full server state tree
			// minus excludes, streamed to disk. See ADR 0004.
			owner, oerr := docker.LoadOrCreateInstallationID(s.appConfig.Storage.DataDir)
			if oerr != nil {
				return fmt.Errorf("installation identity: %w", oerr)
			}
			ws, werr := worldstore.OpenServerWorlds(owner, server.ID, server.NodeID,
				filepath.Join(s.appConfig.Storage.DataDir, "worldstore-journal"), worldDataPath)
			if werr != nil {
				return fmt.Errorf("open world store: %w", werr)
			}
			defer func() { _ = ws.Close() }()
			if rerr := ws.Recover(); rerr != nil {
				return fmt.Errorf("world store recovery: %w", rerr)
			}
			if _, cerr := ws.BackupTo(ws.Identity(), destPath, func(rel string) bool {
				return leftOutOfFolderBackup(rel, excludes)
			}); cerr != nil {
				return fmt.Errorf("failed to create backup archive: %w", cerr)
			}
			if zr, zerr := zip.OpenReader(destPath); zerr == nil {
				for _, f := range zr.File {
					if strings.TrimSuffix(f.Name, "/") != ".worldstore-manifest.json" {
						count++
					}
				}
				_ = zr.Close()
			}
		} else {
			// Explicit path requests keep the legacy zip pipeline so existing
			// custom-path tasks behave exactly as before (ADR 0004).
			var cerr error
			count, cerr = files.CreateZipArchive(paths, worldDataPath, destPath, config.Compress, func(rel string) bool {
				return files.PathExcluded(rel, excludes)
			})
			if cerr != nil {
				return fmt.Errorf("failed to create backup archive: %w", cerr)
			}
		}
		if err := secureBackupArtifact(destPath); err != nil {
			return fmt.Errorf("failed to secure backup archive: %w", err)
		}

		// Verify the plaintext archive before any encryption wrapper so a corrupt
		// archive fails as itself (OSS-236).
		if err := verifyZipArchive(destPath); err != nil {
			return fmt.Errorf("backup archive failed verification: %w", err)
		}

		// Authenticated encryption at rest and offsite (OSS-236). The stored
		// artifact is the ciphertext and its checksum covers the ciphertext.
		key, kerr := s.backupKey()
		if kerr != nil {
			return kerr
		}
		encrypted := false
		keyID := ""
		if key != nil {
			tmp := destPath + ".enc-tmp"
			if err := backupcrypt.EncryptFile(destPath, tmp, key); err != nil {
				_ = os.Remove(tmp)
				return fmt.Errorf("failed to encrypt backup archive: %w", err)
			}
			if err := os.Rename(tmp, destPath); err != nil {
				_ = os.Remove(tmp)
				return fmt.Errorf("failed to finalize encrypted backup archive: %w", err)
			}
			if err := secureBackupArtifact(destPath); err != nil {
				return fmt.Errorf("failed to secure encrypted backup archive: %w", err)
			}
			encrypted = true
			keyID = key.ID
		}

		var size int64
		if info, err := os.Stat(destPath); err == nil {
			size = info.Size()
		}

		// Integrity proof (MINE-146): checksum sidecar + CRC verification.
		sum, sumErr := sha256File(destPath)
		if sumErr != nil {
			return fmt.Errorf("failed to checksum backup archive: %w", sumErr)
		}
		sidecarPath := destPath + ".sha256"
		if err := os.WriteFile(sidecarPath, []byte(sum+"  "+filepath.Base(destPath)+"\n"), 0600); err != nil {
			return fmt.Errorf("failed to write backup checksum: %w", err)
		}

		// A verified archive survives even if the catalog is unavailable.
		// Publication and retention need a recorded archive to proceed.
		rec := &storage.BackupRecord{
			ID: backupID, ServerID: server.ID,
			Name: filepath.Base(destPath), Path: destPath,
			SizeBytes: size, SHA256: sum, Status: "complete",
			Encrypted: encrypted, EncryptionKeyID: keyID,
		}
		recordCtx, recorded := recordContext(ctx)
		catalogErr := s.store.CreateBackupRecord(recordCtx, rec)
		recorded()

		// Offsite failures are reported without failing the local backup.
		remoteNote := ""
		offsiteCatalogIncomplete := false
		if catalogErr != nil {
			s.log.Error("Backup: failed to record backup %s: %v", destPath, catalogErr)
			remoteNote = "; catalog: FAILED (verified local archive kept); offsite: skipped (backup is local-only)"
		} else if s3uploader.Enabled(s.appConfig.Storage.S3) {
			key, uploadErr := s.uploadBackupToS3(ctx, server, rec, destPath)
			switch {
			case uploadErr == nil:
				remoteNote = fmt.Sprintf("; offsite: S3 (%s)", key)
			case key != "":
				offsiteCatalogIncomplete = true
				remoteNote = fmt.Sprintf("; offsite: catalog update FAILED after S3 upload (%s). Only the local copy is cataloged", key)
			default:
				remoteNote = fmt.Sprintf("; offsite: FAILED (%v). Backup is local-only", uploadErr)
			}
			if uploadErr != nil {
				s.log.Error("Backup %s: %v", destPath, uploadErr)
			}
		} else {
			remoteNote = "; offsite: disabled (backup is local-only)"
		}
		if encrypted {
			remoteNote += fmt.Sprintf("; encrypted (key %s)", keyID)
		}

		var pruned int
		var pruneErr error
		if catalogErr == nil {
			created = rec
			if !offsiteCatalogIncomplete {
				pruned, pruneErr = s.pruneServerBackups(ctx, server, destDir, prefix+"_", config.RetentionDays, config.MinBackups, config.MaxBackups, archivePrefix+"_")
			}
		}

		output = fmt.Sprintf("backup created: %s (%d files, %s, sha256:%s, took %s, consistency: %s)%s%s",
			filepath.Base(destPath), count, formatBytes(size), sum[:12], time.Since(start).Round(time.Millisecond), consistency, remoteNote, recoveryNote)
		if len(missing) > 0 {
			output += fmt.Sprintf("; skipped missing paths: %s", strings.Join(missing, ", "))
		}
		if pruned > 0 {
			output += fmt.Sprintf("; pruned %d old backup(s)", pruned)
		}
		if pruneErr != nil {
			output += fmt.Sprintf("; prune warning: %v", pruneErr)
		}
		return nil
	})
	return output, created, err
}

// archiveWorldViaAccessor writes a backup archive through nodestorage.ForNode.
// The artifact lands in destPath on the controller; world bytes never pass
// through a controller-local data tree (ADR 0004/0005).
func (s *Scheduler) archiveWorldViaAccessor(ctx context.Context, server *storage.Server, info nodestorage.NodeInfo, destPath string, config BackupTaskConfig, excludes []string) (int, error) {
	acc, err := s.storageResolver.ForNode(ctx, info, server.DataPath)
	if err != nil {
		return 0, err
	}
	defer func() { _ = acc.Close() }()

	if len(config.Paths) == 0 {
		if _, err := worldstore.BackupToAccessor(acc, destPath, func(rel string) bool {
			return leftOutOfFolderBackup(rel, excludes)
		}); err != nil {
			return 0, err
		}
		count := 0
		if zr, zerr := zip.OpenReader(destPath); zerr == nil {
			for _, f := range zr.File {
				if strings.TrimSuffix(f.Name, "/") != ".worldstore-manifest.json" {
					count++
				}
			}
			_ = zr.Close()
		}
		return count, nil
	}

	paths, _, err := resolveBackupPathsAccessor(acc, config.Paths)
	if err != nil {
		return 0, err
	}
	out, err := os.OpenFile(destPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return 0, err
	}
	count, zerr := nodestorage.WriteZip(ctx, acc, paths, out, config.Compress)
	cerr := out.Close()
	if zerr != nil {
		_ = os.Remove(destPath)
		return 0, zerr
	}
	if cerr != nil {
		_ = os.Remove(destPath)
		return 0, cerr
	}
	return count, nil
}

func resolveBackupPathsAccessor(acc nodestorage.Accessor, requested []string) (paths []string, missing []string, err error) {
	cleaned := make([]string, 0, len(requested))
	for _, p := range requested {
		rel := filepath.ToSlash(filepath.Clean(strings.TrimSpace(p)))
		if rel == "" || rel == "." {
			continue
		}
		if filepath.IsAbs(rel) || rel == ".." || strings.HasPrefix(rel, "../") {
			return nil, nil, fmt.Errorf("invalid backup path %q: must be relative to the server directory", p)
		}
		cleaned = append(cleaned, rel)
	}
	if len(cleaned) == 0 {
		if _, serr := acc.Stat("world"); serr != nil {
			return nil, nil, fmt.Errorf("no world directory found to back up (configure explicit paths for a custom layout): %w", serr)
		}
		return []string{"world"}, nil, nil
	}
	for _, rel := range cleaned {
		if _, serr := acc.Stat(rel); serr != nil {
			missing = append(missing, rel)
			continue
		}
		paths = append(paths, rel)
	}
	if len(paths) == 0 {
		return nil, nil, fmt.Errorf("none of the configured backup paths exist in the server directory")
	}
	return paths, missing, nil
}

// Validates the requested paths against the server data
// directory and returns the relative paths to archive plus any that were
// configured but do not exist. An empty request means the server's world directory.
func resolveBackupPaths(dataPath string, requested []string) (paths []string, missing []string, err error) {
	cleaned := make([]string, 0, len(requested))
	for _, p := range requested {
		rel := filepath.Clean(strings.TrimSpace(p))
		if rel == "" || rel == "." {
			continue
		}
		if filepath.IsAbs(rel) || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return nil, nil, fmt.Errorf("invalid backup path %q: must be relative to the server directory", p)
		}
		cleaned = append(cleaned, rel)
	}

	if len(cleaned) == 0 {
		// Default backup: archive the server's world directory and any dimension siblings
		worldDirs, err := files.FindWorldDirs(dataPath)
		if err != nil {
			return nil, nil, fmt.Errorf("no world directory found to back up (configure explicit paths for a custom layout): %w", err)
		}
		for _, dir := range worldDirs {
			rel, err := filepath.Rel(dataPath, dir)
			if err != nil {
				return nil, nil, fmt.Errorf("failed to resolve world directory: %w", err)
			}
			paths = append(paths, rel)
		}
		return paths, nil, nil
	}

	for _, rel := range cleaned {
		if _, err := os.Stat(filepath.Join(dataPath, rel)); err != nil {
			missing = append(missing, rel)
			continue
		}
		paths = append(paths, rel)
	}
	if len(paths) == 0 {
		return nil, nil, fmt.Errorf("none of the configured backup paths exist in the server directory")
	}
	return paths, missing, nil
}

// pauseWorldSaves freezes world saves for the archive through the shared
// quiesce rules (snapshot.QuiesceWorld). The consistency level says what the
// archive may claim; the resume function reports failure so a world left in
// save-off is never silent (OSS-235).
func (s *Scheduler) pauseWorldSaves(ctx context.Context, server *storage.Server) (func() error, snapshot.Consistency) {
	return snapshot.QuiesceWorld(ctx, s.sender, s.log, server)
}

// backupKey resolves the configured backup encryption key. A nil key with no
// error is the explicit disabled-encryption state (OSS-236).
func (s *Scheduler) backupKey() (*backupcrypt.Key, error) {
	enc := s.appConfig.Storage.BackupEncryption
	return backupcrypt.ResolveKey(enc.KeyID, enc.Key)
}

// maxBackupsPrunedPerRun is the most backup records one prune removes. The
// prune runs before world saves are turned back on or the server is
// restarted, so a long backlog is removed over several runs.
const maxBackupsPrunedPerRun = 100

// The prefix is already sanitized to ASCII. Reserve filename bytes for the
// timestamp, UUID and the longest suffix (.partial or .enc-tmp).
func boundedBackupPrefix(prefix string) string {
	const maxPrefix = 255 - len("_20060102-150405_12345678-1234-1234-1234-123456789abc.zip.partial")
	if len(prefix) <= maxPrefix {
		return prefix
	}
	sum := sha256.Sum256([]byte(prefix))
	// '~' cannot appear in the sanitized task prefix, so this namespace does
	// not overlap with ordinary names. Keep the full prefix for legacy reads.
	suffix := "~" + hex.EncodeToString(sum[:16])
	return prefix[:maxPrefix-len(suffix)] + suffix
}

// pruneServerBackups enforces backup retention rules (retentionDays, minBackups, maxBackups)
// across both database records (including remote S3 copies) and local disk files.
// Files and records marked locked or ending in .locked.zip are sticky and never pruned.
// One run removes at most maxBackupsPrunedPerRun records, the oldest first.
func (s *Scheduler) pruneServerBackups(ctx context.Context, server *storage.Server, destDir, prefix string, retentionDays, minBackups, maxBackups int, alternatePrefixes ...string) (int, error) {
	if retentionDays <= 0 && maxBackups <= 0 {
		return 0, nil
	}

	var lockedNames, keptNames map[string]bool
	totalPruned := 0
	var firstErr error
	matches := func(name string) bool {
		if strings.HasPrefix(name, prefix) {
			return true
		}
		for _, alternate := range alternatePrefixes {
			if strings.HasPrefix(name, alternate) {
				return true
			}
		}
		return false
	}

	if s.store != nil && server != nil {
		// The backup is finished, so its caller may have left.
		listCtx, listed := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		recs, err := s.store.ListAllBackupRecords(listCtx, server.ID)
		var locked []*storage.BackupRecord
		if err == nil {
			locked, err = s.store.ListLockedBackupRecords(listCtx, server.ID)
		}
		listed()
		if err != nil {
			// The records say which archives are locked.
			s.log.Warn("Failed to list backup records, so no old backups were pruned: %v", err)
			return 0, fmt.Errorf("no old backups were pruned: failed to list backup records: %w", err)
		} else {
			lockedNames = make(map[string]bool)
			for _, r := range locked {
				lockedNames[r.Name] = true
				if r.Path != "" {
					lockedNames[filepath.Base(r.Path)] = true
				}
			}
			var eligible, retained []*storage.BackupRecord
			toDelete := make(map[string]*storage.BackupRecord)

			for _, r := range recs {
				isLocked := r.Locked || lockedNames[r.Name]
				if isLocked || r.Status == storage.BackupStatusRestoring {
					continue
				}
				if !matches(r.Name) && (r.Path == "" || !matches(filepath.Base(r.Path))) {
					continue
				}
				eligible = append(eligible, r)
				if r.Status == storage.BackupStatusDeleting {
					toDelete[r.ID] = r
				} else {
					retained = append(retained, r)
				}
			}

			// ListAllBackupRecords is newest-first (Order("created_at DESC")).
			if maxBackups > 0 && len(retained) > maxBackups {
				for _, r := range retained[maxBackups:] {
					toDelete[r.ID] = r
				}
			}
			if retentionDays > 0 {
				cutoff := time.Now().AddDate(0, 0, -retentionDays)
				protected := max(minBackups, 1)
				if len(retained) > protected {
					for _, r := range retained[protected:] {
						if r.CreatedAt.Before(cutoff) {
							toDelete[r.ID] = r
						}
					}
				}
			}
			// Preserve both the newest complete backup and the newest complete
			// offsite copy. A newer local-only backup cannot replace the latter.
			keptComplete := false
			var offsiteWitness *storage.BackupRecord
			for _, r := range retained {
				if r.Status != "complete" {
					continue
				}
				if !keptComplete {
					delete(toDelete, r.ID)
					keptComplete = true
				}
				if offsiteWitness == nil && r.RemoteKey != "" {
					delete(toDelete, r.ID)
					offsiteWitness = r
				}
				if keptComplete && offsiteWitness != nil {
					break
				}
			}
			// Only the oldest maxBackupsPrunedPerRun of the records due are
			// removed now. The newer ones are kept, with their archives, for
			// a later run. eligible is newest first.
			if left := len(toDelete) - maxBackupsPrunedPerRun; left > 0 {
				s.log.Info("Backup prune for server %s removes %d old backups in this run and leaves %d for later runs", server.ID, maxBackupsPrunedPerRun, left)
				for _, r := range eligible {
					if left == 0 {
						break
					}
					if _, due := toDelete[r.ID]; due {
						delete(toDelete, r.ID)
						left--
					}
				}
			}
			// The disk pass only removes unrecorded archives. Protect every
			// catalog-owned name, including a candidate whose delete fails or
			// cannot start before the deadline.
			keptNames = make(map[string]bool)
			for _, r := range recs {
				keptNames[r.Name] = true
				if r.Path != "" {
					keptNames[filepath.Base(r.Path)] = true
				}
			}

			var up *s3uploader.Uploader
			var backendErr error
			if s3uploader.Enabled(s.appConfig.Storage.S3) {
				up, backendErr = s3uploader.NewUploader(s.appConfig.Storage.S3)
			} else {
				backendErr = errors.New("offsite storage is not configured")
			}
			if backendErr == nil {
				for _, r := range toDelete {
					if r.RemoteKey == "" {
						continue
					}
					if offsiteWitness == nil {
						backendErr = errors.New("the catalog has no complete offsite copy to verify")
					} else {
						verifyCtx, verified := context.WithTimeout(ctx, 5*time.Second)
						backendErr = up.CheckObjectSize(verifyCtx, offsiteWitness.RemoteKey, offsiteWitness.SizeBytes)
						verified()
					}
					if backendErr != nil {
						backendErr = fmt.Errorf("the protected copy could not be verified: %w", backendErr)
					}
					break
				}
			}

			deadline, limited := ctx.Deadline()
			for _, r := range toDelete {
				// No delete starts after the deadline of the run, also when its
				// caller has left.
				if limited && !time.Now().Before(deadline) {
					if firstErr == nil {
						firstErr = fmt.Errorf("failed to delete backup record: %w", context.DeadlineExceeded)
					}
					break
				}
				if r.RemoteKey != "" && backendErr != nil {
					if firstErr == nil {
						firstErr = fmt.Errorf("failed to delete remote backup %s: %w", r.Name, backendErr)
					}
					continue
				}
				beginCtx, begun := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
				started, err := s.store.BeginBackupDeletion(beginCtx, r.ID, server.ID)
				begun()
				if err != nil {
					if firstErr == nil {
						firstErr = fmt.Errorf("failed to mark backup %s for deletion: %w", r.Name, err)
					}
					continue
				}
				if !started {
					continue
				}
				// Delete remote S3 backup first: a failed remote delete must not
				// orphan the object, so the record stays and a later prune
				// retries (OSS-236). Locked and sole verified copies never
				// reach this loop.
				if r.RemoteKey != "" {
					if remoteErr := up.Delete(ctx, r.RemoteKey); remoteErr != nil {
						s.log.Warn("Failed to delete remote S3 backup %s during pruning (keeping the record to retry): %v", r.RemoteKey, remoteErr)
						if firstErr == nil {
							firstErr = fmt.Errorf("failed to delete remote backup %s: %w", r.Name, remoteErr)
						}
						continue
					}
				}
				if err := removeRecordedBackupFiles(r, destDir); err != nil {
					if firstErr == nil {
						firstErr = err
					}
					continue
				}

				// Delete database record
				deleteCtx, deleted := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
				err = s.store.DeleteBackupRecord(deleteCtx, r.ID)
				deleted()
				if err != nil {
					if firstErr == nil {
						firstErr = fmt.Errorf("failed to delete backup record: %w", err)
					}
				} else {
					totalPruned++
				}
			}
		}
	}

	// Clean up any unrecorded or legacy files on disk matching the prefix
	diskPruned, diskErr := pruneBackupsKeeping(destDir, matches, retentionDays, minBackups, maxBackups, keptNames, lockedNames)
	if diskErr != nil && firstErr == nil {
		firstErr = diskErr
	}
	if s.store == nil {
		totalPruned = diskPruned
	}

	return totalPruned, firstErr
}

// removeRecordedBackupFiles removes archives and sidecars associated with a
// catalog row. A failure leaves the row available for a later retry.
func removeRecordedBackupFiles(record *storage.BackupRecord, destDir string) error {
	paths := []string{record.Path}
	if destDir != "" && record.Name != "" {
		paths = append(paths, filepath.Join(destDir, record.Name))
	}
	for _, path := range paths {
		if path == "" {
			continue
		}
		for _, file := range []string{path, path + ".sha256"} {
			if err := os.Remove(file); err != nil && !os.IsNotExist(err) {
				return fmt.Errorf("failed to remove local backup artifact: %w", err)
			}
		}
	}
	return nil
}

// Removes old backups matching prefix in dir, keeping at most maxBackups (0 = unlimited) and dropping any older than retentionDays.
// Age-based expiry never reduces the backup count below minBackups (at minimum the most recent backup is always kept),
// while maxBackups is a hard cap that takes precedence over minBackups.
// Files ending in .locked.zip are sticky: never pruned (MINE-146).
// Returns the number of backups removed.
func pruneBackups(dir, prefix string, retentionDays, minBackups, maxBackups int, lockedNames ...map[string]bool) (int, error) {
	matches := func(name string) bool { return strings.HasPrefix(name, prefix) }
	return pruneBackupsKeeping(dir, matches, retentionDays, minBackups, maxBackups, nil, lockedNames...)
}

// pruneBackupsKeeping is pruneBackups for a caller that has already chosen
// which recorded backups to keep. An archive named in keptNames, with or
// without its extension as for lockedNames, is counted in its place among the
// others, newest first, and is never removed.
func pruneBackupsKeeping(dir string, matches func(string) bool, retentionDays, minBackups, maxBackups int, keptNames map[string]bool, lockedNames ...map[string]bool) (int, error) {
	if retentionDays <= 0 && maxBackups <= 0 {
		return 0, nil
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0, fmt.Errorf("failed to read backup directory: %w", err)
	}

	type backupFile struct {
		name    string
		modTime time.Time
	}
	var backups []backupFile
	for _, entry := range entries {
		if entry.IsDir() || !matches(entry.Name()) || !strings.HasSuffix(entry.Name(), ".zip") {
			continue
		}
		if strings.HasSuffix(entry.Name(), ".locked.zip") {
			continue // sticky backup: exempt from pruning
		}
		locked := false
		for _, lm := range lockedNames {
			if lm != nil && (lm[entry.Name()] || lm[strings.TrimSuffix(entry.Name(), ".zip")]) {
				locked = true
				break
			}
		}
		if locked {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		backups = append(backups, backupFile{name: entry.Name(), modTime: info.ModTime()})
	}

	// Newest first
	sort.Slice(backups, func(i, j int) bool {
		return backups[i].modTime.After(backups[j].modTime)
	})

	toDelete := make(map[string]bool)
	if maxBackups > 0 {
		for _, b := range backups[min(maxBackups, len(backups)):] {
			toDelete[b.name] = true
		}
	}
	if retentionDays > 0 {
		cutoff := time.Now().AddDate(0, 0, -retentionDays)
		// Keep the newest minBackups regardless of age (always at least the most recent backup)
		protected := max(minBackups, 1)
		for _, b := range backups[min(protected, len(backups)):] {
			if b.modTime.Before(cutoff) {
				toDelete[b.name] = true
			}
		}
	}

	for name := range toDelete {
		if keptNames[name] || keptNames[strings.TrimSuffix(name, ".zip")] {
			delete(toDelete, name)
		}
	}

	pruned := 0
	var firstErr error
	for name := range toDelete {
		p := filepath.Join(dir, name)
		if err := os.Remove(p); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		_ = os.Remove(p + ".sha256")
		pruned++
	}
	return pruned, firstErr
}

// uploadBackupToS3 offloads a finished archive and records the object key.
// It returns the object key if upload succeeds, even when cataloging fails.
// DeleteLocalCopy removes local files only after the catalog update succeeds.
func (s *Scheduler) uploadBackupToS3(ctx context.Context, server *storage.Server, rec *storage.BackupRecord, destPath string) (string, error) {
	cfg := s.appConfig.Storage.S3
	up, err := s3uploader.NewUploader(cfg)
	if err != nil {
		return "", err
	}
	key := up.Key(server.ID, filepath.Base(destPath))
	attempt := storage.BackupUploadAttempt{
		BackupID: rec.ID, ServerID: rec.ServerID, Backend: up.BackendID(),
		ObjectKey: key, SizeBytes: rec.SizeBytes, SHA256: rec.SHA256,
	}
	if err := s.store.BeginBackupRemoteUpload(ctx, attempt); err != nil {
		return "", fmt.Errorf("could not record offsite upload intent: %w", err)
	}
	_, err = up.Upload(ctx, server.ID, destPath)
	// Settle the recorded intent even if the caller left.
	commitCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err != nil {
		if errors.Is(err, s3uploader.ErrUploadBeforeCommit) {
			if clearErr := s.store.ClearUncommittedBackupRemoteUpload(commitCtx, attempt); clearErr != nil {
				return "", fmt.Errorf("could not clear the uncommitted offsite upload at %s: %w", key, errors.Join(err, clearErr))
			}
			return "", err
		}
		return "", fmt.Errorf("offsite upload at %s remains pending: %w", key, err)
	}
	if err := s.store.ConfirmBackupRemoteUpload(commitCtx, attempt, cfg.DeleteLocalCopy); err != nil {
		return key, fmt.Errorf("S3 object %s uploaded but its catalog update failed: %w", key, err)
	}
	rec.RemoteKey = key
	if cfg.DeleteLocalCopy {
		_ = os.Remove(destPath)
		_ = os.Remove(destPath + ".sha256")
		rec.Path = ""
	}
	return key, nil
}

// recoverBackupOffsite promotes only remotely verified bytes. It leaves the
// local archive intact and does not rewrite or delete an uncertain object.
func (s *Scheduler) recoverBackupOffsite(ctx context.Context, serverID string) string {
	cfg := s.appConfig.Storage.S3
	if !s3uploader.Enabled(cfg) {
		return ""
	}
	up, err := s3uploader.NewUploader(cfg)
	if err != nil {
		s.log.Warn("Could not prepare offsite backup recovery: %v", err)
		return ""
	}
	verifyCtx, verified := context.WithTimeout(ctx, 15*time.Second)
	defer verified()
	attempts, err := s.store.PendingBackupRemoteUploads(verifyCtx, serverID, up.BackendID())
	if err != nil {
		s.log.Warn("Could not read pending offsite backups for server %s: %v", serverID, err)
		return "; offsite recovery: catalog read failed"
	}
	if len(attempts) == 0 {
		return ""
	}
	for _, attempt := range attempts {
		if verifyCtx.Err() != nil {
			break
		}
		if err := s.store.MarkBackupRemoteUploadChecked(verifyCtx, attempt); err != nil {
			s.log.Warn("Could not record the offsite check for backup %s: %v", attempt.BackupID, err)
			continue
		}
		if err := up.VerifyObject(verifyCtx, attempt.ObjectKey, attempt.SizeBytes, attempt.SHA256); err != nil {
			s.log.Warn("Offsite backup %s remains pending: %v", attempt.BackupID, err)
			continue
		}
		commitCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		err := s.store.ConfirmBackupRemoteUpload(commitCtx, attempt, false)
		cancel()
		if err != nil {
			s.log.Warn("Could not catalog verified offsite backup %s: %v", attempt.BackupID, err)
			return "; offsite recovery: catalog write failed"
		}
		return fmt.Sprintf("; offsite recovery: verified (%s)", attempt.ObjectKey)
	}
	return "; offsite recovery pending"
}

// stopServerForBackup stops a running, starting or unhealthy container. A stopped
// or paused server is left alone, and so is one that the panel has marked as
// failed while Docker still tries to start it, or whose state the panel does not
// know. The caller starts the ones stopped here again after the archive, including
// on failure. down says whether the server is known to be down for the archive.
func (s *Scheduler) stopServerForBackup(ctx context.Context, server *storage.Server) (stopped, down bool, err error) {
	if server.ContainerID == "" {
		return false, true, nil
	}
	dockerCli, err := s.dockerForNode(server.NodeID)
	if err != nil {
		return false, false, fmt.Errorf("stop_for_backup: %w", err)
	}
	if dockerCli == nil {
		return false, false, fmt.Errorf("stop_for_backup: docker is unavailable")
	}
	status, err := dockerCli.GetContainerStatus(ctx, server.ContainerID)
	if err != nil {
		return false, false, fmt.Errorf("stop_for_backup: %w", err)
	}
	switch status {
	case storage.StatusRunning, storage.StatusUnhealthy:
	case storage.StatusStarting:
		if server.Status == storage.StatusError {
			// The panel has marked it as failed, usually because it keeps
			// crashing. A new start would give it new attempts, and each time
			// it gives up can trigger the next backup.
			return false, false, nil
		}
	default:
		return false, status == storage.StatusStopped, nil
	}
	if _, err := dockerCli.StopContainer(ctx, server.ContainerID); err != nil {
		// The server can have stopped all the same: Docker refuses to kill one
		// that exits just as the caller leaves.
		checkCtx, checked := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer checked()
		status, statusErr := dockerCli.GetContainerStatus(checkCtx, server.ContainerID)
		if statusErr != nil || status != storage.StatusStopped {
			return false, false, fmt.Errorf("stop_for_backup: %w", err)
		}
	}
	return true, true, nil
}

// restartLimit is how long the restart after a backup goes on without its caller.
// It is a variable for the tests.
var restartLimit = 90 * time.Second

// restartContext lets a server that was stopped for a backup start again after
// the backup's caller has left or its time has run out. The limit counts from
// then, or from the start of the restart if that is later: a caller who stays can
// still wait for other starts on the node. A panel that is shutting down does not
// start the server without its caller.
func (s *Scheduler) restartContext(ctx context.Context) (context.Context, context.CancelFunc) {
	select {
	case <-s.shutDown:
		return ctx, func() {}
	default:
	}
	limit := restartLimit
	restartCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	go func() {
		defer cancel()
		select {
		case <-ctx.Done():
		case <-restartCtx.Done():
			return
		}
		select {
		case <-time.After(limit):
		case <-s.shutDown:
		case <-restartCtx.Done():
		}
	}()
	return restartCtx, cancel
}

func (s *Scheduler) startServerAfterBackup(ctx context.Context, server *storage.Server) error {
	// The server was stopped only for the archive; its restart is a real
	// container start and must contend with other starts on the node (OSS-405).
	release, err := s.acquireNodeAdmission(ctx, server)
	if err != nil {
		return err
	}
	defer release()

	dockerCli, err := s.dockerForNode(server.NodeID)
	if err != nil {
		return fmt.Errorf("docker is unavailable: %w", err)
	}
	if dockerCli == nil || server.ContainerID == "" {
		return fmt.Errorf("docker is unavailable")
	}
	if err := dockerCli.StartContainer(ctx, server.ContainerID); err != nil {
		return err
	}
	// The restart after an archive owns only the status it established and the
	// start time. A whole-row save would roll back a routing claim made while
	// the archive was being written (OSS-508).
	server.Status = storage.StatusStarting
	now := time.Now()
	server.LastStarted = &now
	return s.store.UpdateServerFields(ctx, server.ID, map[string]interface{}{
		"status":       storage.StatusStarting,
		"last_started": now,
	})
}

// sha256File returns the hex SHA256 of a file.
func sha256File(path string) (string, error) {
	return files.SHA256File(path)
}

// verifyZipArchive opens the archive and fully reads every entry so stored
// CRCs are validated (MINE-146 integrity proof).
func verifyZipArchive(path string) error {
	return files.VerifyZipArchive(path)
}

func formatBytes(size int64) string {
	const unit = 1024
	if size < unit {
		return fmt.Sprintf("%d B", size)
	}
	div, exp := int64(unit), 0
	for n := size / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(size)/float64(div), "KMGTPE"[exp])
}
