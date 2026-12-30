// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package services

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"

	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/docker"
	"github.com/athNdev/carbon-panel/internal/nodestorage"
	"github.com/athNdev/carbon-panel/internal/operation"
	"github.com/athNdev/carbon-panel/internal/serverruntime"
	"github.com/athNdev/carbon-panel/internal/worldstore"
	v1 "github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1"
	"github.com/containerd/errdefs"
)

// migrationPlayabilityTimeout bounds how long a migration waits for the
// target server to accept player connections before it rolls back to the
// source. Package-level so tests can shorten it.
var migrationPlayabilityTimeout = 5 * time.Minute

// restorePlayabilityTimeout bounds the playability probe after a restore
// restarts the server. Restore cannot roll back once the world is swapped,
// so an unverified timeout is reported honestly instead of failing the
// restore (OSS-235).
var restorePlayabilityTimeout = 2 * time.Minute

const migrationPlayabilityPoll = 5 * time.Second

var errMigrationNeedsReconciliation = errors.New("confirm which node holds the world before retrying the migration")

// acquireMigrationNodeGates holds both node keys for the whole migration. The
// sorted order makes a pair of migrations with swapped source/target nodes
// contend on the same first key instead of deadlocking on opposing holds. The
// returned function releases every gate that was actually acquired, in reverse.
func (s *ServerService) acquireMigrationNodeGates(ctx context.Context, a, b string) (func(), error) {
	// The coordinator folds local aliases and case, so two raw IDs can name the
	// same key. Acquiring it twice would self-deadlock against our own token.
	nodes := []string{a, b}
	if serverruntime.CanonicalNodeKey(a) == serverruntime.CanonicalNodeKey(b) {
		nodes = []string{a}
	} else {
		sort.Strings(nodes)
	}
	releases := make([]func(), 0, len(nodes))
	for _, nodeID := range nodes {
		release, err := s.acquireNodeAdmissionRaw(ctx, nodeID)
		if err != nil {
			for i := len(releases) - 1; i >= 0; i-- {
				releases[i]()
			}
			return nil, fmt.Errorf("node %s start admission: %w", nodeID, err)
		}
		releases = append(releases, release)
	}
	return func() {
		for i := len(releases) - 1; i >= 0; i-- {
			releases[i]()
		}
	}, nil
}

