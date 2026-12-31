// SPDX-License-Identifier: MIT AND MPL-2.0
// This file includes DiscoPanel material under the MIT License,
// Copyright (c) 2025 Nicholas W. Heyer. The MIT license text is in LICENSE
// and still applies to that inherited material.
// Maintainer changes are licensed under the Mozilla Public License, v. 2.0.
// If a copy of the MPL was not distributed with this file, You can obtain
// one at https://mozilla.org/MPL/2.0/.

package services

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"github.com/athNdev/carbon-panel/internal/activity"
	"github.com/athNdev/carbon-panel/internal/auth"
	"github.com/athNdev/carbon-panel/internal/command"
	"github.com/athNdev/carbon-panel/internal/config"
	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/docker"
	"github.com/athNdev/carbon-panel/internal/events"
	"github.com/athNdev/carbon-panel/internal/metrics"
	"github.com/athNdev/carbon-panel/internal/minecraft"
	"github.com/athNdev/carbon-panel/internal/module"
	"github.com/athNdev/carbon-panel/internal/nodestorage"
	"github.com/athNdev/carbon-panel/internal/operation"
	"github.com/athNdev/carbon-panel/internal/proxy"
	"github.com/athNdev/carbon-panel/internal/rbac"
	"github.com/athNdev/carbon-panel/internal/scheduler"
	"github.com/athNdev/carbon-panel/internal/serverruntime"
	"github.com/athNdev/carbon-panel/internal/snapshot"
	"github.com/athNdev/carbon-panel/internal/staging"
	"github.com/athNdev/carbon-panel/pkg/download"
	"github.com/athNdev/carbon-panel/pkg/files"
	"github.com/athNdev/carbon-panel/pkg/logger"
	v1 "github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1"
	"github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1/carbonpanelv1connect"
	"github.com/athNdev/carbon-panel/pkg/upload"
	"github.com/athNdev/carbon-panel/pkg/utils"
	"github.com/containerd/errdefs"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Compile-time check that ServerService implements the interface
var _ carbonpanelv1connect.ServerServiceHandler = (*ServerService)(nil)

// statusRefreshTimeout bounds the live Docker status refresh done by list/get
// endpoints. It is deliberately far below the panel's HTTP write timeout so a
// single unresponsive node cannot hold the response open until the server
// drops the connection; the background metrics collector and reconciler keep
// the stored status fresh, so falling back to it is safe.
const statusRefreshTimeout = 5 * time.Second

// SetStorageResolver supplies the instance-owned node storage resolver.
func (s *ServerService) SetStorageResolver(resolver *nodestorage.Resolver) {
	s.storageResolver = resolver
}

// ServerService implements the Server service
type ServerService struct {
	store            *storage.Store
	docker           *docker.Client
	storageResolver  *nodestorage.Resolver
	archiveDownloads *download.Manager
	archiveUploads   *upload.Manager
	hostMemoryMB     func(context.Context, string) (int64, error)
	hostPortBound    func(int) bool
	removeData       func(string) error
	hostPortBoundUDP func(int) bool
	capacityMu       sync.Mutex
	pool             *docker.ClientPool
	placementEngine  *docker.PlacementEngine
	sender           *command.Sender
	config           *config.Config
	proxy            serverRouter
	log              *logger.Logger
	logStreamer      *logger.LogStreamer
	metricsCollector *metrics.Collector
	moduleManager    *module.Manager
	bus              *events.Bus
	enforcer         *rbac.Enforcer

	// moduleAuthorizer is the named-profile RBAC seam for a staged module
	// recreate. It is normally the same enforcer; nil fails closed.
	moduleAuthorizer ModuleAuthorizer

	// admission is the shared in-process start gate. It is supplied by the
	// composition root and serializes same-node starts across RPC and scheduler
	// entrypoints. Nil fails closed at the acquire helper.
	admission *serverruntime.AdmissionCoordinator

	// hibernation and deepSleep are the managers that own the freeze and the
	// stop-to-zero lifecycles. They are supplied by the composition root so an
	// operator can move a running server into either mode on demand. Nil fails
	// closed: the RPC reports that the mode is not configured.
	hibernation serverFreezer
	deepSleep   serverSleeper

	daemonInfoMu sync.Mutex
	daemonInfo   map[string]daemonEnforcementCache

	// inspectArchiveContainer is the stopped-export observation seam. It
	// returns the live container status and effective bind mounts from the
	// owning node; tests replace it so archive verification never needs a real
	// Docker daemon.
	inspectArchiveContainer func(ctx context.Context, nodeID, containerID string) (archiveContainerObservation, error)

	// archiveSubmissionMu serializes same-request archive submissions in this
	// controller so two retries cannot both reclaim and re-place one durable
	// destination.
	archiveSubmissionMu keyedMutex
}

// beginServerLifecycleTransition claims the lifecycle transition for a server
// id coming straight from a request. A missing id is an invalid argument, not a
// competing transition: without this, TryBeginServerTransition("") fails with a
// misleading "server transition already in progress". The returned handle owns
// the claim and must be released.
func beginServerLifecycleTransition(id string) (*docker.Transition, error) {
	if strings.TrimSpace(id) == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("server id is required"))
	}
	transition, err := docker.TryBeginServerTransition(id)
	if err != nil {
		return nil, connect.NewError(connect.CodeAborted, err)
	}
	return transition, nil
}

func (s *ServerService) getDockerClient(nodeID string) *docker.Client {
	cli, err := s.getDockerClientStrict(nodeID)
	if err != nil {
		return nil
	}
	return cli
}

func (s *ServerService) recreateStagedModule(ctx context.Context, moduleID string) error {
	if s.moduleManager == nil {
		return errors.New("module recreate is not configured")
	}
	// A staged change is applied from the same request that starts or restarts
	// the server, so the named-profile decision must match the module service.
	if err := s.checkStagedModuleConfinement(ctx, moduleID); err != nil {
		return err
	}
	// This callback only runs from a user StartServer/RestartServer request
	// after the preflight grant above. The manager may therefore provision the
	// module even if its persisted marker is stale; background restart paths
	// never set this context grant and must present a valid marker.
	ctx = module.WithHostExtensionProvisioningGrant(ctx)
	return s.moduleManager.RecreateModule(ctx, moduleID)
}

// checkStagedModuleConfinement is the preflight form of recreateStagedModule:
// it resolves the stored module and template and demands the named-profile
// grant without touching a container. StartServer and RestartServer run it
// across the batch before CommitNextRestartFiles mutates any live row or file,
// so a denial never depends on an undo running after that mutation.
func (s *ServerService) checkStagedModuleConfinement(ctx context.Context, moduleID string) error {
	return requireStoredModuleConfinement(ctx, s.store, s.moduleAuthorizer, moduleID)
}

// stagedContentError preserves an authorization refusal raised by the staged
// module recreate callback or a reviewed-mod precondition refusal. Other
// staged-content failures stay internal.
func stagedContentError(err error) error {
	var connectErr *connect.Error
	if errors.As(err, &connectErr) {
		return connectErr
	}
	if errors.Is(err, storage.ErrStagedModVersionChange) ||
		errors.Is(err, storage.ErrStagedModRuntimeTargetChanged) {
		return connect.NewError(connect.CodeFailedPrecondition, err)
	}
	return connect.NewError(connect.CodeInternal, fmt.Errorf("failed to apply staged content: %w", err))
}

func (s *ServerService) getDockerClientStrict(nodeID string) (*docker.Client, error) {
	return docker.NewLocator(s.pool, s.docker, s.store).For(context.Background(), nodeID)
}

// checkNodeHostPort checks the game port, which is TCP, on the selected daemon.
// The controller socket table is used only when that daemon is the local node.
func (s *ServerService) checkNodeHostPort(ctx context.Context, nodeID string, port int) error {
	return s.checkNodeHostPortProtocol(ctx, nodeID, port, "tcp")
}

// checkNodeHostPortProtocol checks one protocol. A publish of the other
// protocol does not occupy this port.
func (s *ServerService) checkNodeHostPortProtocol(ctx context.Context, nodeID string, port int, protocol string) error {
	protocol = strings.ToLower(strings.TrimSpace(protocol))
	if protocol == "" {
		protocol = "tcp"
	}
	if protocol != "tcp" && protocol != "udp" {
		return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid protocol %s", protocol))
	}
	if port < 1 || port > 65535 {
		return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid host port %d", port))
	}
	if s.store == nil {
		return connect.NewError(connect.CodeUnavailable, fmt.Errorf("cannot identify host for port %d", port))
	}
	node, err := s.store.GetNode(ctx, nodeID)
	if err != nil {
		return connect.NewError(connect.CodeUnavailable, fmt.Errorf("cannot identify Docker node %q for port %d: %w", nodeID, port, err))
	}
	cli, err := s.getDockerClientStrict(nodeID)
	if err != nil || cli == nil {
		if err == nil {
			err = fmt.Errorf("no Docker client available")
		}
		return connect.NewError(connect.CodeUnavailable, fmt.Errorf("cannot check port %d on Docker node %s: %w", port, node.Name, err))
	}
	allocated, err := cli.AllocatedHostPorts(ctx, protocol)
	if err != nil {
		return connect.NewError(connect.CodeUnavailable, fmt.Errorf("cannot check allocated ports on Docker node %s: %w", node.Name, err))
	}
	if allocated[port] {
		return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("port %d/%s is already in use on Docker node %s", port, protocol, node.Name))
	}
	if node.IsLocal && s.hostPortBoundOn(port, protocol) {
		return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("port %d/%s is already in use on the local host", port, protocol))
	}
	return nil
}

func hostPorts(ports []*v1.AdditionalPort, proxied bool) []storage.HostPort {
	out := make([]storage.HostPort, 0, len(ports))
	for _, port := range ports {
		if port == nil {
			continue
		}
		out = append(out, storage.HostPort{
			Port:     int(port.HostPort),
			Protocol: port.Protocol,
			Address:  docker.AdditionalPortHostIP(proxied, port.GetExposePublic()),
		})
	}
	return out
}

// additionalPortRuntimeChanged compares the fields that change the container's
// published ports. A label-only edit is still persisted, but it does not need
// a Docker check, lease replacement or recreation.
func additionalPortRuntimeChanged(current, requested []*v1.AdditionalPort) bool {
	return !slices.Equal(additionalPortRuntimeKeys(current), additionalPortRuntimeKeys(requested))
}

func additionalPortRuntimeKeys(ports []*v1.AdditionalPort) []string {
	keys := make([]string, 0, len(ports))
	for _, port := range ports {
		if port == nil {
			continue
		}
		protocol := strings.ToLower(strings.TrimSpace(port.GetProtocol()))
		if protocol == "" {
			protocol = "tcp"
		}
		keys = append(keys, fmt.Sprintf("%d/%d/%s/%t", port.GetContainerPort(), port.GetHostPort(), protocol, port.GetExposePublic()))
	}
	slices.Sort(keys)
	return keys
}

// dockerOverridesEqual treats absent and empty overrides as the same effective
// container spec. A whole-form client can therefore echo either shape without
// forcing a recreation.
func dockerOverridesEqual(current, requested *v1.DockerOverrides) bool {
	if current == nil {
		current = &v1.DockerOverrides{}
	}
	if requested == nil {
		requested = &v1.DockerOverrides{}
	}
	return proto.Equal(current, requested)
}

// recreationRetryRequired reports whether an update must re-attempt a failed
// recreation even though the stored row already matches the request. UpdateServer
// persists the requested runtime values before Docker replaces the container, so
// a failed recreation leaves the desired state ahead of the running container. An
// operator retry of the same request must therefore try the replacement again
// instead of treating those values as unchanged. A stop records its own status,
// so a stopped server is matched by the container it was waiting to replace.
func recreationRetryRequired(server *storage.Server, msg *v1.UpdateServerRequest) bool {
	if server == nil || msg == nil {
		return false
	}
	stoppedWhilePending := server.Status == storage.StatusStopped &&
		server.ContainerID != "" && server.ContainerID == server.PendingRecreationContainerID
	if server.Status != storage.StatusError && !stoppedWhilePending {
		return false
	}
	clearNeedsRetry := msg.GetClearAdditionalPorts() && len(server.AdditionalPorts) > 0
	// Every field that takes part in container recreation must keep the
	// recreation pending. Omitting one (Memory, port, runtime versions or the
	// image) lets a whole-form retry match the already-persisted desired row
	// and report a saved update against the unreplaced container.
	return msg.GetMaxPlayers() > 0 ||
		msg.GetMemory() > 0 ||
		msg.Port != nil ||
		msg.GetMcVersion() != "" ||
		msg.GetModLoader() != "" ||
		msg.LoaderVersion != nil ||
		msg.GetDockerImage() != "" ||
		clearNeedsRetry ||
		len(msg.GetAdditionalPorts()) > 0 ||
		msg.GetDockerOverrides() != nil
}

func (s *ServerService) checkAdditionalHostPorts(ctx context.Context, nodeID string, ports []*v1.AdditionalPort) error {
	for _, extra := range ports {
		protocol := extra.GetProtocol()
		if protocol == "" {
			protocol = "tcp"
		}
		if err := s.checkNodeHostPortProtocol(ctx, nodeID, int(extra.GetHostPort()), protocol); err != nil {
			return err
		}
	}
	return nil
}

func (s *ServerService) isHostPortBound(port int) bool {
	if s.hostPortBound != nil {
		return s.hostPortBound(port)
	}
	return isHostPortBound(port)
}

func (s *ServerService) hostPortBoundOn(port int, protocol string) bool {
	if protocol == "udp" {
		if s.hostPortBoundUDP != nil {
			return s.hostPortBoundUDP(port)
		}
		return isHostPortBoundOn(port, "udp")
	}
	return s.isHostPortBound(port)
}

func (s *ServerService) getHostMemoryMB(ctx context.Context, nodeID string) (int64, error) {
	if s.hostMemoryMB != nil {
		return s.hostMemoryMB(ctx, nodeID)
	}
	if s.pool != nil {
		return s.pool.GetHostMemoryMB(ctx, nodeID)
	}
	cli, err := s.getDockerClientStrict(nodeID)
	if err != nil || cli == nil {
		if err == nil {
			err = fmt.Errorf("no docker client available for node %s", nodeID)
		}
		return 0, err
	}
	return cli.HostMemoryMB(ctx)
}

// checkNodeMemoryCapacity prevents operations that would exceed either the
// operator-configured node cap or the capacity reported by its Docker daemon.
// additionalMemoryMB is the new reservation for creation; starts pass zero
// because their server memory is already included in the node allocation.
func (s *ServerService) checkNodeMemoryCapacity(ctx context.Context, nodeID string, additionalMemoryMB int64) error {
	node, err := s.store.GetNode(ctx, nodeID)
	if err != nil {
		return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("failed to load target node capacity: %w", err))
	}
	hostMemoryMB, err := s.getHostMemoryMB(ctx, nodeID)
	if err != nil {
		return connect.NewError(connect.CodeUnavailable, fmt.Errorf("cannot verify memory capacity on node %s: %w", node.Name, err))
	}
	allocatedMemoryMB, _, _, err := s.store.GetNodeStats(ctx, nodeID)
	if err != nil {
		return connect.NewError(connect.CodeUnavailable, fmt.Errorf("cannot verify allocated memory on node %s: %w", node.Name, err))
	}

	capacityMB := hostMemoryMB
	if node.MaxMemoryMB > 0 && node.MaxMemoryMB < capacityMB {
		capacityMB = node.MaxMemoryMB
	}
	if allocatedMemoryMB+additionalMemoryMB > capacityMB {
		return connect.NewError(connect.CodeResourceExhausted, fmt.Errorf("node %s lacks memory capacity (allocated %d MB + requested %d MB > limit %d MB)", node.Name, allocatedMemoryMB, additionalMemoryMB, capacityMB))
	}
	return nil
}

// SetAdmissionCoordinator supplies the shared in-process admission gate.
func (s *ServerService) SetAdmissionCoordinator(c *serverruntime.AdmissionCoordinator) {
	s.admission = c
}

// serverRouter is the proxy routing surface owned by the server lifecycle.
// *proxy.Manager satisfies it; a nil seam disables route updates.
type serverRouter interface {
	UpdateServerRoute(server *storage.Server) error
	RemoveServerRoute(serverID string) error
	StopDirectKnock(serverID string)
}

// refreshProxyRouteAfterLifecycle reprograms the proxy route for a server that
// just started, resumed, restarted or was recreated. It reloads the
// authoritative row instead of trusting the pre-operation snapshot: a routing
// claim may have rewritten the hostname, listener or status while the
// container was being manipulated, and replaying the stale snapshot would
// restore the old route until a later re-read (OSS-508). A row without a
// hostname is passed on too, because applying it is what removes the route a
// staged disable left behind. Failures only warn. The reconciler applies the
// route again when it sees the status, container or address change, and retries
// its own update if the proxy refuses it. It does not act on an out-of-date
// hostname alone, and a resume has already saved its new status, so a refresh
// that fails after a resume has no second attempt.
func (s *ServerService) refreshProxyRouteAfterLifecycle(ctx context.Context, server *storage.Server, operation string) {
	if s.proxy == nil {
		return
	}
	routeServer, err := s.store.GetServer(ctx, server.ID)
	if err != nil {
		s.log.Warn("Failed to reload server %s before proxy route update after %s: %v", server.ID, operation, err)
		return
	}
	if err := s.proxy.UpdateServerRoute(routeServer); err != nil {
		s.log.Warn("Failed to update proxy route after %s for server %s: %v", operation, server.ID, err)
	}
}

// serverFreezer freezes a running server container with the cgroup freezer.
// The hibernation manager satisfies it.
type serverFreezer interface {
	HibernateServer(ctx context.Context, serverID string) error
}

// serverSleeper parks a running server container into deep sleep. The deep
// sleep manager satisfies it.
type serverSleeper interface {
	SleepServer(ctx context.Context, serverID string) error
}

// SetHibernationManager supplies the manager that freezes a container with the
// cgroup freezer so an operator can freeze a running server on demand. A nil
// manager clears the seam: the RPC then fails closed instead of calling a nil
// receiver.
func (s *ServerService) SetHibernationManager(m *docker.HibernationManager) {
	if m == nil {
		s.hibernation = nil
		return
	}
	s.hibernation = m
}

// SetDeepSleepManager supplies the manager that stops a container into deep
// sleep so an operator can park a running server on demand. A nil manager
// clears the seam: the RPC then fails closed instead of calling a nil
// receiver.
func (s *ServerService) SetDeepSleepManager(m *docker.DeepSleepManager) {
	if m == nil {
		s.deepSleep = nil
		return
	}
	s.deepSleep = m
}

// acquireNodeAdmission claims the per-node gate before a capacity check. The
// caller must defer the returned release at function scope so the gate is held
// through runtime mutation and status persistence. A refusal or cancellation
// uses the same typed-to-Connect mapping as the shared capacity check.
func (s *ServerService) acquireNodeAdmission(ctx context.Context, server *storage.Server) (func(), error) {
	release, err := s.acquireNodeAdmissionRaw(ctx, server.NodeID)
	if err == nil {
		return release, nil
	}
	var refusal *serverruntime.AdmissionError
	if errors.As(err, &refusal) {
		code := connect.CodeUnavailable
		if refusal.Kind == serverruntime.InvalidNode {
			code = connect.CodeFailedPrecondition
		}
		return nil, connect.NewError(code, err)
	}
	if errors.Is(err, context.Canceled) {
		return nil, connect.NewError(connect.CodeCanceled, err)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return nil, connect.NewError(connect.CodeDeadlineExceeded, err)
	}
	return nil, connect.NewError(connect.CodeUnavailable, err)
}

// acquireNodeAdmissionRaw claims the shared per-node gate for an explicit node
// id. Migration starts a container on the target node, so it must contend on
// the target's key rather than the source server's current NodeID.
func (s *ServerService) acquireNodeAdmissionRaw(ctx context.Context, nodeID string) (func(), error) {
	return s.admission.Acquire(ctx, nodeID)
}

// checkServerStartCapacity ensures starting a server does not exceed the node's
// memory limit when combined with other currently active (running/starting) servers.
func (s *ServerService) checkServerStartCapacity(ctx context.Context, server *storage.Server) error {
	err := serverruntime.CheckStartCapacity(ctx, s.store, server, s.getHostMemoryMB)
	var refusal *serverruntime.AdmissionError
	if !errors.As(err, &refusal) {
		return err
	}
	code := connect.CodeUnavailable
	switch refusal.Kind {
	case serverruntime.InvalidNode:
		code = connect.CodeFailedPrecondition
	case serverruntime.CapacityExceeded:
		code = connect.CodeResourceExhausted
	}
	return connect.NewError(code, err)
}

// statusAfterContainerRecreation preserves intentional deep sleep when a
// replacement container is created stopped. Other non-running replacements
// represent a normal stopped server; a replacement that was running remains
// running (or starting, where the caller owns that transition).
func statusAfterContainerRecreation(previous storage.ServerStatus, wasRunning bool) storage.ServerStatus {
	if wasRunning {
		return storage.StatusRunning
	}
	if previous == storage.StatusDeepSleep {
		return storage.StatusDeepSleep
	}
	return storage.StatusStopped
}

// replacementSuccessFields returns only the columns a successful container
// replacement owns: identity, the status the caller actually established, and
// optionally the start timestamp. It deliberately omits routing and every
// other column so a ClaimServerRouting that raced the replacement is not
// rolled back to the pre-operation snapshot.
func replacementSuccessFields(server *storage.Server, includeLastStarted bool) map[string]interface{} {
	fields := map[string]interface{}{
		"container_id": server.ContainerID,
		"status":       server.Status,
	}
	if includeLastStarted && server.LastStarted != nil {
		fields["last_started"] = *server.LastStarted
	}
	return fields
}

func (s *ServerService) selectNodeWithHostCapacity(ctx context.Context, strategy docker.PlacementStrategy, req docker.PlacementRequest) (*storage.Node, error) {
	nodes, err := s.store.ListNodesWithStats(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to query Docker nodes: %w", err)
	}

	// Probe hosts concurrently with a short per-node budget. A stale "online"
	// record with an unreachable Docker daemon must not be treated as unlimited.
	var wg sync.WaitGroup
	for _, node := range nodes {
		if !node.Enabled || node.Status != storage.NodeStatusOnline {
			continue
		}
		wg.Add(1)
		go func(node *storage.Node) {
			defer wg.Done()
			probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
			defer cancel()
			hostMemoryMB, err := s.getHostMemoryMB(probeCtx, node.ID)
			if err != nil {
				node.Status = storage.NodeStatusOffline
				return
			}
			if node.MaxMemoryMB == 0 || hostMemoryMB < node.MaxMemoryMB {
				node.MaxMemoryMB = hostMemoryMB
			}
		}(node)
	}
	wg.Wait()

	// Disk admission uses the collector's measured per-server data and the
	// node filesystem capacity. Without a metric the node capacity stays 0 and
	// disk-reserving requests exclude that node (fail-closed); requests with no
	// disk requirement are unaffected.
	s.populateNodeDiskStats(ctx, nodes)

	eligible := docker.FilterEligibleNodesForRequest(nodes, req)
	if len(eligible) == 0 {
		return nil, fmt.Errorf("no reachable Docker node has capacity for %d MB memory and %d MB disk (including sidecar and backup overhead)",
			req.TotalMemoryMB(), req.TotalDiskMB())
	}
	switch strategy {
	case docker.StrategyLeastServers:
		return docker.SelectLeastServers(eligible), nil
	case docker.StrategyRoundRobin:
		return s.placementEngine.SelectRoundRobin(eligible), nil
	default:
		return docker.SelectLeastMemory(eligible), nil
	}
}

// configuredDiskLimitMB is the server's configured writable-layer plus
// world-data cap. World data is bind-mounted, so this is the only configured
// bound on how large the server's disk footprint may become.
func (s *ServerService) configuredDiskLimitMB(server *storage.Server) int64 {
	if server == nil || s.config == nil {
		return 0
	}
	return int64(s.config.Storage.ContainerWritableMB) + int64(s.config.Storage.WorldQuotaMB)
}

// placementRequestFor builds the full admission reservation for a server:
// configured memory, the configured writable-layer and world-disk caps, a
// backup staging copy, and any module sidecar memory. World data is
// bind-mounted, so its configured cap has to be reserved even though Docker
// storage-opt cannot bound it.
func (s *ServerService) placementRequestFor(ctx context.Context, server *storage.Server) docker.PlacementRequest {
	req := docker.PlacementRequest{}
	if server == nil {
		return req
	}
	req.MemoryMB = int64(server.Memory)
	req.DiskMB = s.configuredDiskLimitMB(server)
	// Backups stage a full copy in the controller temp directory, so a node
	// must have room for the data and its staging copy.
	req.BackupDiskMB = req.DiskMB
	if s.store != nil && server.ID != "" {
		modules, err := s.store.ListServerModules(ctx, server.ID)
		if err == nil {
			for _, mod := range modules {
				mem := mod.Memory
				if mem <= 0 {
					mem = 512
				}
				req.SidecarMemoryMB += int64(mem)
			}
		}
	}
	return req
}

// populateNodeDiskStats fills the runtime-only disk admission fields. Existing
// servers reserve the larger of their configured writable/world cap and their
// measured usage, doubled for backup staging, so a bind-mounted world cannot
// grow into space already promised to another server. Node capacity comes from
// the collector's filesystem total, or from a direct stat of the node's shared
// storage when the node has no server metrics yet. An unmeasurable node is left
// at zero and is therefore not admitted for a disk-reserving request.
func (s *ServerService) populateNodeDiskStats(ctx context.Context, nodes []*storage.Node) {
	if s.store == nil {
		return
	}
	servers, err := s.store.ListServers(ctx)
	if err != nil {
		return
	}
	var live map[string]*metrics.ServerMetrics
	if s.metricsCollector != nil {
		live = s.metricsCollector.GetAllMetrics()
	}
	reservedMB := make(map[string]int64)
	capacityBytes := make(map[string]int64)
	for _, server := range servers {
		reserved := s.configuredDiskLimitMB(server)
		if m := live[server.ID]; m != nil {
			if usage := m.DiskUsage >> 20; usage > reserved {
				reserved = usage
			}
			if m.DiskTotal > capacityBytes[server.NodeID] {
				capacityBytes[server.NodeID] = m.DiskTotal
			}
		}
		// Data plus its staging copy.
		reservedMB[server.NodeID] += reserved * 2
	}
	for _, node := range nodes {
		node.AllocatedDiskMB = reservedMB[node.ID]
		node.MaxDiskMB = capacityBytes[node.ID] >> 20
		if node.MaxDiskMB > 0 {
			continue
		}
		if root := s.nodeDiskRoot(node); root != "" {
			if space, err := files.GetDiskSpace(root); err == nil && space > 0 {
				node.MaxDiskMB = space >> 20
			}
		}
	}
}

