// SPDX-License-Identifier: MIT AND MPL-2.0
// This file includes DiscoPanel material under the MIT License,
// Copyright (c) 2025 Nicholas W. Heyer. The MIT license text is in LICENSE
// and still applies to that inherited material.
// Maintainer changes are licensed under the Mozilla Public License, v. 2.0.
// If a copy of the MPL was not distributed with this file, You can obtain
// one at https://mozilla.org/MPL/2.0/.

package proxy

import (
	"context"
	"fmt"
	"maps"
	"net"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/athNdev/carbon-panel/internal/config"
	db "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/docker"
	"github.com/athNdev/carbon-panel/pkg/logger"
	v1 "github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1"
	"github.com/moby/moby/client"
)

// Manager handles the lifecycle of the proxy and manages routes
type Manager struct {
	proxies           map[int]Proxier // Map of port -> Proxy instance (TCP or UDP)
	directKnocks      *DirectKnockManager
	store             *db.Store
	config            *config.ProxyConfig
	logger            *logger.Logger
	mu                sync.Mutex
	networkName       string
	dockerClient      DockerInspector
	ownsDockerClient  bool
	wakeHandler       WakeHandler
	activityHandler   ActivityHandler
	sleepWakeHandler  WakeHandler
	valkeySync        *ValkeySyncManager
	serverHostnames   map[string]string
	listeners         ListenerFactory
	trustedProxyCIDRs []*net.IPNet
}

// DockerInspector is the subset of the Docker client used for container IP
// resolution. It exists so tests can fake inspection without a daemon.
type DockerInspector interface {
	ContainerInspect(ctx context.Context, containerID string, options client.ContainerInspectOptions) (client.ContainerInspectResult, error)
}

// NewManager creates a new proxy manager
func NewManager(store *db.Store, cfg *config.Config, logger *logger.Logger, dockerCli ...DockerInspector) *Manager {
	return NewManagerWithListeners(store, cfg, logger, ListenerFactory{}, dockerCli...)
}

// NewManagerWithListeners supplies instance-owned sockets for an isolated
// environment. The ordinary constructor retains the operating system defaults.
func NewManagerWithListeners(store *db.Store, cfg *config.Config, logger *logger.Logger, listeners ListenerFactory, dockerCli ...DockerInspector) *Manager {
	m := &Manager{
		proxies:         make(map[int]Proxier),
		directKnocks:    NewDirectKnockManager(nil, logger),
		store:           store,
		config:          &cfg.Proxy,
		logger:          logger,
		networkName:     cfg.Docker.NetworkName,
		serverHostnames: make(map[string]string),
		listeners:       listeners,
	}
	trusted, err := ParseTrustedProxyCIDRs(cfg.Proxy.TrustedProxyCIDRs)
	if err != nil {
		logger.Error("Invalid proxy.trusted_proxy_cidrs: %v; no inbound PROXY header will be trusted", err)
	} else {
		m.trustedProxyCIDRs = trusted
	}
	m.directKnocks.SetKnockBindHost(cfg.Proxy.BindHost)
	m.directKnocks.listen = listeners.listenTCP
	if cfg.Proxy.AcceptsTransfers != nil {
		m.directKnocks.SetAcceptsTransfers(*cfg.Proxy.AcceptsTransfers)
	}

	if cfg.Proxy.ValkeyURL != "" {
		valkeyClient := NewRespClient(cfg.Proxy.ValkeyURL)
		m.valkeySync = NewValkeySyncManager(valkeyClient, "node-local", logger)
		m.valkeySync.SetRemoteHandler(func(event *RoutingEvent) {
			m.handleRemoteRoutingEvent(event)
		})
		_ = m.valkeySync.Start(context.Background())
	}

	if len(dockerCli) > 0 && dockerCli[0] != nil {
		m.dockerClient = dockerCli[0]
	} else {
		// Initialize Docker client using configured Docker host/version
		opts := []client.Opt{}
		if cfg.Docker.Host != "" {
			opts = append(opts, client.WithHost(cfg.Docker.Host))
		} else {
			opts = append(opts, client.FromEnv)
		}
		if cfg.Docker.Version != "" {
			opts = append(opts, client.WithAPIVersion(cfg.Docker.Version))
		}
		if cli, err := docker.NewAPIClient(opts...); err == nil {
			m.dockerClient = cli
			m.ownsDockerClient = true
		} else if logger != nil {
			logger.Error("Failed to initialize Docker client in proxy manager: %v", err)
		}
	}

	return m
}

// SetWakeHandler configures the wake callback for hibernated servers across proxies (MINE-18)
func (m *Manager) SetWakeHandler(h WakeHandler) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.wakeHandler = h
	for _, p := range m.proxies {
		if mcProxy, ok := p.(*MinecraftProxy); ok {
			mcProxy.SetWakeHandler(h)
		}
	}
}

