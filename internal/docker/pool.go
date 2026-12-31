// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package docker

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	models "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/pkg/logger"
	"github.com/docker/go-connections/tlsconfig"
	"github.com/moby/moby/client"
)

// ErrDaemonIdentity is returned when a node answers with a different Docker
// daemon than the one already accepted for that endpoint.
var ErrDaemonIdentity = errors.New("docker: daemon identity mismatch")

var errManagedAgentEndpoint = errors.New("node requires managed agent control")

func requiresManagedAgent(node *models.Node) bool {
	host := strings.TrimSpace(node.Host)
	if strings.HasPrefix(host, models.NodeAgentEndpointPrefix) {
		return true
	}
	// A fresh pending reservation cannot use stale endpoint metadata. A
	// configured Docker endpoint remains usable during re-enrollment after a claim.
	missingEndpoint := host == "" && !node.IsLocal
	return node.Transport == models.NodeTransportManagedAgent && node.EnrollmentState == models.NodeEnrollmentStatePending &&
		(missingEndpoint || node.CredentialGeneration <= 0 || strings.TrimSpace(node.KeyFingerprint) == "")
}

// pingDocker and readDaemonIdentity are the live daemon calls PingNode makes.
// Tests replace them so identity behavior does not require a running daemon.
var pingDocker = func(ctx context.Context, cli *Client) error {
	_, err := cli.Ping(ctx)
	return err
}

var readDaemonIdentity = func(ctx context.Context, cli *Client) (string, error) {
	return cli.DaemonID(ctx)
}

// NodeStore defines the DB interface needed by ClientPool
type NodeStore interface {
	GetNode(ctx context.Context, id string) (*models.Node, error)
	ListNodes(ctx context.Context) ([]*models.Node, error)
	RecordNodeCheck(ctx context.Context, checked *models.Node) error
	RecordNodeTimeout(ctx context.Context, checked *models.Node) error
}

// PoolStats tracks telemetry for Docker client pool access (PERF-5).
type PoolStats struct {
	TotalRequests uint64
	CacheHits     uint64
	CacheMisses   uint64
	Fallbacks     uint64
	CreateErrors  uint64
}

type poolStatsInternal struct {
	totalRequests uint64
	cacheHits     uint64
	cacheMisses   uint64
	fallbacks     uint64
	createErrors  uint64
}

// ClientPool manages Docker client instances for multiple nodes concurrently.
type ClientPool struct {
	mu            sync.RWMutex
	clients       map[string]*Client
	nodeConfigs   map[string]*models.Node
	store         NodeStore
	log           *logger.Logger
	baseConfig    ClientConfig
	defaultClient *Client
	defaultNodeID string
	allowFallback bool
	stopChan      chan struct{}
	checkerActive bool
	stats         poolStatsInternal
	hostMemories  map[string]int64
}

// NewClientPool creates a new multi-node Docker ClientPool.
func NewClientPool(store NodeStore, defaultClient *Client, log *logger.Logger, cfg ...ClientConfig) *ClientPool {
	var baseCfg ClientConfig
	if len(cfg) > 0 {
		baseCfg = cfg[0]
	} else if defaultClient != nil {
		baseCfg = defaultClient.GetConfig()
		if baseCfg.NetworkName == "" {
			baseCfg.NetworkName = "carbon-panel-network"
		}
	} else {
		baseCfg = ClientConfig{
			NetworkName: "carbon-panel-network",
		}
	}

	p := &ClientPool{
		clients:       make(map[string]*Client),
		nodeConfigs:   make(map[string]*models.Node),
		store:         store,
		log:           log,
		baseConfig:    baseCfg,
		defaultClient: defaultClient,
		defaultNodeID: "default",
		stopChan:      make(chan struct{}),
		hostMemories:  make(map[string]int64),
	}

	if defaultClient != nil {
		p.clients[p.defaultNodeID] = defaultClient
	}

	return p
}