// nodeDiskRoot returns the controller-visible filesystem root for a node's
// shared storage, or "" when the node's storage is not directly reachable.
func (s *ServerService) nodeDiskRoot(node *storage.Node) string {
	info := node.StorageInfo()
	if info.IsLocal {
		if info.StorageRoot != "" {
			return info.StorageRoot
		}
		if s.config != nil {
			return s.config.Storage.DataDir
		}
		return ""
	}
	if nodestorage.RequiresRemoteTransport(info) {
		return ""
	}
	if info.ControllerStorageRoot != "" {
		return info.ControllerStorageRoot
	}
	return info.StorageRoot
}

// SetClientPool sets the client pool on the service
func (s *ServerService) SetClientPool(pool *docker.ClientPool) {
	s.pool = pool
}

// SetPlacementEngine sets the placement engine on the service
func (s *ServerService) SetPlacementEngine(engine *docker.PlacementEngine) {
	s.placementEngine = engine
}

// auditPower records a server power event in the audit trail (MINE-141).
// Audit failures are logged, never returned.
func (s *ServerService) auditPower(ctx context.Context, ip, event, serverID, requestID string) {
	s.auditServerLifecycle(ctx, ip, event, serverID, requestID)
}

// auditServerLifecycle records a server lifecycle event in the audit trail (MINE-141, SEC-3).
// Audit failures are logged, never returned.
func (s *ServerService) auditServerDelete(ctx context.Context, ip string, server *storage.Server, keepData, detach bool, requestID string) {
	if server == nil {
		return
	}
	actorID, actorName := "", ""
	if u := auth.GetUserFromContext(ctx); u != nil {
		actorID, actorName = u.ID, u.Username
	}
	props, err := json.Marshal(map[string]any{
		"keep_data":    keepData,
		"detach":       detach,
		"data_path":    server.DataPath,
		"container_id": server.ContainerID,
		"port":         server.Port,
	})
	if err != nil {
		s.log.Error("Audit log failed for %s: %v", activity.EventServerDelete, err)
		return
	}
	if err := activity.Log(s.store.DB(), activity.Entry{
		ActorID:    actorID,
		ActorName:  actorName,
		IP:         ip,
		Event:      activity.EventServerDelete,
		SubjectTyp: "server",
		SubjectID:  server.ID,
		Properties: string(props),
		RequestID:  strings.TrimSpace(requestID),
	}); err != nil {
		s.log.Error("Audit log failed for %s: %v", activity.EventServerDelete, err)
	}
}

func (s *ServerService) auditServerLifecycle(ctx context.Context, ip, event, serverID, requestID string) {
	s.audit(ctx, auditFields{
		IP:         ip,
		Event:      event,
		SubjectTyp: "server",
		SubjectID:  serverID,
		RequestID:  requestID,
	}, nil)
}

// auditServerCommand records one attempted console command. It is called only
// after the request passed lookup, running-state and argument validation, and
// covers both a successful and a failed send. Only the command verb and its
// original byte length are stored: arguments can contain credentials and the
// feed is readable with the scoped activity:read permission.
func (s *ServerService) auditServerCommand(ctx context.Context, ip, serverID, command string, silent, success bool, sendErr error) {
	properties := map[string]any{
		"command":        commandVerb(command),
		"command_length": len(command),
		"silent":         silent,
		"success":        success,
	}
	if sendErr != nil {
		properties["error"] = sendErr.Error()
	}
	s.audit(ctx, auditFields{
		IP:         ip,
		Event:      activity.EventServerCommand,
		SubjectTyp: "server",
		SubjectID:  serverID,
		ServerID:   serverID,
	}, properties)
}

// auditPrivilegedOverrides records an immutable audit log entry whenever privileged
// Docker overrides are granted to a server (SEC-3).
func (s *ServerService) auditPrivilegedOverrides(ctx context.Context, ip, serverID string, overrides *v1.DockerOverrides) {
	if !docker.IsPrivilegedDockerOverride(overrides) {
		return
	}
	s.audit(ctx, auditFields{
		IP:         ip,
		Event:      activity.EventServerPrivilegedOverrides,
		SubjectTyp: "server",
		SubjectID:  serverID,
	}, map[string]any{
		"action":          "grant_docker_privileged_overrides",
		"override_fields": docker.PrivilegedOverrideFields(overrides),
	})
}

// auditServerImage records a requested image change and whether the daemon
// identity of the running container moved with it.
func (s *ServerService) auditServerImage(ctx context.Context, ip, serverID, previous, requested, appliedID, repoDigest string, applied bool) {
	actorID, actorName := "", ""
	if u := auth.GetUserFromContext(ctx); u != nil {
		actorID, actorName = u.ID, u.Username
	}
	propsJSON, err := json.Marshal(map[string]any{
		"previous":            previous,
		"requested":           requested,
		"applied_image_id":    appliedID,
		"applied_repo_digest": repoDigest,
		"applied":             applied,
	})
	if err != nil {
		s.log.Error("Audit log failed for %s: %v", activity.EventServerImage, err)
		return
	}
	if err := activity.Log(s.store.DB(), activity.Entry{
		ActorID:    actorID,
		ActorName:  actorName,
		IP:         ip,
		Event:      activity.EventServerImage,
		SubjectTyp: "server",
		SubjectID:  serverID,
		Properties: string(propsJSON),
	}); err != nil {
		s.log.Error("Audit log failed for %s: %v", activity.EventServerImage, err)
	}
}

// recordAppliedImageID stores the daemon image identity after a container
// exists. A miss is logged and does not undo the container.
func (s *ServerService) recordAppliedImageID(ctx context.Context, dockerCli *docker.Client, server *storage.Server) {
	if dockerCli == nil || server == nil || s.store == nil {
		return
	}
	imageID, repoDigest, err := dockerCli.ServerImageIdentity(ctx, server)
	if err != nil {
		s.log.Error("Failed to read applied image for server %s: %v", server.ID, err)
		return
	}
	server.AppliedImageID = imageID
	server.AppliedRepoDigest = repoDigest
	if err := s.store.UpdateServerFields(ctx, server.ID, map[string]any{
		"applied_image_id":    imageID,
		"applied_repo_digest": repoDigest,
	}); err != nil {
		s.log.Error("Failed to store applied image for server %s: %v", server.ID, err)
	}
}

// NewServerService creates a new server service
func NewServerService(
	store *storage.Store,
	dockerCli *docker.Client,
	sender *command.Sender,
	config *config.Config,
	proxy *proxy.Manager,
	logStreamer *logger.LogStreamer,
	metricsCollector *metrics.Collector,
	moduleManager *module.Manager,
	bus *events.Bus,
	log *logger.Logger,
	pool *docker.ClientPool,
	placementEngine *docker.PlacementEngine,
	enforcer *rbac.Enforcer,
) *ServerService {
	if pool == nil && dockerCli != nil {
		pool = docker.NewClientPool(store, dockerCli, log)
	}
	if placementEngine == nil && store != nil {
		placementEngine = docker.NewPlacementEngine(store)
	}
	svc := &ServerService{
		store:            store,
		docker:           dockerCli,
		pool:             pool,
		placementEngine:  placementEngine,
		sender:           sender,
		config:           config,
		log:              log,
		logStreamer:      logStreamer,
		metricsCollector: metricsCollector,
		moduleManager:    moduleManager,
		bus:              bus,
		enforcer:         enforcer,
		// Every service owns a gate by default; the composition root replaces
		// it with the one shared by RPC and scheduler starts.
		admission:  serverruntime.NewAdmissionCoordinator(),
		daemonInfo: make(map[string]daemonEnforcementCache),
	}
	if enforcer != nil {
		// Avoid storing a typed nil *rbac.Enforcer in the interface: the
		// confinement gate must see a genuinely missing authorizer.
		svc.moduleAuthorizer = enforcer
	}
	if proxy != nil {
		// Avoid storing a typed nil *proxy.Manager in the interface: lifecycle
		// paths must see a genuinely missing router.
		svc.proxy = proxy
	}
	return svc
}

// checkDockerPrivilegedOverrides enforces that only callers holding the
// elevated ResourceServers/ActionManageDockerPrivileged permission may set
// host-breakout-capable Docker overrides (Privileged mode, CapAdd, or a
// confinement-weakening SecurityOpt). Benign overrides are always allowed.
// This is a payload-conditional check in addition to the ordinary
// create/update permission already enforced by the RPC auth interceptor.
func (s *ServerService) checkDockerPrivilegedOverrides(ctx context.Context, overrides *v1.DockerOverrides) error {
	if !docker.IsPrivilegedDockerOverride(overrides) {
		return nil
	}

	if s.enforcer == nil {
		return connect.NewError(connect.CodePermissionDenied, errors.New("privileged docker overrides require the servers/manage_docker_privileged permission, but the RBAC enforcer is unavailable"))
	}

	user := auth.GetUserFromContext(ctx)
	if user == nil {
		return connect.NewError(connect.CodeUnauthenticated, errors.New("authentication required"))
	}

	allowed, err := s.enforcer.Enforce(user.Roles, rbac.ResourceServers, rbac.ActionManageDockerPrivileged, "*")
	if err != nil {
		return connect.NewError(connect.CodeInternal, fmt.Errorf("rbac enforcement error: %w", err))
	}
	if !allowed {
		return connect.NewError(connect.CodePermissionDenied, docker.ErrElevatedDockerPermissionRequired)
	}
	return nil
}

// checkDockerOverridesConfinement rejects host-breakout-capable Docker
// overrides (host-path bind mounts outside the server's own data path, host
// device mappings, host/none networking) for ALL callers, including holders
// of the elevated docker permission. Unlike the permission-gated
// checkDockerPrivilegedOverrides above, this is a pure payload check that
// maps to CodeInvalidArgument. It must run before the overrides are persisted
// to the server record; container creation (ApplyOverrides) trusts the stored
// value and does not re-check.
func (s *ServerService) checkDockerOverridesConfinement(overrides *v1.DockerOverrides, serverDataPath string) error {
	if err := docker.ValidateDockerOverridesConfinement(overrides, docker.ServerOverrideSafeRoots(serverDataPath)...); err != nil {
		return connect.NewError(connect.CodeInvalidArgument, err)
	}
	return nil
}

// checkDockerOverrideLabels rejects label keys in the panel's own namespace.
// CreateServer and UpdateServer both call it before the overrides are
// persisted.
func (s *ServerService) checkDockerOverrideLabels(overrides *v1.DockerOverrides) error {
	if err := docker.ValidateDockerLabels(overrides.GetLabels()); err != nil {
		return connect.NewError(connect.CodeInvalidArgument, err)
	}
	return nil
}

// dbServerToProto converts a database server model to proto server
func dbServerToProto(server *storage.Server) *v1.Server {
	if server == nil {
		return nil
	}

	// Convert JavaVersion string to int32
	javaVersion, _ := strconv.ParseInt(server.JavaVersion, 10, 32)

	protoServer := &v1.Server{
		Id:                      server.ID,
		Name:                    server.Name,
		Description:             server.Description,
		McVersion:               server.MCVersion,
		LoaderVersion:           server.LoaderVersion,
		Port:                    int32(server.Port),
		ProxyHostname:           server.ProxyHostname,
		ProxyListenerId:         server.ProxyListenerID,
		ProxyPort:               int32(server.ProxyPort),
		MaxPlayers:              int32(server.MaxPlayers),
		Memory:                  int32(server.Memory),
		DataPath:                server.DataPath,
		ContainerId:             server.ContainerID,
		JavaVersion:             int32(javaVersion),
		DockerImage:             server.DockerImage,
		AutoStart:               server.AutoStart,
		Detached:                server.Detached,
		TpsCommand:              server.TPSCommand,
		AutoHibernate:           server.AutoHibernate,
		IdleTimeoutMinutes:      int32(server.IdleTimeoutMinutes),
		AutoDeepSleep:           server.AutoDeepSleep,
		DeepSleepTimeoutMinutes: int32(server.DeepSleepTimeoutMinutes),
		MemoryUsage:             int64(server.MemoryUsage),
		CpuPercent:              server.CPUPercent,
		DiskUsage:               server.DiskUsage,
		DiskTotal:               server.DiskTotal,
		WorldSize:               server.WorldSize,
		PlayersOnline:           int32(server.PlayersOnline),
		Tps:                     server.TPS,
		AdditionalPorts:         server.AdditionalPorts,
		CreatedAt:               timestamppb.New(server.CreatedAt),
		UpdatedAt:               timestamppb.New(server.UpdatedAt),

		// SLP fields
		SlpAvailable:        server.SLPAvailable,
		SlpLatencyMs:        server.SLPLatencyMs,
		Motd:                server.MOTD,
		ServerVersion:       server.ServerVersion,
		ProtocolVersion:     int32(server.ProtocolVersion),
		PlayerSample:        server.PlayerSample,
		MaxPlayersSlp:       int32(server.MaxPlayersSLP),
		Favicon:             server.Favicon,
		NodeId:              server.NodeID,
		JoinObservationKind: server.JoinObservationKind,
	}

	// Apply overrides
	protoServer.DockerOverrides = server.DockerOverrides

	// Map mod loader
	protoServer.ModLoader = dbModLoaderToProto(server.ModLoader)

	// Display loader underneath a modpack platform. Empty is UNSPECIFIED, not
	// vanilla: an unresolved platform must keep showing the platform.
	if server.ModpackLoader == "" {
		protoServer.ModpackLoader = v1.ModLoader_MOD_LOADER_UNSPECIFIED
	} else {
		protoServer.ModpackLoader = dbModLoaderToProto(server.ModpackLoader)
	}

	// Map status
	protoServer.Status = dbStatusToProto(server.Status)
	protoServer.StatusReason = server.StatusReason

	// Map optional last started
	if server.LastStarted != nil {
		protoServer.LastStarted = timestamppb.New(*server.LastStarted)
	}
	if !server.JoinObservedAt.IsZero() {
		protoServer.JoinObservedAt = timestamppb.New(server.JoinObservedAt)
	}
	if !server.LastGoodJoinAt.IsZero() {
		protoServer.LastGoodJoinAt = timestamppb.New(server.LastGoodJoinAt)
	}

	return protoServer
}

// dbModLoaderToProto converts database mod loader to proto
func dbModLoaderToProto(loader storage.ModLoader) v1.ModLoader {
	switch loader {
	case storage.ModLoaderVanilla:
		return v1.ModLoader_MOD_LOADER_VANILLA
	case storage.ModLoaderForge:
		return v1.ModLoader_MOD_LOADER_FORGE
	case storage.ModLoaderFabric:
		return v1.ModLoader_MOD_LOADER_FABRIC
	case storage.ModLoaderQuilt:
		return v1.ModLoader_MOD_LOADER_QUILT
	case storage.ModLoaderPaper:
		return v1.ModLoader_MOD_LOADER_PAPER
	case storage.ModLoaderFolia:
		return v1.ModLoader_MOD_LOADER_FOLIA
	case storage.ModLoaderSpigot:
		return v1.ModLoader_MOD_LOADER_SPIGOT
	case storage.ModLoaderBukkit:
		return v1.ModLoader_MOD_LOADER_BUKKIT
	case storage.ModLoaderPurpur:
		return v1.ModLoader_MOD_LOADER_PURPUR
	case storage.ModLoaderPufferfish:
		return v1.ModLoader_MOD_LOADER_PUFFERFISH
	case storage.ModLoaderSpongeVanilla:
		return v1.ModLoader_MOD_LOADER_SPONGE_VANILLA
	case storage.ModLoaderMohist:
		return v1.ModLoader_MOD_LOADER_MOHIST
	case storage.ModLoaderCatserver:
		return v1.ModLoader_MOD_LOADER_CATSERVER
	case storage.ModLoaderArclight:
		return v1.ModLoader_MOD_LOADER_ARCLIGHT
	case storage.ModLoaderAutoCurseForge:
		return v1.ModLoader_MOD_LOADER_AUTO_CURSEFORGE
	case storage.ModLoaderModrinth:
		return v1.ModLoader_MOD_LOADER_MODRINTH
	case storage.ModLoaderNeoForge:
		return v1.ModLoader_MOD_LOADER_NEOFORGE
	default:
		return v1.ModLoader_MOD_LOADER_VANILLA
	}
}

// protoModLoaderToDB converts proto mod loader to database
func protoModLoaderToDB(loader v1.ModLoader) storage.ModLoader {
	switch loader {
	case v1.ModLoader_MOD_LOADER_VANILLA:
		return storage.ModLoaderVanilla
	case v1.ModLoader_MOD_LOADER_FORGE:
		return storage.ModLoaderForge
	case v1.ModLoader_MOD_LOADER_FABRIC:
		return storage.ModLoaderFabric
	case v1.ModLoader_MOD_LOADER_QUILT:
		return storage.ModLoaderQuilt
	case v1.ModLoader_MOD_LOADER_PAPER:
		return storage.ModLoaderPaper
	case v1.ModLoader_MOD_LOADER_FOLIA:
		return storage.ModLoaderFolia
	case v1.ModLoader_MOD_LOADER_SPIGOT:
		return storage.ModLoaderSpigot
	case v1.ModLoader_MOD_LOADER_BUKKIT:
		return storage.ModLoaderBukkit
	case v1.ModLoader_MOD_LOADER_PURPUR:
		return storage.ModLoaderPurpur
	case v1.ModLoader_MOD_LOADER_PUFFERFISH:
		return storage.ModLoaderPufferfish
	case v1.ModLoader_MOD_LOADER_SPONGE_VANILLA:
		return storage.ModLoaderSpongeVanilla
	case v1.ModLoader_MOD_LOADER_MOHIST:
		return storage.ModLoaderMohist
	case v1.ModLoader_MOD_LOADER_CATSERVER:
		return storage.ModLoaderCatserver
	case v1.ModLoader_MOD_LOADER_ARCLIGHT:
		return storage.ModLoaderArclight
	case v1.ModLoader_MOD_LOADER_AUTO_CURSEFORGE:
		return storage.ModLoaderAutoCurseForge
	case v1.ModLoader_MOD_LOADER_MODRINTH:
		return storage.ModLoaderModrinth
	case v1.ModLoader_MOD_LOADER_NEOFORGE:
		return storage.ModLoaderNeoForge
	default:
		return storage.ModLoaderVanilla
	}
}

// parseModLoaderString normalizes any modloader string or proto enum name to storage.ModLoader
func parseModLoaderString(s string) storage.ModLoader {
	clean := strings.TrimSpace(s)
	if clean == "" {
		return storage.ModLoaderVanilla
	}
	if val, ok := v1.ModLoader_value[clean]; ok {
		return protoModLoaderToDB(v1.ModLoader(val))
	}
	clean = strings.TrimPrefix(clean, "MOD_LOADER_")
	switch strings.ToLower(clean) {
	case "vanilla":
		return storage.ModLoaderVanilla
	case "forge":
		return storage.ModLoaderForge
	case "fabric":
		return storage.ModLoaderFabric
	case "quilt":
		return storage.ModLoaderQuilt
	case "paper":
		return storage.ModLoaderPaper
	case "folia":
		return storage.ModLoaderFolia
	case "spigot":
		return storage.ModLoaderSpigot
	case "bukkit":
		return storage.ModLoaderBukkit
	case "purpur":
		return storage.ModLoaderPurpur
	case "spongevanilla", "sponge_vanilla":
		return storage.ModLoaderSpongeVanilla
	case "mohist":
		return storage.ModLoaderMohist
	case "catserver":
		return storage.ModLoaderCatserver
	case "arclight":
		return storage.ModLoaderArclight
	case "auto_curseforge", "curseforge":
		return storage.ModLoaderAutoCurseForge
	case "modrinth":
		return storage.ModLoaderModrinth
	case "neoforge":
		return storage.ModLoaderNeoForge
	case "custom":
		return storage.ModLoaderCustom
	default:
		return storage.ModLoader(strings.ToLower(clean))
	}
}

// preserveStoredStatus reports whether the stored DB status owns the display
// value and must not be clobbered by a live Docker inspect in List/Get.
//
//   - DeepSleep: the container is EXPECTED to be stopped (exited). Docker
//     reports StatusStopped for it, which would flip the UI to OFFLINE/STOPPED
//     and hide the DEEP SLEEP state + Wake action (MINE-172). The
//     DeepSleepManager owns this state and flips it to Running on wake.
//   - Paused: the container is cgroup-frozen and still exists. A Stopped
//     reading means the daemon lost the pause state; keep PAUSED until the
//     reconciler converges rather than flapping the UI (MINE-172).
func preserveStoredStatus(stored, live storage.ServerStatus) bool {
	if stored == storage.StatusDeepSleep {
		return true
	}
	if stored == storage.StatusPaused && live == storage.StatusStopped {
		return true
	}
	if live == storage.StatusUnhealthy &&
		(stored == storage.StatusStarting || stored == storage.StatusCreating) {
		// Healthchecks fail during normal boot (image pulls and modpack
		// downloads take minutes). A starting server that fails probes is
		// still starting; let the reconciler own the transition instead of
		// flapping the UI on every list refresh.
		return true
	}
	if stored == storage.StatusError &&
		(live == storage.StatusStarting || live == storage.StatusUnhealthy || live == storage.StatusStopped) {
		// A recorded game failure owns the display until the server actually
		// recovers or a stop is recorded. Docker's stopped state alone does
		// not distinguish a clean shutdown from a failed process.
		return true
	}
	return false
}

// dbStatusToProto converts database status to proto
func dbStatusToProto(status storage.ServerStatus) v1.ServerStatus {
	switch status {
	case storage.StatusCreating:
		return v1.ServerStatus_SERVER_STATUS_CREATING
	case storage.StatusStarting:
		return v1.ServerStatus_SERVER_STATUS_STARTING
	case storage.StatusRunning:
		return v1.ServerStatus_SERVER_STATUS_RUNNING
	case storage.StatusStopping:
		return v1.ServerStatus_SERVER_STATUS_STOPPING
	case storage.StatusStopped:
		return v1.ServerStatus_SERVER_STATUS_STOPPED
	case storage.StatusError:
		return v1.ServerStatus_SERVER_STATUS_ERROR
	case storage.StatusUnhealthy:
		return v1.ServerStatus_SERVER_STATUS_UNHEALTHY
	case storage.StatusPaused:
		return v1.ServerStatus_SERVER_STATUS_PAUSED
	case storage.StatusDeepSleep:
		return v1.ServerStatus_SERVER_STATUS_DEEPSLEEP
	default:
		return v1.ServerStatus_SERVER_STATUS_UNSPECIFIED
	}
}

// ListServers lists all servers
func (s *ServerService) ListServers(ctx context.Context, req *connect.Request[v1.ListServersRequest]) (*connect.Response[v1.ListServersResponse], error) {
	servers, err := s.store.ListServers(ctx)
	if err != nil {
		s.log.Error("Failed to list servers: %v", err)
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to list servers"))
	}

	// Get all proxy listeners once for efficiency
	var listeners map[string]*storage.ProxyListener
	if s.config.Proxy.Enabled {
		allListeners, err := s.store.GetProxyListeners(ctx)
		if err == nil {
			listeners = make(map[string]*storage.ProxyListener)
			for _, l := range allListeners {
				listeners[l.ID] = l
			}
		}
	}

	// Update status from Docker and apply cached metrics. The live refresh runs
	// under one shared budget so N servers on an unresponsive node cannot sum
	// up to N times the per-call timeout.
	statusCtx, cancelStatus := context.WithTimeout(ctx, statusRefreshTimeout)
	defer cancelStatus()

	for _, server := range servers {
		// If server uses proxy, ensure ProxyPort is populated from the listener
		if server.ProxyHostname != "" && server.ProxyListenerID != "" && listeners != nil {
			if listener, ok := listeners[server.ProxyListenerID]; ok {
				server.ProxyPort = listener.Port
			}
		}

		if server.ContainerID != "" {
			dockerCli := s.getDockerClient(server.NodeID)
			if dockerCli != nil {
				status, err := dockerCli.GetContainerStatus(statusCtx, server.ContainerID)
				if err == nil && !preserveStoredStatus(server.Status, status) {
					server.Status = status
					// Display-only: a live non-error reading retires any
					// recorded crash reason. The row itself converges on the
					// next reconciler sweep.
					if server.Status != storage.StatusError {
						server.StatusReason = ""
					}
				}
			}

			// Converge the display loader for modpack servers created before
			// it existed. Best-effort and self-terminating: resolved rows
			// skip the lookup on later reads.
			s.backfillModpackLoader(ctx, server)

			var live *metrics.ServerMetrics
			if s.metricsCollector != nil {
				live = s.metricsCollector.GetMetrics(server.ID)
			}
			applyCachedMetrics(server, live, time.Now())
		}
	}

	// Convert to proto
	protoServers := make([]*v1.Server, len(servers))
	for i, server := range servers {
		protoServers[i] = s.toProtoServer(ctx, server)
	}

	return connect.NewResponse(&v1.ListServersResponse{
		Servers: protoServers,
	}), nil
}

// GetServer gets a specific server
func (s *ServerService) GetServer(ctx context.Context, req *connect.Request[v1.GetServerRequest]) (*connect.Response[v1.GetServerResponse], error) {
	server, err := s.store.GetServer(ctx, req.Msg.Id)
	if err != nil {
		return nil, serverReadError(ctx, s.log, err)
	}

	// If server uses proxy, ensure ProxyPort is populated from the listener
	if server.ProxyHostname != "" && server.ProxyListenerID != "" {
		listener, err := s.store.GetProxyListener(ctx, server.ProxyListenerID)
		if err == nil && listener != nil {
			server.ProxyPort = listener.Port
		}
	}

	// Update status from Docker, bounded so an unresponsive node cannot outlive
	// the HTTP write timeout (the stored status is the fallback).
	if server.ContainerID != "" {
		dockerCli := s.getDockerClient(server.NodeID)
		if dockerCli != nil {
			statusCtx, cancelStatus := context.WithTimeout(ctx, statusRefreshTimeout)
			status, err := dockerCli.GetContainerStatus(statusCtx, server.ContainerID)
			cancelStatus()
			if err == nil && !preserveStoredStatus(server.Status, status) {
				server.Status = status
				if server.Status != storage.StatusError {
					server.StatusReason = ""
				}
			}
		}
	}

	// See ListServers: converge the display loader for older modpack servers.
	s.backfillModpackLoader(ctx, server)

	var live *metrics.ServerMetrics
	if s.metricsCollector != nil {
		live = s.metricsCollector.GetMetrics(server.ID)
	}
	applyCachedMetrics(server, live, time.Now())

	return connect.NewResponse(&v1.GetServerResponse{
		Server: s.toProtoServer(ctx, server),
	}), nil
}