// SetActivityHandler configures the login-intent activity callback across
// proxies (MINE-120). Stored so proxies created later also receive it.
func (m *Manager) SetActivityHandler(h ActivityHandler) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.activityHandler = h
	for _, p := range m.proxies {
		if mcProxy, ok := p.(*MinecraftProxy); ok {
			mcProxy.SetActivityHandler(h)
		}
	}
}

// SetSleepWakeHandler configures the deep-sleep boot callback across proxies
// (MINE-121). Stored so proxies created later also receive it.
func (m *Manager) SetSleepWakeHandler(h WakeHandler) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sleepWakeHandler = h
	if m.directKnocks != nil {
		m.directKnocks.SetWakeHandler(h)
	}
	for _, p := range m.proxies {
		if mcProxy, ok := p.(*MinecraftProxy); ok {
			mcProxy.SetSleepWakeHandler(h)
		}
	}
}

// InitDirectKnocks initializes direct knock listeners for all eligible asleep servers.
func (m *Manager) InitDirectKnocks() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.store == nil || m.directKnocks == nil {
		return
	}
	servers, err := m.store.ListServersForStartup(context.Background())
	if err != nil {
		if m.logger != nil {
			m.logger.Warn("Failed to load servers for direct knock initialization: %v", err)
		}
		return
	}
	m.initDirectKnocksLocked(servers)
}

// StopDirectKnock stops any active direct knock listener for a server.
func (m *Manager) StopDirectKnock(serverID string) {
	if m.directKnocks != nil {
		m.directKnocks.StopKnock(serverID)
	}
}

// GetDirectKnockManager returns the direct knock manager instance.
func (m *Manager) GetDirectKnockManager() *DirectKnockManager {
	return m.directKnocks
}

// isDirectPortServer returns true if the server is not proxied through an active proxy listener.
func isDirectPortServer(server *db.Server, proxyEnabled bool) bool {
	if server == nil || server.Port <= 0 {
		return false
	}
	return !proxyEnabled || server.ProxyHostname == "" || server.ProxyPort == 0 || server.ProxyListenerID == ""
}

func (m *Manager) isLocalServer(server *db.Server) bool {
	if server == nil || server.NodeID == "" || m.store == nil {
		return true
	}
	node, err := m.store.GetNode(context.Background(), server.NodeID)
	if err != nil || node == nil {
		return true
	}
	return isLocalNode(node)
}

func (m *Manager) initDirectKnocksLocked(servers []*db.Server) {
	if m.directKnocks == nil {
		return
	}
	for _, server := range servers {
		if isDirectPortServer(server, m.config.Enabled) && server.Status == db.StatusDeepSleep {
			if !m.isLocalServer(server) {
				continue
			}
			_ = m.directKnocks.StartKnock(server)
		}
	}
}

// Start initializes and starts the proxy if enabled
func (m *Manager) Start() error {
	m.mu.Lock()
	defer m.mu.Unlock()

	// Read one routing snapshot before either type of listener is opened.
	var servers []*db.Server
	if m.store != nil {
		var err error
		servers, err = m.store.ListServersForStartup(context.Background())
		if err != nil {
			if m.config.Enabled {
				return fmt.Errorf("failed to load servers for proxy startup: %w", err)
			}
			m.logger.Warn("Failed to load servers for direct knock initialization: %v", err)
		}
	}
	m.initDirectKnocksLocked(servers)

	if !m.config.Enabled {
		m.logger.Info("Proxy is disabled in configuration")
		return nil
	}

	// Ensure a default listener exists when proxy is enabled
	if _, err := m.ensureDefaultListenerLocked(); err != nil {
		m.logger.Error("Failed to ensure default listener: %v", err)
	}

	// Get all proxy listeners from database
	listeners, err := m.store.GetProxyListeners(context.Background())
	if err != nil {
		return fmt.Errorf("failed to load proxy listeners: %w", err)
	}

	// Create a proxy instance for each enabled listener
	for _, listener := range listeners {
		if !listener.Enabled {
			continue
		}

		listenAddr := m.listenAddress(listener.Port)
		proxy := NewMinecraftProxy(&Config{
			Listeners:         m.listeners,
			ListenAddr:        listenAddr,
			Logger:            m.logger,
			ProxyProtocol:     listener.ProxyProtocol,
			TrustedProxyCIDRs: m.trustedProxyCIDRs,
			WakeHandler:       m.wakeHandler,
			ActivityHandler:   m.activityHandler,
			SleepWakeHandler:  m.sleepWakeHandler,
			AcceptsTransfers:  m.acceptsTransfers(),
			LoginRateLimit:    m.loginRateLimit(),
		})

		m.proxies[listener.Port] = proxy
		m.logger.Info("Created Minecraft proxy for listener %s on port %d", listener.Name, listener.Port)
	}

	// Map to track which listener each server uses
	listenerMap := make(map[string]*db.ProxyListener)
	for _, listener := range listeners {
		listenerMap[listener.ID] = listener
	}

	for _, server := range servers {
		// Add routes for servers with proxy hostname that are either running, paused, deeply asleep, or have a container
		if server.ProxyHostname != "" && server.ProxyListenerID != "" && (server.ContainerID != "" || server.Status == db.StatusRunning || server.Status == db.StatusPaused || server.Status == db.StatusDeepSleep || server.NodeID != "") {
			// Find which listener this server uses
			listener, ok := listenerMap[server.ProxyListenerID]
			if !ok || !listener.Enabled {
				m.logger.Error("Server %s has invalid or disabled listener %s", server.Name, server.ProxyListenerID)
				continue
			}

			// Get the proxy instance for this listener's port
			proxy, ok := m.proxies[listener.Port]
			if !ok {
				m.logger.Error("No proxy instance for port %d", listener.Port)
				continue
			}

			backendHost, backendPort, err := m.resolveBackend(server)
			if err != nil {
				// A deeply-asleep backend has no address (stopped container,
				// no IP) — retain a down route for MOTD + wake-on-login.
				if server.Status == db.StatusDeepSleep {
					m.ensureDownRoute(server, server.ProxyHostname, proxy)
					continue
				}
				m.logger.Error("Failed to resolve backend for server %s: %v", server.Name, err)
				continue
			}

			proxy.AddRoute(
				server.ID,
				server.ProxyHostname,
				backendHost,
				backendPort,
			)
			if server.Status == db.StatusPaused {
				proxy.SetRouteHibernated(server.ProxyHostname, true)
			}
			if server.Status == db.StatusDeepSleep {
				proxy.SetRouteDown(server.ProxyHostname, true)
			}
			m.logger.Info("Added proxy route for server %s: %s -> %s:%d on listener port %d (paused=%v)",
				server.Name, server.ProxyHostname, backendHost, backendPort, listener.Port, server.Status == db.StatusPaused)
		}
	}

	// Start all proxy instances
	for port, proxy := range m.proxies {
		if err := proxy.Start(); err != nil {
			return fmt.Errorf("failed to start proxy on port %d: %w", port, err)
		}
	}

	m.logger.Info("Proxy manager started")
	return nil
}