// RegisterClient explicitly registers a client for a given nodeID.
// SetProxyEnabled propagates the proxy mode setting across all pooled clients and base config.
func (p *ClientPool) SetProxyEnabled(enabled bool) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.baseConfig.ProxyEnabled = enabled
	for _, cli := range p.clients {
		if cli != nil {
			cli.SetProxyEnabled(enabled)
		}
	}
}

func (p *ClientPool) RegisterClient(nodeID string, cli *Client) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.clients[nodeID] = cli
	if nodeID == p.defaultNodeID && p.defaultClient == nil {
		p.defaultClient = cli
	}
}

// SetFallbackEnabled records the historical fallback flag. A named node is never
// served by the local daemon, whether or not the flag is set. Local aliases
// ("", "local", the default node id, and a node marked local) still use the
// controller client.
func (p *ClientPool) SetFallbackEnabled(enabled bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.allowFallback = enabled
}

// IsFallbackEnabled reports whether silent fallback to the default client is enabled.
func (p *ClientPool) IsFallbackEnabled() bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.allowFallback
}

// GetDefaultNodeID returns the configured ID of the default node (e.g. "default").
func (p *ClientPool) GetDefaultNodeID() string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.defaultNodeID
}

// GetDefaultClient returns the default Docker client (typically local host).
func (p *ClientPool) GetDefaultClient() *Client {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.defaultClient != nil {
		return p.defaultClient
	}
	return p.clients[p.defaultNodeID]
}

// Stats returns a point-in-time snapshot of the ClientPool metrics.
func (p *ClientPool) Stats() PoolStats {
	return PoolStats{
		TotalRequests: atomic.LoadUint64(&p.stats.totalRequests),
		CacheHits:     atomic.LoadUint64(&p.stats.cacheHits),
		CacheMisses:   atomic.LoadUint64(&p.stats.cacheMisses),
		Fallbacks:     atomic.LoadUint64(&p.stats.fallbacks),
		CreateErrors:  atomic.LoadUint64(&p.stats.createErrors),
	}
}

// GetClient retrieves the Docker client for the given nodeID. A named node
// that cannot be resolved returns an error. It is not served by the local
// daemon. Empty, "local", the default node id, and a node marked local use
// the controller client.
func (p *ClientPool) GetClient(nodeID string) (*Client, error) {
	return p.GetClientStrictContext(context.Background(), nodeID)
}

// GetClientStrict retrieves the Docker client for the given nodeID without fallback to default.
// This is the recommended path for multi-node-sensitive operations: callers get an
// explicit error instead of silently executing against the local Docker daemon
// when the requested node is unavailable. See GetClient's doc comment for why the
// fallback there is risky.
func (p *ClientPool) GetClientStrict(nodeID string) (*Client, error) {
	return p.GetClientStrictContext(context.Background(), nodeID)
}

// GetClientStrictContext resolves and constructs a node client within the
// operation lifetime. Cancellation never substitutes the controller client.
func (p *ClientPool) GetClientStrictContext(ctx context.Context, nodeID string) (*Client, error) {
	return p.getClientStrictContext(ctx, nodeID, "")
}