// validateModpackServerSupport checks the provider declaration before a deployment changes server resources.
func validateModpackServerSupport(pack *storage.IndexedModpack) error {
	if pack != nil && pack.Indexer == "modrinth" && pack.ServerSide == "unsupported" {
		return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("cannot deploy %q: Modrinth lists this project as unsupported on dedicated servers. Choose a pack that supports server installation", pack.Name))
	}
	return nil
}

// CreateServer creates a new server
func (s *ServerService) CreateServer(ctx context.Context, req *connect.Request[v1.CreateServerRequest]) (*connect.Response[v1.CreateServerResponse], error) {
	msg := req.Msg

	serverUUID := uuid.New().String()
	var imported *archiveImport
	var archiveIntent *storage.ArchiveImport
	var archiveCleanup func() error
	var archiveRelease func()
	var archiveCleanupNeeded bool
	var archiveCommitted bool
	var archivePath string
	if msg.GetArchiveUploadId() != "" {
		archiveCtx, cancel := s.beginArchiveRequest(ctx)
		defer cancel()
		ctx = archiveCtx
		// Defaults derived from an archive belong to this invocation.
		msg = proto.CloneOf(msg)
		releaseSubmission := s.archiveSubmissionMu.Lock(uploadOwnerID(ctx) + "\x00" + strings.TrimSpace(msg.GetRequestId()))
		defer releaseSubmission()

		var prior *storage.Server
		var err error
		imported, prior, err = s.prepareArchiveImport(ctx, msg)
		if err != nil {
			return nil, err
		}
		if prior != nil {
			return connect.NewResponse(&v1.CreateServerResponse{Server: s.toProtoServer(ctx, prior)}), nil
		}
		defer func() {
			if imported.file != nil {
				_ = imported.file.Close()
			}
		}()

		if imported.claim == nil {
			// New submission: record the destination and the verified content
			// identity in the same transaction as the idempotency claim.
			archivePath = s.archiveDataPath(msg.Name, serverUUID)
			intent, claimed, err := s.store.ClaimArchiveImport(ctx, imported.replayKey, imported.replayKind, serverUUID, archivePath, imported.digest, imported.uploadID)
			if err != nil {
				if errors.Is(err, storage.ErrArchiveImportUnproven) {
					return nil, connect.NewError(connect.CodeFailedPrecondition,
						errors.New("an earlier submission was interrupted before its destination was recorded; use a new request id and inspect the destination node's server storage"))
				}
				return nil, archiveReplayError(err)
			}
			if claimed {
				archiveIntent = intent
				imported.claim = intent
			} else {
				// Another attempt won the claim between the read-only prepare
				// and this transaction. Adopt its durable intent and validate
				// the current upload against the recorded content identity.
				serverUUID = intent.ServerID
				archiveIntent = intent
				imported.claim = intent
			}
		} else {
			serverUUID = imported.claim.ServerID
			archiveIntent = imported.claim
		}

		// A committed server always wins: answer idempotently before requiring
		// the upload that may already have expired.
		committed, exists, getErr := s.committedArchiveServer(ctx, archiveIntent.ServerID)
		if getErr != nil {
			return nil, connect.NewError(connect.CodeInternal, errors.New("could not verify the archive destination state"))
		}
		if exists {
			if err := s.verifyCommittedArchiveReplay(ctx, msg.GetArchiveUploadId(), committed.ID, imported.replayKey, imported.replayKind, ""); err != nil {
				return nil, err
			}
			s.settleCommittedArchiveImport(ctx, imported.replayKey)
			return connect.NewResponse(&v1.CreateServerResponse{Server: s.toProtoServer(ctx, committed)}), nil
		}
		// Validate the supplied upload against the durable content identity
		// before any destination is reclaimed. A restart may use a fresh upload
		// id only for identical verified content.
		if imported.file == nil {
			resumed, err := s.openServerArchive(ctx, msg.GetArchiveUploadId())
			if err != nil {
				return nil, err
			}
			imported.file = resumed.file
			imported.verified = resumed.verified
			imported.digest = resumed.digest
			imported.uploadID = resumed.uploadID
		}
		if err := verifyArchiveClaimIdentity(imported, archiveIntent); err != nil {
			return nil, err
		}
		if err := applyArchiveDefaults(msg, imported.verified.Manifest.Runtime); err != nil {
			return nil, err
		}
		// Only now reclaim the destination this durable intent proves this
		// submission created.
		archiveCleanupNeeded = true
		if err := s.recoverArchiveImport(ctx, archiveIntent); err != nil {
			return nil, err
		}
		archiveCleanupNeeded = false
		committed, exists, getErr = s.committedArchiveServer(ctx, archiveIntent.ServerID)
		if getErr != nil {
			return nil, connect.NewError(connect.CodeInternal, errors.New("could not verify the archive destination state"))
		}
		if exists {
			if err := s.verifyCommittedArchiveReplay(ctx, msg.GetArchiveUploadId(), committed.ID, imported.replayKey, imported.replayKind, ""); err != nil {
				return nil, err
			}
			s.settleCommittedArchiveImport(ctx, imported.replayKey)
			return connect.NewResponse(&v1.CreateServerResponse{Server: s.toProtoServer(ctx, committed)}), nil
		}
		// A failed attempt releases the request claim only after its own
		// destination is gone. If cleanup cannot prove and remove it, the
		// durable claim and intent stay so the next retry can recover them.
		defer func() {
			// The exact allocation opened for this request is always closed,
			// whether the request committed or is rolling back.
			if archiveRelease != nil {
				defer archiveRelease()
			}
			if archiveCommitted {
				return
			}
			if archiveCleanupNeeded {
				if archiveCleanup == nil {
					return
				}
				if err := archiveCleanup(); err != nil {
					s.log.Error("Cleanup interrupted archive import %s: %v", serverUUID, err)
					return
				}
			}
			// Release the durable claim and intent atomically, and only while
			// this attempt still owns the recorded intent.
			if archiveIntent == nil {
				return
			}
			if _, err := s.store.ReleaseArchiveImportClaim(context.WithoutCancel(ctx),
				imported.replayKey, imported.replayKind, archiveIntent.ClaimToken); err != nil {
				s.log.Error("Release interrupted archive import %s: %v", serverUUID, err)
			}
		}()
		if err := s.store.CheckArchiveServerName(ctx, msg.Name); err != nil {
			return nil, archiveNameError(err)
		}
	}

	if err := s.checkDockerPrivilegedOverrides(ctx, msg.DockerOverrides); err != nil {
		return nil, err
	}
	if err := s.checkDockerOverrideLabels(msg.DockerOverrides); err != nil {
		return nil, err
	}

	// Convert mod loader from proto
	modLoader := protoModLoaderToDB(msg.ModLoader)

	// Display loader underneath a modpack platform; empty unless a modpack
	// resolved a real game loader below.
	var modpackLoader storage.ModLoader

	// If modpack is selected, load it and derive settings
	var modpackURL string
	modpackVersion := msg.ModpackVersionId
	if msg.ModpackId != "" {
		modpack, err := s.store.GetIndexedModpack(ctx, msg.ModpackId)
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid modpack"))
		}

		if err := validateModpackServerSupport(modpack); err != nil {
			return nil, err
		}

		// Set the modpack URL
		modpackURL = modpack.WebsiteURL

		// Override mod loader based on indexer
		switch modpack.Indexer {
		case "fuego", "manual":
			modLoader = storage.ModLoaderAutoCurseForge
		case "modrinth":
			modLoader = storage.ModLoaderModrinth
		}

		// Record the real game loader for display. The container TYPE must
		// stay the platform so the image fetches the pack; the console names
		// the loader players actually run.
		modpackLoader, modpackVersion = s.resolveAttachedModpack(ctx, modpack, modpackVersion)

		// Get MC version from modpack if not explicitly set
		if msg.McVersion == "" {
			var gameVersions []string
			if err := json.Unmarshal([]byte(modpack.GameVersions), &gameVersions); err == nil && len(gameVersions) > 0 {
				msg.McVersion = minecraft.FindMostRecentMinecraftVersion(gameVersions)
			}
		}

		// A caller's memory choice is authoritative. Only fill an omitted
		// value, preferring the pack's recommendation.
		if msg.Memory <= 0 {
			msg.Memory = int32(modpack.RecommendedRAM)
			if msg.Memory <= 0 {
				msg.Memory = 4096
			}
		}
	}

	// Validate request
	if msg.Name == "" || msg.McVersion == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("name and MC version are required"))
	}

	// Handle proxy configuration
	proxyHostname := msg.ProxyHostname
	proxyListenerID := msg.ProxyListenerId
	port := int(msg.Port)

	// If auto deep sleep is enabled but no proxy hostname is provided,
	// auto-generate one if proxy is enabled globally so wake-on-login works (MINE-172).
	if msg.AutoDeepSleep && proxyHostname == "" && s.config != nil && s.config.Proxy.Enabled {
		proxyConfig, _, err := s.store.GetProxyConfig(ctx)
		if err == nil && proxyConfig != nil && proxyConfig.Enabled {
			baseName := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(msg.Name), " ", "-"))
			if baseName == "" {
				baseName = "mc-server"
			}
			if proxyConfig.BaseURL != "" {
				proxyHostname = baseName + "." + proxyConfig.BaseURL
			} else {
				proxyHostname = baseName
			}
		}
	}

	if proxyHostname != "" {
		// If using base URL, append it to the hostname
		if msg.UseBaseUrl {
			proxyConfig, _, err := s.store.GetProxyConfig(ctx)
			if err == nil && proxyConfig.BaseURL != "" {
				// Only append base URL if hostname doesn't already contain a domain
				if !strings.Contains(proxyHostname, ".") {
					proxyHostname = proxyHostname + "." + proxyConfig.BaseURL
				}
			}
		}

		// Validate listener selection
		if proxyListenerID != "" {
			listener, err := s.store.GetProxyListener(ctx, proxyListenerID)
			if err != nil || !listener.Enabled {
				return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid or disabled proxy listener"))
			}
			port = listener.Port
		} else {
			// No listener specified, get the default one
			listeners, err := s.store.GetProxyListeners(ctx)
			if err != nil || len(listeners) == 0 {
				return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("no proxy listeners configured"))
			}

			// Find default or first enabled listener
			var defaultListener *storage.ProxyListener
			for _, l := range listeners {
				if l.IsDefault && l.Enabled {
					defaultListener = l
					break
				}
			}
			if defaultListener == nil {
				for _, l := range listeners {
					if l.Enabled {
						defaultListener = l
						break
					}
				}
			}
			if defaultListener == nil {
				return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("no enabled proxy listeners available"))
			}
			proxyListenerID = defaultListener.ID
			port = defaultListener.Port
		}
	} else {
		// For non-proxy servers, must have a unique port
		if port == 0 {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("port is required for non-proxy servers"))
		}

		// Check if port is already in use
		existing, err := s.store.GetServerByPort(ctx, port)
		if err != nil {
			s.log.Error("Failed to check port: %v", err)
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to check port availability"))
		}
		if existing != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("port already in use"))
		}

		// Also check if this port is used by the proxy
		if s.config.Proxy.Enabled {
			if slices.Contains(s.config.Proxy.ListenPorts, port) {
				return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("port is already in use by the proxy server"))
			}
		}
	}

	// Determine Docker image if not specified. A provided reference is
	// normalized here so a full itzg name is not prefixed again later.
	dockerImage := msg.DockerImage
	if dockerImage == "" {
		dockerImage = docker.GetOptimalDockerTag(msg.McVersion, modLoader, false)
	} else {
		canonical, err := docker.CanonicalServerImage(dockerImage)
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
		dockerImage = canonical
	}

	// Validate additional ports
	var additionalPorts []*v1.AdditionalPort
	usedPorts := make(map[string]bool)

	for _, protoPort := range msg.AdditionalPorts {
		// Validate port range
		if protoPort.ContainerPort < 1 || protoPort.ContainerPort > 65535 {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid container port %d", protoPort.ContainerPort))
		}
		if protoPort.HostPort < 1 || protoPort.HostPort > 65535 {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid host port %d", protoPort.HostPort))
		}

		// Default protocol to TCP
		protocol := protoPort.Protocol
		if protocol == "" {
			protocol = "tcp"
		} else if protocol != "tcp" && protocol != "udp" {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid protocol %s (must be tcp or udp)", protocol))
		}

		// Check for duplicate ports
		portKey := fmt.Sprintf("%d/%s", protoPort.HostPort, protocol)
		if usedPorts[portKey] {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("duplicate host port %d/%s", protoPort.HostPort, protocol))
		}
		usedPorts[portKey] = true

		// The game port is TCP. A UDP publish of the same number is a different bind.
		if protocol == "tcp" && int(protoPort.HostPort) == port {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("additional port %d conflicts with main server port", protoPort.HostPort))
		}
		if s.config.Proxy.Enabled && slices.Contains(s.config.Proxy.ListenPorts, int(protoPort.HostPort)) {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("port %d is already in use by the proxy server", protoPort.HostPort))
		}

		additionalPorts = append(additionalPorts, &v1.AdditionalPort{
			ContainerPort: protoPort.ContainerPort,
			HostPort:      protoPort.HostPort,
			Protocol:      protocol,
			Name:          protoPort.Name,
			ExposePublic:  protoPort.ExposePublic,
		})
	}

	// Create server object
	loaderVersion, err := validateLoaderVersion(modLoader, msg.LoaderVersion)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}

	serverDataPath := archivePath
	if archiveIntent != nil {
		serverDataPath = archiveIntent.DataPath
	}
	if serverDataPath == "" {
		serverDataDir := fmt.Sprintf("%s_%s", files.SanitizePathName(msg.Name), serverUUID)
		serverDataPath = filepath.Join(s.config.Storage.DataDir, "servers", serverDataDir)
	}

	// Persist the requested provisioning intent with publication. A server
	// that was explicitly created stopped must be recorded stopped, so a crash
	// before the asynchronous container provision cannot make the reconciler
	// recreate and start it behind the operator's back.
	initialStatus := storage.StatusCreating
	if !msg.StartImmediately {
		initialStatus = storage.StatusStopped
	}
	server := &storage.Server{
		ID:              serverUUID,
		Name:            msg.Name,
		Description:     msg.Description,
		ModLoader:       modLoader,
		ModpackLoader:   modpackLoader,
		MCVersion:       msg.McVersion,
		LoaderVersion:   loaderVersion,
		Status:          initialStatus,
		Port:            port,
		ProxyHostname:   proxyHostname,
		ProxyListenerID: proxyListenerID,
		MaxPlayers:      int(msg.MaxPlayers),
		Memory:          int(msg.Memory),
		DataPath:        serverDataPath,
		JavaVersion:     docker.GetRequiredJavaVersion(msg.McVersion, modLoader),
		DockerImage:     dockerImage,
		AutoStart:       msg.AutoStart,
		Detached:        msg.Detached,
		TPSCommand:      minecraft.GetTPSCommand(modLoader),
		AutoHibernate:   msg.AutoHibernate,
		AutoDeepSleep:   msg.AutoDeepSleep,
		AdditionalPorts: additionalPorts,
		DockerOverrides: msg.DockerOverrides,
	}

	// Confinement check for the volume/device/network gap. This runs here —
	// not next to the privileged-overrides check at the top of this function
	// — because the safe roots are derived from the server's own data path,
	// which is only assigned above.
	if err := s.checkDockerOverridesConfinement(msg.DockerOverrides, serverDataPath); err != nil {
		return nil, err
	}

	// Set defaults
	if server.MaxPlayers == 0 {
		server.MaxPlayers = 20
	}
	if server.Memory == 0 {
		server.Memory = 4096
	}
	if server.ModLoader == "" {
		server.ModLoader = storage.ModLoaderVanilla
	}

	// When using proxy, remember the player-facing listener. The backend port is
	// allocated after the node is known so two servers do not publish the same bind.
	if server.ProxyHostname != "" && proxyListenerID != "" {
		listener, err := s.store.GetProxyListener(ctx, proxyListenerID)
		if err == nil && listener != nil {
			server.ProxyPort = listener.Port
		}
	}

	// Determine node placement
	nodeID := msg.NodeId
	if nodeID == "" && s.placementEngine != nil {
		strategy := docker.StrategyRoundRobin
		if msg.PlacementStrategy != "" {
			strategy = docker.PlacementStrategy(strings.ToLower(msg.PlacementStrategy))
		}
		selectedNode, err := s.selectNodeWithHostCapacity(ctx, strategy, s.placementRequestFor(ctx, server))
		if err != nil {
			s.log.Error("Failed to select node using strategy %s: %v", strategy, err)
			return nil, connect.NewError(connect.CodeResourceExhausted, fmt.Errorf("placement failed: %w", err))
		}
		nodeID = selectedNode.ID
	} else if nodeID != "" {
		if s.store != nil {
			node, err := s.store.GetNode(ctx, nodeID)
			if err != nil {
				return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("specified node %s not found: %w", nodeID, err))
			}
			if !node.Enabled {
				return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("specified node %s is disabled", node.Name))
			}
		}
	}
	if nodeID == "" {
		return nil, connect.NewError(connect.CodeResourceExhausted, fmt.Errorf("no Docker nodes available: register and enable a node in Settings before creating servers"))
	}
	server.NodeID = nodeID

	requestID := strings.TrimSpace(msg.GetRequestId())
	if err := operation.ValidateRequestID(requestID); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	releaseClaim := false
	if requestID != "" && imported == nil {
		owner, claimed, claimErr := s.store.ClaimIdempotencyKey(ctx, requestID, server.ID, "create")
		if claimErr != nil {
			code := connect.CodeInternal
			if errors.Is(claimErr, storage.ErrRequestIDTooLong) || errors.Is(claimErr, storage.ErrRequestIDReused) {
				code = connect.CodeInvalidArgument
			}
			return nil, connect.NewError(code, claimErr)
		}
		if !claimed {
			existing, getErr := s.store.GetServer(ctx, owner)
			if getErr != nil {
				return nil, connect.NewError(connect.CodeAborted, fmt.Errorf("create request is already in progress"))
			}
			return connect.NewResponse(&v1.CreateServerResponse{Server: s.toProtoServer(ctx, existing)}), nil
		}
		releaseClaim = true
		defer func() {
			if releaseClaim {
				_ = s.store.ReleaseIdempotencyKey(context.WithoutCancel(ctx), requestID)
			}
		}()
	}

	portsReserved := false
	if server.ProxyHostname != "" {
		used := map[int]bool{}
		dockerCli, err := s.getDockerClientStrict(server.NodeID)
		if err != nil || dockerCli == nil {
			if err == nil {
				err = fmt.Errorf("no Docker client available")
			}
			return nil, connect.NewError(connect.CodeUnavailable, fmt.Errorf("cannot check allocated backend ports on node %s: %w", server.NodeID, err))
		}
		allocated, err := dockerCli.AllocatedHostPorts(ctx, "tcp")
		if err != nil {
			return nil, connect.NewError(connect.CodeUnavailable, fmt.Errorf("cannot check allocated backend ports on node %s: %w", server.NodeID, err))
		}
		used = allocated
		gamePort, _, err := s.store.ReserveBackendPortPair(ctx, server.NodeID, server.ID, used)
		if err != nil {
			return nil, connect.NewError(connect.CodeResourceExhausted, fmt.Errorf("no free backend port on node: %w", err))
		}
		server.Port = gamePort
		portsReserved = true
	}
	keepLease := false
	defer func() {
		if portsReserved && !keepLease {
			_ = s.store.ReleaseBackendPorts(context.WithoutCancel(ctx), server.ID)
		}
	}()

	// Check port availability on host and target node for non-proxy servers.
	// Additional ports use their own protocol, so a UDP publish does not
	// occupy the TCP game port.
	if server.ProxyHostname == "" && server.Port > 0 {
		if err := s.checkNodeHostPort(ctx, server.NodeID, server.Port); err != nil {
			return nil, err
		}
	}
	if err := s.checkAdditionalHostPorts(ctx, server.NodeID, server.AdditionalPorts); err != nil {
		return nil, err
	}
	if len(server.AdditionalPorts) > 0 {
		if err := s.store.ReplaceAdditionalPortLeases(ctx, server.NodeID, server.ID, hostPorts(server.AdditionalPorts, server.ProxyHostname != "")); err != nil {
			if errors.Is(err, storage.ErrPortLeaseHeld) {
				return nil, connect.NewError(connect.CodeInvalidArgument, err)
			}
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to reserve additional ports: %w", err))
		}
		portsReserved = true
	}

	// The creation task continues after this RPC returns. Claim the same
	// lifecycle transition used by start/stop/update/delete so those operations
	// cannot race container creation or its final database writes.
	transition, err := docker.TryBeginServerTransition(server.ID)
	if err != nil {
		return nil, connect.NewError(connect.CodeAborted, err)
	}
	transitionHeld := true
	defer func() {
		if transitionHeld {
			transition.Release()
		}
	}()

	if imported != nil {
		cleanup, release, err := s.placeArchive(ctx, imported, server)
		archiveCleanup = cleanup
		archiveRelease = release
		archiveCleanupNeeded = cleanup != nil
		if err != nil {
			return nil, err
		}
	}

	// Serialize capacity check and DB reservation so concurrent create
	// requests cannot both observe the same free memory and overcommit a node.
	s.capacityMu.Lock()
	if err := s.checkNodeMemoryCapacity(ctx, server.NodeID, int64(server.Memory)); err != nil {
		s.capacityMu.Unlock()
		return nil, err
	}

	// Create the world on the node's storage. A remote node with no reachable
	// mount is refused before a controller-local directory can be mistaken for
	// the world the remote daemon will use.
	if imported == nil {
		if _, err := dataRootFor(ctx, s.store, server, true, s.storageResolver); err != nil {
			s.capacityMu.Unlock()
			if nodestorage.IsUnavailable(err) {
				return nil, connect.NewError(connect.CodeUnavailable, err)
			}
			s.log.Error("Failed to create data directory: %v", err)
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to create server directory"))
		}
	}

	// A manual server pack is written through ForNode before the row is kept,
	// so a missing remote adapter cannot leave a controller-local zip.
	placedManualPack := false
	if msg.ModpackId != "" {
		placed, err := s.writeManualServerPack(ctx, server, msg.ModpackId)
		if err != nil {
			s.capacityMu.Unlock()
			if nodestorage.IsUnavailable(err) {
				return nil, connect.NewError(connect.CodeUnavailable, err)
			}
			s.log.Error("Failed to place manual server pack: %v", err)
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to place server pack"))
		}
		placedManualPack = placed
	}

	// Save to database
	if err := s.store.CreateOnNode(ctx, server.NodeID, func(store *storage.Store) error {
		if imported != nil {
			return store.CreateArchiveServer(ctx, server, archiveGameplaySeed(imported.verified.Gameplay),
				archiveIntent.RequestKey, imported.digest, imported.uploadID)
		}
		return store.CreateServer(ctx, server)
	}); err != nil {
		s.capacityMu.Unlock()
		if errors.Is(err, storage.ErrNodeNotFound) {
			return nil, connect.NewError(connect.CodeNotFound, err)
		}
		if imported != nil {
			return nil, archiveNameError(err)
		}
		s.log.Error("Failed to create server: %v", err)
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to create server"))
	}
	if imported != nil {
		archiveCommitted = true
	}
	keepLease = true
	releaseClaim = false
	s.capacityMu.Unlock()
	if imported != nil {
		s.finishArchiveImport(ctx, archiveIntent)
	}

	// Get the server config
	serverConfig, err := s.store.GetServerConfig(ctx, server.ID)
	if err != nil {
		s.log.Error("Failed to get server config: %v", err)
		serverConfig = s.store.CreateDefaultServerConfig(server.ID)
	}

	// Set memory configuration with dynamic headroom and OOM guard (MINE-4)
	alloc := utils.CalculateMemoryAllocation(server.Memory)
	if serverConfig.MaxMemory == nil && serverConfig.Memory == nil && serverConfig.InitMemory == nil {
		serverConfig.MaxMemory = &alloc.MaxMemoryStr
		serverConfig.InitMemory = &alloc.InitMemoryStr
	}

	if serverConfig.Memory != nil {
		serverConfig.MaxMemory = serverConfig.Memory
		serverConfig.InitMemory = serverConfig.Memory
	}

	if err := s.store.UpdateServerConfig(ctx, serverConfig); err != nil {
		s.log.Error("Failed to update server config with memory settings: %v", err)
	}

	// Configure modpack if selected
	if msg.ModpackId != "" {
		modpack, _ := s.store.GetIndexedModpack(ctx, msg.ModpackId)
		if modpack != nil && modpack.Indexer == "manual" && placedManualPack {
			cfModpackZip := "/data/modpack.zip"
			serverConfig.CFModpackZip = &cfModpackZip
			cfSlug := "manual-" + modpack.ID
			serverConfig.CFSlug = &cfSlug
		} else if modpackURL != "" && server.ModLoader == storage.ModLoaderAutoCurseForge {
			// If version is pinned, append /files/<id>
			if msg.ModpackVersionId != "" {
				versionedURL := fmt.Sprintf("%s/files/%s", modpackURL, msg.ModpackVersionId)
				serverConfig.CFPageURL = &versionedURL
			} else {
				serverConfig.CFPageURL = &modpackURL
			}
		} else if modpack != nil && modpack.Indexer == "modrinth" {
			configureModrinthModpack(serverConfig, modpack.IndexerID, modpackVersion)
		}

		// Update config with modpack settings
		if err := s.store.UpdateServerConfig(ctx, serverConfig); err != nil {
			s.log.Error("Failed to update server config with modpack settings: %v", err)
		}
	}

	// The create task can outlive this RPC. Give it a private snapshot and use
	// targeted writes for its lifecycle fields so a later UpdateServer cannot
	// be overwritten by a stale full-row Save from this goroutine.
	createServer := *server
	startImmediately := msg.StartImmediately
	go func(server *storage.Server, startImmediately bool, transition *docker.Transition) {
		defer transition.Release()
		bgCtx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
		defer cancel()
		s.log.Info("Starting async Docker container creation for server %s", server.ID)

		s.prepareServerConfig(bgCtx, server, serverConfig)
		dockerCli, err := s.getDockerClientStrict(server.NodeID)
		if err != nil {
			s.log.Error("Failed to get docker client for node %q: %v", server.NodeID, err)
			if updateErr := s.store.UpdateServerStatus(bgCtx, server.ID, storage.StatusError); updateErr != nil {
				s.log.Error("Failed to update server status to error: %v", updateErr)
			}
			return
		}
		var containerID string
		if err := s.runJournaledMutation(bgCtx, server, "create", requestID, func() error {
			var createErr error
			containerID, createErr = dockerCli.CreateContainer(bgCtx, server, serverConfig)
			return createErr
		}); err != nil {
			s.log.Error("Failed to create container: %v", err)
			if updateErr := s.store.UpdateServerStatus(bgCtx, server.ID, storage.StatusError); updateErr != nil {
				s.log.Error("Failed to update server status to error: %v", updateErr)
			}
			return
		}

		server.ContainerID = containerID
		s.log.Info("Container created successfully for server %s: %s", server.ID, containerID)
		s.recordAppliedImageID(bgCtx, dockerCli, server)

		// Update server with container ID
		if err := s.store.UpdateServerContainerID(bgCtx, server.ID, containerID); err != nil {
			s.log.Error("Failed to update server with container ID: %v", err)
			cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(bgCtx), 10*time.Second)
			defer cancel()
			if cleanupErr := dockerCli.RemoveContainer(cleanupCtx, containerID); cleanupErr != nil {
				s.log.Error("Failed to remove untracked container %s after identity persistence failed: %v", containerID, cleanupErr)
			}
			if statusErr := s.store.UpdateServerStatus(cleanupCtx, server.ID, storage.StatusError); statusErr != nil {
				s.log.Error("Failed to mark server %s as errored after container identity persistence failed: %v", server.ID, statusErr)
			}
			return
		}

		// Start the container immediately if requested
		if startImmediately {
			if err := s.runJournaledMutation(bgCtx, server, "start", requestID, func() error {
				return serverruntime.Start(bgCtx, s.store, dockerCli, server)
			}); err != nil {
				s.log.Error("Failed to start container: %v", err)
				server.Status = storage.StatusError
				if updateErr := s.store.UpdateServerStatus(bgCtx, server.ID, storage.StatusError); updateErr != nil {
					s.log.Error("Failed to update server status to error: %v", updateErr)
				}
			} else {
				server.Status = storage.StatusStarting
				// Update last started time
				now := time.Now()
				server.LastStarted = &now
				// Clear ephemeral configuration fields
				if err := s.store.ClearEphemeralConfigFields(bgCtx, server.ID); err != nil {
					s.log.Error("Failed to clear ephemeral config fields: %v", err)
				}
			}
			// Update only lifecycle fields; settings may have changed since this
			// asynchronous operation began.
			fields := map[string]interface{}{"status": server.Status}
			if server.LastStarted != nil {
				fields["last_started"] = server.LastStarted
			}
			if err := s.store.UpdateServerFields(bgCtx, server.ID, fields); err != nil {
				s.log.Error("Failed to update server status: %v", err)
			}
			// Update proxy route if enabled
			s.refreshProxyRouteAfterLifecycle(bgCtx, server, "create")
		} else {
			// Update status to stopped once container is ready
			server.Status = storage.StatusStopped
			if err := s.store.UpdateServerStatus(bgCtx, server.ID, server.Status); err != nil {
				s.log.Error("Failed to update server status: %v", err)
			}
			s.log.Info("Server %s created but not started immediately", server.ID)
		}
	}(&createServer, startImmediately, transition)
	transitionHeld = false // ownership transferred to the asynchronous task

	peerIP := req.Peer().Addr
	s.auditServerLifecycle(ctx, peerIP, activity.EventServerCreate, server.ID, requestID)
	if docker.IsPrivilegedDockerOverride(msg.DockerOverrides) {
		s.auditPrivilegedOverrides(ctx, peerIP, server.ID, msg.DockerOverrides)
	}

	// Return immediately with the server in its recorded provisioning state:
	// creating when a start was requested, otherwise the safe stopped state.
	return connect.NewResponse(&v1.CreateServerResponse{
		Server: s.toProtoServer(ctx, server),
	}), nil
}