// Stop stops all proxy instances
func (m *Manager) Stop() error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.directKnocks != nil {
		m.directKnocks.StopAll()
	}

	if len(m.proxies) == 0 {
		return nil
	}

	var lastErr error
	for port, proxy := range m.proxies {
		if err := proxy.Stop(); err != nil {
			lastErr = fmt.Errorf("failed to stop proxy on port %d: %w", port, err)
			m.logger.Error("Failed to stop proxy on port %d: %v", port, err)
		}
	}

	m.proxies = make(map[int]Proxier)
	if m.ownsDockerClient && m.dockerClient != nil {
		if closer, ok := m.dockerClient.(interface{ Close() error }); ok {
			closer.Close()
		}
	}
	m.logger.Info("Proxy manager stopped")
	return lastErr
}

// UpdateServerRoute derives a plan from the current server/node/listener state
// and applies it. Store and Docker lookups happen before the manager lock.
func (m *Manager) UpdateServerRoute(server *db.Server) error {
	if server == nil {
		return nil
	}
	plan := PlanFor(m.planInput(server))
	if plan.BackendErr != nil && m.logger != nil {
		m.logger.Error("Failed to resolve backend for %s: %v", server.Name, plan.BackendErr)
	}
	return m.Apply(context.Background(), plan)
}

// planInput gathers the observations route policy needs. It deliberately does
// no route mutation and takes no manager lock, so a slow store or Docker
// inspection cannot serialise unrelated route updates.
func (m *Manager) planInput(server *db.Server) PlanInput {
	in := PlanInput{
		Server:       server,
		ProxyEnabled: m.config != nil && m.config.Enabled,
		HasProxies:   m.hasProxies(),
	}
	if server == nil {
		return in
	}
	if server.NodeID != "" && m.store != nil {
		in.Node, _ = m.store.GetNode(context.Background(), server.NodeID)
	}
	in.Hostname = m.generateHostname(server)
	if !in.ProxyEnabled || !in.HasProxies {
		return in
	}
	if server.ProxyListenerID == "" || m.store == nil {
		return in
	}
	listener, err := m.store.GetProxyListener(context.Background(), server.ProxyListenerID)
	if err != nil {
		in.ListenerErr = fmt.Errorf("failed to get proxy listener: %w", err)
		return in
	}
	in.Listener = listener
	if !listener.Enabled {
		return in
	}
	if isRoutableStatus(server.Status) && server.ProxyHostname != "" {
		in.Backend.Host, in.Backend.Port, in.BackendErr = m.resolveBackendFor(server, in.Node)
	}
	return in
}

func (m *Manager) hasProxies() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.proxies) > 0
}

func isRoutableStatus(status db.ServerStatus) bool {
	return status == db.StatusRunning || status == db.StatusStarting ||
		status == db.StatusPaused || status == db.StatusDeepSleep
}

// Apply executes a route plan. It performs no store reads; the only I/O is the
// Valkey broadcast and the direct-knock listener.
func (m *Manager) Apply(ctx context.Context, plan RoutePlan) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.applyLocked(ctx, plan)
}