// migrateServerNow performs one journaled migration attempt: quiesce the
// source world, transfer and verify it at the target, cut the container over
// per the preserved intent, commit DB and route ownership, and only then
// clean up the source container. A confirmed rollback may restore the source
// identity. An uncertain result keeps the journal lock for reconciliation.
func (s *ServerService) migrateServerNow(ctx context.Context, server *storage.Server, targetNode *storage.Node, sourceDockerCli, targetDockerCli *docker.Client, srcRoot string, isRunning bool, oldContainerID string, startTime time.Time) (*v1.MigrateServerResponse, error) {
	sourceNodeID := server.NodeID

	// A migration starts a brand-new container on the target node and may have
	// to restart the source container during rollback, so both nodes are
	// genuine starts and must contend with ordinary starts there (OSS-405).
	// The two keys are always acquired in sorted order: two migrations with
	// swapped source/target nodes would otherwise deadlock on opposing holds.
	// The caller already holds the per-server lifecycle transition.
	releaseBoth, err := s.acquireMigrationNodeGates(ctx, sourceNodeID, targetNode.ID)
	if err != nil {
		return nil, err
	}
	defer releaseBoth()

	serverConfig, err := s.store.GetServerConfig(ctx, server.ID)
	if err != nil {
		return nil, fmt.Errorf("failed to get server configuration: %w", err)
	}
	dstRoot, err := nodestorage.EnsureDataRoot(targetNode.StorageInfo(), server.DataPath, s.storageResolver)
	if err != nil {
		return nil, fmt.Errorf("target node %q storage is not reachable from the controller: %w", targetNode.ID, err)
	}

	// Quiesce the source world. The flush is best-effort (a clean stop saves
	// the world itself); the stop must succeed or the migration aborts.
	if isRunning && oldContainerID != "" {
		if s.sender != nil {
			if _, ferr := s.sender.SendCommand(ctx, server.ID, "save-all flush"); ferr != nil {
				s.log.Warn("World save flush before migration failed; relying on clean stop: %v", ferr)
			}
		}
		if sourceDockerCli != nil {
			if _, serr := sourceDockerCli.StopContainer(ctx, oldContainerID); serr != nil {
				return nil, errors.Join(errMigrationNeedsReconciliation, fmt.Errorf("could not confirm that the source stopped: %w", serr))
			}
		}
	}

	source := *server
	ownershipAttempted := false
	ownershipCommitted := false
	stayOnTarget := func(cause error) error {
		return fmt.Errorf("route cutover failed and the server could not go back, so it stays on node %q: %w", targetNode.ID, cause)
	}

	// Once the source has stopped, recovery cannot depend on the caller's
	// connection. Restart it after target cleanup and ownership restoration.
	rollback := func(targetContainerID string, cause error) error {
		recoveryCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), docker.DefaultStopWindow+30*time.Second)
		defer cancel()

		if ownershipCommitted && !nodestorage.IsLegacyLocalNodeID(sourceNodeID) {
			if _, err := s.store.GetNode(recoveryCtx, sourceNodeID); errors.Is(err, storage.ErrNodeNotFound) {
				// The row, leases and running container remain on the target.
				return stayOnTarget(cause)
			} else if err != nil {
				return errors.Join(cause, errMigrationNeedsReconciliation, fmt.Errorf("could not verify the original source node: %w", err))
			}
		}

		var targetFound bool
		if targetContainerID != "" {
			var err error
			targetFound, err = targetDockerCli.StopContainer(recoveryCtx, targetContainerID)
			if err != nil {
				return errors.Join(cause, errMigrationNeedsReconciliation, fmt.Errorf("could not confirm that the target stopped: %w", err))
			}
		}
		restartSource := isRunning && oldContainerID != "" && sourceDockerCli != nil
		if ownershipAttempted {
			current, err := s.store.GetServer(recoveryCtx, source.ID)
			switch {
			case errors.Is(err, storage.ErrServerNotFound):
				restartSource = false
			case err != nil:
				return errors.Join(cause, errMigrationNeedsReconciliation, fmt.Errorf("could not read current ownership: %w", err))
			case current.NodeID == targetNode.ID && current.ContainerID == targetContainerID:
				// Keep the target container until its ownership and port leases
				// have moved back. The row may still name it if the write fails.
				if retained, err := s.store.MoveServerToNode(recoveryCtx, &source); err != nil {
					if !errors.Is(err, storage.ErrNodeNotFound) || retained == nil ||
						retained.NodeID != targetNode.ID || retained.ContainerID != targetContainerID ||
						(targetContainerID != "" && !targetFound) {
						return errors.Join(cause, errMigrationNeedsReconciliation, fmt.Errorf("could not restore source ownership: %w", err))
					}
					// The source disappeared while the target was stopping.
					// The refused transaction confirms target ownership.
					if targetFound {
						if err := targetDockerCli.StartContainer(recoveryCtx, targetContainerID); err != nil {
							return errors.Join(cause, errMigrationNeedsReconciliation, fmt.Errorf("could not confirm that the retained target restarted: %w", err))
						}
					}
					return stayOnTarget(cause)
				}
			case current.NodeID != sourceNodeID || current.ContainerID != source.ContainerID:
				return errors.Join(cause, errMigrationNeedsReconciliation, errors.New("could not confirm original or target ownership"))
			}
		}
		if targetFound {
			if err := targetDockerCli.RemoveContainer(recoveryCtx, targetContainerID); err != nil && !errdefs.IsNotFound(err) {
				return errors.Join(cause, errMigrationNeedsReconciliation, fmt.Errorf("could not remove the stopped target: %w", err))
			}
		}
		if restartSource {
			if err := sourceDockerCli.StartContainer(recoveryCtx, oldContainerID); err != nil {
				return errors.Join(cause, errMigrationNeedsReconciliation, fmt.Errorf("could not confirm that the source restarted: %w", err))
			}
		}
		if ownershipCommitted {
			return fmt.Errorf("route cutover failed; rolled back: %w", cause)
		}
		return cause
	}

	// Transfer and verify the world before any container change.
	if err := s.transferWorld(server, targetNode.ID, srcRoot, dstRoot); err != nil {
		return nil, rollback("", fmt.Errorf("world transfer failed; source preserved: %w", err))
	}

	// Target container per preserved intent: running servers are created and
	// started, stopped/paused/sleep-intent servers stay stopped and get their
	// container on the next start.
	newContainerID := ""
	endpoint := ""
	if isRunning {
		if targetDockerCli == nil {
			return nil, rollback("", errors.New("target docker client unavailable"))
		}
		s.prepareServerConfig(ctx, server, serverConfig)
		id, cerr := targetDockerCli.CreateContainer(ctx, server, serverConfig)
		if cerr != nil {
			return nil, rollback("", fmt.Errorf("failed to create container on target node: %w", cerr))
		}
		newContainerID = id
		if serr := targetDockerCli.StartContainer(ctx, newContainerID); serr != nil {
			return nil, rollback(newContainerID, fmt.Errorf("failed to start container on target node: %w", serr))
		}

		// Players must be able to connect before the migration is called
		// successful (OSS-234 acceptance); roll back a target that never
		// becomes playable.
		endpoint = gameEndpoint(server, targetNode, s.proxyListenPort())
		if perr := waitForPlayable(ctx, endpoint, migrationPlayabilityTimeout); perr != nil {
			return nil, rollback(newContainerID, fmt.Errorf("target did not become playable: %w", perr))
		}
	}

	// Commit ownership before any source cleanup (OSS-234 acceptance): a DB
	// or route failure must stay reversible and must never leave the world
	// without its recoverable source.
	server.NodeID = targetNode.ID
	server.ContainerID = newContainerID
	if isRunning {
		now := time.Now()
		server.Status = storage.StatusRunning
		server.LastStarted = &now
	}
	ownershipAttempted = true
	committed, err := s.store.MoveServerToNode(ctx, server)
	if err != nil {
		return nil, rollback(newContainerID, fmt.Errorf("commit target ownership: %w", err))
	}
	ownershipCommitted = true
	server = committed
	if s.proxy != nil && server.ProxyHostname != "" {
		if err := s.proxy.UpdateServerRoute(server); err != nil {
			return nil, rollback(newContainerID, err)
		}
	}

	// Records follow the parent; source sidecar containers stay so their
	// volumes are not purged. Reconcile recreates on the target node.
	if merr := s.store.MoveServerModulesToNode(ctx, server.ID, targetNode.ID); merr != nil {
		return nil, fmt.Errorf("parent moved but child modules could not follow: %w", merr)
	}

	// Cutover committed: the source container can go now — synchronously, so
	// no unscoped cleanup outlives the operation. The source world DATA is
	// preserved for recovery (world disposition is OSS-244's lane).
	if oldContainerID != "" && sourceDockerCli != nil {
		if rmerr := sourceDockerCli.RemoveContainer(ctx, oldContainerID); rmerr != nil {
			s.log.Warn("Retained source container %s could not be cleaned up after migration: %v", oldContainerID, rmerr)
		}
	}

	durationMs := time.Since(startTime).Milliseconds()
	detail := "; target will start on next boot per its stopped intent"
	if isRunning {
		detail = "; player connections verified on " + endpoint
	}
	msg := fmt.Sprintf("Migrated '%s' to node '%s' (%dms downtime; world transfer verified%s)", server.Name, targetNode.ID, durationMs, detail)
	s.log.Info("%s", msg)

	return &v1.MigrateServerResponse{
		Success:      true,
		Message:      msg,
		SourceNodeId: sourceNodeID,
		TargetNodeId: targetNode.ID,
		DurationMs:   durationMs,
		Server:       s.toProtoServer(ctx, server),
	}, nil
}