// preflightReviewedModRuntimeTarget refuses an UpdateServer that would move the
// effective Docker runtime target while a reviewed mod candidate is staged. It
// runs before the write phase, and CommitServerSettings re-runs the same check
// inside its writer transaction so a concurrent admission still refuses it.
func (s *ServerService) preflightReviewedModRuntimeTarget(ctx context.Context, current *storage.Server, currentConfig *storage.ServerConfig, proposed *storage.Server, proposedConfig *storage.ServerConfig) error {
	err := s.store.RefuseReviewedModRuntimeChange(ctx, current, currentConfig, proposed, proposedConfig)
	if err == nil {
		return nil
	}
	if errors.Is(err, storage.ErrStagedModVersionChange) {
		return connect.NewError(connect.CodeFailedPrecondition, err)
	}
	return connect.NewError(connect.CodeInternal, fmt.Errorf("failed to check the reviewed mod runtime target: %w", err))
}

// UpdateServer updates a server
func (s *ServerService) UpdateServer(ctx context.Context, req *connect.Request[v1.UpdateServerRequest]) (*connect.Response[v1.UpdateServerResponse], error) {
	transition, err := beginServerLifecycleTransition(req.Msg.Id)
	if err != nil {
		return nil, err
	}
	defer transition.Release()

	msg := req.Msg

	server, err := s.store.GetServer(ctx, msg.Id)
	if err != nil {
		return nil, serverReadError(ctx, s.log, err)
	}
	currentServer := *server
	currentConfig, err := s.store.GetServerConfig(ctx, server.ID)
	if err != nil {
		if !errors.Is(err, storage.ErrServerConfigNotFound) {
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to get server configuration: %w", err))
		}
		currentConfig = nil
	}
	var proposedConfig *storage.ServerConfig
	if currentConfig != nil {
		cloned := *currentConfig
		proposedConfig = &cloned
	}
	var baseConfig *storage.ServerConfig

	var modpack *storage.IndexedModpack
	if msg.ModpackId != "" {
		modpack, _ = s.store.GetIndexedModpack(ctx, msg.ModpackId)
		if err := validateModpackServerSupport(modpack); err != nil {
			return nil, err
		}
	}

	// Check if container recreation is needed
	needsRecreation := false
	originalContainerID := server.ContainerID
	originalMemory := server.Memory
	originalModLoader := server.ModLoader
	destinationModLoader := originalModLoader
	if msg.ModLoader != "" {
		destinationModLoader = parseModLoaderString(msg.ModLoader)
	}
	originalMCVersion := server.MCVersion
	originalDockerImage := server.DockerImage

	// Pre-flight compatibility gate: refuse a Minecraft version change that
	// installed content declares incompatible BEFORE any mutation, so a
	// failed recreation can never leave the new version behind in the
	// database (the row is persisted before recreation is attempted). When
	// the loader changes too, scan the content the destination loader will
	// load without mutating the stored server.
	if msg.McVersion != "" && msg.McVersion != originalMCVersion {
		effectiveServer := server
		if destinationModLoader != originalModLoader {
			effective := *server
			effective.ModLoader = destinationModLoader
			effectiveServer = &effective
		}
		if err := s.refuseVersionIncompatibleContent(ctx, effectiveServer, msg.McVersion); err != nil {
			return nil, err
		}
	}

	if msg.DockerImage != "" && msg.DockerImage != originalDockerImage {
		canonical, imageErr := docker.CanonicalServerImage(msg.DockerImage)
		if imageErr != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, imageErr)
		}
		msg.DockerImage = canonical
	}
	// Restart-bound runtime values are only applied immediately to a server the
	// owning node confirms is stopped. An active instance must use the typed
	// next-restart schedule instead of silently restarting or replacing it.
	if changed := changedStopOnlyFields(server, msg); len(changed) > 0 {
		if err := s.confirmStoppedForRuntimeChange(ctx, server); err != nil {
			return nil, err
		}
	}
	// A failed recreation leaves the requested values already stored. The
	// retry has no changed field for the normal admission gate above, so
	// re-confirm the stopped window here before any write. A container that
	// started in the meantime refuses the retry.
	if recreationRetryRequired(server, msg) {
		if err := s.confirmPendingRecreationCanProceed(ctx, server); err != nil {
			return nil, err
		}
	}
	capacityLockHeld := false
	defer func() {
		if capacityLockHeld {
			s.capacityMu.Unlock()
		}
	}()

	// A contradictory clear carries two mutually exclusive intents. Refuse it
	// before any mutation (including the memory config write below), while
	// keeping the running-server admission refusal above authoritative.
	if msg.ClearDescription && msg.Description != "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("clear_description cannot be combined with a non-empty description"))
	}
	if msg.ClearAdditionalPorts && len(msg.AdditionalPorts) > 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("clear_additional_ports cannot be combined with additional_ports"))
	}

	// Update fields
	if msg.Name != "" {
		server.Name = msg.Name
	}
	if msg.ClearDescription {
		server.Description = ""
	} else if msg.Description != "" {
		server.Description = msg.Description
	}
	if msg.Port != nil && int(*msg.Port) != server.Port {
		newPort := int(*msg.Port)

		if server.ProxyHostname != "" {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("cannot change port for proxy-enabled servers"))
		}

		if newPort < 1 || newPort > 65535 {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid port %d", newPort))
		}

		existing, err := s.store.GetServerByPort(ctx, newPort)
		if err != nil {
			s.log.Error("Failed to check port: %v", err)
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to check port availability"))
		}
		if existing != nil && existing.ID != server.ID {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("port already in use"))
		}

		if s.config.Proxy.Enabled && slices.Contains(s.config.Proxy.ListenPorts, newPort) {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("port is already in use by the proxy server"))
		}

		if err := s.checkNodeHostPort(ctx, server.NodeID, newPort); err != nil {
			return nil, err
		}

		server.Port = newPort
		needsRecreation = true
	}
	if msg.MaxPlayers > 0 && int(msg.MaxPlayers) != server.MaxPlayers {
		server.MaxPlayers = int(msg.MaxPlayers)
		needsRecreation = true
	}
	var pendingConfigMemory int
	if msg.Memory > 0 && int(msg.Memory) != originalMemory {
		if int(msg.Memory) > originalMemory {
			s.capacityMu.Lock()
			capacityLockHeld = true
			if err := s.checkNodeMemoryCapacity(ctx, server.NodeID, int64(msg.Memory)-int64(originalMemory)); err != nil {
				return nil, err
			}
		}
		server.Memory = int(msg.Memory)
		needsRecreation = true
		pendingConfigMemory = int(msg.Memory)
	}
	loaderChanged := msg.ModLoader != "" && destinationModLoader != originalModLoader
	if loaderChanged {
		server.ModLoader = destinationModLoader
		server.TPSCommand = minecraft.GetTPSCommand(server.ModLoader)
		needsRecreation = true
	}
	if msg.McVersion != "" && msg.McVersion != originalMCVersion {
		server.MCVersion = msg.McVersion
		needsRecreation = true
	}
	if msg.LoaderVersion != nil || loaderChanged {
		// A pin belongs to the loader family that produced it. An explicit value
		// replaces it; otherwise a loader change clears it and an unchanged
		// loader still preserves the stored pin.
		loaderVersion, err := loaderPinForUpdate(originalModLoader, server.LoaderVersion, destinationModLoader, msg.LoaderVersion)
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
		if loaderVersion != server.LoaderVersion {
			server.LoaderVersion = loaderVersion
			// The loader build is baked into the container at creation, so a
			// change only takes effect on the next recreate.
			needsRecreation = true
		}
	}
	if msg.DockerImage != "" && msg.DockerImage != originalDockerImage {
		server.DockerImage = msg.DockerImage
		needsRecreation = true
	}
	if msg.AutoStart != nil {
		server.AutoStart = *msg.AutoStart
	}
	if msg.Detached != nil {
		server.Detached = *msg.Detached
	}
	if msg.TpsCommand != nil {
		server.TPSCommand = *msg.TpsCommand
	}
	if msg.AutoHibernate != nil {
		server.AutoHibernate = *msg.AutoHibernate
	}
	if msg.IdleTimeoutMinutes != nil {
		if int(*msg.IdleTimeoutMinutes) < 0 {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid idle timeout %d", *msg.IdleTimeoutMinutes))
		}
		server.IdleTimeoutMinutes = int(*msg.IdleTimeoutMinutes)
	}
	if msg.AutoDeepSleep != nil {
		server.AutoDeepSleep = *msg.AutoDeepSleep
	}
	if msg.DeepSleepTimeoutMinutes != nil {
		if int(*msg.DeepSleepTimeoutMinutes) < 0 {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid deep sleep timeout %d", *msg.DeepSleepTimeoutMinutes))
		}
		server.DeepSleepTimeoutMinutes = int(*msg.DeepSleepTimeoutMinutes)
	}

	var rollbackAdditional bool
	var releaseAdditionalLeases bool
	// Handle additional ports update. An empty list still means "not supplied"
	// for existing callers; clear_additional_ports is the explicit presence
	// marker that removes every port, including the last one.
	if msg.ClearAdditionalPorts || len(msg.AdditionalPorts) > 0 {
		// Validate additional ports
		var additionalPorts []*v1.AdditionalPort
		usedPorts := make(map[string]bool)

		for _, protoPort := range msg.AdditionalPorts {
			// Validate port range
			if protoPort.ContainerPort < 1 || protoPort.ContainerPort > 65535 {
				return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid container port %d", protoPort.ContainerPort))
			}
			if protoPort.HostPort < 1 || protoPort.HostPort > 65535 {
				return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid host port %d", protoPort.HostPort))
			}

			// Default protocol to TCP
			protocol := protoPort.Protocol
			if protocol == "" {
				protocol = "tcp"
			} else if protocol != "tcp" && protocol != "udp" {
				return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid protocol %s", protocol))
			}

			// Check for duplicate ports
			portKey := fmt.Sprintf("%d/%s", protoPort.HostPort, protocol)
			if usedPorts[portKey] {
				return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("duplicate host port %d/%s", protoPort.HostPort, protocol))
			}
			usedPorts[portKey] = true

			// The game port is TCP. A UDP publish of the same number is a different bind.
			if protocol == "tcp" && int(protoPort.HostPort) == server.Port {
				return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("additional port %d conflicts with main server port", protoPort.HostPort))
			}
			if s.config.Proxy.Enabled && slices.Contains(s.config.Proxy.ListenPorts, int(protoPort.HostPort)) {
				return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("port %d is already in use by the proxy server", protoPort.HostPort))
			}

			additionalPorts = append(additionalPorts, &v1.AdditionalPort{
				ContainerPort: protoPort.ContainerPort,
				HostPort:      protoPort.HostPort,
				Protocol:      protocol,
				Name:          protoPort.Name,
				ExposePublic:  protoPort.ExposePublic,
			})
		}

		// A whole-form client may send the ports it loaded unchanged. Only an
		// effective runtime change needs a host port check, lease replacement
		// and container recreation; a renamed port label is persisted without
		// touching Docker.
		runtimeChanged := additionalPortRuntimeChanged(server.AdditionalPorts, additionalPorts)
		if runtimeChanged {
			if err := s.checkAdditionalHostPorts(ctx, server.NodeID, additionalPorts); err != nil {
				return nil, err
			}
			proxied := server.ProxyHostname != ""
			if len(additionalPorts) > 0 {
				previous, listErr := s.store.ListAdditionalPortLeases(ctx, server.ID)
				if listErr != nil {
					return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to read additional port leases: %w", listErr))
				}
				if err := s.store.ReplaceAdditionalPortLeases(ctx, server.NodeID, server.ID, hostPorts(additionalPorts, proxied)); err != nil {
					if errors.Is(err, storage.ErrPortLeaseHeld) {
						return nil, connect.NewError(connect.CodeInvalidArgument, err)
					}
					return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to reserve additional ports: %w", err))
				}
				rollbackAdditional = true
				defer func(previous []storage.HostPort) {
					// Restore exactly the binds that existed before this attempt
					// when Docker reverts to the old container. The persisted row
					// may already carry the requested ports, so deriving the
					// rollback set from it would release the old container's
					// bind. If Docker already advanced to a replacement
					// identity, the new lease set describes that container.
					if rollbackAdditional && server.ContainerID == originalContainerID {
						if err := s.store.ReplaceAdditionalPortLeases(context.WithoutCancel(ctx), server.NodeID, server.ID, previous); err != nil {
							s.log.Error("Failed to restore additional port leases after recreation failure: %v", err)
						}
					}
				}(previous)
			}
			// Removing every port keeps the old lease until the replacement
			// container is authoritative. A failed recreation then cannot
			// release a bind the restored container still publishes.
			needsRecreation = true
		}
		server.AdditionalPorts = additionalPorts
		if msg.ClearAdditionalPorts {
			if runtimeChanged {
				releaseAdditionalLeases = true
			} else if len(server.AdditionalPorts) == 0 {
				// An explicit clear of an already-empty set is a no-op. The only
				// exception is a previous failed clear that left the stored row
				// empty but the old lease/container binding still in place.
				leases, listErr := s.store.ListAdditionalPortLeases(ctx, server.ID)
				if listErr != nil {
					return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to read additional port leases: %w", listErr))
				}
				if len(leases) > 0 {
					releaseAdditionalLeases = true
					needsRecreation = true
				}
			}
		}
	}

	// Handle docker overrides update
	if msg.DockerOverrides != nil {
		// A whole-form client re-sends the overrides it loaded. Compare the
		// effective message first so an unchanged copy neither revalidates nor
		// triggers recreation.
		if !dockerOverridesEqual(server.DockerOverrides, msg.DockerOverrides) {
			if err := s.checkDockerPrivilegedOverrides(ctx, msg.DockerOverrides); err != nil {
				return nil, err
			}
			if err := s.checkDockerOverridesConfinement(msg.DockerOverrides, server.DataPath); err != nil {
				return nil, err
			}
			if err := s.checkDockerOverrideLabels(msg.DockerOverrides); err != nil {
				return nil, err
			}

			server.DockerOverrides = msg.DockerOverrides
			needsRecreation = true
		}
	}

	// A failed recreation leaves the desired runtime state persisted while the
	// container still runs the old configuration, so retry the replacement.
	if recreationRetryRequired(server, msg) {
		needsRecreation = true
		// A failed non-clear replacement restored the old lease set while the
		// stored row already carries the requested ports. Re-reserve the row's
		// current ports so this retry cannot recreate with unreserved host
		// binds, and keep the actual pre-retry leases so a repeated failure
		// restores them instead of releasing the old container's bind. A
		// pending clear keeps its old lease until the replacement is
		// authoritative.
		if !rollbackAdditional && !releaseAdditionalLeases && len(server.AdditionalPorts) > 0 {
			previous, listErr := s.store.ListAdditionalPortLeases(ctx, server.ID)
			if listErr != nil {
				return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to read additional port leases: %w", listErr))
			}
			proxied := server.ProxyHostname != ""
			if err := s.store.ReplaceAdditionalPortLeases(ctx, server.NodeID, server.ID, hostPorts(server.AdditionalPorts, proxied)); err != nil {
				if errors.Is(err, storage.ErrPortLeaseHeld) {
					return nil, connect.NewError(connect.CodeInvalidArgument, err)
				}
				return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to reserve additional ports: %w", err))
			}
			rollbackAdditional = true
			defer func(previous []storage.HostPort) {
				if rollbackAdditional && server.ContainerID == originalContainerID {
					if err := s.store.ReplaceAdditionalPortLeases(context.WithoutCancel(ctx), server.NodeID, server.ID, previous); err != nil {
						s.log.Error("Failed to restore additional port leases after recreation failure: %v", err)
					}
				}
			}(previous)
		}
	}

	// Handle modpack version update
	if modpack != nil {
		serverConfig := proposedConfig
		if serverConfig == nil {
			serverConfig = s.store.CreateDefaultServerConfig(server.ID)
		}
		withoutModpack := *serverConfig
		baseConfig = &withoutModpack

		modpackURL := modpack.WebsiteURL
		// A re-attached pack replaces the previous display loader.
		loader, version := s.resolveAttachedModpack(ctx, modpack, msg.ModpackVersionId)
		server.ModpackLoader = loader

		switch modpack.Indexer {
		case "fuego", "manual":
			server.ModLoader = storage.ModLoaderAutoCurseForge
			needsRecreation = true

			if msg.ModpackVersionId != "" {
				versionedURL := fmt.Sprintf("%s/files/%s", modpackURL, msg.ModpackVersionId)
				serverConfig.CFPageURL = &versionedURL
			} else {
				serverConfig.CFPageURL = &modpackURL
			}
		case "modrinth":
			server.ModLoader = storage.ModLoaderModrinth
			needsRecreation = true

			configureModrinthModpack(serverConfig, modpack.IndexerID, version)
		}

		proposedConfig = serverConfig
	}

	if err := s.preflightReviewedModRuntimeTarget(ctx, &currentServer, currentConfig, server, proposedConfig); err != nil {
		return nil, err
	}

	// Save server updates first, together with the container they still have to
	// replace, and re-verify the reviewed-mod runtime target atomically with
	// any modpack config update inside one writer transaction.
	saved, err := s.store.CommitServerSettings(ctx, storage.ServerSettingsCommit{
		ServerID:       server.ID,
		Base:           &currentServer,
		Proposed:       server,
		BaseConfig:     baseConfig,
		ProposedConfig: proposedConfig,
		SaveConfig:     modpack != nil,
		Recreate:       needsRecreation,
	})
	if err != nil {
		s.log.Error("Failed to update server: %v", err)
		if errors.Is(err, storage.ErrStagedModVersionChange) {
			return nil, connect.NewError(connect.CodeFailedPrecondition, err)
		}
		if errors.Is(err, storage.ErrServerSettingsMoved) {
			return nil, connect.NewError(connect.CodeAborted, err)
		}
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to update server"))
	}
	// Go on with the row as it was saved. It can hold what another request
	// wrote after this one read the server, the container included.
	server, originalContainerID = saved, saved.ContainerID
	if pendingConfigMemory > 0 {
		if err := s.store.UpdateServerConfigMemory(ctx, server.ID, pendingConfigMemory); err != nil {
			s.log.Error("Failed to update server config memory: %v", err)
		}
	}
	if capacityLockHeld {
		s.capacityMu.Unlock()
		capacityLockHeld = false
	}

	peerIP := req.Peer().Addr
	var imageApplied bool
	if server.DockerImage != originalDockerImage {
		defer func() {
			s.auditServerImage(ctx, peerIP, server.ID, originalDockerImage, server.DockerImage, server.AppliedImageID, server.AppliedRepoDigest, imageApplied)
		}()
	}
	s.auditServerLifecycle(ctx, peerIP, activity.EventServerUpdate, server.ID, "")
	if docker.IsPrivilegedDockerOverride(msg.DockerOverrides) {
		s.auditPrivilegedOverrides(ctx, peerIP, server.ID, msg.DockerOverrides)
	}

	// If container needs recreation
	if needsRecreation {
		// Get server config for container creation
		serverConfig, err := s.store.GetServerConfig(ctx, server.ID)
		if err != nil {
			s.log.Error("Failed to get server config: %v", err)
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to get server configuration"))
		}

		// Recreate container
		dockerCli, err := s.getDockerClientStrict(server.NodeID)
		if err != nil {
			s.log.Error("Docker node %q unavailable for recreation: %v", server.NodeID, err)
			server.Status = storage.StatusError
			_ = s.store.UpdateServerFields(ctx, server.ID, map[string]interface{}{"status": server.Status})
			return nil, connect.NewError(connect.CodeUnavailable, fmt.Errorf("docker node %q unavailable: %w", server.NodeID, err))
		}
		s.prepareServerConfig(ctx, server, serverConfig)
		result, err := serverruntime.Recreate(ctx, s.store, dockerCli, server, serverConfig)
		if err != nil {
			s.log.Error("Failed to recreate container: %v", err)
			operationErr := fmt.Errorf("server settings are pending and were not applied: container recreation failed: %w; resolve the failure and retry the same Save to finish the replacement", err)
			return nil, connect.NewError(connect.CodeInternal, operationErr)
		} else {
			server.Status = statusAfterContainerRecreation(server.Status, result.WasRunning)
			if result.ImageID != "" {
				server.AppliedImageID = result.ImageID
				server.AppliedRepoDigest = result.RepoDigest
				imageApplied = true
			}
		}

		fields := replacementSuccessFields(server, false)
		if imageApplied {
			fields["applied_image_id"] = server.AppliedImageID
			fields["applied_repo_digest"] = server.AppliedRepoDigest
		}
		if err := s.store.UpdateServerFields(ctx, server.ID, fields); err != nil {
			s.log.Error("Failed to update server after container recreation: %v", err)
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("container was recreated but server state could not be saved: %w", err))
		}
		// The replacement container owns the new lease set now; a later
		// failure must not restore the ports of the container it replaced.
		rollbackAdditional = false
	}

	// An explicit last-port clear keeps the old lease until the replacement
	// container exists, so a failed recreation never releases a bind that the
	// restored container still publishes. Only after that authoritative cutover
	// does the empty set become the stored lease set.
	if releaseAdditionalLeases {
		proxied := server.ProxyHostname != ""
		if err := s.store.ReplaceAdditionalPortLeases(ctx, server.NodeID, server.ID, hostPorts(server.AdditionalPorts, proxied)); err != nil {
			s.log.Error("Failed to release removed additional port leases: %v", err)
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("server settings were saved and the container was recreated, but the removed additional port lease could not be released: %w", err))
		}
	}

	return connect.NewResponse(&v1.UpdateServerResponse{
		Server: s.toProtoServer(ctx, server),
	}), nil
}