// An allocation supplies the host from its node snapshot. Refuse a newer
// endpoint before constructing a client, since construction can set up the
// Docker network. The allocation caller also checks the returned client.
func (p *ClientPool) getClientStrictContext(ctx context.Context, nodeID, allocationHost string) (*Client, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	atomic.AddUint64(&p.stats.totalRequests, 1)

	if nodeID == "" || nodeID == p.defaultNodeID || nodeID == "local" {
		def := p.GetDefaultClient()
		if def != nil {
			atomic.AddUint64(&p.stats.cacheHits, 1)
			return def, nil
		}
	}

	cached, fresh, err := p.lookupCachedClient(ctx, nodeID)
	if err != nil {
		return nil, err
	}
	if fresh {
		atomic.AddUint64(&p.stats.cacheHits, 1)
		return cached, nil
	}

	atomic.AddUint64(&p.stats.cacheMisses, 1)

	if p.store == nil {
		return nil, fmt.Errorf("node store is nil and client not found for node: %s", nodeID)
	}

	node, err := p.store.GetNode(ctx, nodeID)
	if err != nil {
		return nil, fmt.Errorf("node %s not found: %w", nodeID, err)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if requiresManagedAgent(node) {
		return nil, errManagedAgentEndpoint
	}
	if allocationHost != "" && nodeDockerHost(node.Host, node.IsLocal) != allocationHost {
		return nil, errStorageAllocationEndpointChanged
	}

	if node.IsLocal && p.defaultClient != nil {
		p.mu.Lock()
		p.clients[nodeID] = p.defaultClient
		p.nodeConfigs[nodeID] = cloneNode(node)
		p.mu.Unlock()
		atomic.AddUint64(&p.stats.cacheHits, 1)
		return p.defaultClient, nil
	}

	// See GetClient: build the client outside the pool lock so its bounded
	// API-version ping cannot stall callers for other nodes.
	newCli, err := p.createClientForNodeContext(ctx, node)
	if err != nil {
		atomic.AddUint64(&p.stats.createErrors, 1)
		return nil, fmt.Errorf("failed to create client for node %s: %w", nodeID, err)
	}

	if err := ctx.Err(); err != nil {
		return nil, errors.Join(err, newCli.Close())
	}
	p.mu.Lock()
	defer p.mu.Unlock()

	if err := ctx.Err(); err != nil {
		return nil, errors.Join(err, newCli.Close())
	}
	if existing, ok := p.clients[nodeID]; ok && existing != nil {
		_ = newCli.Close()
		return existing, nil
	}

	p.clients[nodeID] = newCli
	p.nodeConfigs[nodeID] = cloneNode(node)
	return newCli, nil
}

// lookupCachedClient returns a cached client only when its recorded endpoint
// still matches the node row. A changed host or TLS material drops that
// client so the caller builds one for the current daemon. A client registered
// without an endpoint, such as a test double, is returned as-is.
func (p *ClientPool) lookupCachedClient(ctx context.Context, nodeID string) (*Client, bool, error) {
	p.mu.RLock()
	cli := p.clients[nodeID]
	var cached *models.Node
	if cfg := p.nodeConfigs[nodeID]; cfg != nil {
		cp := *cfg
		cached = &cp
	}
	store := p.store
	p.mu.RUnlock()

	if cli == nil {
		return nil, false, nil
	}
	if cached == nil || store == nil {
		return cli, true, nil
	}
	node, err := store.GetNode(ctx, nodeID)
	if err != nil {
		return nil, false, fmt.Errorf("node %s endpoint could not be confirmed: %w", nodeID, err)
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if requiresManagedAgent(node) {
		p.dropCachedClient(nodeID)
		return nil, false, errManagedAgentEndpoint
	}
	if !endpointChanged(cached, node) {
		return cli, true, nil
	}
	p.dropCachedClient(nodeID)
	return nil, false, nil
}

// dropCachedClient forgets a node client after its endpoint changes. The
// shared default client is left open because other node ids still use it.
func (p *ClientPool) dropCachedClient(nodeID string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.forgetClientLocked(nodeID)
}

func (p *ClientPool) forgetClientLocked(nodeID string) {
	cli := p.clients[nodeID]
	delete(p.clients, nodeID)
	delete(p.nodeConfigs, nodeID)
	delete(p.hostMemories, nodeID)
	if cli == nil || cli == p.defaultClient {
		return
	}
	if err := cli.Close(); err != nil && p.log != nil {
		p.log.Warn("Error closing stale client for node %s: %v", nodeID, err)
	}
}

// applyDaemonIdentity records the first observed daemon id. A later id that
// differs is refused and the accepted id is left unchanged.
func applyDaemonIdentity(node *models.Node, observed string) error {
	if node == nil {
		return fmt.Errorf("node is nil")
	}
	observed = strings.TrimSpace(observed)
	if observed == "" {
		return fmt.Errorf("docker daemon reported an empty id")
	}
	if node.DaemonID == "" {
		node.DaemonID = observed
		return nil
	}
	if node.DaemonID != observed {
		return fmt.Errorf("%w: node %q", ErrDaemonIdentity, node.ID)
	}
	return nil
}

func endpointChanged(cached, current *models.Node) bool {
	if cached == nil || current == nil {
		return false
	}
	if !cached.SameEndpoint(current) {
		return true
	}
	return cached.EndpointGeneration != current.EndpointGeneration
}

func cloneNode(node *models.Node) *models.Node {
	if node == nil {
		return nil
	}
	cp := *node
	return &cp
}

// RemoveNode closes and unregisters a node client from the pool.
func (p *ClientPool) RemoveNode(nodeID string) error {
	if nodeID == p.defaultNodeID {
		return fmt.Errorf("cannot remove default node from client pool")
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	if cli, ok := p.clients[nodeID]; ok {
		if err := cli.Close(); err != nil && p.log != nil {
			p.log.Warn("Error closing client for node %s: %v", nodeID, err)
		}
		delete(p.clients, nodeID)
	}
	delete(p.nodeConfigs, nodeID)
	delete(p.hostMemories, nodeID)
	return nil
}

// NodeProbe is one enabled node's reachability. It carries no hostname or
// secret: health aggregates these into counts.
type NodeProbe struct {
	Reachable bool
	// ManagedOnly observations come from the stored authenticated health report.
	ManagedOnly bool
	ObservedAt  time.Time
}

// ProbeNodes pings configured Docker endpoints in parallel and reads the
// persisted observation for each managed-only node. An empty result means no
// enabled inventory; a list error leaves reachability unknown.
func (p *ClientPool) ProbeNodes(ctx context.Context) ([]NodeProbe, error) {
	if p == nil || p.store == nil {
		return nil, nil
	}
	nodes, err := p.store.ListNodes(ctx)
	if err != nil {
		return nil, err
	}

	var enabled []*models.Node
	for _, node := range nodes {
		if node != nil && node.Enabled {
			enabled = append(enabled, node)
		}
	}
	if len(enabled) == 0 {
		return nil, nil
	}

	out := make([]NodeProbe, len(enabled))
	var wg sync.WaitGroup
	for i, node := range enabled {
		if requiresManagedAgent(node) {
			out[i].ManagedOnly = true
			if node.Transport == models.NodeTransportManagedAgent && node.EnrollmentState == models.NodeEnrollmentStateActive &&
				node.LastHeartbeat != nil && (node.Status == models.NodeStatusOnline || node.Status == models.NodeStatusOffline) {
				out[i].ObservedAt = *node.LastHeartbeat
				out[i].Reachable = node.Status == models.NodeStatusOnline
			}
			continue
		}
		wg.Add(1)
		go func(i int, id string) {
			defer wg.Done()
			nodeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
			defer cancel()
			ok, err := p.PingNode(nodeCtx, id)
			out[i] = NodeProbe{Reachable: err == nil && ok}
		}(i, node.ID)
	}
	wg.Wait()
	return out, nil
}

// PingNode tests connectivity to a specific Docker node and updates its DB status.
func (p *ClientPool) PingNode(ctx context.Context, nodeID string) (bool, error) {
	return p.checkNode(ctx, ctx, nodeID)
}

// checkNode is PingNode for a caller that gives the check less time than it has
// itself. When the daemon does not answer within ctx, the node is saved as
// offline with callerCtx.
func (p *ClientPool) checkNode(ctx, callerCtx context.Context, nodeID string) (bool, error) {
	if p.store == nil {
		return false, fmt.Errorf("node store is nil")
	}

	node, err := p.store.GetNode(ctx, nodeID)
	if err != nil {
		return false, fmt.Errorf("failed to get node %s: %w", nodeID, err)
	}

	if requiresManagedAgent(node) {
		// Only the managed health reports own this node's status and daemon pin.
		return false, errManagedAgentEndpoint
	}
	cli, err := p.GetClientStrictContext(ctx, nodeID)
	if errors.Is(err, errManagedAgentEndpoint) {
		return false, err
	}
	if err != nil {
		p.saveNoAnswer(ctx, callerCtx, node)
		return false, fmt.Errorf("failed to get client for node %s: %w", nodeID, err)
	}

	if err = pingDocker(ctx, cli); err != nil {
		p.saveNoAnswer(ctx, callerCtx, node)
		if nodeID != p.defaultNodeID && !node.IsLocal {
			p.mu.Lock()
			if cached, ok := p.clients[nodeID]; ok && cached == cli {
				_ = cached.Close()
				delete(p.clients, nodeID)
			}
			p.mu.Unlock()
		}
		return false, fmt.Errorf("ping failed for node %s: %w", nodeID, err)
	}

	daemonID, idErr := readDaemonIdentity(ctx, cli)
	if idErr != nil {
		p.saveNoAnswer(ctx, callerCtx, node)
		return false, fmt.Errorf("daemon identity for node %s could not be read: %w", nodeID, idErr)
	}
	if err := applyDaemonIdentity(node, daemonID); err != nil {
		p.dropCachedClient(nodeID)
		node.Status = models.NodeStatusOffline
		_ = p.store.RecordNodeCheck(ctx, node)
		return false, err
	}

	_ = cli.EnsureNetwork()
	mem, memErr := cli.HostMemoryMB(ctx)

	now := time.Now().UTC()
	node.LastHeartbeat = &now
	node.Status = models.NodeStatusOnline
	if err := p.store.RecordNodeCheck(ctx, node); err != nil {
		if errors.Is(err, models.ErrNodeCheckSuperseded) {
			p.dropCheckedClient(node, cli)
			return false, fmt.Errorf("the result for node %s was dropped: %w", nodeID, err)
		}
		if p.log != nil {
			p.log.Warn("Failed to update status for node %s: %v", nodeID, err)
		}
	}

	// Cache the memory only now, so that a dropped result leaves none behind,
	// and not over that of another client.
	if memErr == nil && mem > 0 {
		p.mu.Lock()
		if p.clients[nodeID] == cli {
			p.hostMemories[nodeID] = mem
		}
		p.mu.Unlock()
	}

	return true, nil
}

// saveNoAnswer saves a node as offline. A save that fails because the time for
// the check is up is made again, as a timeout, with callerCtx.
func (p *ClientPool) saveNoAnswer(ctx, callerCtx context.Context, node *models.Node) {
	node.Status = models.NodeStatusOffline
	if err := p.store.RecordNodeCheck(ctx, node); err != nil && ctx.Err() != nil {
		_ = p.store.RecordNodeTimeout(callerCtx, node)
	}
}

// dropCheckedClient forgets the client that a check of node used, after the
// result of that check was dropped. It leaves the shared default client, a
// client that replaced the checked one, and a client that was already built for
// a newer endpoint than the one in node.
func (p *ClientPool) dropCheckedClient(node *models.Node, checked *Client) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if node.ID == p.defaultNodeID || node.IsLocal || checked == p.defaultClient || p.clients[node.ID] != checked {
		return
	}
	if built := p.nodeConfigs[node.ID]; built != nil && built.EndpointGeneration != node.EndpointGeneration {
		return
	}
	p.forgetClientLocked(node.ID)
}

// GetHostMemoryMB returns the cached host memory capacity in MB for a node,
// or queries the Docker daemon directly if not yet cached.
func (p *ClientPool) GetHostMemoryMB(ctx context.Context, nodeID string) (int64, error) {
	p.mu.RLock()
	if mem, ok := p.hostMemories[nodeID]; ok && mem > 0 {
		p.mu.RUnlock()
		return mem, nil
	}
	p.mu.RUnlock()

	cli, err := p.GetClientStrict(nodeID)
	if err != nil || cli == nil {
		if (nodeID == p.defaultNodeID || nodeID == "") && p.defaultClient != nil {
			cli = p.defaultClient
		} else {
			return 0, fmt.Errorf("no client available for node %s: %w", nodeID, err)
		}
	}

	mem, err := cli.HostMemoryMB(ctx)
	if err != nil {
		return 0, err
	}

	p.mu.Lock()
	p.hostMemories[nodeID] = mem
	p.mu.Unlock()
	return mem, nil
}

// StartHealthChecker starts background health checking for all enabled nodes.
func (p *ClientPool) StartHealthChecker(interval time.Duration) {
	p.mu.Lock()
	if p.checkerActive {
		p.mu.Unlock()
		return
	}
	p.checkerActive = true
	p.mu.Unlock()

	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()

		for {
			select {
			case <-p.stopChan:
				return
			case <-ticker.C:
				ctx, cancel := context.WithTimeout(context.Background(), interval/2)
				p.checkAllNodes(ctx)
				cancel()
			}
		}
	}()
}

// StopHealthChecker stops background health checking.
func (p *ClientPool) StopHealthChecker() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.checkerActive {
		return
	}
	close(p.stopChan)
	p.checkerActive = false
}