// migrationResponseError maps migration failures onto connect errors: an
// unreachable storage side is a refusal, everything else is internal. The
// journaled operation stays visible for recovery in either case.
func migrationResponseError(err error) error {
	if errors.Is(err, storage.ErrServerOperationConflict) {
		return connect.NewError(connect.CodeAlreadyExists, errors.New("request_id is already bound to a different migration intent or an older attempt"))
	}
	if errors.Is(err, errMigrationNeedsReconciliation) {
		// The journal records backend causes. The RPC gives the operator the
		// action to take without exposing Docker or database details.
		return connect.NewError(connect.CodeFailedPrecondition, errMigrationNeedsReconciliation)
	}
	if nodestorage.IsUnavailable(err) {
		return connect.NewError(connect.CodeUnavailable, err)
	}
	var refusal *serverruntime.AdmissionError
	if errors.As(err, &refusal) {
		code := connect.CodeUnavailable
		if refusal.Kind == serverruntime.InvalidNode {
			code = connect.CodeFailedPrecondition
		}
		return connect.NewError(code, err)
	}
	if errors.Is(err, context.Canceled) {
		return connect.NewError(connect.CodeCanceled, err)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return connect.NewError(connect.CodeDeadlineExceeded, err)
	}
	if errors.Is(err, storage.ErrActiveOperation) || errors.Is(err, operation.ErrInProgress) {
		return connect.NewError(connect.CodeAborted, fmt.Errorf("migration refused while another operation owns the server: %w", err))
	}
	// The target node or the server was deleted while the migration ran.
	if errors.Is(err, storage.ErrNodeNotFound) || errors.Is(err, storage.ErrServerNotFound) {
		return connect.NewError(connect.CodeNotFound, err)
	}
	return connect.NewError(connect.CodeInternal, err)
}