// StageServerRuntimeUpdate records a typed Server runtime patch in the server's
// one open update batch. It never writes the live Server row, ServerConfig or
// Docker; publication waits for the next restart. The RPC is mapped to
// servers/update, so a config-only grant cannot expose or alter runtime intent.
func (s *ServerService) StageServerRuntimeUpdate(ctx context.Context, req *connect.Request[v1.StageServerRuntimeUpdateRequest]) (*connect.Response[v1.StageServerRuntimeUpdateResponse], error) {
	transition, err := beginServerLifecycleTransition(req.Msg.GetServerId())
	if err != nil {
		return nil, err
	}
	defer transition.Release()

	server, err := s.store.GetServer(ctx, req.Msg.GetServerId())
	if err != nil {
		return nil, serverReadError(ctx, s.log, err)
	}
	window, applyAt, idleMinutes, err := runtimeStageWindow(req.Msg)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	patch, err := s.runtimePatchFromProto(ctx, server, req.Msg.GetPatch())
	if err != nil {
		return nil, err
	}
	if err := s.confirmScheduledMemoryCapacity(ctx, server, patch); err != nil {
		return nil, err
	}
	_, receipt, err := s.store.StageServerRuntimeUpdateExpectingRevisionReceipt(ctx, server.ID, patch, window, applyAt, idleMinutes, req.Msg.GetExpectedBatchId(), req.Msg.GetExpectedBatchRevision())
	if err != nil {
		return nil, connect.NewError(runtimeStageErrorCode(err), err)
	}
	response, staged, err := s.stageRuntimeBatchResponse(ctx, server.ID, receipt)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&v1.StageServerRuntimeUpdateResponse{
		Staged: staged,
		Batch:  response,
	}), nil
}

// stageRuntimeBatchResponse projects the receipt captured by the staging
// transaction. It reads the exact committed batch by id, never the server's
// current open batch: another writer may have discarded or replaced that batch
// between the commit and this response. An empty receipt is the durable no-op
// outcome of a final full revert.
func (s *ServerService) stageRuntimeBatchResponse(ctx context.Context, serverID string, receipt storage.UpdateBatchReceipt) (*v1.GetUpdateBatchResponse, bool, error) {
	if receipt.BatchID == "" {
		// Staging the value back to its live base removes the last item and
		// closes the now-empty batch, matching item discard. Nothing remains
		// staged, so report that instead of treating the missing batch as an
		// internal error.
		return &v1.GetUpdateBatchResponse{}, false, nil
	}
	batch, err := s.store.GetUpdateBatch(ctx, receipt.BatchID)
	if err != nil {
		return nil, false, connect.NewError(connect.CodeInternal, err)
	}
	if batch.ServerID != serverID {
		return nil, false, connect.NewError(connect.CodeInternal, errors.New("staged runtime batch belongs to another server"))
	}
	response, err := batchResponse(ctx, s.store, batch)
	if err != nil {
		return nil, false, err
	}
	// Report the identity this mutation committed, even if a later writer moved
	// the revision. A stale acknowledgement must be refused by the next stage.
	response.BatchId = receipt.BatchID
	response.Revision = receipt.Revision
	if batch.Status != storage.UpdateBatchOpen {
		// A concurrent discard or publish closed the batch after our commit.
		// Keep its receipt identity so the caller fails closed on the next
		// stage instead of adopting a replacement batch.
		response.Open = false
	}
	return response, true, nil
}

// confirmScheduledMemoryCapacity admits a memory stage only when the owning
// node can still take the requested allocation. It mirrors the normal
// UpdateServer memory admission: an increase is checked against the node's
// allocated total plus the delta; a decrease or unchanged value is not blocked.
// An unreadable node or Docker host refuses visibly instead of staging a value
// the next restart cannot safely publish.
func (s *ServerService) confirmScheduledMemoryCapacity(ctx context.Context, server *storage.Server, patch map[string]any) error {
	raw, ok := patch[storage.RuntimeFieldMemory]
	if !ok {
		return nil
	}
	requested, ok := raw.(int)
	if !ok || requested <= 0 {
		return connect.NewError(connect.CodeInvalidArgument, errors.New("memory must be a positive number of megabytes"))
	}
	if requested <= server.Memory {
		return nil
	}
	return s.checkNodeMemoryCapacity(ctx, server.NodeID, int64(requested)-int64(server.Memory))
}

func runtimeStageWindow(msg *v1.StageServerRuntimeUpdateRequest) (storage.UpdateWindow, *time.Time, int, error) {
	switch msg.GetWindow() {
	case v1.ConfigApplyWindow_CONFIG_APPLY_WINDOW_UNSPECIFIED, v1.ConfigApplyWindow_CONFIG_APPLY_WINDOW_NEXT_RESTART:
		if msg.GetApplyAtUnix() != 0 || msg.GetIdleMinutes() != 0 {
			return "", nil, 0, errors.New("next-restart runtime changes do not take an apply time or idle minutes")
		}
		return storage.UpdateWindowNextRestart, nil, 0, nil
	case v1.ConfigApplyWindow_CONFIG_APPLY_WINDOW_AT_TIME:
		return "", nil, 0, fmt.Errorf("%w: timed runtime changes are not supported", storage.ErrRuntimeWindowUnsupported)
	case v1.ConfigApplyWindow_CONFIG_APPLY_WINDOW_IDLE:
		return "", nil, 0, fmt.Errorf("%w: idle runtime changes are not supported", storage.ErrRuntimeWindowUnsupported)
	default:
		return "", nil, 0, errors.New("unknown update window")
	}
}

// runtimePatchFromProto converts the optional proto fields into the typed
// runtime map and validates the destination loader/version/image combination.
func (s *ServerService) runtimePatchFromProto(ctx context.Context, server *storage.Server, patch *v1.ServerRuntimePatch) (map[string]any, error) {
	if patch == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("runtime patch is required"))
	}
	out := map[string]any{}
	destination := *server
	if patch.Name != nil {
		name := strings.TrimSpace(patch.GetName())
		if name == "" {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("server name is required"))
		}
		out[storage.RuntimeFieldName] = name
	}
	if patch.McVersion != nil {
		version := strings.TrimSpace(patch.GetMcVersion())
		if version == "" {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("minecraft version is required"))
		}
		out[storage.RuntimeFieldMCVersion] = version
		destination.MCVersion = version
	}
	if patch.ModLoader != nil {
		loader := strings.TrimSpace(patch.GetModLoader())
		if loader == "" {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("mod loader is required"))
		}
		destination.ModLoader = parseModLoaderString(loader)
		out[storage.RuntimeFieldModLoader] = string(destination.ModLoader)
	}
	if patch.LoaderVersion != nil {
		// A staged patch can sit on an open batch that already changes the
		// loader, so the live loader is not the destination to validate
		// against. Record the supplied pin and let the staging transaction
		// resolve the batch's effective loader. An omitted pin is likewise
		// resolved there: it clears only when the effective family changes and
		// otherwise preserves the pin the reviewed batch already carries.
		out[storage.RuntimeFieldLoaderVersion] = strings.TrimSpace(patch.GetLoaderVersion())
	}
	if patch.DockerImage != nil {
		image := strings.TrimSpace(patch.GetDockerImage())
		if image == "" {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("docker image is required"))
		}
		canonical, err := docker.CanonicalServerImage(image)
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
		out[storage.RuntimeFieldDockerImage] = canonical
		destination.DockerImage = canonical
	}
	if patch.Memory != nil {
		memory := int(patch.GetMemory())
		if memory <= 0 {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("memory must be a positive number of megabytes"))
		}
		out[storage.RuntimeFieldMemory] = memory
	}
	if len(out) == 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("no runtime changes supplied"))
	}
	if destination.MCVersion != server.MCVersion {
		if err := s.refuseVersionIncompatibleContent(ctx, &destination, destination.MCVersion); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func runtimeStageErrorCode(err error) connect.Code {
	switch {
	case errors.Is(err, storage.ErrRuntimeWindowUnsupported),
		errors.Is(err, storage.ErrUpdateBatchConflict),
		errors.Is(err, storage.ErrNoOpenUpdateBatch),
		errors.Is(err, storage.ErrStagedModVersionChange):
		return connect.CodeFailedPrecondition
	case errors.Is(err, storage.ErrServerNotFound):
		return connect.CodeNotFound
	case errors.Is(err, storage.ErrInvalidRuntimePatch):
		return connect.CodeInvalidArgument
	default:
		// An unclassified storage error is unexpected, not a caller mistake.
		return connect.CodeInternal
	}
}

// DeleteServer deletes a server
func (s *ServerService) DeleteServer(ctx context.Context, req *connect.Request[v1.DeleteServerRequest]) (*connect.Response[v1.DeleteServerResponse], error) {
	requestID, reqErr := lifecycleRequestID(req.Msg.GetRequestId())
	if reqErr != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, reqErr)
	}
	transition, err := beginServerLifecycleTransition(req.Msg.Id)
	if err != nil {
		return nil, err
	}
	defer transition.Release()

	server, err := s.store.GetServer(ctx, req.Msg.Id)
	if err != nil {
		// Only a row that is gone can be a deletion that already finished. A
		// read that failed says nothing about the row, so it settles nothing.
		if !isRecordNotFound(err) {
			return nil, serverReadError(ctx, s.log, err)
		}
		if settled, serr := s.settleFinishedDisposition(ctx, req.Msg.Id); serr != nil {
			return nil, connect.NewError(connect.CodeInternal, serr)
		} else if settled {
			return connect.NewResponse(&v1.DeleteServerResponse{}), nil
		}
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("server not found"))
	}

	detach := req.Msg.GetDetach()
	keepData := detach || req.Msg.GetKeepData()
	mode := storage.DispositionDelete
	if detach {
		mode = storage.DispositionDetach
	} else if keepData {
		mode = storage.DispositionKeepData
	}
	peerIP := req.Peer().Addr

	// One journal row covers every destructive step of a delete: modules, the
	// container, the proxy route, the world, the panel row, and the server's
	// pre-update snapshots. An active backup, restore, or migration lock
	// refuses the delete before any of those are touched. A server whose
	// container is already gone still takes the lock, so its world cannot be
	// removed while another job owns it.
	if err := s.runJournaledMutation(ctx, server, "delete", requestID, func() error {
		// Startup resumes these records, so only the admitted operation can
		// create or update one. Persist its choice before touching any resource.
		disposition, err := s.store.BeginServerDisposition(ctx, &storage.ServerDisposition{
			ServerID: server.ID, Name: server.Name, NodeID: server.NodeID,
			ContainerID: server.ContainerID, DataPath: server.DataPath, Port: server.Port,
			Mode: mode,
		})
		if err != nil {
			return connect.NewError(connect.CodeInternal, fmt.Errorf("failed to record deletion disposition: %w", err))
		}
		// Once the world outcome is recorded, a retry can make the row keep
		// more and never less. The row delete, the port lease, the snapshots
		// and the audit entry follow the recorded mode, not this request's.
		detach = disposition.Mode == storage.DispositionDetach
		keepData = detach || disposition.Mode == storage.DispositionKeepData
		// A restart can observe that the world disposition was already recorded
		// and only the panel row remains. Do not delete the world again.
		if disposition.Phase != storage.DispositionDataSettled {
			var dockerCli *docker.Client
			if server.ContainerID != "" && !detach {
				var cliErr error
				dockerCli, cliErr = s.getDockerClientStrict(server.NodeID)
				if cliErr != nil {
					return connect.NewError(connect.CodeUnavailable, fmt.Errorf("docker node %q unavailable during deletion: %w", server.NodeID, cliErr))
				}
			}

			// Child policy: a full delete stops and removes sidecar containers
			// before the parent row. keep_data drops module records but leaves
			// containers and volumes so sidecar data is not purged with
			// RemoveVolumes. Detach leaves those containers running with the
			// server container. A module cleanup or lookup failure must keep
			// the parent row so remaining resources stay addressable.
			if s.moduleManager != nil && !detach {
				modules, listErr := s.store.ListServerModules(ctx, server.ID)
				if listErr != nil {
					return fmt.Errorf("failed to list server modules before deletion: %w", listErr)
				}
				for _, mod := range modules {
					var childErr error
					if keepData {
						childErr = s.moduleManager.ForgetModule(ctx, mod.ID)
					} else {
						childErr = s.moduleManager.DeleteModule(ctx, mod.ID)
					}
					if childErr != nil {
						s.log.Error("Failed to settle module %s during deletion: %v", mod.ID, childErr)
						return fmt.Errorf("failed to settle module %s: %w", mod.ID, childErr)
					}
				}
			}

			// Stop and remove the server container before deleting its database row
			// or data directory. A failed removal must not orphan a live container.
			if server.ContainerID != "" && !detach {
				if _, stopErr := dockerCli.StopContainer(ctx, server.ContainerID); stopErr != nil {
					s.log.Warn("Failed to stop container %s during deletion; removal will still be attempted: %v", server.ContainerID, stopErr)
				}
				if rmErr := dockerCli.RemoveContainer(ctx, server.ContainerID); rmErr != nil && !errdefs.IsNotFound(rmErr) {
					return fmt.Errorf("failed to remove server container %s: %w", server.ContainerID, rmErr)
				}
			}

			// Remove proxy route or direct knock listener only after Docker resources
			// are gone. If earlier cleanup failed, the live server remains reachable
			// while the caller retries. Detach keeps the published port and does not
			// tear down the route in this call. A later panel start rebuilds routes
			// from remaining rows, so the proxy name is not kept after a restart.
			if s.proxy != nil && !detach {
				if server.ProxyHostname != "" {
					if routeErr := s.proxy.RemoveServerRoute(server.ID); routeErr != nil {
						return fmt.Errorf("failed to remove server proxy route: %w", routeErr)
					}
				} else {
					s.proxy.StopDirectKnock(server.ID)
				}
			}

			// Remove the data directory before the row. A failure leaves the server
			// addressable so the same delete can be retried. keep_data and detach
			// leave the world directory in place and still remove the panel record.
			if !keepData {
				// A world that is not there to remove, for example on a volume
				// that is not mounted, is not recorded as removed.
				present, _ := s.serverWorldPresent(ctx, server)
				disposition.WorldRemoved = present
				if rmErr := s.removeServerData(ctx, server); rmErr != nil {
					s.log.Error("Failed to delete server data: %v", rmErr)
					code := connect.CodeInternal
					if nodestorage.IsUnavailable(rmErr) {
						code = connect.CodeUnavailable
					}
					return connect.NewError(code, fmt.Errorf("failed to delete server data: %w", rmErr))
				}
			}
			if phaseErr := s.store.RecordServerDispositionData(ctx, disposition.ID, disposition.WorldRemoved); phaseErr != nil {
				return fmt.Errorf("failed to record data disposition: %w", phaseErr)
			}
		}

		// Delete from database. Detach keeps the port lease so a new server cannot
		// publish the port the left-behind container still binds.
		deleteRecord := s.store.DeleteServer
		if detach {
			deleteRecord = s.store.DeleteServerKeepPorts
		}
		if delErr := deleteRecord(ctx, req.Msg.Id); delErr != nil {
			s.log.Error("Failed to delete server: %v", delErr)
			return fmt.Errorf("failed to delete server")
		}
		// The snapshots go only after the row, and only when the row records
		// that a full delete removed the world and nothing is at the world's
		// path now. A server that was started again since the removal has a
		// world there again. With a backup directory a server that survives a
		// failed delete keeps its snapshots. With none the archives are inside
		// the world directory and went with it, before the row. A retry finds
		// no row and only settles, so the cleanup has its own short deadline
		// and a cancelled request does not stop it.
		if !keepData && disposition.WorldRemoved {
			cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), detachedWriteBudget)
			present, statErr := s.serverWorldPresent(cleanupCtx, server)
			switch {
			case statErr != nil:
				s.log.Error("Keeping the snapshots of deleted server %s: its world path could not be checked: %v", server.ID, statErr)
			case present:
				s.log.Warn("Keeping the snapshots of deleted server %s: something is at its world path again: %s", server.ID, server.DataPath)
			default:
				s.removeServerSnapshots(cleanupCtx, server.ID)
			}
			cancel()
		}
		return s.store.SetServerDispositionPhase(ctx, disposition.ID, storage.DispositionSettled)
	}); err != nil {
		if errors.Is(err, storage.ErrActiveOperation) || errors.Is(err, operation.ErrInProgress) {
			return nil, connect.NewError(connect.CodeAborted, fmt.Errorf("delete refused while another operation owns the server: %w", err))
		}
		var connErr *connect.Error
		if errors.As(err, &connErr) {
			return nil, connErr
		}
		return nil, connect.NewError(connect.CodeInternal, err)
	}

	s.auditServerDelete(ctx, peerIP, server, keepData, detach, requestID)

	return connect.NewResponse(&v1.DeleteServerResponse{}), nil
}

// createContainerError maps a refused runtime profile to a precondition the
// caller can act on. Every other create failure keeps the generic message so
// daemon internals are not returned to the user.
func createContainerError(err error) *connect.Error {
	if errors.Is(err, docker.ErrRuntimeIncompatible) {
		return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("this server cannot start with the requested image and runtime settings: %w", err))
	}
	if errors.Is(err, docker.ErrDockerMandatoryProtection) {
		return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("this server has a stored Docker override that would disable a mandatory protection: %w", err))
	}
	return connect.NewError(connect.CodeInternal, fmt.Errorf("failed to create server container"))
}

// ResumeUnsettledDispositions finishes deletions that were recorded and then
// interrupted. A pending row continues the original delete, keep_data, or
// detach choice. A row that already recorded the world disposition does not
// delete the world a second time. It removes the panel record and then, if
// it records that a full delete removed the world and nothing is at the
// world's path, the server's pre-update snapshots. If the panel record is
// already gone it only settles, and removes no files.
func (s *ServerService) ResumeUnsettledDispositions(ctx context.Context) (int, error) {
	rows, err := s.store.ListUnsettledDispositions(ctx)
	if err != nil {
		return 0, err
	}
	finished := 0
	for _, row := range rows {
		req := connect.NewRequest(&v1.DeleteServerRequest{
			Id:       row.ServerID,
			KeepData: row.Mode == storage.DispositionKeepData || row.Mode == storage.DispositionDetach,
			Detach:   row.Mode == storage.DispositionDetach,
		})
		if _, err := s.DeleteServer(ctx, req); err != nil {
			if s.log != nil {
				s.log.Error("Failed to resume deletion for server %s: %v", row.ServerID, err)
			}
			continue
		}
		finished++
	}
	return finished, nil
}

// settleFinishedDisposition completes a delete whose panel row is already
// gone and whose world disposition was recorded. It does not delete files.
func (s *ServerService) settleFinishedDisposition(ctx context.Context, serverID string) (bool, error) {
	disp, err := s.store.LatestServerDisposition(ctx, serverID)
	if err != nil || disp == nil {
		return false, err
	}
	if disp.Phase == storage.DispositionSettled {
		return true, nil
	}
	if disp.Phase != storage.DispositionDataSettled {
		return false, nil
	}
	if err := s.store.SetServerDispositionPhase(ctx, disp.ID, storage.DispositionSettled); err != nil {
		return false, err
	}
	return true, nil
}

// removeServerData deletes the server directory on the owning node's storage.
// A remote node without shared storage is refused so a controller-local path
// is not removed in its place.
func (s *ServerService) removeServerData(ctx context.Context, server *storage.Server) error {
	mapped, info, err := s.mappedServerData(ctx, server)
	if err != nil {
		return err
	}
	if unsafeDataRemoval(mapped) {
		return fmt.Errorf("refusing to delete unsafe server data path %q", mapped)
	}
	if !info.IsLocal {
		root := info.ControllerStorageRoot
		if root == "" {
			root = info.StorageRoot
		}
		if root != "" && filepath.Clean(mapped) == filepath.Clean(root) {
			return fmt.Errorf("refusing to delete storage root %q", mapped)
		}
	}
	if s.removeData != nil {
		return s.removeData(mapped)
	}
	return os.RemoveAll(mapped)
}

// mappedServerData maps the server directory to where the controller reaches
// it on the owning node's storage.
func (s *ServerService) mappedServerData(ctx context.Context, server *storage.Server) (string, nodestorage.NodeInfo, error) {
	if server == nil || strings.TrimSpace(server.DataPath) == "" {
		return "", nodestorage.NodeInfo{}, errors.New("server data path is empty")
	}
	info, err := storageNodeInfo(ctx, s.store, server.NodeID)
	if err != nil {
		return "", info, err
	}
	mapped, err := nodestorage.MapDataPath(info, server.DataPath)
	return mapped, info, err
}