func (p *ClientPool) checkAllNodes(ctx context.Context) {
	if p.store == nil {
		return
	}

	nodes, err := p.store.ListNodes(ctx)
	if err != nil {
		if p.log != nil {
			p.log.Error("Failed to list nodes for health check: %v", err)
		}
		return
	}

	var wg sync.WaitGroup
	for _, node := range nodes {
		if !node.Enabled {
			continue
		}
		n := node
		wg.Add(1)
		go func() {
			defer wg.Done()
			nodeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			_, _ = p.checkNode(nodeCtx, ctx, n.ID)
		}()
	}
	wg.Wait()
}

// Close closes all managed clients and stops background tasks.
func (p *ClientPool) Close() error {
	p.StopHealthChecker()

	p.mu.Lock()
	defer p.mu.Unlock()

	var firstErr error
	for id, cli := range p.clients {
		if cli != nil {
			if err := cli.Close(); err != nil && firstErr == nil {
				firstErr = err
			}
		}
		delete(p.clients, id)
	}

	return firstErr
}

func (p *ClientPool) createClientForNodeContext(ctx context.Context, node *models.Node) (*Client, error) {
	cli, err := NewClientForNodeContext(ctx, node, p.log, p.baseConfig)
	if err != nil {
		return nil, err
	}
	if p.defaultClient != nil && p.defaultClient.logStreamer != nil {
		cli.SetLogStreamer(p.defaultClient.logStreamer)
	}
	return cli, nil
}