// migrationPayloadDigest identifies the requested destination and force policy.
// The journal transaction compares the source binding separately.
func migrationPayloadDigest(targetNodeID string, force bool) string {
	payload := fmt.Sprintf("%q:%t", targetNodeID, force)
	return fmt.Sprintf("migrate-v1:%x", sha256.Sum256([]byte(payload)))
}

// migrationWorldRoots checks controller-side paths without creating a
// destination directory. The accepted operation creates it before source stop.
func (s *ServerService) migrationWorldRoots(ctx context.Context, server *storage.Server, targetNode *storage.Node) (string, string, error) {
	srcInfo, err := storageNodeInfo(ctx, s.store, server.NodeID)
	if err != nil {
		return "", "", fmt.Errorf("cannot identify source storage: %w", err)
	}
	srcRoot, err := nodestorage.MapDataPath(srcInfo, server.DataPath, s.storageResolver)
	if err != nil {
		return "", "", fmt.Errorf("source node %q storage is not reachable from the controller: %w", server.NodeID, err)
	}
	if _, err := os.Stat(srcRoot); err != nil {
		return "", "", fmt.Errorf("source world %q is not reachable: %w", srcRoot, err)
	}

	dstInfo := targetNode.StorageInfo()
	dstRoot, err := nodestorage.MapDataPath(dstInfo, server.DataPath, s.storageResolver)
	if err != nil {
		return "", "", fmt.Errorf("target node %q storage is not reachable from the controller: %w", targetNode.ID, err)
	}
	if !dstInfo.IsLocal && !nodestorage.RequiresRemoteTransport(dstInfo) {
		mount := filepath.Dir(dstRoot)
		if info, err := os.Stat(mount); err != nil || !info.IsDir() {
			return "", "", fmt.Errorf("%w: controller storage root %q for node %q is not accessible", nodestorage.ErrUnavailable, mount, targetNode.Name)
		}
	}
	return srcRoot, dstRoot, nil
}

// transferWorld moves the server's full data tree from srcRoot to dstRoot
// through the world-data seam (ADR 0004): a manifest archive with per-file
// hashes is restored into the target, then the restored tree is re-archived
// and compared so success means verified content equality, not just a
// completed copy. Source and target sharing one storage root (a common mount)
// need no copy.
func (s *ServerService) transferWorld(server *storage.Server, targetNodeID, srcRoot, dstRoot string) error {
	if filepath.Clean(srcRoot) == filepath.Clean(dstRoot) {
		s.log.Info("Source and target share world storage %s; no transfer needed", srcRoot)
		return nil
	}
	if s.config == nil || s.config.Storage.DataDir == "" {
		return errors.New("world transfer requires a configured storage data dir")
	}
	if err := os.MkdirAll(s.config.Storage.DataDir, 0o755); err != nil {
		return fmt.Errorf("prepare world transfer workspace: %w", err)
	}
	owner, err := docker.LoadOrCreateInstallationID(s.config.Storage.DataDir)
	if err != nil {
		return fmt.Errorf("installation identity: %w", err)
	}
	journal := filepath.Join(s.config.Storage.DataDir, "worldstore-journal")

	src, err := worldstore.OpenServerWorlds(owner, server.ID, server.NodeID, journal, srcRoot)
	if err != nil {
		return fmt.Errorf("open source world: %w", err)
	}
	defer func() { _ = src.Close() }()
	if err := src.Recover(); err != nil {
		return fmt.Errorf("source world recovery: %w", err)
	}

	dst, err := worldstore.OpenServerWorlds(owner, server.ID, targetNodeID, journal, dstRoot)
	if err != nil {
		return fmt.Errorf("open target world: %w", err)
	}
	defer func() { _ = dst.Close() }()
	if err := dst.Recover(); err != nil {
		return fmt.Errorf("target world recovery: %w", err)
	}

	archivePath, verifyPath, cleanup, err := newMigrationArchivePaths()
	if err != nil {
		return err
	}
	defer cleanup()

	if _, err := src.BackupTo(src.Identity(), archivePath, nil); err != nil {
		return fmt.Errorf("archive source world: %w", err)
	}
	// RestoreFrom verifies every file against the source manifest while it
	// extracts, so a corrupted transfer can never pass as complete.
	if err := dst.RestoreFrom(dst.Identity(), archivePath); err != nil {
		return fmt.Errorf("restore world at target (verified against the source manifest): %w", err)
	}

	// Content equality: re-archive the restored target and compare digests.
	if _, err := dst.BackupTo(dst.Identity(), verifyPath, nil); err != nil {
		return fmt.Errorf("verify target world: %w", err)
	}
	srcSum, err := fileSHA256(archivePath)
	if err != nil {
		return err
	}
	dstSum, err := fileSHA256(verifyPath)
	if err != nil {
		return err
	}
	if srcSum != dstSum {
		return fmt.Errorf("target world content does not match the source after transfer (source %s, target %s)", srcSum, dstSum)
	}
	s.log.Info("World transfer for %s verified: digest %s", server.ID, srcSum)
	return nil
}