// serverWorldPresent reports whether anything is at the server's world path.
// An error means the path could not be mapped or read. A path whose volume is
// not mounted reads as not present.
func (s *ServerService) serverWorldPresent(ctx context.Context, server *storage.Server) (bool, error) {
	mapped, _, err := s.mappedServerData(ctx, server)
	if err != nil {
		return false, err
	}
	if _, err = os.Lstat(mapped); errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// removeServerSnapshots deletes the pre-update snapshot archives of a server
// whose panel row is gone, with their checksum files and records. The daily
// retention pass visits only servers that still have a row. The row is gone
// by now, so a failure is logged and does not fail the delete. A snapshot
// whose files could not both be removed keeps its record.
func (s *ServerService) removeServerSnapshots(ctx context.Context, serverID string) {
	snaps, err := s.store.ListSnapshots(ctx, serverID)
	if err != nil {
		s.log.Error("Failed to list the snapshots of deleted server %s; their archives stay on disk: %v", serverID, err)
		return
	}
	for _, snap := range snaps {
		if rmErr := snapshot.RemoveFiles(snap.FilePath); rmErr != nil {
			s.log.Error("Failed to remove the files of snapshot %s of deleted server %s; its record is kept: %v", snap.ID, serverID, rmErr)
			continue
		}
		if err := s.store.DeleteSnapshot(ctx, snap.ID); err != nil {
			s.log.Error("Failed to remove the record of snapshot %s of deleted server %s: %v", snap.ID, serverID, err)
		}
	}
}

func unsafeDataRemoval(path string) bool {
	cleaned := filepath.Clean(strings.TrimSpace(path))
	if cleaned == "" || cleaned == "." || cleaned == string(filepath.Separator) {
		return true
	}
	rest := strings.TrimPrefix(cleaned, filepath.VolumeName(cleaned))
	rest = strings.Trim(rest, string(filepath.Separator))
	return rest == ""
}

// errLifecycleRequestCompleted refuses a replay whose journaled callback was
// suppressed: the runtime mutation already ran for this request ID and no
// staged row may be published under it.
var errLifecycleRequestCompleted = errors.New("this lifecycle request ID was already completed; retry the staged change with a new request ID")

// refuseCompletedLifecycleRequest refuses a replay of a request whose journaled
// step already completed. The journal key carries the step kind, so checking
// only the kind the current state would select would let a replay of the same
// request ID select another kind (unpause, create, recreate or in-place
// restart) and mutate the runtime. This gate spans every kind and runs before
// the first live write or dispatch.
func (s *ServerService) refuseCompletedLifecycleRequest(ctx context.Context, serverID, requestID string) error {
	completed, err := s.store.HasCompletedServerOperationForRequest(ctx, serverID, requestID)
	if err != nil {
		return connect.NewError(connect.CodeInternal, fmt.Errorf("failed to check the lifecycle request journal: %w", err))
	}
	if completed {
		return connect.NewError(connect.CodeInternal, errLifecycleRequestCompleted)
	}
	return nil
}

// A completed request ID may suppress the mutation callback. It cannot
// acknowledge fresh staged changes that were published by this attempt. The
// dispatch intent is written inside the journaled callback so a suppressed
// request cannot leave a durable dispatch for bytes that were never sent to a
// runtime.
func (s *ServerService) runPublicationMutation(ctx context.Context, publication *staging.RestartPublication, server *storage.Server, kind, requestID string, mutate func() error) error {
	ran := false
	err := s.runJournaledMutation(ctx, server, kind, requestID, func() error {
		if dispatchErr := publication.BeginDispatch(ctx); dispatchErr != nil {
			return fmt.Errorf("failed to record staged publication dispatch: %w", dispatchErr)
		}
		ran = true
		return mutate()
	})
	if err == nil && !ran && publication.HasChanges() {
		return errLifecycleRequestCompleted
	}
	return err
}

// startRecreateSettleWindow bounds how long a failed start waits for a
// mid-termination container to settle before recreation takes over.
const startRecreateSettleWindow = 30 * time.Second

// startStopWaitPoll is the DB/docker polling cadence while a start waits
// behind an in-flight stop.
const startStopWaitPoll = 500 * time.Millisecond

// waitForInFlightStop waits out a stop that still owns the server before a
// start proceeds. It returns nil when the server is not stopping, when the
// stop demonstrably finished (status left STOPPING, or the container is
// observed no longer holding a live JVM), or when the caller's context ends;
// it returns an aborted error with the waited duration when the budget runs
// out, so the UI shows a clear refusal instead of appearing to hang.
func (s *ServerService) waitForInFlightStop(ctx context.Context, server *storage.Server) error {
	if server.Status != storage.StatusStopping {
		return nil
	}
	budget := s.stopWaitBudget(ctx, server)
	s.log.Info("start waiting for in-flight stop to finish (server %s, waiting up to %s)", server.ID, budget.Round(time.Second))
	err := awaitInFlightStop(ctx, server.ID, budget, startStopWaitPoll,
		func() bool { return docker.ServerTransitionInFlight(server.ID) },
		func(wctx context.Context) { _ = docker.WaitForServerTransition(wctx, server.ID) },
		func() bool { return s.stopSettled(ctx, server) })
	if err != nil {
		return err
	}
	s.log.Info("in-flight stop finished; proceeding with start (server %s)", server.ID)
	return nil
}

// awaitInFlightStop is the polling loop behind waitForInFlightStop. The
// inputs are injected so tests can drive the loop without real Docker or a
// long budget.
func awaitInFlightStop(ctx context.Context, serverID string, budget, pollInterval time.Duration,
	transitionInFlight func() bool, waitForTransition func(context.Context), settled func() bool) error {
	deadline := time.Now().Add(budget)
	for {
		if transitionInFlight() {
			// The stop still owns the lifecycle transition: block on its
			// release instead of spinning.
			wctx, cancel := context.WithDeadline(ctx, deadline)
			waitForTransition(wctx)
			cancel()
		}
		if settled() {
			return nil
		}
		if time.Now().After(deadline) {
			return connect.NewError(connect.CodeAborted, fmt.Errorf("server is still stopping; the previous stop has not finished (waited %s)", budget.Round(time.Second)))
		}
		select {
		case <-ctx.Done():
			// The caller went away; the follow-up start attempt will fail
			// naturally on the dead context.
			return nil
		case <-time.After(pollInterval):
		}
	}
}

// stopSettled reports whether the recorded stop has demonstrably finished:
// the server row left STOPPING, or the container is observed no longer
// holding a live JVM (a container mid-save still reports running).
func (s *ServerService) stopSettled(ctx context.Context, server *storage.Server) bool {
	if fresh, err := s.store.GetServer(ctx, server.ID); err == nil && fresh.Status != storage.StatusStopping {
		return true
	}
	if server.ContainerID == "" {
		return false
	}
	dockerCli, err := s.getDockerClientStrict(server.NodeID)
	if err != nil || dockerCli == nil {
		return false
	}
	obsCtx, cancel := context.WithTimeout(ctx, statusRefreshTimeout)
	defer cancel()
	status, err := dockerCli.GetContainerStatus(obsCtx, server.ContainerID)
	if err != nil {
		// An absent container is a finished stop; anything else is unknown.
		return errdefs.IsNotFound(err)
	}
	return status != storage.StatusRunning && status != storage.StatusStarting && status != storage.StatusUnhealthy
}

// stopWaitBudget bounds how long a start waits behind an in-flight stop: the
// stop's own save window (whichever path started it) plus margin for the
// journal finalize and status persist that trail the Docker stop.
func (s *ServerService) stopWaitBudget(ctx context.Context, server *storage.Server) time.Duration {
	window := docker.DefaultStopWindow
	if cfg, err := s.store.GetServerConfig(ctx, server.ID); err == nil {
		if w := docker.StopWindow(cfg); w > window {
			window = w
		}
	}
	return window + 45*time.Second
}

// interactiveStopWindow resolves the save window for a user-initiated stop or
// restart: the server's explicit StopDuration override when one is
// configured, otherwise the short interactive default.
func (s *ServerService) interactiveStopWindow(ctx context.Context, server *storage.Server) time.Duration {
	if cfg, err := s.store.GetServerConfig(ctx, server.ID); err == nil {
		return docker.InteractiveStopWindow(cfg)
	}
	return docker.DefaultInteractiveStopWindow
}

// awaitTerminatingContainer polls a container that failed to start until it
// has finished terminating: gone, exited, dead, or otherwise stopped. It
// reports whether the container settled before the window closed. A start
// that failed while the container is paused, or that cannot be observed,
// returns immediately so recreation proceeds without a pointless stall.
func awaitTerminatingContainer(ctx context.Context, dockerCli *docker.Client, containerID string, maxWait time.Duration) bool {
	if dockerCli == nil || containerID == "" {
		return false
	}
	deadline := time.Now().Add(maxWait)
	for {
		obsCtx, cancel := context.WithTimeout(ctx, statusRefreshTimeout)
		status, err := dockerCli.GetContainerStatus(obsCtx, containerID)
		cancel()
		switch {
		case err != nil:
			if errdefs.IsNotFound(err) {
				return true // already gone
			}
			return false // unobservable: do not stall recreation
		case status == storage.StatusStopped:
			return true // exited, dead, removing, or a stopped replacement
		case status == storage.StatusPaused:
			return false // frozen, not terminating: recreation must unpause
		}
		if time.Now().After(deadline) {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(startStopWaitPoll):
		}
	}
}

// StartServer starts a server
func (s *ServerService) StartServer(ctx context.Context, req *connect.Request[v1.StartServerRequest]) (out *connect.Response[v1.StartServerResponse], retErr error) {
	requestID, reqErr := lifecycleRequestID(req.Msg.GetRequestId())
	if reqErr != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, reqErr)
	}
	// A stop holds the lifecycle transition and journal for its whole save
	// window. Instead of failing fast with "server transition already in
	// progress" (which the UI reads as a hang), wait for the in-flight stop
	// to finish before claiming the transition.
	if peek, peekErr := s.store.GetServer(ctx, req.Msg.Id); peekErr == nil {
		if waitErr := s.waitForInFlightStop(ctx, peek); waitErr != nil {
			return nil, waitErr
		}
	}
	transition, err := beginServerLifecycleTransition(req.Msg.Id)
	if err != nil {
		return nil, err
	}
	defer transition.Release()

	server, err := s.store.GetServer(ctx, req.Msg.Id)
	if err != nil {
		return nil, serverReadError(ctx, s.log, err)
	}
	if err := s.refuseActiveOperation(ctx, server.ID); err != nil {
		return nil, err
	}
	if err := s.refuseCompletedLifecycleRequest(ctx, server.ID, requestID); err != nil {
		return nil, err
	}

	dockerCli, err := s.getDockerClientStrict(server.NodeID)
	if err != nil {
		server.Status = storage.StatusError
		_ = s.store.UpdateServerFields(ctx, server.ID, map[string]interface{}{"status": server.Status})
		return nil, connect.NewError(connect.CodeUnavailable, fmt.Errorf("docker node %q is unavailable: %w", server.NodeID, err))
	}
	release, err := s.acquireNodeAdmission(ctx, server)
	if err != nil {
		return nil, err
	}
	defer release()
	if err := s.checkServerStartCapacity(ctx, server); err != nil {
		return nil, err
	}

	// Apply staged configs on restart/start (STAGED-CONFIG). Content waiting
	// for a clock time or an idle window stays staged. Re-authorize every
	// staged container recreate before the commit writes live files or module
	// rows, or any container lookup runs: the commit path can only undo after
	// mutating.
	if err := staging.PreflightStagedModules(ctx, s.store, server, s.checkStagedModuleConfinement, s.storageResolver); err != nil {
		s.log.Error("Refused staged content on start for server %s: %v", server.ID, err)
		return nil, stagedContentError(err)
	}

	// If container doesn't exist (e.g. ContainerID lost/never persisted), try to recover an
	// existing-but-untracked container before creating a duplicate (MINE-103).
	if server.ContainerID == "" {
		if resolved, resolveErr := dockerCli.ResolveContainer(ctx, server.ID); resolveErr == nil && resolved != nil {
			s.log.Info("Recovered untracked container %s for server %s via label/name resolution", resolved.ID, server.ID)
			server.ContainerID = resolved.ID
			// The resolved identity is the only column this recovery owns. A
			// whole-row save would roll back a routing claim made while the
			// lookup was in flight (OSS-508).
			if err := s.store.UpdateServerFields(ctx, server.ID, map[string]interface{}{
				"container_id": server.ContainerID,
			}); err != nil {
				s.log.Error("Failed to update server with resolved container ID: %v", err)
				return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to update server"))
			}
		}
	}

	// The preflight above already ran the read-only module check on this batch,
	// so the commit passes no second one.
	commit, fileErr := staging.CommitNextRestartFiles(ctx, s.store, server, s.recreateStagedModule, nil, s.storageResolver)
	if fileErr != nil {
		s.log.Error("Failed to apply staged content on start for server %s: %v", server.ID, fileErr)
		return nil, stagedContentError(fileErr)
	}
	// Applied content whose publication an earlier lifecycle already accepted
	// owes cleanup only. It must not trigger a new recreation; the normal start
	// below still starts the existing container when the user asked for one.
	contentReady := commit.NeedsRuntimePublication()
	runtimeRecreate := commit.RuntimeRecreate()
	publication := staging.RestartPublication{
		Commit: commit,
	}
	defer func() {
		if retErr == nil && out != nil && publication.RuntimeAccepted {
			if _, err := s.store.ConsumeAppliedRuntimeEngineChanges(ctx, server.ID); err != nil {
				out = nil
				retErr = connect.NewError(connect.CodeInternal, fmt.Errorf("server lifecycle completed but the applied runtime marker could not be consumed: %w", err))
			}
		}
		if finishErr := publication.Resolve(ctx, s.store, retErr); finishErr != nil {
			out = nil
			retErr = connect.NewError(connect.CodeInternal, errors.Join(retErr, finishErr))
		}
	}()
	// A staged memory value is now on the live row. Revalidate the node's
	// capacity against that requested allocation before any container mutation;
	// a refusal compensates the committed runtime/content via publication.Resolve.
	if !commit.NeedsIdentityVerification() {
		if err := s.checkServerStartCapacity(ctx, server); err != nil {
			return nil, err
		}
	}
	appliedStaged, err := commit.ApplyConfigs(ctx, s.store)
	publication.Configs = appliedStaged
	if err != nil {
		s.log.Error("Failed to apply staged config changes on start for server %s: %v", server.ID, err)
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to apply staged config changes: %w", err))
	}
	appliedNow := commit.AppliedConfigsThisAttempt()
	if n := len(appliedStaged); n > 0 {
		s.log.Info("Applied %d staged config change(s) on start for server %s", n, server.ID)
	}
	pendingRecreate, err := scheduler.HasPendingRestartStagedConfigRecreate(ctx, s.store, server.ID, server.LastStarted)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to check staged config recovery: %w", err))
	}
	pendingRuntime, err := s.store.HasAppliedRuntimeEngineChange(ctx, server.ID)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to check applied runtime recovery: %w", err))
	}
	needsStagedRecreate := appliedNow > 0 || pendingRecreate || pendingRuntime || contentReady || runtimeRecreate
	if commit.NeedsIdentityVerification() {
		// A dispatch intent is durable but unverified. Repair the tracked
		// identity if needed, then accept only the exact replacement identity
		// captured at creation. Any other canonical container is drift.
		if _, reconcileErr := serverruntime.ReconcileContainerIdentity(ctx, s.store, dockerCli, server); reconcileErr != nil {
			return nil, connect.NewError(connect.CodeInternal, errors.Join(commit.Retain(ctx), fmt.Errorf("failed to reconcile server container identity: %w", reconcileErr)))
		}
		verified, verifyErr := commit.VerifyExpectedReplacement(ctx, server.ContainerID)
		if verifyErr != nil {
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to verify the recorded container replacement: %w", verifyErr))
		}
		if !verified {
			return nil, connect.NewError(connect.CodeInternal, errors.Join(commit.Retain(ctx),
				fmt.Errorf("canonical container %q is not the recorded replacement %q; refusing to acknowledge the publication", server.ContainerID, commit.ExpectedReplacementID())))
		}
		// The runtime is verified; this attempt owes cleanup, not another
		// replacement. The operator's explicit start continues below.
		publication.RuntimeAccepted = true
		needsStagedRecreate = false
	} else if phase := commit.PublicationPhase(); phase == storage.PublicationVerified || phase == storage.PublicationCleaned {
		// An earlier attempt already verified this publication; finish
		// consuming markers and closing the batch without recreating again.
		publication.RuntimeAccepted = true
		needsStagedRecreate = false
	}
	stagedContainerStarted := false

	// If server was in deep sleep, release direct knock listener before starting
	if server.Status == storage.StatusDeepSleep && s.proxy != nil {
		s.proxy.StopDirectKnock(server.ID)
	}

	// Resume a paused container directly only when no staged changes require
	// replacement. For staged replacement, keep it frozen until config loading
	// succeeds and RecreateContainer owns the stop/remove transition.
	if server.Status == storage.StatusPaused && server.ContainerID != "" && !needsStagedRecreate {
		if err := s.runPublicationMutation(ctx, &publication, server, "start_unpause", requestID, func() error {
			publication.RuntimeAttempted = true
			return resumePausedContainer(ctx, dockerCli, server.ContainerID)
		}); err != nil {
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to resume server: %w", err))
		}
		server.Status = storage.StatusRunning
		// Unpause owns only the status it established. A whole-row save of the
		// pre-unpause snapshot would roll back a routing claim made while Docker
		// was resuming the container (OSS-508).
		if err := s.store.UpdateServerFields(ctx, server.ID, map[string]interface{}{
			"status": storage.StatusRunning,
		}); err != nil {
			resumeErr := fmt.Errorf("server resumed but status could not be saved: %w", err)
			rollbackErr := s.rollbackPausedResume(ctx, dockerCli, server)
			return nil, connect.NewError(connect.CodeInternal, errors.Join(resumeErr, rollbackErr))
		}
		// Reload the authoritative row: a routing claim may have landed while
		// Docker was resuming the container, and reprogramming from the
		// pre-unpause snapshot would restore the stale route (OSS-508).
		s.refreshProxyRouteAfterLifecycle(ctx, server, "unpause")
		// Unpause lands on running inside this RPC, so it announces here.
		// Create and StartServer announce from the reconciler when it records running.
		publication.RuntimeAccepted = true
		if s.bus != nil {
			s.bus.Emit(ctx, events.Event{
				Type:     v1.TriggeredEventType_TRIGGERED_EVENT_TYPE_SERVER_START,
				ServerID: server.ID,
			})
		}
		return connect.NewResponse(&v1.StartServerResponse{Status: "running"}), nil
	}

	if needsStagedRecreate && server.ContainerID != "" {
		serverConfig, err := s.store.GetServerConfig(ctx, server.ID)
		if err != nil {
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to get server configuration: %w", err))
		}
		if serverConfig == nil {
			return nil, connect.NewError(connect.CodeInternal, errors.New("server configuration is empty"))
		}
		s.prepareServerConfig(ctx, server, serverConfig)
		// The dispatch and the replacement share the journaled mutation: a
		// completed request ID suppresses both, so fresh rows are never
		// published under a runtime this request did not touch.
		var result *docker.RecreateContainerResult
		recreateRan := false
		recreateErr := s.runPublicationMutation(ctx, &publication, server, "start_recreate", requestID, func() error {
			publication.RuntimeAttempted = true
			recreateRan = true
			var err error
			result, err = serverruntime.Recreate(ctx, s.store, dockerCli, server, serverConfig)
			return err
		})
		if recreateErr == nil && !recreateRan {
			// The request ID already completed and nothing needed publishing:
			// never recreate or start a runtime for a replayed request.
			return nil, connect.NewError(connect.CodeInternal, errLifecycleRequestCompleted)
		}
		if recreateErr != nil {
			var outcomeErr *serverruntime.RecreationError
			if errors.As(recreateErr, &outcomeErr) {
				if outcomeErr.Operation == nil {
					publication.RuntimeIdentityUnresolved = true
				}
				// A typed preflight proves no container mutation began; set the
				// flag before deciding whether to record an identity.
				publication.RuntimePreflight = outcomeErr.Preflight
			}
		}
		if result != nil && result.NewContainerID != "" && !publication.RuntimePreflight {
			if recordErr := publication.RecordReplacement(ctx, result.NewContainerID); recordErr != nil {
				return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to record the replacement identity: %w", recordErr))
			}
		}
		if recreateErr != nil {
			if publication.RuntimeIdentityUnresolved {
				return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("container recreated but its ID could not be saved: %w", recreateErr))
			}
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to recreate server with staged configuration: %w", recreateErr))
		}
		if !result.WasRunning {
			if err := serverruntime.Start(ctx, s.store, dockerCli, server); err != nil {
				return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to start recreated server: %w", err))
			}
		}
		publication.RuntimeAccepted = true
		stagedContainerStarted = true
	}

	// Still no container - create it
	if server.ContainerID == "" {
		serverConfig, err := s.store.GetServerConfig(ctx, server.ID)
		if err != nil {
			s.log.Error("Failed to get server config: %v", err)
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to get server configuration"))
		}

		if serverConfig == nil {
			return nil, connect.NewError(connect.CodeInternal, errors.New("server configuration is empty"))
		}
		s.prepareServerConfig(ctx, server, serverConfig)
		// A completed request ID suppresses this journaled mutation before the
		// dispatch and the create, so a replay cannot build a container for
		// freshly applied rows.
		var containerID string
		createRan := false
		if createErr := s.runPublicationMutation(ctx, &publication, server, "start_create", requestID, func() error {
			publication.RuntimeAttempted = true
			createRan = true
			var err error
			containerID, err = dockerCli.CreateContainer(ctx, server, serverConfig)
			return err
		}); createErr != nil {
			s.log.Error("Failed to create container: %v", createErr)
			return nil, createContainerError(createErr)
		}
		if !createRan {
			// The request ID already completed and nothing needed publishing:
			// never create or start a runtime for a replayed request.
			return nil, connect.NewError(connect.CodeInternal, errLifecycleRequestCompleted)
		}
		if recordErr := publication.RecordReplacement(ctx, containerID); recordErr != nil {
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to record the replacement identity: %w", recordErr))
		}

		server.ContainerID = containerID
		if imageID, repoDigest, idErr := dockerCli.ServerImageIdentity(ctx, server); idErr != nil {
			s.log.Error("Failed to read applied image for server %s: %v", server.ID, idErr)
		} else {
			server.AppliedImageID = imageID
			server.AppliedRepoDigest = repoDigest
		}
		fields := map[string]interface{}{"container_id": server.ContainerID}
		if server.AppliedImageID != "" {
			fields["applied_image_id"] = server.AppliedImageID
			fields["applied_repo_digest"] = server.AppliedRepoDigest
		}
		if err := s.store.UpdateServerFields(ctx, server.ID, fields); err != nil {
			// A recorded replacement identity is recovery evidence. Keep the
			// created container: it may already contain the staged bytes and it
			// is the only object that identity can verify on retry. The deferred
			// resolution seals the batch. Without that evidence the container is
			// untracked and is removed instead of becoming an orphan.
			s.log.Error("Failed to update server with container ID: %v", err)
			if !publication.Commit.NeedsIdentityVerification() {
				_ = dockerCli.RemoveContainer(ctx, containerID)
			}
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to update server"))
		}
	}

	if !stagedContainerStarted {
		// Start container. The dispatch is written inside the journaled
		// mutation, immediately before this live write, and only for a request
		// that still runs.
		if err := s.runPublicationMutation(ctx, &publication, server, "start", requestID, func() error {
			publication.RuntimeAttempted = true
			return serverruntime.Start(ctx, s.store, dockerCli, server)
		}); err != nil {
			if publication.HasChanges() {
				return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to start staged server: %w", err))
			}
			s.log.Error("Failed to start container, attempting to recreate: %v", err)

			// A start that races an unfinished stop finds the old container
			// mid-termination. Recreating on top of it would run a second
			// full stop window inside the lifecycle lock, so first give the
			// old container a bounded chance to settle on its own.
			if awaitTerminatingContainer(ctx, dockerCli, server.ContainerID, startRecreateSettleWindow) {
				s.log.Info("Container %s settled before recreation", server.ContainerID)
			}

			// Get server config for container creation
			serverConfig, err := s.store.GetServerConfig(ctx, server.ID)
			if err != nil {
				s.log.Error("Failed to get server config: %v", err)
				server.Status = storage.StatusError
				_ = s.store.UpdateServerFields(ctx, server.ID, map[string]interface{}{"status": server.Status})
				return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to get server configuration"))
			}

			// Recreate container
			if serverConfig == nil {
				return nil, connect.NewError(connect.CodeInternal, errors.New("server configuration is empty"))
			}
			s.prepareServerConfig(ctx, server, serverConfig)
			publication.RuntimeAttempted = true
			result, err := serverruntime.Recreate(ctx, s.store, dockerCli, server, serverConfig)
			if err != nil {
				var outcomeErr *serverruntime.RecreationError
				if errors.As(err, &outcomeErr) {
					if outcomeErr.Operation == nil {
						publication.RuntimeIdentityUnresolved = true
					}
					publication.RuntimePreflight = outcomeErr.Preflight
				}
			}
			if result != nil && result.NewContainerID != "" && !publication.RuntimePreflight {
				if recordErr := publication.RecordReplacement(ctx, result.NewContainerID); recordErr != nil {
					return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to record the replacement identity: %w", recordErr))
				}
			}
			if err != nil {
				s.log.Error("Failed to recreate container: %v", err)
				return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to start server: %w", err))
			}

			// RecreateContainer only starts the container if result.WasRunning was true.
			// Since StartServer was requested, start the newly recreated container.
			if !result.WasRunning {
				if startErr := serverruntime.Start(ctx, s.store, dockerCli, server); startErr != nil {
					s.log.Error("Failed to start recreated container: %v", startErr)
					server.Status = storage.StatusError
					_ = s.store.UpdateServerFields(ctx, server.ID, map[string]interface{}{"status": server.Status})
					return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to start server: %w", startErr))
				}
			}

			publication.RuntimeAccepted = true
			// Record the replacement identity without saving the pre-operation
			// snapshot back over concurrent routing claims.
			if err := s.store.UpdateServerFields(ctx, server.ID, map[string]interface{}{
				"container_id": server.ContainerID,
			}); err != nil {
				s.log.Error("Failed to update server after container recreation: %v", err)
				return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to update server after container recreation"))
			}
		}

	}

	publication.RuntimeAccepted = true
	// Update server status
	now := time.Now()
	server.Status = storage.StatusStarting
	server.LastStarted = &now

	if err := s.store.UpdateServerFields(ctx, server.ID, replacementSuccessFields(server, true)); err != nil {
		s.log.Error("Failed to update server status: %v", err)
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("server started but status could not be saved: %w", err))
	}

	// Update proxy route if enabled
	s.refreshProxyRouteAfterLifecycle(ctx, server, "start")

	// Clear ephemeral configuration fields
	if err := s.store.ClearEphemeralConfigFields(ctx, server.ID); err != nil {
		s.log.Error("Failed to clear ephemeral config fields: %v", err)
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("server started but temporary config could not be cleared: %w", err))
	}

	// SERVER_START is emitted by the reconciler when status becomes running,
	// so create, unpause, and this RPC share one announcement.

	// Audit trail (MINE-141): never break the op on audit failure.
	s.auditPower(ctx, req.Peer().Addr, activity.EventServerStart, server.ID, requestID)

	return connect.NewResponse(&v1.StartServerResponse{
		Status: "starting",
	}), nil
}

// resumePausedContainer is the idempotent unpause step for lifecycle requests.
// Docker refuses an unpause when the container is not frozen. A completed
// unpause whose status write was interrupted leaves the database PAUSED while
// the container is already running, so a new request ID must observe the
// running state and continue instead of failing the lifecycle. Only a live
// observed state (running or unhealthy) is accepted; paused, stopped, error and
// absent containers keep the original unpause error so a stopped runtime is
// never mistaken for a successful resume.
func resumePausedContainer(ctx context.Context, dockerCli *docker.Client, containerID string) error {
	if err := dockerCli.UnpauseContainer(ctx, containerID); err != nil {
		observed, observeErr := dockerCli.GetContainerStatus(ctx, containerID)
		if observeErr != nil {
			return errors.Join(err, fmt.Errorf("failed to verify the container state after the unpause was refused: %w", observeErr))
		}
		if observed == storage.StatusRunning || observed == storage.StatusUnhealthy {
			return nil
		}
		return err
	}
	return nil
}

// rollbackPausedResume keeps the persisted PAUSED intent aligned with Docker
// when a resume succeeds but the database cannot record RUNNING. The rollback
// uses a detached bounded context because the RPC may already be cancelled.
func (s *ServerService) rollbackPausedResume(ctx context.Context, dockerCli *docker.Client, server *storage.Server) error {
	rollbackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()

	rollbackErr := dockerCli.PauseContainer(rollbackCtx, server.ContainerID)
	if rollbackErr == nil {
		status, statusErr := dockerCli.GetContainerStatus(rollbackCtx, server.ContainerID)
		if statusErr == nil && status == storage.StatusPaused {
			server.Status = storage.StatusPaused
			return nil
		}
		if statusErr != nil {
			rollbackErr = fmt.Errorf("failed to verify refrozen container: %w", statusErr)
		} else {
			rollbackErr = fmt.Errorf("container reported %s after refreeze", status)
		}
	}

	server.Status = storage.StatusError
	persistErr := s.store.UpdateServerFields(rollbackCtx, server.ID, map[string]interface{}{"status": server.Status})
	if persistErr != nil && s.log != nil {
		s.log.Error("Failed to persist error state after paused-server resume rollback failed: %v", persistErr)
	}
	return errors.Join(fmt.Errorf("failed to restore paused container state: %w", rollbackErr), persistErr)
}