func (m *Manager) applyLocked(ctx context.Context, plan RoutePlan) error {
	switch plan.Knock {
	case KnockStart:
		if m.directKnocks != nil {
			_ = m.directKnocks.StartKnock(plan.Server)
		}
	case KnockStop:
		if m.directKnocks != nil {
			m.directKnocks.StopKnock(plan.ServerID)
		}
	}

	if plan.ListenerErr != nil {
		return plan.ListenerErr
	}
	if plan.BackendErr != nil {
		return plan.BackendErr
	}

	proxy, hasProxy := m.proxies[plan.ListenerPort]

	// The row is the authority for this server's route. A staged apply claims
	// the new hostname/listener before publication, so the previous target
	// cannot be recovered from the store; any live route the server still owns
	// that the plan no longer names is stale and must stop proxying.
	desired := routeHostname(plan.Hostname)
	if plan.Server != nil {
		desired = routeHostname(plan.Server.ProxyHostname)
	}
	if plan.ListenerPort != 0 && desired != "" && hasProxy {
		if m.serverHostnames == nil {
			m.serverHostnames = make(map[string]string)
		}
		m.serverHostnames[plan.ServerID] = desired
	}
	if plan.Action == PlanNone {
		// Clearing the hostname reports no action, but the listener still
		// serves the previous route until it is removed here. The row no
		// longer names a listener either, so the stale route is found by
		// ownership across every live listener.
		if desired == "" && m.config != nil && m.config.Enabled && len(m.proxies) > 0 {
			m.removeStaleRoutesLocked(plan.ServerID, 0, desired)
		}
		return nil
	}
	if !hasProxy {
		return fmt.Errorf("no proxy instance for port %d", plan.ListenerPort)
	}

	switch plan.Action {
	case PlanUpsert:
		routes := proxy.GetRoutes()
		if _, exists := routes[plan.Hostname]; exists {
			proxy.UpdateRoute(plan.Hostname, plan.Backend.Host, plan.Backend.Port)
		} else {
			proxy.AddRoute(plan.ServerID, plan.Hostname, plan.Backend.Host, plan.Backend.Port)
		}
		proxy.SetRouteHibernated(plan.Hostname, plan.Hibernated)
		proxy.SetRouteDown(plan.Hostname, plan.Down)
		if m.valkeySync != nil {
			if err := m.valkeySync.BroadcastRouteAdd(ctx, plan.ServerID, plan.Hostname, plan.Backend.Host, plan.Backend.Port, plan.ListenerPort); err != nil && m.logger != nil {
				m.logger.Warn("Failed to broadcast route add for %s: %v", plan.ServerName, err)
			}
		}
		if m.logger != nil {
			m.logger.Info("Updated route for server %s (%s -> %s:%d, paused=%v) on port %d", plan.ServerName, plan.Hostname, plan.Backend.Host, plan.Backend.Port, plan.Hibernated, plan.ListenerPort)
		}
	case PlanDown:
		m.ensureDownRoute(plan.Server, plan.Hostname, proxy)
		if m.logger != nil {
			m.logger.Info("Retained down route for deeply-asleep server %s (%s)", plan.ServerName, plan.Hostname)
		}
	case PlanRemove:
		proxy.RemoveRoute(plan.Hostname)
		if m.valkeySync != nil {
			if err := m.valkeySync.BroadcastRouteRemove(ctx, plan.Hostname, plan.ListenerPort); err != nil && m.logger != nil {
				m.logger.Warn("Failed to broadcast route remove for %s: %v", plan.ServerName, err)
			}
		}
	}
	// Only after the planned route is live (or the row says there is none) do
	// we retire the previous one: a failed add keeps the old route serving
	// instead of leaving the server unreachable.
	m.removeStaleRoutesLocked(plan.ServerID, plan.ListenerPort, desired)
	return nil
}

// removeStaleRoutesLocked removes every route this server owns that is not the
// planned hostname on the planned listener. It runs under the manager lock
// after the plan has been validated, so a failed apply never strips the route a
// still-valid row depends on. Route ownership comes from the live table rather
// than a cached previous hostname, so it also covers a listener move and a
// concurrent process that started from the same row.
func (m *Manager) removeStaleRoutesLocked(serverID string, listenerPort int, hostname string) {
	if serverID == "" {
		return
	}
	if hostname == "" && m.serverHostnames != nil {
		delete(m.serverHostnames, serverID)
	}
	for port, proxy := range m.proxies {
		if proxy == nil {
			continue
		}
		routes := proxy.GetRoutes()
		for routeHostname, route := range routes {
			if route == nil || route.ServerID != serverID {
				continue
			}
			if port == listenerPort && routeHostname == hostname {
				continue
			}
			proxy.RemoveRoute(routeHostname)
			if m.logger != nil {
				m.logger.Info("Removed stale route for server %s: %s on port %d (target %q on port %d)",
					serverID, routeHostname, port, hostname, listenerPort)
			}
		}
	}
}