// dockerTLSInsecure reports whether a node tls_skip_verify flag may disable
// certificate checks. The node row alone never does.
func dockerTLSInsecure(nodeSkipVerify bool) bool {
	return nodeSkipVerify && os.Getenv("CARBON_ALLOW_INSECURE_DOCKER_TLS") == "1"
}

// NewClientForNode constructs a *Client configured specifically for a Node.
// Supports unix:// sockets, tcp:// (with optional TLS certs or TLS skip verify), and ssh://.
func NewClientForNode(node *models.Node, log *logger.Logger, baseConfig ClientConfig) (*Client, error) {
	return NewClientForNodeContext(context.Background(), node, log, baseConfig)
}

func nodeDockerHost(endpoint string, local bool) string {
	host := strings.TrimSpace(endpoint)
	if host == "" && local {
		return "unix:///var/run/docker.sock"
	}
	if host == "" || strings.Contains(host, "://") {
		return host
	}
	if strings.HasPrefix(host, "/") {
		return "unix://" + host
	}
	return "tcp://" + host
}

// NewClientForNodeContext cancels node construction and owned network setup
// with the initiating operation, while keeping the legacy bounded wrappers.
func NewClientForNodeContext(ctx context.Context, node *models.Node, log *logger.Logger, baseConfig ClientConfig) (*Client, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if requiresManagedAgent(node) {
		return nil, errManagedAgentEndpoint
	}
	opts := []client.Opt{
		client.FromEnv,
	}

	if baseConfig.APIVersion != "" {
		opts = append(opts, client.WithAPIVersion(baseConfig.APIVersion))
	}
	if baseConfig.NetworkName == "" {
		baseConfig.NetworkName = "carbon-panel-network"
	}

	host := nodeDockerHost(node.Host, node.IsLocal)
	if host != "" {
		opts = append(opts, client.WithHost(host))
	}

	// TLS configuration. The SDK no longer exposes the underlying transport,
	// so build the TLS config here and hand the client a transport carrying
	// it (this branch only runs for TCP hosts, where DefaultTransport
	// semantics apply).
	//
	// A node row cannot turn verification off by itself (MINE-180). The
	// homelab escape is the process env CARBON_ALLOW_INSECURE_DOCKER_TLS=1.
	skipVerify := dockerTLSInsecure(node.TLSSkipVerify)
	if node.TLSSkipVerify && !skipVerify && log != nil {
		log.Warn("Docker TLS verification stays on for node %s; set CARBON_ALLOW_INSECURE_DOCKER_TLS=1 to honor tls_skip_verify", node.Name)
	}
	if node.TLSEnabled || node.TLSCert != "" || node.TLSCACert != "" || node.TLSSkipVerify {
		caFile, certFile, keyFile, err := resolveTLSCertFiles(node)
		if err != nil {
			return nil, fmt.Errorf("failed to prepare TLS certs: %w", err)
		}

		tlsConf, err := tlsconfig.Client(tlsconfig.Options{
			CAFile:             caFile,
			CertFile:           certFile,
			KeyFile:            keyFile,
			InsecureSkipVerify: skipVerify,
			ExclusiveRootPools: caFile != "",
		})
		if err != nil {
			return nil, fmt.Errorf("failed to build TLS config: %w", err)
		}
		transport := http.DefaultTransport.(*http.Transport).Clone()
		transport.TLSClientConfig = tlsConf
		opts = append(opts, client.WithHTTPClient(&http.Client{Transport: transport}))
	}

	dockerCli, err := NewAPIClientContext(ctx, opts...)
	if err != nil {
		return nil, fmt.Errorf("failed to create docker client for host %s: %w", host, err)
	}

	c := &Client{
		docker:             dockerCli,
		host:               host,
		log:                log,
		config:             baseConfig,
		nodeStorage:        node.StorageInfo(),
		endpointGeneration: node.EndpointGeneration,
	}

	// An already pinned remote endpoint must prove its identity before
	// startup network setup or a caller can use the client.
	if !node.IsLocal && node.DaemonID != "" {
		observed, err := c.DaemonID(ctx)
		if err != nil {
			return nil, errors.Join(err, c.Close())
		}
		if observed != node.DaemonID {
			return nil, errors.Join(fmt.Errorf("%w: node %q", ErrDaemonIdentity, node.ID), c.Close())
		}
	}

	go func() {
		_ = c.EnsureNetworkContext(ctx)
	}()

	return c, nil
}