// StopServer stops a server
func (s *ServerService) StopServer(ctx context.Context, req *connect.Request[v1.StopServerRequest]) (*connect.Response[v1.StopServerResponse], error) {
	requestID, reqErr := lifecycleRequestID(req.Msg.GetRequestId())
	if reqErr != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, reqErr)
	}
	transition, err := beginServerLifecycleTransition(req.Msg.Id)
	if err != nil {
		return nil, err
	}
	defer transition.Release()

	server, err := s.store.GetServer(ctx, req.Msg.Id)
	if err != nil {
		return nil, serverReadError(ctx, s.log, err)
	}
	if err := s.refuseActiveOperation(ctx, server.ID); err != nil {
		return nil, err
	}

	if server.ContainerID == "" {
		// If there's no container, server is already stopped. The stop owns
		// only the stopped status; a whole-row save would roll back a routing
		// claim made while the request was in flight (OSS-508).
		if server.Status != storage.StatusStopped {
			if err := s.store.UpdateServerFields(ctx, server.ID, map[string]interface{}{
				"status": storage.StatusStopped,
			}); err != nil {
				s.log.Error("Failed to update server status: %v", err)
				return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("server stopped but status could not be saved: %w", err))
			}
			server.Status = storage.StatusStopped
		}
		return connect.NewResponse(&v1.StopServerResponse{
			Status: "stopped",
		}), nil
	}
	if server.Status == storage.StatusDeepSleep {
		// DEEPSLEEP containers are already exited: skip DockerStop, record the
		// journaled no-op, clear the wake listener, and park as STOPPED.
		if s.proxy != nil {
			if server.ProxyHostname != "" {
				if err := s.proxy.RemoveServerRoute(server.ID); err != nil {
					s.log.Error("Failed to remove proxy route: %v", err)
				}
			} else {
				s.proxy.StopDirectKnock(server.ID)
			}
		}
		if stopErr := s.runJournaledMutation(ctx, server, "stop", requestID, func() error { return nil }); stopErr != nil {
			s.log.Error("Failed to stop container: %v", stopErr)
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to stop server"))
		}
		// Deep-sleep stop owns only the stopped status. A whole-row save would
		// roll back a routing claim made while the request was in flight
		// (OSS-508).
		if server.Status != storage.StatusStopped {
			if err := s.store.UpdateServerFields(ctx, server.ID, map[string]interface{}{
				"status": storage.StatusStopped,
			}); err != nil {
				s.log.Error("Failed to update server status: %v", err)
				return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("server stopped but status could not be saved: %w", err))
			}
			server.Status = storage.StatusStopped
		}
		if s.bus != nil {
			s.bus.Emit(ctx, events.Event{
				Type:     v1.TriggeredEventType_TRIGGERED_EVENT_TYPE_SERVER_STOP,
				ServerID: server.ID,
			})
		}
		s.auditPower(ctx, req.Peer().Addr, activity.EventServerStop, server.ID, requestID)
		return connect.NewResponse(&v1.StopServerResponse{
			Status: "stopped",
		}), nil
	}

	// Stop container
	dockerCli, err := s.getDockerClientStrict(server.NodeID)
	if err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, fmt.Errorf("docker node %q is unavailable: %w", server.NodeID, err))
	}

	// If server is paused, unpause it first so Docker daemon doesn't reject stop (Docker requires unpaused before stop)
	if server.Status == storage.StatusPaused && server.ContainerID != "" {
		if err := dockerCli.UnpauseContainer(ctx, server.ContainerID); err != nil {
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to resume server before stopping: %w", err))
		}
	}

	// Interactive stop: the short default window keeps the lifecycle
	// transition and journal held for ~35s worst case instead of ~75s+, so a
	// start issued right after a stop waits briefly instead of failing fast.
	// An explicit StopDuration override is still honored.
	window := s.interactiveStopWindow(ctx, server)

	// Persist stopping before the save window so a panel restart resumes the
	// stop instead of starting the JVM again. The stop owns only that status; a
	// whole-row save would roll back a routing claim made while the stop is in
	// flight (OSS-508).
	if server.Status != storage.StatusStopping {
		if err := s.store.UpdateServerFields(ctx, server.ID, map[string]interface{}{
			"status": storage.StatusStopping,
		}); err != nil {
			s.log.Error("Failed to persist stopping status: %v", err)
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to record stop: %w", err))
		}
		server.Status = storage.StatusStopping
	}

	// Drop the player route before the save wait so the proxy is not held open.
	if s.proxy != nil {
		if server.ProxyHostname != "" {
			if err := s.proxy.RemoveServerRoute(server.ID); err != nil {
				s.log.Error("Failed to remove proxy route: %v", err)
			}
		} else {
			s.proxy.StopDirectKnock(server.ID)
		}
	}

	stopCtx, stopCancel := context.WithTimeout(context.WithoutCancel(ctx), window+15*time.Second)
	defer stopCancel()
	var (
		found   bool
		stopErr error
	)
	stopErr = s.runJournaledMutation(ctx, server, "stop", requestID, func() error {
		var err error
		found, err = dockerCli.StopContainerWithin(stopCtx, server.ContainerID, window)
		return err
	})
	if stopErr != nil {
		s.log.Error("Failed to stop container: %v", stopErr)
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to stop server"))
	}

	// The completed stop owns only the outcome it observed: the stopped
	// status, and the identity it lost when the container was already gone. A
	// whole-row save would roll back a routing claim made while Docker was
	// stopping the container (OSS-508).
	fields := map[string]interface{}{
		"status": storage.StatusStopped,
	}
	// If container wasn't found, clean up stale reference
	if !found {
		s.log.Warn("Container %s not found, cleaning up stale reference", server.ContainerID)
		server.ContainerID = ""
		fields["container_id"] = ""
	}
	server.Status = storage.StatusStopped

	if err := s.store.UpdateServerFields(ctx, server.ID, fields); err != nil {
		s.log.Error("Failed to update server status: %v", err)
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("server stopped but status could not be saved: %w", err))
	}

	// Emit the server-stop event
	if s.bus != nil {
		s.bus.Emit(ctx, events.Event{
			Type:     v1.TriggeredEventType_TRIGGERED_EVENT_TYPE_SERVER_STOP,
			ServerID: server.ID,
		})
	}

	// Audit trail (MINE-141): never break the op on audit failure.
	s.auditPower(ctx, req.Peer().Addr, activity.EventServerStop, server.ID, requestID)

	return connect.NewResponse(&v1.StopServerResponse{
		Status: "stopped",
	}), nil
}

// PauseServer freezes a running server with the cgroup freezer. The server
// keeps its container and its world: only the JVM processes are frozen, so
// the operator can resume it without a boot. Starting a paused server
// unfreezes it (see StartServer).
func (s *ServerService) PauseServer(ctx context.Context, req *connect.Request[v1.PauseServerRequest]) (*connect.Response[v1.PauseServerResponse], error) {
	requestID, reqErr := lifecycleRequestID(req.Msg.GetRequestId())
	if reqErr != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, reqErr)
	}
	transition, err := beginServerLifecycleTransition(req.Msg.Id)
	if err != nil {
		return nil, err
	}
	defer transition.Release()

	server, err := s.store.GetServer(ctx, req.Msg.Id)
	if err != nil {
		return nil, serverReadError(ctx, s.log, err)
	}
	if err := s.refuseActiveOperation(ctx, server.ID); err != nil {
		return nil, err
	}
	if s.hibernation == nil {
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("server freeze is not configured"))
	}
	if server.ContainerID == "" {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("server has no container"))
	}
	if server.Status != storage.StatusRunning {
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("server is %s; only a running server can be frozen", server.Status))
	}
	if err := s.runJournaledMutation(ctx, server, "pause", requestID, func() error {
		if h, ok := s.hibernation.(interface {
			HibernateServerHeld(context.Context, string) error
		}); ok {
			return h.HibernateServerHeld(ctx, server.ID)
		}
		return s.hibernation.HibernateServer(ctx, server.ID)
	}); err != nil {
		s.log.Error("Failed to freeze server %s: %v", server.ID, err)
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to freeze server: %w", err))
	}
	// Audit trail (MINE-141): never break the op on audit failure.
	s.auditPower(ctx, req.Peer().Addr, activity.EventServerPause, server.ID, requestID)
	return connect.NewResponse(&v1.PauseServerResponse{
		Status: "paused",
	}), nil
}

// DeepSleepServer stops a running server into deep sleep. The container is
// stopped, so the server uses no CPU or RAM, and the proxy route is kept so a
// login wakes it again. Starting a deeply asleep server wakes it (see
// StartServer).
func (s *ServerService) DeepSleepServer(ctx context.Context, req *connect.Request[v1.DeepSleepServerRequest]) (*connect.Response[v1.DeepSleepServerResponse], error) {
	requestID, reqErr := lifecycleRequestID(req.Msg.GetRequestId())
	if reqErr != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, reqErr)
	}
	transition, err := beginServerLifecycleTransition(req.Msg.Id)
	if err != nil {
		return nil, err
	}
	defer transition.Release()

	server, err := s.store.GetServer(ctx, req.Msg.Id)
	if err != nil {
		return nil, serverReadError(ctx, s.log, err)
	}
	if err := s.refuseActiveOperation(ctx, server.ID); err != nil {
		return nil, err
	}
	if s.deepSleep == nil {
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("server deep sleep is not configured"))
	}
	if server.ContainerID == "" {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("server has no container"))
	}
	if server.Status != storage.StatusRunning {
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("server is %s; only a running server can be put into deep sleep", server.Status))
	}
	if err := s.runJournaledMutation(ctx, server, "deep_sleep", requestID, func() error {
		if h, ok := s.deepSleep.(interface {
			SleepServerHeld(context.Context, string) error
		}); ok {
			return h.SleepServerHeld(ctx, server.ID)
		}
		return s.deepSleep.SleepServer(ctx, server.ID)
	}); err != nil {
		s.log.Error("Failed to deep sleep server %s: %v", server.ID, err)
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to put server into deep sleep: %w", err))
	}
	// Audit trail (MINE-141): never break the op on audit failure.
	s.auditPower(ctx, req.Peer().Addr, activity.EventServerDeepSleep, server.ID, requestID)
	return connect.NewResponse(&v1.DeepSleepServerResponse{
		Status: "deepsleep",
	}), nil
}

// RestartServer restarts a server
func (s *ServerService) RestartServer(ctx context.Context, req *connect.Request[v1.RestartServerRequest]) (out *connect.Response[v1.RestartServerResponse], retErr error) {
	requestID, reqErr := lifecycleRequestID(req.Msg.GetRequestId())
	if reqErr != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, reqErr)
	}
	transition, err := beginServerLifecycleTransition(req.Msg.Id)
	if err != nil {
		return nil, err
	}
	defer transition.Release()

	server, err := s.store.GetServer(ctx, req.Msg.Id)
	if err != nil {
		return nil, serverReadError(ctx, s.log, err)
	}
	if err := s.refuseActiveOperation(ctx, server.ID); err != nil {
		return nil, err
	}
	if err := s.refuseCompletedLifecycleRequest(ctx, server.ID, requestID); err != nil {
		return nil, err
	}

	dockerCli, err := s.getDockerClientStrict(server.NodeID)
	if err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, fmt.Errorf("docker node %q is unavailable: %w", server.NodeID, err))
	}
	release, err := s.acquireNodeAdmission(ctx, server)
	if err != nil {
		return nil, err
	}
	defer release()
	if err := s.checkServerStartCapacity(ctx, server); err != nil {
		return nil, err
	}

	// This RPC stops and starts the container separately for its interactive
	// stop window. Check the mount before publishing or stopping anything.
	if err := dockerCli.VerifySharedStorage(); err != nil {
		transition.ReleaseQuiet()
		return nil, connect.NewError(connect.CodeUnavailable, err)
	}

	// Apply any staged config changes marked for restart. A future time or idle
	// window is not published by this restart. Re-authorize every staged
	// container recreate before the commit writes live files or module rows;
	// the commit path can only undo after mutating.
	if err := staging.PreflightStagedModules(ctx, s.store, server, s.checkStagedModuleConfinement, s.storageResolver); err != nil {
		s.log.Error("Refused staged content on restart for server %s: %v", server.ID, err)
		return nil, stagedContentError(err)
	}
	// The preflight above already ran the read-only module check on this batch,
	// so the commit passes no second one.
	commit, fileErr := staging.CommitNextRestartFiles(ctx, s.store, server, s.recreateStagedModule, nil, s.storageResolver)
	if fileErr != nil {
		s.log.Error("Failed to apply staged content on restart for server %s: %v", server.ID, fileErr)
		return nil, stagedContentError(fileErr)
	}
	runtimeRecreate := commit.RuntimeRecreate()
	publication := staging.RestartPublication{
		Commit: commit,
	}
	defer func() {
		if retErr == nil && out != nil && publication.RuntimeAccepted {
			if _, err := s.store.ConsumeAppliedRuntimeEngineChanges(ctx, server.ID); err != nil {
				out = nil
				retErr = connect.NewError(connect.CodeInternal, fmt.Errorf("server lifecycle completed but the applied runtime marker could not be consumed: %w", err))
			}
		}
		if finishErr := publication.Resolve(ctx, s.store, retErr); finishErr != nil {
			out = nil
			retErr = connect.NewError(connect.CodeInternal, errors.Join(retErr, finishErr))
		}
	}()
	// The commit may have applied a requested memory value. Revalidate it
	// against the owning node before applying config records or mutating the
	// container; a refusal compensates via publication.Resolve.
	if !commit.NeedsIdentityVerification() {
		if err := s.checkServerStartCapacity(ctx, server); err != nil {
			return nil, err
		}
	}
	appliedStaged, err := commit.ApplyConfigs(ctx, s.store)
	publication.Configs = appliedStaged
	if err != nil {
		s.log.Error("Failed to apply staged config changes on restart for server %s: %v", server.ID, err)
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to apply staged config changes: %w", err))
	}
	stagedApplied := commit.AppliedConfigsThisAttempt()
	// If server is in deep sleep, release direct knock listener before starting
	if server.Status == storage.StatusDeepSleep && s.proxy != nil {
		s.proxy.StopDirectKnock(server.ID)
	}
	pendingRecreate, err := scheduler.HasPendingRestartStagedConfigRecreate(ctx, s.store, server.ID, server.LastStarted)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to check staged config recovery: %w", err))
	}
	pendingRuntime, err := s.store.HasAppliedRuntimeEngineChange(ctx, server.ID)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to check applied runtime recovery: %w", err))
	}
	if commit.NeedsIdentityVerification() {
		// A previous attempt recorded a dispatch but the canonical outcome was
		// not verified. Repair the tracked ID if needed, then accept only the
		// exact captured replacement identity; anything else is drift.
		if _, reconcileErr := serverruntime.ReconcileContainerIdentity(ctx, s.store, dockerCli, server); reconcileErr != nil {
			return nil, connect.NewError(connect.CodeInternal, errors.Join(commit.Retain(ctx), fmt.Errorf("failed to reconcile server container identity: %w", reconcileErr)))
		}
		verified, verifyErr := commit.VerifyExpectedReplacement(ctx, server.ContainerID)
		if verifyErr != nil {
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to verify the recorded container replacement: %w", verifyErr))
		}
		if !verified {
			return nil, connect.NewError(connect.CodeInternal, errors.Join(commit.Retain(ctx),
				fmt.Errorf("canonical container %q is not the recorded replacement %q; refusing to acknowledge the publication", server.ContainerID, commit.ExpectedReplacementID())))
		}
		publication.RuntimeAccepted = true
		stagedApplied = 0
		pendingRecreate = false
		pendingRuntime = false
		runtimeRecreate = false
	} else if phase := commit.PublicationPhase(); phase == storage.PublicationVerified || phase == storage.PublicationCleaned {
		// An earlier attempt already verified this publication; finish
		// consuming markers and closing the batch without recreating again.
		publication.RuntimeAccepted = true
		stagedApplied = 0
		pendingRecreate = false
		pendingRuntime = false
		runtimeRecreate = false
	}

	// If staged config changes were applied and container exists, recreate it with new config
	if (stagedApplied > 0 || pendingRecreate || pendingRuntime || runtimeRecreate) && server.ContainerID != "" {
		serverConfig, err := s.store.GetServerConfig(ctx, server.ID)
		if err != nil {
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to get server configuration: %w", err))
		}
		if serverConfig == nil {
			return nil, connect.NewError(connect.CodeInternal, errors.New("server configuration is empty"))
		}
		s.prepareServerConfig(ctx, server, serverConfig)
		// The dispatch and the replacement share the journaled mutation: a
		// completed request ID suppresses both, so fresh config is never
		// published under a runtime this request did not touch.
		var result *docker.RecreateContainerResult
		recreateRan := false
		recreateErr := s.runPublicationMutation(ctx, &publication, server, "restart_recreate", requestID, func() error {
			publication.RuntimeAttempted = true
			recreateRan = true
			var err error
			result, err = serverruntime.Recreate(ctx, s.store, dockerCli, server, serverConfig)
			return err
		})
		if recreateErr == nil && !recreateRan {
			// The request ID already completed and nothing needed publishing:
			// never recreate or start a runtime for a replayed request.
			return nil, connect.NewError(connect.CodeInternal, errLifecycleRequestCompleted)
		}
		if recreateErr != nil {
			var outcomeErr *serverruntime.RecreationError
			if errors.As(recreateErr, &outcomeErr) {
				if outcomeErr.Operation == nil {
					publication.RuntimeIdentityUnresolved = true
				}
				publication.RuntimePreflight = outcomeErr.Preflight
			}
		}
		if result != nil && result.NewContainerID != "" && !publication.RuntimePreflight {
			if recordErr := publication.RecordReplacement(ctx, result.NewContainerID); recordErr != nil {
				return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to record the replacement identity: %w", recordErr))
			}
		}
		if recreateErr != nil {
			if publication.RuntimeIdentityUnresolved {
				return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("container recreated but its ID could not be saved: %w", recreateErr))
			}
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to recreate server with staged configuration: %w", recreateErr))
		}
		if !result.WasRunning {
			if err := s.runPublicationMutation(ctx, &publication, server, "restart_start", requestID, func() error {
				publication.RuntimeAttempted = true
				return serverruntime.Start(ctx, s.store, dockerCli, server)
			}); err != nil {
				return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to start recreated server: %w", err))
			}
		}
		publication.RuntimeAccepted = true
		now := time.Now()
		server.Status = storage.StatusStarting
		server.LastStarted = &now
		if err := s.store.UpdateServerFields(ctx, server.ID, replacementSuccessFields(server, true)); err != nil {
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("server recreated but status could not be saved: %w", err))
		}
		s.refreshProxyRouteAfterLifecycle(ctx, server, "restart")
		if err := s.store.ClearEphemeralConfigFields(ctx, server.ID); err != nil {
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("server restarted but temporary config could not be cleared: %w", err))
		}
		if s.bus != nil {
			s.bus.Emit(ctx, events.Event{
				Type:     v1.TriggeredEventType_TRIGGERED_EVENT_TYPE_SERVER_RESTART,
				ServerID: server.ID,
			})
		}
		s.auditPower(ctx, req.Peer().Addr, activity.EventServerRestart, server.ID, requestID)
		return connect.NewResponse(&v1.RestartServerResponse{Status: "starting"}), nil
	}
	// If container doesn't exist, create it and start it
	if server.ContainerID == "" {
		// Get server config for container creation
		serverConfig, err := s.store.GetServerConfig(ctx, server.ID)
		if err != nil {
			s.log.Error("Failed to get server config: %v", err)
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to get server configuration"))
		}

		// Create container
		if serverConfig == nil {
			return nil, connect.NewError(connect.CodeInternal, errors.New("server configuration is empty"))
		}
		s.prepareServerConfig(ctx, server, serverConfig)
		var containerID string
		createRan := false
		if err := s.runPublicationMutation(ctx, &publication, server, "restart_create", requestID, func() error {
			publication.RuntimeAttempted = true
			createRan = true
			var createErr error
			containerID, createErr = dockerCli.CreateContainer(ctx, server, serverConfig)
			return createErr
		}); err != nil {
			s.log.Error("Failed to create container: %v", err)
			return nil, createContainerError(err)
		}
		if !createRan {
			return nil, connect.NewError(connect.CodeInternal, errLifecycleRequestCompleted)
		}
		if recordErr := publication.RecordReplacement(ctx, containerID); recordErr != nil {
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to record the replacement identity: %w", recordErr))
		}

		server.ContainerID = containerID
		if imageID, repoDigest, idErr := dockerCli.ServerImageIdentity(ctx, server); idErr != nil {
			s.log.Error("Failed to read applied image for server %s: %v", server.ID, idErr)
		} else {
			server.AppliedImageID = imageID
			server.AppliedRepoDigest = repoDigest
		}
		fields := map[string]interface{}{"container_id": server.ContainerID}
		if server.AppliedImageID != "" {
			fields["applied_image_id"] = server.AppliedImageID
			fields["applied_repo_digest"] = server.AppliedRepoDigest
		}
		if err := s.store.UpdateServerFields(ctx, server.ID, fields); err != nil {
			// A recorded replacement identity is recovery evidence. Keep the
			// created container: it may already contain the staged bytes and it
			// is the only object that identity can verify on retry. The deferred
			// resolution seals the batch. Without that evidence the container is
			// untracked and is removed instead of becoming an orphan.
			s.log.Error("Failed to update server with container ID: %v", err)
			if !publication.Commit.NeedsIdentityVerification() {
				_ = dockerCli.RemoveContainer(ctx, containerID)
			}
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to update server"))
		}

		// Now start the container. These kinds stay distinct from StartServer
		// so a reused request id cannot replay a completed start as this restart.
		if err := s.runPublicationMutation(ctx, &publication, server, "restart_start", requestID, func() error {
			publication.RuntimeAttempted = true
			return serverruntime.Start(ctx, s.store, dockerCli, server)
		}); err != nil {
			s.log.Error("Failed to start container: %v", err)
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to start server: %w", err))
		}

		publication.RuntimeAccepted = true
		// Update server status
		now := time.Now()
		server.Status = storage.StatusStarting
		server.LastStarted = &now

		if err := s.store.UpdateServerFields(ctx, server.ID, replacementSuccessFields(server, true)); err != nil {
			s.log.Error("Failed to update server status: %v", err)
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("server restarted but status could not be saved: %w", err))
		}

		// Clear ephemeral configuration fields
		if err := s.store.ClearEphemeralConfigFields(ctx, server.ID); err != nil {
			s.log.Error("Failed to clear ephemeral config fields: %v", err)
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("server restarted but temporary config could not be cleared: %w", err))
		}

		// Emit the server-restart event
		if s.bus != nil {
			s.bus.Emit(ctx, events.Event{
				Type:     v1.TriggeredEventType_TRIGGERED_EVENT_TYPE_SERVER_RESTART,
				ServerID: server.ID,
			})
		}

		// Update proxy route if enabled
		s.refreshProxyRouteAfterLifecycle(ctx, server, "restart")

		return connect.NewResponse(&v1.RestartServerResponse{
			Status: "starting",
		}), nil
	}

	// If server is paused, unpause it first so Docker can restart it. The
	// unpause is a journaled mutation: a completed request ID must not resume
	// the container or record a dispatch for freshly staged rows.
	if server.Status == storage.StatusPaused && server.ContainerID != "" {
		if err := s.runPublicationMutation(ctx, &publication, server, "restart_unpause", requestID, func() error {
			publication.RuntimeAttempted = true
			publication.RuntimeInPlaceMayHaveMutated = true
			return resumePausedContainer(ctx, dockerCli, server.ContainerID)
		}); err != nil {
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to resume server before restarting: %w", err))
		}
		// Record RUNNING before the restart so an interruption after the
		// unpause is recovered by a new request ID instead of being stranded
		// as PAUSED over a running container. A failed write is an error, not
		// a success claim; the retained publication can be retried.
		server.Status = storage.StatusRunning
		if err := s.store.UpdateServerFields(ctx, server.ID, map[string]interface{}{"status": server.Status}); err != nil {
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("server resumed but status could not be saved before restarting: %w", err))
		}
		s.refreshProxyRouteAfterLifecycle(ctx, server, "unpause")
	}

	// Restart container. The request stays inside the publication mutation so
	// a consumed request ID cannot silently skip freshly published changes.
	// The inner stop uses the same short interactive window as StopServer -
	// RestartContainer would use DefaultStopWindow (60s) and hold the lifecycle
	// lock for a full minute.
	restartWindow := s.interactiveStopWindow(ctx, server)
	if err := s.runPublicationMutation(ctx, &publication, server, "restart", requestID, func() error {
		publication.RuntimeAttempted = true
		found, stopErr := dockerCli.StopContainerWithin(ctx, server.ContainerID, restartWindow)
		if stopErr != nil {
			return stopErr
		}
		if !found {
			// Nothing was stopped and no start was attempted: Docker has no
			// such container, so the caller can safely fall back to recreation
			// without treating the restart as a possibly accepted mutation.
			return fmt.Errorf("%w: container %s is absent before the restart", docker.ErrRecreatePreflight, server.ContainerID)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
		return dockerCli.StartContainer(ctx, server.ContainerID)
	}); err != nil {
		// Record what the in-place attempt actually proved. A typed preflight
		// means Docker never stopped or started the container; every other
		// failure may already have exposed the staged bytes and survives any
		// later fallback preflight.
		if publication.RuntimeAttempted {
			if errors.Is(err, docker.ErrRecreatePreflight) {
				publication.RuntimePreflight = true
			} else {
				publication.RuntimeInPlaceMayHaveMutated = true
			}
		}
		if publication.HasChanges() && !publication.RuntimePreflight {
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to restart staged server: %w", err))
		}
		s.log.Warn("Failed to restart container directly (%v), attempting recreation", err)
		serverConfig, cfgErr := s.store.GetServerConfig(ctx, server.ID)
		if cfgErr == nil {
			if serverConfig == nil {
				return nil, connect.NewError(connect.CodeInternal, errors.New("server configuration is empty"))
			}
			s.prepareServerConfig(ctx, server, serverConfig)
			// The fallback is a separate runtime attempt. It starts without the
			// in-place preflight's proof; only its own typed preflight may
			// restore it.
			publication.RuntimePreflight = false
			publication.RuntimeAttempted = true
			recResult, recErr := serverruntime.Recreate(ctx, s.store, dockerCli, server, serverConfig)
			if recErr != nil {
				var outcomeErr *serverruntime.RecreationError
				if errors.As(recErr, &outcomeErr) {
					if outcomeErr.Operation == nil {
						publication.RuntimeIdentityUnresolved = true
					} else {
						publication.RuntimePreflight = outcomeErr.Preflight
					}
				}
			}
			if recResult != nil && recResult.NewContainerID != "" && !publication.RuntimePreflight {
				if recordErr := publication.RecordReplacement(ctx, recResult.NewContainerID); recordErr != nil {
					return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to record the replacement identity: %w", recordErr))
				}
			}
			if recErr == nil && !recResult.WasRunning {
				recErr = serverruntime.Start(ctx, s.store, dockerCli, server)
			}
			if recErr == nil {
				publication.RuntimeAccepted = true
				server.ContainerID = recResult.NewContainerID
				now := time.Now()
				server.Status = storage.StatusStarting
				server.LastStarted = &now
				if saveErr := s.store.UpdateServerFields(ctx, server.ID, replacementSuccessFields(server, true)); saveErr != nil {
					return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("server restarted but status could not be saved: %w", saveErr))
				}
				if clearErr := s.store.ClearEphemeralConfigFields(ctx, server.ID); clearErr != nil {
					return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("server restarted but temporary config could not be cleared: %w", clearErr))
				}
				if s.bus != nil {
					s.bus.Emit(ctx, events.Event{
						Type:     v1.TriggeredEventType_TRIGGERED_EVENT_TYPE_SERVER_RESTART,
						ServerID: server.ID,
					})
				}
				s.refreshProxyRouteAfterLifecycle(ctx, server, "restart")
				return connect.NewResponse(&v1.RestartServerResponse{
					Status: "starting",
				}), nil
			}
			err = errors.Join(err, recErr)
		} else {
			err = errors.Join(err, cfgErr)
		}
		s.log.Error("Failed to restart container: %v", err)
		server.Status = storage.StatusError
		_ = s.store.UpdateServerFields(ctx, server.ID, map[string]interface{}{"status": server.Status})
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to restart server: %w", err))
	}

	publication.RuntimeAccepted = true
	// Update server status
	now := time.Now()
	server.Status = storage.StatusStarting
	server.LastStarted = &now
	if err := s.store.UpdateServerFields(ctx, server.ID, replacementSuccessFields(server, true)); err != nil {
		s.log.Error("Failed to update server status: %v", err)
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("server restarted but status could not be saved: %w", err))
	}

	// Clear ephemeral configuration fields
	if err := s.store.ClearEphemeralConfigFields(ctx, server.ID); err != nil {
		s.log.Error("Failed to clear ephemeral config fields: %v", err)
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("server restarted but temporary config could not be cleared: %w", err))
	}

	// Emit the server-restart event
	if s.bus != nil {
		s.bus.Emit(ctx, events.Event{
			Type:     v1.TriggeredEventType_TRIGGERED_EVENT_TYPE_SERVER_RESTART,
			ServerID: server.ID,
		})
	}

	// Update proxy route if enabled
	s.refreshProxyRouteAfterLifecycle(ctx, server, "restart")

	s.auditPower(ctx, req.Peer().Addr, activity.EventServerRestart, server.ID, requestID)

	return connect.NewResponse(&v1.RestartServerResponse{
		Status: "restarting",
	}), nil
}