// ensureDownRoute retains a route for a deeply-asleep server whose backend
// has no resolvable address (stopped container, no IP). Down routes never
// dial: pings get a cached MOTD and logins boot first (MINE-121).
func (m *Manager) ensureDownRoute(server *db.Server, hostname string, proxy Proxier) {
	routes := proxy.GetRoutes()
	if _, exists := routes[hostname]; !exists {
		proxy.AddRoute(server.ID, hostname, "", 0)
	}
	proxy.SetRouteHibernated(hostname, false)
	proxy.SetRouteDown(hostname, true)
}

// resolveBackend determines the backend host and port for a server.
// If the server belongs to a remote node (!node.IsLocal), it proxies directly to node.AdvertisedIP:server.Port.
// If the server is on the local node, it proxies to the local bridge containerIP:25565.
// dockerHostAddress strips a scheme and a port without cutting an IPv6 address
// at the first colon. "tcp://[2001:db8::1]:2376" stays 2001:db8::1.
func dockerHostAddress(raw string) string {
	raw = strings.TrimSpace(raw)
	raw = strings.TrimPrefix(raw, "tcp://")
	raw = strings.TrimPrefix(raw, "http://")
	raw = strings.TrimPrefix(raw, "https://")
	if host, _, err := net.SplitHostPort(raw); err == nil {
		return strings.Trim(host, "[]")
	}
	return strings.Trim(raw, "[]")
}

func isLocalDockerNode(node *db.Node) bool {
	if node == nil {
		return true
	}
	if node.IsLocal {
		return true
	}
	return node.Host == "" || strings.HasPrefix(node.Host, "unix://")
}

func (m *Manager) resolveBackend(server *db.Server) (string, int, error) {
	var node *db.Node
	if server.NodeID != "" && m.store != nil {
		node, _ = m.store.GetNode(context.Background(), server.NodeID)
	}
	return m.resolveBackendFor(server, node)
}

func (m *Manager) resolveBackendFor(server *db.Server, node *db.Node) (string, int, error) {
	if node != nil && !isLocalDockerNode(node) {
		backendHost := node.AdvertisedIP
		if backendHost == "" {
			backendHost = node.Host
		}
		backendHost = dockerHostAddress(backendHost)
		backendPort := server.Port
		if backendPort == 0 {
			backendPort = 25565
		}
		return backendHost, backendPort, nil
	}

	// Local node: resolve container IP
	if server.ContainerID == "" {
		return "", 0, fmt.Errorf("server %s has no container ID", server.Name)
	}

	containerIP, err := m.GetContainerIP(server.ContainerID)
	if err != nil {
		return "", 0, fmt.Errorf("failed to get container IP for %s: %w", server.Name, err)
	}

	return containerIP, 25565, nil
}

// RemoveServerRoute removes a route for a server
func (m *Manager) RemoveServerRoute(serverID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.directKnocks != nil {
		m.directKnocks.StopKnock(serverID)
	}

	if len(m.proxies) == 0 || !m.config.Enabled {
		return nil
	}

	hostname := ""
	if m.serverHostnames != nil {
		hostname = m.serverHostnames[serverID]
		delete(m.serverHostnames, serverID)
	}

	if hostname == "" {
		server, err := m.store.GetServer(context.Background(), serverID)
		if err != nil {
			return err
		}
		hostname = m.generateHostname(server)
	}

	// Remove from all proxies (in case it was moved between listeners)
	for _, proxy := range m.proxies {
		proxy.RemoveRoute(hostname)
	}

	return nil
}

// Removes a route using the hostname
func (m *Manager) RemoveRouteByHostname(hostname string, listenerID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if len(m.proxies) == 0 || !m.config.Enabled || hostname == "" {
		return nil
	}

	// If listenerID provided, only remove from that specific listener's proxy
	if listenerID != "" {
		listener, err := m.store.GetProxyListener(context.Background(), listenerID)
		if err == nil && listener != nil {
			if proxy, ok := m.proxies[listener.Port]; ok {
				proxy.RemoveRoute(hostname)
				m.logger.Info("Removed route %s from listener port %d", hostname, listener.Port)
				return nil
			}
		}
	}

	// Otherwise remove from all proxies
	for port, proxy := range m.proxies {
		proxy.RemoveRoute(hostname)
		m.logger.Debug("Removed route %s from port %d", hostname, port)
	}

	return nil
}

// routeHostname normalizes a configured hostname the same way the proxy route
// table keys it, so convergence comparisons cannot miss on case or a port
// suffix.
func routeHostname(hostname string) string {
	return strings.ToLower(strings.Split(strings.TrimSpace(hostname), ":")[0])
}

// generateHostname generates the hostname for a server
func (m *Manager) generateHostname(server *db.Server) string {
	// Use custom hostname if set
	if server.ProxyHostname != "" {
		return server.ProxyHostname
	}

	// Otherwise use default pattern
	if m.config.BaseURL != "" {
		// Use server name as subdomain
		return fmt.Sprintf("%s.%s", strings.ToLower(strings.ReplaceAll(server.Name, " ", "-")), m.config.BaseURL)
	}
	// Fallback to using server ID
	return fmt.Sprintf("server-%s.minecraft.mc", server.ID)
}