func resolveTLSCertFiles(node *models.Node) (caFile, certFile, keyFile string, err error) {
	certDir := filepath.Join(os.TempDir(), "carbon-panel-node-certs", node.ID)

	writeIfPEM := func(name, content string) (string, error) {
		trimmed := strings.TrimSpace(content)
		if trimmed == "" {
			return "", nil
		}
		// If it looks like a path without newlines and exists, return path
		if !strings.Contains(trimmed, "\n") && !strings.Contains(trimmed, "-----BEGIN") {
			if _, err := os.Stat(trimmed); err == nil {
				return trimmed, nil
			}
		}
		if err := os.MkdirAll(certDir, 0700); err != nil {
			return "", err
		}
		filePath := filepath.Join(certDir, name)
		if err := os.WriteFile(filePath, []byte(trimmed), 0600); err != nil {
			return "", err
		}
		return filePath, nil
	}

	caFile, err = writeIfPEM("ca.pem", node.TLSCACert)
	if err != nil {
		return "", "", "", err
	}
	certFile, err = writeIfPEM("cert.pem", node.TLSCert)
	if err != nil {
		return "", "", "", err
	}
	keyFile, err = writeIfPEM("key.pem", node.TLSKey)
	if err != nil {
		return "", "", "", err
	}

	return caFile, certFile, keyFile, nil
}