// Destroys and recreates a server container from scratch - brute force reset
func (s *ServerService) RecreateServer(ctx context.Context, req *connect.Request[v1.RecreateServerRequest]) (*connect.Response[v1.RecreateServerResponse], error) {
	transition, err := beginServerLifecycleTransition(req.Msg.Id)
	if err != nil {
		return nil, err
	}
	defer transition.Release()

	server, err := s.store.GetServer(ctx, req.Msg.Id)
	if err != nil {
		return nil, serverReadError(ctx, s.log, err)
	}
	if err := s.refuseActiveOperation(ctx, server.ID); err != nil {
		return nil, err
	}

	// Get server config for container creation
	serverConfig, err := s.store.GetServerConfig(ctx, server.ID)
	if err != nil {
		s.log.Error("Failed to get server config: %v", err)
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to get server configuration"))
	}

	// Recreate container
	dockerCli, err := s.getDockerClientStrict(server.NodeID)
	if err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, fmt.Errorf("docker node %q is unavailable: %w", server.NodeID, err))
	}
	release, err := s.acquireNodeAdmission(ctx, server)
	if err != nil {
		return nil, err
	}
	defer release()
	if err := s.checkServerStartCapacity(ctx, server); err != nil {
		return nil, err
	}
	s.prepareServerConfig(ctx, server, serverConfig)
	result, err := serverruntime.Recreate(ctx, s.store, dockerCli, server, serverConfig)
	if err != nil {
		s.log.Error("Failed to recreate container: %v", err)
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to recreate server container: %w", err))
	}

	// If the container was not already running (and thus not started by RecreateContainer),
	// start it now since RecreateServer intends to start the freshly recreated container.
	if !result.WasRunning {
		if startErr := serverruntime.Start(ctx, s.store, dockerCli, server); startErr != nil {
			s.log.Error("Failed to start recreated container: %v", startErr)
			server.Status = storage.StatusError
			_ = s.store.UpdateServerFields(ctx, server.ID, map[string]interface{}{"status": server.Status})
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to start recreated container: %w", startErr))
		}
	}

	// Update server status
	now := time.Now()
	server.Status = storage.StatusStarting
	server.LastStarted = &now

	if err := s.store.UpdateServerFields(ctx, server.ID, replacementSuccessFields(server, true)); err != nil {
		s.log.Error("Failed to update server: %v", err)
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to update server"))
	}

	// Update proxy route if enabled
	s.refreshProxyRouteAfterLifecycle(ctx, server, "recreate")

	// Clear ephemeral configuration fields
	if err := s.store.ClearEphemeralConfigFields(ctx, server.ID); err != nil {
		s.log.Error("Failed to clear ephemeral config fields: %v", err)
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("server recreated but temporary config could not be cleared: %w", err))
	}

	// The manual replacement now runs the applied engine spec. Consume the
	// crash-window marker so the next Start/Restart does not recreate again,
	// but keep any unrelated staged item open.
	if _, err := s.store.ConsumeAppliedRuntimeEngineChanges(ctx, server.ID); err != nil {
		s.log.Error("Failed to consume applied runtime marker after recreate: %v", err)
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("server recreated but the applied runtime marker could not be consumed: %w", err))
	}
	if err := staging.FinishNextRestartBatch(ctx, s.store, server.ID, s.storageResolver); err != nil {
		s.log.Error("Failed to close staged batch after recreate: %v", err)
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("server recreated but the staged batch could not be closed: %w", err))
	}

	s.log.Info("Server %s recreated successfully with new container %s", server.Name, result.NewContainerID)

	return connect.NewResponse(&v1.RecreateServerResponse{
		Status: "recreated",
	}), nil
}

// SendCommand sends a command to a server
func (s *ServerService) SendCommand(ctx context.Context, req *connect.Request[v1.SendCommandRequest]) (*connect.Response[v1.SendCommandResponse], error) {
	server, err := s.store.GetServer(ctx, req.Msg.Id)

	silent := false
	if req.Msg.Silent != nil {
		silent = *req.Msg.Silent
	}

	if err != nil {
		return nil, serverReadError(ctx, s.log, err)
	}

	// Check if server is running
	if server.ContainerID == "" {
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("server container not found"))
	}

	dockerCli, err := s.getDockerClientStrict(server.NodeID)
	if err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, fmt.Errorf("docker node %q is unavailable: %w", server.NodeID, err))
	}
	// Status-aware refusals: a frozen (paused) or deep-sleeping server is not
	// "not running", and saying so sends the operator down the wrong recovery
	// path. Deep sleep is visible only in the database row — the container is
	// exited by design (MINE-121). The wording is shared with the websocket
	// console path (internal/ws/hub.go).
	status, statusErr := dockerCli.GetContainerStatus(ctx, server.ContainerID)
	if reason := commandBlockedReason(server.Status, status, statusErr); reason != "" {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New(reason))
	}

	if req.Msg.Command == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("command is required"))
	}

	// A backup owns the server for its whole run and keeps world saves off
	// until it has flushed and archived. An operator save-on in the middle
	// would race the archive. The shared guard claims the same lifecycle
	// transition the backup holds before reading the journal, so a backup
	// cannot start between the check and delivery, and holds it across
	// dispatch. The WebSocket console uses the same guard.
	guard, guardErr := command.HoldSaveCommandGuard(ctx, s.store, server, req.Msg.Command)
	if guardErr != nil {
		return nil, saveGuardConnectError(guardErr)
	}
	defer guard.Release()

	// Add command to log stream if available
	commandTime := time.Now()
	if !silent && s.logStreamer != nil {
		s.logStreamer.AddCommandEntry(server.ContainerID, req.Msg.Command, commandTime)
	}

	// Send command
	output, err := s.sender.SendCommand(ctx, server.ID, req.Msg.Command)
	success := err == nil
	s.auditServerCommand(ctx, req.Peer().Addr, server.ID, req.Msg.Command, silent, success, err)

	// Add command output to log stream if available
	if !silent && s.logStreamer != nil && (output != "" || !success) {
		s.logStreamer.AddCommandOutput(server.ContainerID, output, success, commandTime)
	}

	if err != nil {
		s.log.Error("Failed to execute command: %v", err)
		return connect.NewResponse(&v1.SendCommandResponse{
			Success: false,
			Error:   err.Error(),
		}), nil
	}

	return connect.NewResponse(&v1.SendCommandResponse{
		Success: true,
		Output:  output,
	}), nil
}

// saveGuardConnectError maps the shared save-command guard's refusals to
// connect codes. A journal read failure is internal; every other guard error
// is a precondition the operator can act on.
func saveGuardConnectError(err error) *connect.Error {
	if errors.Is(err, command.ErrSaveGuardCheckFailed) {
		return connect.NewError(connect.CodeInternal, err)
	}
	return connect.NewError(connect.CodeFailedPrecondition, err)
}

// commandBlockedReason renders the refusal for a console command a server
// cannot take right now. It returns "" when the command may proceed. The
// database row speaks for deep sleep (the container is exited by design) and
// for the panel-recorded paused/stopping intent; the live Docker observation
// covers a freeze the row has not caught up with.
func commandBlockedReason(dbStatus, observed storage.ServerStatus, observeErr error) string {
	if observeErr == nil && observed == storage.StatusRunning {
		return ""
	}
	switch dbStatus {
	case storage.StatusPaused:
		return "server is frozen (paused); resume the server before sending commands"
	case storage.StatusDeepSleep:
		return "server is in deep sleep; it wakes when a player connects — wake it first to run commands"
	case storage.StatusStopping:
		return "server is stopping; try again shortly"
	}
	switch observed {
	case storage.StatusPaused:
		return "server is frozen (paused); resume the server before sending commands"
	case storage.StatusStopping:
		return "server is stopping; try again shortly"
	}
	return "server is not running"
}

// ListServerPlayers returns the live online roster from the metrics
// collector (RCON `list` / SLP sample), empty when offline (MINE-140).
func (s *ServerService) ListServerPlayers(ctx context.Context, req *connect.Request[v1.ListServerPlayersRequest]) (*connect.Response[v1.ListServerPlayersResponse], error) {
	server, err := s.store.GetServer(ctx, req.Msg.ServerId)
	if err != nil {
		return nil, serverReadError(ctx, s.log, err)
	}
	players := []string{}
	online := 0
	if s.metricsCollector != nil {
		if m := s.metricsCollector.GetMetrics(req.Msg.ServerId); m != nil {
			players, online = livePlayerRoster(server, m, time.Now())
		}
	}
	return connect.NewResponse(&v1.ListServerPlayersResponse{
		Players: players, OnlineCount: int32(online),
	}), nil
}

// writeManualServerPack copies a panel-extracted manual server pack onto the
// owning node's storage through ForNode. It refuses a missing remote adapter
// and never writes a controller-local fallback zip.
func (s *ServerService) writeManualServerPack(ctx context.Context, server *storage.Server, modpackID string) (bool, error) {
	modpack, err := s.store.GetIndexedModpack(ctx, modpackID)
	if err != nil || modpack == nil || modpack.Indexer != "manual" {
		return false, nil
	}
	modpackFile, err := s.store.GetIndexedModpackFiles(ctx, modpackID)
	if err != nil {
		return false, err
	}
	if len(modpackFile) == 0 {
		return false, nil
	}
	source, err := os.Open(modpackFile[0].DownloadURL)
	if err != nil {
		return false, err
	}
	defer func() { _ = source.Close() }()
	info, err := storageNodeInfo(ctx, s.store, server.NodeID)
	if err != nil {
		return false, err
	}
	acc, err := s.storageResolver.ForNode(ctx, info, server.DataPath)
	if err != nil {
		return false, err
	}
	defer func() { _ = acc.Close() }()
	if _, err := nodestorage.WriteFrom(ctx, acc, "modpack.zip", source, 64<<30); err != nil {
		return false, err
	}
	return true, nil
}

// serverLatestLog reads logs/latest.log from the owning node's mapped root.
// A remote node without reachable storage is refused, so a controller-local
// copy is not uploaded in its place.
func serverLatestLog(ctx context.Context, store *storage.Store, server *storage.Server, resolver *nodestorage.Resolver) ([]byte, error) {
	info, err := storageNodeInfo(ctx, store, server.NodeID)
	if err != nil {
		return nil, err
	}
	acc, err := resolver.ForNode(ctx, info, server.DataPath)
	if err != nil {
		return nil, err
	}
	defer func() { _ = acc.Close() }()
	rel := filepath.Join("logs", "latest.log")
	source, err := acc.OpenRead(ctx, rel)
	if err != nil {
		return nil, err
	}
	defer func() { _ = source.Close() }()
	fi, err := acc.Stat(rel)
	if err != nil {
		return nil, err
	}
	// Diagnostics retain the recent tail instead of failing on a large log.
	return io.ReadAll(io.NewSectionReader(source, max(0, fi.Size()-(8<<20)), 8<<20))
}

// Reads the server's latest.log and uploads it to mclo.gs
func (s *ServerService) UploadToMCLogs(ctx context.Context, req *connect.Request[v1.UploadToMCLogsRequest]) (*connect.Response[v1.UploadToMCLogsResponse], error) {
	server, err := s.store.GetServer(ctx, req.Msg.Id)
	if err != nil {
		return nil, serverReadError(ctx, s.log, err)
	}

	content, err := serverLatestLog(ctx, s.store, server, s.storageResolver)
	if nodestorage.IsUnavailable(err) {
		return nil, connect.NewError(connect.CodeUnavailable, err)
	}
	if err != nil {
		s.log.Error("Failed to read server log file: %v", err)
		if os.IsNotExist(err) {
			return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("log file not found"))
		}
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to read server log"))
	}

	if len(content) == 0 {
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("log file is empty"))
	}

	// Truncate to 25000 lines if needed
	lines := bytes.Split(content, []byte("\n"))
	if len(lines) > 25000 {
		lines = lines[len(lines)-25000:]
		content = bytes.Join(lines, []byte("\n"))
	}

	// Build mclo.gs request
	payload, _ := json.Marshal(map[string]string{
		"content": string(content),
		"source":  fmt.Sprintf("carbon-panel-%s", server.Name),
	})

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.mclo.gs/1/log", bytes.NewReader(payload))
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to create request"))
	}
	httpReq.Header.Set("Content-Type", "application/json")

	resp, err := http.DefaultClient.Do(httpReq)
	if err != nil {
		s.log.Error("Failed to upload to mclo.gs: %v", err)
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to upload to mclo.gs"))
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to read mclo.gs response"))
	}

	var result struct {
		Success bool   `json:"success"`
		URL     string `json:"url"`
		Error   string `json:"error"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to parse mclo.gs response"))
	}

	if !result.Success {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("mclo.gs error: %s", result.Error))
	}

	return connect.NewResponse(&v1.UploadToMCLogsResponse{
		Url: result.URL,
	}), nil
}

// GetServerLogs gets server logs
func (s *ServerService) GetServerLogs(ctx context.Context, req *connect.Request[v1.GetServerLogsRequest]) (*connect.Response[v1.GetServerLogsResponse], error) {
	// Parse tail parameter
	tail := int(req.Msg.Tail)
	if tail == 0 {
		tail = 100
	}

	server, err := s.store.GetServer(ctx, req.Msg.Id)
	if err != nil {
		return nil, serverReadError(ctx, s.log, err)
	}

	// If container not created yet, return empty logs
	if server.ContainerID == "" {
		return connect.NewResponse(&v1.GetServerLogsResponse{
			Logs:  []*v1.LogEntry{},
			Total: 0,
		}), nil
	}

	// Get structured log entries from the log streamer if available
	var protoLogs []*v1.LogEntry
	if s.logStreamer != nil {
		protoLogs = s.logStreamer.GetLogs(server.ContainerID, tail)
	}

	return connect.NewResponse(&v1.GetServerLogsResponse{
		Logs:  protoLogs,
		Total: int32(len(protoLogs)),
	}), nil
}

// ClearServerLogs clears server logs
func (s *ServerService) ClearServerLogs(ctx context.Context, req *connect.Request[v1.ClearServerLogsRequest]) (*connect.Response[v1.ClearServerLogsResponse], error) {
	server, err := s.store.GetServer(ctx, req.Msg.Id)
	if err != nil {
		return nil, serverReadError(ctx, s.log, err)
	}

	if server.ContainerID == "" {
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("server container not created"))
	}

	// Clear structured log entries if log streamer is available
	if s.logStreamer != nil {
		s.logStreamer.ClearLogs(server.ContainerID)
	}

	return connect.NewResponse(&v1.ClearServerLogsResponse{}), nil
}

// isHostPortBound checks if a port is already bound by an OS process in the local network namespace.
//
// On some platforms (notably Windows) a socket bound to a specific address (for
// example 127.0.0.1) does not conflict with a bind to the wildcard address, so
// a single bind attempt is not reliable. Probe a set of common local addresses
// and treat the port as bound if any of them cannot be acquired.
func isHostPortBound(port int) bool {
	return isHostPortBoundWith(port, net.Listen)
}

func isHostPortBoundOn(port int, network string) bool {
	if network != "udp" {
		return isHostPortBound(port)
	}
	for _, addr := range hostPortCandidates() {
		conn, err := net.ListenPacket("udp", net.JoinHostPort(addr, strconv.Itoa(port)))
		if err == nil {
			_ = conn.Close()
			continue
		}
		if portBindInUse(err) {
			return true
		}
	}
	return false
}

func hostPortCandidates() []string {
	candidates := []string{"127.0.0.1", "0.0.0.0", "::1", "::"}
	if ifaces, err := net.Interfaces(); err == nil {
		for _, iface := range ifaces {
			addrs, _ := iface.Addrs()
			for _, a := range addrs {
				var ip net.IP
				switch v := a.(type) {
				case *net.IPNet:
					ip = v.IP
				case *net.IPAddr:
					ip = v.IP
				}
				if ip != nil {
					candidates = append(candidates, ip.String())
				}
			}
		}
	}
	return candidates
}

func portBindInUse(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "in use") || strings.Contains(msg, "only one usage")
}

func isHostPortBoundWith(port int, listen func(string, string) (net.Listener, error)) bool {
	seen := make(map[string]bool)
	for _, addr := range hostPortCandidates() {
		if seen[addr] {
			continue
		}
		seen[addr] = true

		ln, err := listen("tcp", net.JoinHostPort(addr, strconv.Itoa(port)))
		if err == nil {
			_ = ln.Close()
			continue
		}
		// Only treat address-in-use failures as "bound"; ignore unrelated
		// errors (e.g. disabled IPv6, permission) so they don't produce
		// false positives.
		if portBindInUse(err) {
			return true
		}
	}
	return false
}

// GetNextAvailablePort gets the next available port
func (s *ServerService) GetNextAvailablePort(ctx context.Context, req *connect.Request[v1.GetNextAvailablePortRequest]) (*connect.Response[v1.GetNextAvailablePortResponse], error) {
	// Get all servers
	servers, err := s.store.ListServers(ctx)
	if err != nil {
		s.log.Error("Failed to list servers: %v", err)
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to get available port"))
	}

	// Build a map of used ports (only for non-proxied servers)
	usedPortsMap := make(map[int32]bool)
	for _, server := range servers {
		// Only count ports for servers that don't use proxy
		if server.ProxyHostname == "" && server.Port > 0 {
			usedPortsMap[int32(server.Port)] = true
		}
	}

	// Mark proxy listening ports as used (only if proxy is enabled)
	if s.config.Proxy.Enabled {
		for _, port := range s.config.Proxy.ListenPorts {
			usedPortsMap[int32(port)] = true
		}
	}

	// Mark ports allocated on the Docker daemon as used
	dockerCli, err := s.getDockerClientStrict("")
	if err != nil || dockerCli == nil {
		if err == nil {
			err = fmt.Errorf("no default Docker client available")
		}
		return nil, connect.NewError(connect.CodeUnavailable, fmt.Errorf("cannot check default Docker host ports for availability: %w", err))
	}
	allocated, err := dockerCli.AllocatedHostPorts(ctx, "tcp")
	if err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, fmt.Errorf("cannot check default Docker host ports for availability: %w", err))
	}
	for port := range allocated {
		usedPortsMap[int32(port)] = true
	}

	// Find the next available port starting from 25565
	var nextPort int32 = 25565
	for usedPortsMap[nextPort] || s.isHostPortBound(int(nextPort)) {
		usedPortsMap[nextPort] = true
		nextPort++
		// Safety check to avoid infinite loop
		if nextPort > 65535 {
			return nil, connect.NewError(connect.CodeResourceExhausted, fmt.Errorf("no available ports"))
		}
	}

	// Convert map to proto UsedPort array
	usedPorts := make([]*v1.UsedPort, 0, len(usedPortsMap))
	for port, inUse := range usedPortsMap {
		usedPorts = append(usedPorts, &v1.UsedPort{
			Port:  port,
			InUse: inUse,
		})
	}

	return connect.NewResponse(&v1.GetNextAvailablePortResponse{
		Port:      nextPort,
		UsedPorts: usedPorts,
	}), nil
}

// prepareServerConfig fills in global settings and defaults for server config before container launch
func (s *ServerService) prepareServerConfig(ctx context.Context, server *storage.Server, serverConfig *storage.ServerConfig) {
	serverruntime.PrepareConfig(ctx, s.store, server, serverConfig)
}

// MigrateServer moves a server instance from its current node to a target node
func (s *ServerService) MigrateServer(ctx context.Context, req *connect.Request[v1.MigrateServerRequest]) (*connect.Response[v1.MigrateServerResponse], error) {
	requestID, reqErr := lifecycleRequestID(req.Msg.GetRequestId())
	if reqErr != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, reqErr)
	}
	startTime := time.Now()
	serverID := req.Msg.Id
	targetNodeID := req.Msg.TargetNodeId
	force := req.Msg.GetForce()

	if serverID == "" || targetNodeID == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("server ID and target node ID are required"))
	}

	server, err := s.store.GetServer(ctx, serverID)
	if err != nil {
		return nil, rowReadError(ctx, s.log, err, "server", fmt.Sprintf("server %s not found", serverID))
	}

	sourceNodeID := server.NodeID

	if sourceNodeID == targetNodeID {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("server is already hosted on node '%s'", targetNodeID))
	}

	// Retrieve target node & validate
	targetNode, err := s.store.GetNode(ctx, targetNodeID)
	if err != nil {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("target node '%s' not found: %w", targetNodeID, err))
	}

	if !targetNode.Enabled {
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("target node '%s' is disabled", targetNode.Name))
	}

	// Verify target node connectivity
	if s.pool != nil {
		online, pingErr := s.pool.PingNode(ctx, targetNodeID)
		if errors.Is(pingErr, docker.ErrDaemonIdentity) {
			return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("target Docker daemon identity changed; reconcile the node before retrying migration"))
		}
		if (!online || pingErr != nil) && !force {
			return nil, connect.NewError(connect.CodeUnavailable, fmt.Errorf("target node daemon is unreachable: %v", pingErr))
		}
	}

	// Check capacity limits if not forced
	if !force && (targetNode.MaxMemoryMB > 0 || targetNode.MaxServers > 0) {
		allocMem, serverCount, _, err := s.store.GetNodeStats(ctx, targetNode.ID)
		if err == nil {
			if targetNode.MaxServers > 0 && serverCount >= targetNode.MaxServers {
				return nil, connect.NewError(connect.CodeResourceExhausted, fmt.Errorf("target node has reached its maximum server capacity (%d/%d)", serverCount, targetNode.MaxServers))
			}
			if targetNode.MaxMemoryMB > 0 && (allocMem+int64(server.Memory)) > targetNode.MaxMemoryMB {
				return nil, connect.NewError(connect.CodeResourceExhausted, fmt.Errorf("target node lacks memory headroom (allocated %dMB + required %dMB > limit %dMB)", allocMem, server.Memory, targetNode.MaxMemoryMB))
			}
		}
	}

	var sourceDockerCli, targetDockerCli *docker.Client
	if s.pool != nil || s.docker != nil {
		var err error
		sourceDockerCli, err = s.getDockerClientStrict(sourceNodeID)
		if err != nil {
			return nil, connect.NewError(connect.CodeUnavailable, fmt.Errorf("source docker node %q is unavailable: %w", sourceNodeID, err))
		}
		targetDockerCli, err = s.getDockerClientStrict(targetNodeID)
		if err != nil {
			return nil, connect.NewError(connect.CodeUnavailable, fmt.Errorf("target docker node %q is unavailable: %w", targetNodeID, err))
		}
	}

	// One durable operation per server (OSS-229): the journal's active lock
	// refuses concurrent lifecycle mutations of the same world, and the
	// transition lease serializes in-process callers (OSS-230).
	transition, terr := docker.TryBeginServerTransition(server.ID)
	if terr != nil {
		return nil, connect.NewError(connect.CodeAborted, terr)
	}
	defer transition.Release()

	// The checks above can take a while. Now that no other lifecycle operation
	// can change the server, read it again and work with that.
	checkedMemory := server.Memory
	if server, err = s.store.GetServer(ctx, serverID); err != nil {
		return nil, rowReadError(ctx, s.log, err, "server", fmt.Sprintf("server %s not found", serverID))
	}
	if server.NodeID != sourceNodeID || server.Memory != checkedMemory {
		return nil, connect.NewError(connect.CodeAborted, errors.New("the server's node or memory changed while the migration was being checked; try again"))
	}

	// The world may be copied only after its source runtime is known. A
	// container confirmed missing has no writer and needs no later cleanup.
	oldContainerID := server.ContainerID
	var isRunning bool
	if oldContainerID != "" && sourceDockerCli != nil {
		status, err := sourceDockerCli.GetContainerStatus(ctx, oldContainerID)
		switch {
		case errdefs.IsNotFound(err):
			oldContainerID = ""
		case ctx.Err() != nil:
			return nil, migrationResponseError(ctx.Err())
		case err != nil || status == storage.StatusError:
			s.log.Warn("Cannot determine migration source state for server %s: status=%s err=%v", serverID, status, err)
			return nil, connect.NewError(connect.CodeUnavailable, errors.New("cannot verify the source container state; retry when the source node responds"))
		case status == storage.StatusPaused:
			return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("resume or stop the paused source server before migrating"))
		default:
			isRunning = status == storage.StatusRunning || status == storage.StatusStarting || status == storage.StatusUnhealthy
		}
	}

	// A stopped or stale recorded ID does not rule out a different source
	// container, including a retained container that can still write.
	if sourceDockerCli != nil {
		verifyErr := sourceDockerCli.VerifyMigrationSourceContainer(ctx, serverID, oldContainerID)
		switch {
		case ctx.Err() != nil:
			return nil, migrationResponseError(ctx.Err())
		case errors.Is(verifyErr, docker.ErrMigrationSourceIdentity):
			return nil, connect.NewError(connect.CodeAborted, errors.New("a source container was found outside the recorded identity; retry after the server is reconciled"))
		case verifyErr != nil:
			s.log.Warn("Cannot verify the migration source container for server %s: %v", serverID, verifyErr)
			return nil, connect.NewError(connect.CodeUnavailable, errors.New("cannot verify the source container state; retry when the source node responds"))
		}
	}

	// Resolve the world transfer paths before touching anything, so a world
	// that cannot be transferred aborts with the source fully intact.
	srcRoot, _, rootErr := s.migrationWorldRoots(ctx, server, targetNode)
	if rootErr != nil {
		return nil, migrationResponseError(rootErr)
	}

	// The durable journal claims the world before transfer or container changes.
	var migrateResp *v1.MigrateServerResponse
	payload := migrationPayloadDigest(targetNodeID, force)
	_, migrateErr := operation.RunJournaledOutcome(ctx, s.store, s.log, server, "migrate", requestID, payload, func(opCtx context.Context) (bool, error) {
		var err error
		migrateResp, err = s.migrateServerNow(opCtx, server, targetNode, sourceDockerCli, targetDockerCli, srcRoot, isRunning, oldContainerID, startTime)
		return errors.Is(err, errMigrationNeedsReconciliation), err
	})
	if migrateErr != nil {
		return nil, migrationResponseError(migrateErr)
	}

	if s.bus != nil {
		s.bus.Emit(ctx, events.Event{
			Type:     v1.TriggeredEventType_TRIGGERED_EVENT_TYPE_SERVER_RESTART,
			ServerID: server.ID,
		})
	}

	return connect.NewResponse(migrateResp), nil
}