// GetRoutes returns all current proxy routes from all proxies
func (m *Manager) GetRoutes() map[string]*Route {
	m.mu.Lock()
	defer m.mu.Unlock()

	allRoutes := make(map[string]*Route)
	for _, proxy := range m.proxies {
		maps.Copy(allRoutes, proxy.GetRoutes())
	}

	return allRoutes
}

// IsRunning returns whether any proxy is running
func (m *Manager) IsRunning() bool {
	m.mu.Lock()
	defer m.mu.Unlock()

	for _, proxy := range m.proxies {
		if proxy.IsRunning() {
			return true
		}
	}

	return false
}

func (m *Manager) acceptsTransfers() *bool {
	if m.config == nil {
		return nil
	}
	return m.config.AcceptsTransfers
}

func (m *Manager) listenAddress(port int) string {
	return net.JoinHostPort(m.config.BindHost, fmt.Sprint(port))
}

func (m *Manager) loginRateLimit() time.Duration {
	if m.config == nil || m.config.LoginRateLimitMS <= 0 {
		return 0
	}
	return time.Duration(m.config.LoginRateLimitMS) * time.Millisecond
}

// AddListener creates and starts a proxy instance for a new listener
func (m *Manager) AddListener(listener *db.ProxyListener) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if !m.config.Enabled || !listener.Enabled {
		return nil
	}

	// Check if proxy already exists for this port
	if _, exists := m.proxies[listener.Port]; exists {
		return fmt.Errorf("proxy already exists for port %d", listener.Port)
	}

	// Create new proxy instance
	listenAddr := m.listenAddress(listener.Port)
	proxy := NewMinecraftProxy(&Config{
		Listeners:         m.listeners,
		ListenAddr:        listenAddr,
		Logger:            m.logger,
		ProxyProtocol:     listener.ProxyProtocol,
		TrustedProxyCIDRs: m.trustedProxyCIDRs,
		WakeHandler:       m.wakeHandler,
		ActivityHandler:   m.activityHandler,
		SleepWakeHandler:  m.sleepWakeHandler,
		AcceptsTransfers:  m.acceptsTransfers(),
		LoginRateLimit:    m.loginRateLimit(),
	})

	// Start the proxy
	if err := proxy.Start(); err != nil {
		return fmt.Errorf("failed to start proxy on port %d: %w", listener.Port, err)
	}

	m.proxies[listener.Port] = proxy
	m.logger.Info("Added and started Minecraft proxy for listener %s on port %d", listener.Name, listener.Port)

	return nil
}

// RemoveListener stops and removes a proxy instance for a listener
func (m *Manager) RemoveListener(port int) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	proxy, exists := m.proxies[port]
	if !exists {
		return nil // Already removed or doesn't exist
	}

	// Stop the proxy
	if err := proxy.Stop(); err != nil {
		m.logger.Error("Failed to stop proxy on port %d: %v", port, err)
	}

	delete(m.proxies, port)
	m.logger.Info("Removed proxy for port %d", port)

	return nil
}

// AllocateProxyPort allocates a proxy port for a server
func (m *Manager) AllocateProxyPort(serverID string) (int, error) {
	// Get all servers to find used proxy ports
	servers, err := m.store.ListServers(context.Background())
	if err != nil {
		return 0, err
	}

	usedPorts := make(map[int]bool)
	for _, server := range servers {
		if server.ProxyPort > 0 && server.ID != serverID {
			usedPorts[server.ProxyPort] = true
		}
	}

	// Find an available port in the configured range
	for port := m.config.PortRangeMin; port <= m.config.PortRangeMax; port++ {
		if !usedPorts[port] {
			return port, nil
		}
	}

	return 0, fmt.Errorf("no available proxy ports in range %d-%d", m.config.PortRangeMin, m.config.PortRangeMax)
}

// routableModulePort excludes private renderer ports with no host listener.
func routableModulePort(port *v1.ModulePort) bool {
	return port != nil && port.ProxyEnabled && port.HostPort > 0
}