func newMigrationArchivePaths() (string, string, func(), error) {
	// Worldstore publishes by renaming a closed .partial to the final path.
	// Reserve a private directory so publishing never replaces a placeholder.
	dir, err := os.MkdirTemp("", "carbon-world-transfer-*")
	if err != nil {
		return "", "", nil, fmt.Errorf("create world archive workspace: %w", err)
	}
	archivePath := filepath.Join(dir, "source.zip")
	verifyPath := filepath.Join(dir, "verify.zip")
	return archivePath, verifyPath, func() {
		_ = os.Remove(archivePath)
		_ = os.Remove(verifyPath)
		// A failed publication can leave a .partial for recovery.
		_ = os.Remove(dir)
	}, nil
}

func fileSHA256(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read archive %q: %w", path, err)
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}

// gameEndpoint returns the address players connect to for a server: the
// proxy listener for proxied servers, otherwise the game port on the target
// node's advertised address.
func gameEndpoint(server *storage.Server, targetNode *storage.Node, proxyListenPort int) string {
	if server.ProxyHostname != "" && proxyListenPort > 0 {
		return net.JoinHostPort(server.ProxyHostname, strconv.Itoa(proxyListenPort))
	}
	host := strings.TrimSpace(targetNode.AdvertisedIP)
	if host == "" {
		host = dockerHostAddress(targetNode.Host)
	}
	if host == "" {
		host = "127.0.0.1"
	}
	return net.JoinHostPort(host, strconv.Itoa(server.Port))
}

// dockerHostAddress extracts the host part of a Docker daemon URL such as
// "tcp://192.168.0.10:2376".
func dockerHostAddress(host string) string {
	if u, err := url.Parse(host); err == nil && u.Hostname() != "" {
		return u.Hostname()
	}
	return ""
}

// waitForPlayable waits until the server's player-facing endpoint accepts TCP
// connections. Migration is only reported as successful after players can
// connect; the bounded wait fails otherwise so callers roll back (OSS-234
// acceptance).
func waitForPlayable(ctx context.Context, addr string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		conn, err := net.DialTimeout("tcp", addr, 3*time.Second)
		if err == nil {
			_ = conn.Close()
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("target server did not accept player connections on %s within %s: %w", addr, timeout, err)
		}
		wait := migrationPlayabilityPoll
		if rem := time.Until(deadline); rem < wait {
			wait = rem
		}
		if wait <= 0 {
			continue
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
	}
}

// proxyListenPort is the player-facing proxy listener used for playability
// probes of proxied servers; zero when no proxy listener is configured.
func (s *ServerService) proxyListenPort() int {
	if s.config != nil && s.config.Proxy.Enabled && len(s.config.Proxy.ListenPorts) > 0 {
		return int(s.config.Proxy.ListenPorts[0])
	}
	return 0
}