// AddModuleRoute adds a proxy route for a module's ports
// Modules use their own ports on the same hostname as their parent server
func (m *Manager) AddModuleRoute(module *db.Module, server *db.Server) error {
	if !m.config.Enabled || server.ProxyHostname == "" || !slices.ContainsFunc(module.Ports, routableModulePort) {
		return nil
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	// Get the container IP first
	if module.ContainerID == "" {
		return fmt.Errorf("module has no container ID")
	}

	containerIP, err := m.GetContainerIP(module.ContainerID)
	if err != nil {
		return fmt.Errorf("failed to get module container IP: %w", err)
	}

	// Add routes for all proxy-enabled ports
	for _, port := range module.Ports {
		if !routableModulePort(port) {
			continue
		}

		protocol := port.Protocol
		if protocol == "" {
			protocol = "tcp"
		}

		routeID := fmt.Sprintf("%s-port-%d", module.ID, port.HostPort)
		if err := m.addPortRouteUnlocked(routeID, server.ProxyHostname, containerIP,
			int(port.HostPort), int(port.ContainerPort), protocol, module.Name, port.Name); err != nil {
			m.logger.Error("Failed to add port route for %s: %v", port.Name, err)
		}
	}

	return nil
}

// addPortRouteUnlocked adds a single port route (must be called with lock held)
func (m *Manager) addPortRouteUnlocked(routeID, hostname, containerIP string, hostPort, containerPort int, protocol, moduleName, portName string) error {
	if containerPort == 0 {
		containerPort = 8081
	}

	// Check if a proxy already exists for this port
	proxy, exists := m.proxies[hostPort]
	if !exists {
		listenAddr := m.listenAddress(hostPort)
		cfg := &Config{
			Listeners:        m.listeners,
			ListenAddr:       listenAddr,
			Logger:           m.logger,
			AcceptsTransfers: m.acceptsTransfers(),
			LoginRateLimit:   m.loginRateLimit(),
		}

		// Create appropriate proxy type based on protocol
		switch protocol {
		case "udp":
			proxy = NewUDPProxy(cfg)
			m.logger.Info("Created UDP proxy for port %d", hostPort)
		case "minecraft":
			proxy = NewMinecraftProxy(cfg)
			m.logger.Info("Created Minecraft proxy for port %d", hostPort)
		case "http":
			proxy = NewHTTPProxy(cfg)
			m.logger.Info("Created HTTP proxy for port %d", hostPort)
		default:
			// Raw TCP forwarding (includes "tcp")
			proxy = NewTCPProxy(cfg)
			m.logger.Info("Created TCP proxy for port %d", hostPort)
		}

		// Start the proxy
		if err := proxy.Start(); err != nil {
			return fmt.Errorf("failed to start module proxy on port %d: %w", hostPort, err)
		}

		m.proxies[hostPort] = proxy
	}

	// Add route
	proxy.AddRoute(routeID, hostname, containerIP, containerPort)
	m.logger.Info("Added module route: %s:%d -> %s:%d (module: %s, port: %s, protocol: %s)",
		hostname, hostPort, containerIP, containerPort, moduleName, portName, protocol)

	return nil
}

// RemoveModuleRoute removes proxy routes for a module's ports
func (m *Manager) RemoveModuleRoute(moduleID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if !m.config.Enabled {
		return nil
	}

	// Find the module to get its ports
	module, err := m.store.GetModule(context.Background(), moduleID)
	if err != nil {
		return err
	}

	// Get the server to find the hostname
	server, err := m.store.GetServer(context.Background(), module.ServerID)
	if err != nil {
		return err
	}

	// Remove all port routes
	for _, port := range module.Ports {
		if port == nil || port.HostPort == 0 {
			continue
		}
		m.removePortRouteUnlocked(int(port.HostPort), server.ProxyHostname, module.Name, port.Name)
	}

	return nil
}

// removePortRouteUnlocked removes a single port route and cleans up empty proxies (must be called with lock held)
func (m *Manager) removePortRouteUnlocked(hostPort int, hostname, moduleName, portName string) {
	proxy, exists := m.proxies[hostPort]
	if !exists {
		return // No proxy for this port
	}

	if hostname != "" {
		proxy.RemoveRoute(hostname)
		m.logger.Info("Removed module route: %s:%d (module: %s, port: %s)", hostname, hostPort, moduleName, portName)
	}

	// Check if this proxy has any remaining routes
	routes := proxy.GetRoutes()
	if len(routes) == 0 {
		// Stop and remove the proxy since it's no longer needed
		if err := proxy.Stop(); err != nil {
			m.logger.Error("Failed to stop module proxy on port %d: %v", hostPort, err)
		}
		delete(m.proxies, hostPort)
		m.logger.Info("Removed unused module proxy for port %d", hostPort)
	}
}

// UpdateModuleRoute updates proxy routes for a module's ports
func (m *Manager) UpdateModuleRoute(module *db.Module, server *db.Server) error {
	if !m.config.Enabled || server.ProxyHostname == "" || !slices.ContainsFunc(module.Ports, routableModulePort) {
		return nil
	}

	if module.ContainerID == "" {
		return nil
	}

	// Get the container IP
	containerIP, err := m.GetContainerIP(module.ContainerID)
	if err != nil {
		return fmt.Errorf("failed to get module container IP: %w", err)
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	// Update routes for all proxy-enabled ports
	for _, port := range module.Ports {
		if !routableModulePort(port) {
			continue
		}

		proxy, exists := m.proxies[int(port.HostPort)]
		if !exists {
			// Need to add it
			protocol := port.Protocol
			if protocol == "" {
				protocol = "tcp"
			}
			routeID := fmt.Sprintf("%s-port-%d", module.ID, port.HostPort)
			if err := m.addPortRouteUnlocked(routeID, server.ProxyHostname, containerIP,
				int(port.HostPort), int(port.ContainerPort), protocol, module.Name, port.Name); err != nil {
				m.logger.Error("Failed to add port route for %s: %v", port.Name, err)
			}
			continue
		}

		proxy.UpdateRoute(server.ProxyHostname, containerIP, int(port.ContainerPort))
		m.logger.Info("Updated module route: %s:%d -> %s:%d (module: %s, port: %s)",
			server.ProxyHostname, port.HostPort, containerIP, port.ContainerPort, module.Name, port.Name)
	}

	return nil
}

// GetModuleRoutes returns all module proxy routes
func (m *Manager) GetModuleRoutes() map[int]map[string]*Route {
	m.mu.Lock()
	defer m.mu.Unlock()

	moduleRoutes := make(map[int]map[string]*Route)

	// Module proxies use ports outside the standard MC port range (e.g., 8100+)
	for port, proxy := range m.proxies {
		// Skip standard Minecraft proxy ports
		if port >= 25565 && port <= 25665 {
			continue
		}
		moduleRoutes[port] = proxy.GetRoutes()
	}

	return moduleRoutes
}

// SetValkeySync configures the Valkey / Dragonfly routing sync manager
func (m *Manager) SetValkeySync(sync *ValkeySyncManager) {
	m.mu.Lock()
	m.valkeySync = sync
	if sync != nil {
		sync.SetRemoteHandler(func(event *RoutingEvent) {
			m.handleRemoteRoutingEvent(event)
		})
	}
	m.mu.Unlock()
}

// handleRemoteRoutingEvent processes a real-time routing update received from a remote node via Valkey Pub/Sub
func (m *Manager) handleRemoteRoutingEvent(event *RoutingEvent) {
	m.mu.Lock()
	defer m.mu.Unlock()

	proxy, exists := m.proxies[event.ProxyPort]
	if !exists {
		return
	}

	switch event.Action {
	case "add", "update":
		routes := proxy.GetRoutes()
		if _, exists := routes[event.Hostname]; exists {
			proxy.UpdateRoute(event.Hostname, event.BackendHost, event.BackendPort)
		} else {
			proxy.AddRoute(event.ServerID, event.Hostname, event.BackendHost, event.BackendPort)
		}
		if m.logger != nil {
			m.logger.Info("Applied remote route %s: %s -> %s:%d on port %d", event.Action, event.Hostname, event.BackendHost, event.BackendPort, event.ProxyPort)
		}
	case "remove":
		proxy.RemoveRoute(event.Hostname)
		if m.logger != nil {
			m.logger.Info("Removed remote route: %s on port %d", event.Hostname, event.ProxyPort)
		}
	}
}

// Creates default proxy listener if proxy is enabled
func (m *Manager) EnsureDefaultListener() (*db.ProxyListener, error) {
	if !m.config.Enabled {
		return nil, nil
	}
	return m.ensureDefaultListenerLocked()
}

// Assumes caller has already verified proxy is enabled
func (m *Manager) ensureDefaultListenerLocked() (*db.ProxyListener, error) {
	ctx := context.Background()

	// Check if any listeners exist
	listeners, err := m.store.GetProxyListeners(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get proxy listeners: %w", err)
	}

	if len(listeners) > 0 {
		return nil, nil
	}

	// Find an available port using the store function
	port, err := m.store.FindAvailableListenerPort(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to find available port: %w", err)
	}

	// Create default listener
	defaultListener := &db.ProxyListener{
		ID:        "default",
		Port:      port,
		Name:      "Primary",
		IsDefault: true,
		Enabled:   true,
	}

	if err := m.store.CreateProxyListener(ctx, defaultListener); err != nil {
		return nil, fmt.Errorf("failed to create default listener: %w", err)
	}

	m.logger.Info("Created default proxy listener on port %d", port)
	return defaultListener, nil
}

// GetContainerIP gets the IP address of a container using the Manager's Docker client
func (m *Manager) GetContainerIP(containerID string) (string, error) {
	return GetContainerIP(m.dockerClient, containerID, m.networkName)
}

// GetContainerIP gets the IP address of a container on the specified network using the provided Docker client
func GetContainerIP(cli DockerInspector, containerID string, networkName string) (string, error) {
	if cli == nil {
		c, err := docker.NewAPIClient(client.FromEnv)
		if err != nil {
			return "", err
		}
		defer c.Close()
		cli = c
	}

	// Bound the inspect so an unresponsive daemon cannot stall the caller
	// (proxy route refresh, wake handlers) past its own budget.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	inspectResult, err := cli.ContainerInspect(ctx, containerID, client.ContainerInspectOptions{})
	if err != nil {
		return "", fmt.Errorf("failed to inspect container: %w", err)
	}
	containerInfo := inspectResult.Container

	// Look for the IP on the specified network
	if networkName != "" {
		if network, ok := containerInfo.NetworkSettings.Networks[networkName]; ok && network.IPAddress.IsValid() {
			return network.IPAddress.String(), nil
		}
	}

	// Fallback to any available IP
	for _, network := range containerInfo.NetworkSettings.Networks {
		if network.IPAddress.IsValid() {
			return network.IPAddress.String(), nil
		}
	}

	return "", fmt.Errorf("no IP address found for container")
}
