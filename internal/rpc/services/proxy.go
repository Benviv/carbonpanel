// SPDX-License-Identifier: MIT AND MPL-2.0
// This file includes DiscoPanel material under the MIT License,
// Copyright (c) 2025 Nicholas W. Heyer. The MIT license text is in LICENSE
// and still applies to that inherited material.
// Maintainer changes are licensed under the Mozilla Public License, v. 2.0.
// If a copy of the MPL was not distributed with this file, You can obtain
// one at https://mozilla.org/MPL/2.0/.

package services

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/athNdev/carbon-panel/internal/config"
	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/docker"
	"github.com/athNdev/carbon-panel/internal/minecraft"
	"github.com/athNdev/carbon-panel/internal/proxy"
	"github.com/athNdev/carbon-panel/internal/routingpatch"
	"github.com/athNdev/carbon-panel/internal/serverruntime"
	"github.com/athNdev/carbon-panel/pkg/logger"
	v1 "github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1"
	"github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1/carbonpanelv1connect"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Compile-time check that ProxyService implements the interface
var _ carbonpanelv1connect.ProxyServiceHandler = (*ProxyService)(nil)

// ProxyService implements the Proxy service
type ProxyService struct {
	store        *storage.Store
	docker       *docker.Client
	pool         *docker.ClientPool
	proxyManager *proxy.Manager
	config       *config.Config
	admission    *serverruntime.AdmissionCoordinator
	log          *logger.Logger
	logStreamer  *logger.LogStreamer
}

// SetAdmissionCoordinator supplies the shared in-process start gate. A routing
// change that recreates a running container can start it on the node, so it
// must contend with ordinary starts there (OSS-405).
func (s *ProxyService) SetAdmissionCoordinator(c *serverruntime.AdmissionCoordinator) {
	if c != nil {
		s.admission = c
	}
}

// NewProxyService creates a new proxy service
func NewProxyService(store *storage.Store, dockerClient *docker.Client, pool *docker.ClientPool, proxyManager *proxy.Manager, cfg *config.Config, logStreamer *logger.LogStreamer, log *logger.Logger) *ProxyService {
	if pool == nil && dockerClient != nil {
		pool = docker.NewClientPool(store, dockerClient, log)
	}
	return &ProxyService{
		store:        store,
		docker:       dockerClient,
		pool:         pool,
		proxyManager: proxyManager,
		config:       cfg,
		admission:    serverruntime.NewAdmissionCoordinator(),
		log:          log,
		logStreamer:  logStreamer,
	}
}

// GetProxyRoutes gets proxy routes
func (s *ProxyService) GetProxyRoutes(ctx context.Context, req *connect.Request[v1.GetProxyRoutesRequest]) (*connect.Response[v1.GetProxyRoutesResponse], error) {
	if s.proxyManager == nil {
		return nil, connect.NewError(connect.CodeUnavailable, fmt.Errorf("proxy not enabled"))
	}

	routes := s.proxyManager.GetRoutes()

	// Convert to proto format
	protoRoutes := make([]*v1.ProxyRoute, 0, len(routes))
	for _, route := range routes {
		protoRoutes = append(protoRoutes, &v1.ProxyRoute{
			ServerId:    route.ServerID,
			Hostname:    route.Hostname,
			BackendHost: route.BackendHost,
			BackendPort: int32(route.BackendPort),
			Active:      route.Active,
		})
	}

	return connect.NewResponse(&v1.GetProxyRoutesResponse{
		Routes: protoRoutes,
	}), nil
}

// GetProxyStatus gets proxy status
func (s *ProxyService) GetProxyStatus(ctx context.Context, req *connect.Request[v1.GetProxyStatusRequest]) (*connect.Response[v1.GetProxyStatusResponse], error) {
	// Load proxy config from database
	proxyConfig, _, err := s.store.GetProxyConfig(ctx)
	if err != nil {
		s.log.Error("Failed to load proxy configuration: %v", err)
		proxyConfig = &storage.ProxyConfig{
			Enabled: s.config.Proxy.Enabled,
			BaseURL: s.config.Proxy.BaseURL,
		}
	}

	// Get listeners
	listeners, err := s.store.GetProxyListeners(ctx)
	if err != nil {
		s.log.Error("Failed to load proxy listeners: %v", err)
		listeners = []*storage.ProxyListener{}
	}

	// Convert listeners to proto format and ports array
	protoListeners := make([]*v1.ProxyListener, len(listeners))
	listenPorts := make([]int32, len(listeners))
	for i, l := range listeners {
		listenPorts[i] = int32(l.Port)
		protoListeners[i] = &v1.ProxyListener{
			Id:            l.ID,
			Name:          l.Name,
			Description:   l.Description,
			Port:          int32(l.Port),
			Enabled:       l.Enabled,
			IsDefault:     l.IsDefault,
			ProxyProtocol: l.ProxyProtocol,
			CreatedAt:     timestamppb.New(l.CreatedAt),
			UpdatedAt:     timestamppb.New(l.UpdatedAt),
		}
	}

	// Primary port
	var primaryPort int32
	if len(listenPorts) > 0 {
		primaryPort = listenPorts[0]
	}

	// Get running status and active routes count
	running := false
	activeRoutes := int32(0)
	if s.proxyManager != nil {
		running = s.proxyManager.IsRunning()
		routes := s.proxyManager.GetRoutes()
		activeRoutes = int32(len(routes))
	}

	return connect.NewResponse(&v1.GetProxyStatusResponse{
		Enabled:      proxyConfig.Enabled,
		BaseUrl:      proxyConfig.BaseURL,
		ListenPorts:  listenPorts,
		Listeners:    protoListeners,
		ListenPort:   primaryPort,
		Running:      running,
		ActiveRoutes: activeRoutes,
	}), nil
}

// UpdateProxyConfig updates proxy configuration
func (s *ProxyService) UpdateProxyConfig(ctx context.Context, req *connect.Request[v1.UpdateProxyConfigRequest]) (*connect.Response[v1.UpdateProxyConfigResponse], error) {
	msg := req.Msg

	// Save to database
	proxyConfig := &storage.ProxyConfig{
		ID:      "default",
		Enabled: msg.Enabled,
		BaseURL: msg.BaseUrl,
	}

	if err := s.store.SaveProxyConfig(ctx, proxyConfig); err != nil {
		s.log.Error("Failed to save proxy configuration: %v", err)
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to save proxy configuration"))
	}

	// Update in-memory configuration
	s.config.Proxy.Enabled = msg.Enabled
	s.config.Proxy.BaseURL = msg.BaseUrl
	if s.pool != nil {
		s.pool.SetProxyEnabled(msg.Enabled)
	} else if s.docker != nil {
		s.docker.SetProxyEnabled(msg.Enabled)
	}

	s.log.Info("Proxy configuration saved to database: enabled=%v, base_url=%v", msg.Enabled, msg.BaseUrl)

	// If enabling proxy, ensure a default listener exists and start if not running
	if msg.Enabled && s.proxyManager != nil {
		if _, err := s.proxyManager.EnsureDefaultListener(); err != nil {
			s.log.Error("Failed to ensure default listener: %v", err)
		}

		if !s.proxyManager.IsRunning() {
			if err := s.proxyManager.Start(); err != nil {
				s.log.Error("Failed to start proxy manager: %v", err)
				return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to start proxy: %w", err))
			}
		}
	} else if !msg.Enabled && s.proxyManager != nil && s.proxyManager.IsRunning() {
		if err := s.proxyManager.Stop(); err != nil {
			s.log.Error("Failed to stop proxy manager: %v", err)
		}
		s.proxyManager.InitDirectKnocks()
	}

	// Return updated status (same as GetProxyStatus response)
	statusResp, err := s.GetProxyStatus(ctx, connect.NewRequest(&v1.GetProxyStatusRequest{}))
	if err != nil {
		return nil, err
	}

	return connect.NewResponse(&v1.UpdateProxyConfigResponse{
		Enabled:      statusResp.Msg.Enabled,
		BaseUrl:      statusResp.Msg.BaseUrl,
		ListenPorts:  statusResp.Msg.ListenPorts,
		Listeners:    statusResp.Msg.Listeners,
		ListenPort:   statusResp.Msg.ListenPort,
		Running:      statusResp.Msg.Running,
		ActiveRoutes: statusResp.Msg.ActiveRoutes,
	}), nil
}

// GetProxyListeners gets proxy listeners
func (s *ProxyService) GetProxyListeners(ctx context.Context, req *connect.Request[v1.GetProxyListenersRequest]) (*connect.Response[v1.GetProxyListenersResponse], error) {
	listeners, err := s.store.GetProxyListeners(ctx)
	if err != nil {
		s.log.Error("Failed to get proxy listeners: %v", err)
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to get proxy listeners"))
	}

	// Get all servers to count usage
	servers, _ := s.store.ListServers(ctx)

	// Convert to proto format with server count
	protoListeners := make([]*v1.ProxyListenerWithCount, len(listeners))
	for i, listener := range listeners {
		// Count servers using this listener
		count := int32(0)
		for _, server := range servers {
			if server.ProxyListenerID == listener.ID {
				count++
			}
		}

		protoListeners[i] = &v1.ProxyListenerWithCount{
			Listener: &v1.ProxyListener{
				Id:            listener.ID,
				Name:          listener.Name,
				Description:   listener.Description,
				Port:          int32(listener.Port),
				Enabled:       listener.Enabled,
				IsDefault:     listener.IsDefault,
				ProxyProtocol: listener.ProxyProtocol,
				CreatedAt:     timestamppb.New(listener.CreatedAt),
				UpdatedAt:     timestamppb.New(listener.UpdatedAt),
			},
			ServerCount: count,
		}
	}

	return connect.NewResponse(&v1.GetProxyListenersResponse{
		Listeners: protoListeners,
	}), nil
}

// CreateProxyListener creates a proxy listener
func (s *ProxyService) CreateProxyListener(ctx context.Context, req *connect.Request[v1.CreateProxyListenerRequest]) (*connect.Response[v1.CreateProxyListenerResponse], error) {
	msg := req.Msg

	// Validate port
	if msg.Port < 1 || msg.Port > 65535 {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid port number"))
	}

	// Check if port is already in use
	existing, _ := s.store.GetProxyListenerByPort(ctx, int(msg.Port))
	if existing != nil {
		return nil, connect.NewError(connect.CodeAlreadyExists, fmt.Errorf("port already in use by another listener"))
	}

	// Check if port is used by a non-proxied server
	servers, _ := s.store.ListServers(ctx)
	for _, server := range servers {
		if server.ProxyHostname == "" && server.Port == int(msg.Port) {
			return nil, connect.NewError(connect.CodeAlreadyExists, fmt.Errorf("port already in use by a non-proxied server"))
		}
	}

	listener := &storage.ProxyListener{
		Name:          msg.Name,
		Description:   msg.Description,
		Port:          int(msg.Port),
		Enabled:       msg.Enabled,
		IsDefault:     msg.IsDefault,
		ProxyProtocol: msg.ProxyProtocol,
	}

	if err := s.store.CreateProxyListener(ctx, listener); err != nil {
		s.log.Error("Failed to create proxy listener: %v", err)
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to create proxy listener"))
	}

	// Add the listener to the proxy manager if it's running
	if s.proxyManager != nil {
		if err := s.proxyManager.AddListener(listener); err != nil {
			s.log.Error("Failed to add listener to proxy manager: %v", err)
			// Not critical - proxy can be restarted to pick it up
		}
	}

	return connect.NewResponse(&v1.CreateProxyListenerResponse{
		Listener: &v1.ProxyListener{
			Id:            listener.ID,
			Name:          listener.Name,
			Description:   listener.Description,
			Port:          int32(listener.Port),
			Enabled:       listener.Enabled,
			IsDefault:     listener.IsDefault,
			ProxyProtocol: listener.ProxyProtocol,
			CreatedAt:     timestamppb.New(listener.CreatedAt),
			UpdatedAt:     timestamppb.New(listener.UpdatedAt),
		},
	}), nil
}

// UpdateProxyListener updates a proxy listener
func (s *ProxyService) UpdateProxyListener(ctx context.Context, req *connect.Request[v1.UpdateProxyListenerRequest]) (*connect.Response[v1.UpdateProxyListenerResponse], error) {
	msg := req.Msg

	listener, err := s.store.GetProxyListener(ctx, msg.Id)
	if err != nil {
		return nil, s.readError(err, "proxy listener", "listener not found")
	}

	// Update fields
	listener.Name = msg.Name
	listener.Description = msg.Description
	listener.Enabled = msg.Enabled
	listener.IsDefault = msg.IsDefault
	if msg.ProxyProtocol != nil {
		listener.ProxyProtocol = *msg.ProxyProtocol
	}

	// If setting as default, unset other defaults
	if msg.IsDefault {
		listeners, _ := s.store.GetProxyListeners(ctx)
		for _, l := range listeners {
			if l.ID != msg.Id && l.IsDefault {
				l.IsDefault = false
				s.store.UpdateProxyListener(ctx, l)
			}
		}
	}

	oldPort := listener.Port
	if msg.Port != 0 && msg.Port != int32(oldPort) {
		listener.Port = int(msg.Port) // Update port if provided and different
	}

	if err := s.store.UpdateProxyListener(ctx, listener); err != nil {
		s.log.Error("Failed to update proxy listener: %v", err)
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to update proxy listener"))
	}

	// Handle proxy manager updates if running
	if s.proxyManager != nil {
		// If port changed, remove old and add new
		if oldPort != listener.Port {
			s.proxyManager.RemoveListener(oldPort)
			if listener.Enabled {
				if err := s.proxyManager.AddListener(listener); err != nil {
					s.log.Error("Failed to add updated listener to proxy manager: %v", err)
				}
			}
		} else if !listener.Enabled {
			// If disabled, remove it
			s.proxyManager.RemoveListener(listener.Port)
		} else if listener.Enabled {
			// If enabled and port didn't change, try to add it (in case it wasn't there)
			s.proxyManager.AddListener(listener)
		}
	}

	return connect.NewResponse(&v1.UpdateProxyListenerResponse{
		Listener: &v1.ProxyListener{
			Id:            listener.ID,
			Name:          listener.Name,
			Description:   listener.Description,
			Port:          int32(listener.Port),
			Enabled:       listener.Enabled,
			IsDefault:     listener.IsDefault,
			ProxyProtocol: listener.ProxyProtocol,
			CreatedAt:     timestamppb.New(listener.CreatedAt),
			UpdatedAt:     timestamppb.New(listener.UpdatedAt),
		},
	}), nil
}

// DeleteProxyListener deletes a proxy listener
func (s *ProxyService) DeleteProxyListener(ctx context.Context, req *connect.Request[v1.DeleteProxyListenerRequest]) (*connect.Response[v1.DeleteProxyListenerResponse], error) {
	// Get the listener first to know which port to remove from proxy manager
	listener, err := s.store.GetProxyListener(ctx, req.Msg.Id)
	if err != nil {
		return nil, s.readError(err, "proxy listener", "listener not found")
	}

	if err := s.store.DeleteProxyListener(ctx, req.Msg.Id); err != nil {
		if strings.Contains(err.Error(), "servers are using it") {
			return nil, connect.NewError(connect.CodeFailedPrecondition, err)
		} else {
			s.log.Error("Failed to delete proxy listener: %v", err)
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to delete proxy listener"))
		}
	}

	// Remove the listener from the proxy manager if it's running
	if s.proxyManager != nil {
		if err := s.proxyManager.RemoveListener(listener.Port); err != nil {
			s.log.Error("Failed to remove listener from proxy manager: %v", err)
			// Not critical - proxy can be restarted to clean it up
		}
	}

	return connect.NewResponse(&v1.DeleteProxyListenerResponse{
		Status: "deleted",
	}), nil
}

// GetServerRouting gets server routing configuration
func (s *ProxyService) GetServerRouting(ctx context.Context, req *connect.Request[v1.GetServerRoutingRequest]) (*connect.Response[v1.GetServerRoutingResponse], error) {
	server, err := s.store.GetServer(ctx, req.Msg.ServerId)
	if err != nil {
		return nil, s.readError(err, "server", "server not found")
	}

	// Get suggested hostname if not set
	suggestedHostname := ""
	if server.ProxyHostname == "" && s.config.Proxy.BaseURL != "" {
		suggestedHostname = strings.ToLower(strings.ReplaceAll(server.Name, " ", "-")) + "." + s.config.Proxy.BaseURL
	}

	// Check if proxy is enabled and get current route
	var currentRoute *v1.ServerRoute
	if s.proxyManager != nil {
		routes := s.proxyManager.GetRoutes()
		for hostname, route := range routes {
			if route.ServerID == server.ID {
				currentRoute = &v1.ServerRoute{
					Hostname: hostname,
					Active:   route.Active,
				}
				break
			}
		}
	}

	// Get listen port from the listener if assigned
	listenPort := int32(s.config.Proxy.ListenPort)
	if server.ProxyListenerID != "" {
		if listener, err := s.store.GetProxyListener(ctx, server.ProxyListenerID); err == nil {
			listenPort = int32(listener.Port)
		}
	}

	return connect.NewResponse(&v1.GetServerRoutingResponse{
		ProxyEnabled:      s.config.Proxy.Enabled,
		ProxyHostname:     server.ProxyHostname,
		ProxyListenerId:   server.ProxyListenerID,
		SuggestedHostname: suggestedHostname,
		BaseUrl:           s.config.Proxy.BaseURL,
		ListenPort:        listenPort,
		CurrentRoute:      currentRoute,
	}), nil
}

// UpdateServerRouting updates server routing configuration
func (s *ProxyService) UpdateServerRouting(ctx context.Context, req *connect.Request[v1.UpdateServerRoutingRequest]) (*connect.Response[v1.UpdateServerRoutingResponse], error) {
	msg := req.Msg

	// A browser save opts into the lifecycle gate. It must not race a start or
	// stop, and it must observe the owning node before a recreation. Legacy
	// callers that omit the guard keep the historical direct-update behavior.
	if msg.GetRequireStopped() {
		transition, err := beginServerLifecycleTransition(msg.ServerId)
		if err != nil {
			return nil, err
		}
		defer transition.Release()
	}

	server, err := s.store.GetServer(ctx, msg.ServerId)
	if err != nil {
		return nil, s.readError(err, "server", "server not found")
	}

	// Store old values to detect changes
	oldProxyHostname := server.ProxyHostname
	oldProxyListenerID := server.ProxyListenerID

	// Validate and normalize the requested target. The same helper is used by
	// the staged path so a schedule cannot accept a hostname or listener the
	// live save would refuse.
	hostname, listenerID, err := s.resolveRoutingTarget(ctx, server, msg.ProxyHostname, msg.ProxyListenerId)
	if err != nil {
		return nil, err
	}

	// Detect what changed
	hostnameChanged := oldProxyHostname != hostname
	listenerChanged := oldProxyListenerID != listenerID
	proxyModeChanged := (oldProxyHostname == "") != (hostname == "")

	// Container recreation needed if proxy mode changes OR listener changes while proxy is enabled
	needsRecreation := proxyModeChanged || (listenerChanged && hostname != "" && oldProxyHostname != "")

	// The browser save sets the guard on every request, but the effective
	// update decides whether a stop is required. A stale client that saw a
	// hostname-only rename cannot turn a now-mode-changing update into a live
	// recreation without the owning node confirming the stop.
	if msg.GetRequireStopped() && needsRecreation {
		if err := s.confirmStoppedForRoutingRecreation(ctx, server); err != nil {
			return nil, err
		}
	}

	// Acquire the node gate before any mutation when recreation will start a
	// replacement container. An admission refusal must leave the old route and
	// the stored hostname intact, not strip a running server's route (OSS-405).
	if needsRecreation && server.ContainerID != "" {
		release, err := s.admission.Acquire(ctx, server.NodeID)
		if err != nil {
			if errors.Is(err, context.Canceled) {
				return nil, connect.NewError(connect.CodeCanceled, fmt.Errorf("node %s start admission: %w", server.NodeID, err))
			}
			if errors.Is(err, context.DeadlineExceeded) {
				return nil, connect.NewError(connect.CodeDeadlineExceeded, fmt.Errorf("node %s start admission: %w", server.NodeID, err))
			}
			return nil, connect.NewError(connect.CodeUnavailable, fmt.Errorf("node %s start admission: %w", server.NodeID, err))
		}
		defer release()
	}

	// Claim the routing row before any route is removed or container is
	// replaced. The claim re-checks the values reviewed above and global
	// hostname ownership in one write, so two servers cannot both pass the
	// pre-check above and end up sharing one proxy hostname.
	claimed, claimErr := s.store.ClaimServerRouting(ctx, server.ID, hostname, listenerID, oldProxyHostname, oldProxyListenerID)
	if claimErr != nil {
		return nil, routingClaimError(claimErr)
	}
	server = claimed

	// Removes old route after the reviewed routing values have been claimed.
	// A refusal above therefore leaves the old route and hostname intact.
	if hostnameChanged && oldProxyHostname != "" && s.proxyManager != nil {
		if err := s.proxyManager.RemoveRouteByHostname(oldProxyHostname, oldProxyListenerID); err != nil {
			cause := fmt.Errorf("failed to remove old proxy route: %w", err)
			s.log.Error("%v", cause)
			return nil, connect.NewError(connect.CodeInternal,
				s.restoreRoutingClaim(ctx, server.ID, hostname, listenerID, oldProxyHostname, oldProxyListenerID, cause))
		}
	}

	// Handle container recreation if needed. The gate acquired above is held
	// through the replacement and status persistence so a routing-triggered
	// start cannot admit against a total another start is about to change.
	recreated := false
	if needsRecreation && server.ContainerID != "" {
		if s.pool == nil {
			cause := fmt.Errorf("docker client pool not configured")
			return nil, connect.NewError(connect.CodeInternal,
				s.restoreRoutingClaim(ctx, server.ID, hostname, listenerID, oldProxyHostname, oldProxyListenerID, cause))
		}

		dockerCli, err := s.pool.GetClientStrict(server.NodeID)
		if err != nil || dockerCli == nil {
			s.log.Error("Failed to resolve docker client for node %s: %v", server.NodeID, err)
			if err == nil {
				err = fmt.Errorf("no docker client available")
			}
			cause := fmt.Errorf("failed to reach node %s for container recreation: %w", server.NodeID, err)
			return nil, connect.NewError(connect.CodeUnavailable,
				s.restoreRoutingClaim(ctx, server.ID, hostname, listenerID, oldProxyHostname, oldProxyListenerID, cause))
		}

		serverConfig, err := s.store.GetServerConfig(ctx, server.ID)
		if err != nil {
			s.log.Error("Failed to get server config: %v", err)
			cause := fmt.Errorf("failed to get server configuration: %w", err)
			return nil, connect.NewError(connect.CodeInternal,
				s.restoreRoutingClaim(ctx, server.ID, hostname, listenerID, oldProxyHostname, oldProxyListenerID, cause))
		}

		serverruntime.PrepareConfig(ctx, s.store, nil, serverConfig)
		previousContainerID := server.ContainerID
		result, err := serverruntime.Recreate(ctx, s.store, dockerCli, server, serverConfig)
		if err != nil {
			s.log.Error("Failed to recreate container for proxy change: %v", err)
			// A container identity that is absent or still the original is a
			// definite failure: no replacement is live. Restore the reviewed
			// routing and let reconciliation rebuild the route. A partial or
			// persisted replacement is uncertain and keeps the claimed routing
			// for authoritative reconciliation.
			if server.ContainerID == "" || server.ContainerID == previousContainerID {
				if server.ContainerID == "" && s.proxyManager != nil && hostname != "" {
					if routeErr := s.proxyManager.RemoveRouteByHostname(hostname, listenerID); routeErr != nil {
						err = errors.Join(err, fmt.Errorf("failed to remove stale proxy route: %w", routeErr))
					}
				}
				cause := fmt.Errorf("failed to recreate container for proxy change: %w", err)
				return nil, connect.NewError(connect.CodeInternal,
					s.restoreRoutingClaim(ctx, server.ID, hostname, listenerID, oldProxyHostname, oldProxyListenerID, cause))
			}
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to recreate container for proxy change: %w", err))
		}
		server.Status = statusAfterContainerRecreation(server.Status, result.WasRunning)
		recreated = true

		s.log.Info("Container recreated for server %s (proxy: %q -> %q, listener: %s -> %s)",
			server.Name, oldProxyHostname, hostname, oldProxyListenerID, listenerID)
	}

	// Recreation already persisted the container identity and recovery status
	// through the narrow store seam. Persist only the completion status here:
	// a whole-row save could overwrite a routing claim made after this
	// request's claim while the container was being replaced.
	if recreated {
		if err := s.store.UpdateServerStatus(ctx, server.ID, server.Status); err != nil {
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("container was recreated but routing status could not be saved: %w", err))
		}
	}

	// Add/update new route if proxy is enabled. A route the listener did not
	// accept is a failure, not a success message: the stored row already names
	// the new target, so report the mismatch and let the editor retry instead
	// of claiming the routing took effect.
	if hostname != "" && s.proxyManager != nil {
		if err := s.proxyManager.UpdateServerRoute(server); err != nil {
			cause := fmt.Errorf("proxy listener did not apply routing %q on listener %s: %w", hostname, listenerID, err)
			if !needsRecreation && !recreated {
				return nil, connect.NewError(connect.CodeUnavailable,
					s.restoreRoutingClaim(ctx, server.ID, hostname, listenerID, oldProxyHostname, oldProxyListenerID, cause))
			}
			return nil, connect.NewError(connect.CodeUnavailable, cause)
		}
		if s.config.Proxy.Enabled {
			route, ok := s.proxyManager.GetRoutes()[hostname]
			if !ok || route == nil || route.ServerID != server.ID {
				cause := fmt.Errorf("proxy listener did not report a route for %q on listener %s", hostname, listenerID)
				if !needsRecreation && !recreated {
					return nil, connect.NewError(connect.CodeUnavailable,
						s.restoreRoutingClaim(ctx, server.ID, hostname, listenerID, oldProxyHostname, oldProxyListenerID, cause))
				}
				return nil, connect.NewError(connect.CodeUnavailable, cause)
			}
		}
	}

	return connect.NewResponse(&v1.UpdateServerRoutingResponse{
		Status:          "Routing updated successfully",
		Hostname:        hostname,
		ProxyListenerId: listenerID,
	}), nil
}

// resolveRoutingTarget performs the hostname shape check, global claim
// pre-check and default-listener resolution shared by the immediate and staged
// routing paths. It does not write; the caller still claims.
func (s *ProxyService) resolveRoutingTarget(ctx context.Context, server *storage.Server, rawHostname, rawListenerID string) (string, string, error) {
	hostname := strings.TrimSpace(strings.ToLower(rawHostname))
	if hostname != "" {
		// A server may already store a hostname this rule refuses, and one with
		// an underscore still routes, so a save may leave the name unchanged.
		if hostname != strings.ToLower(server.ProxyHostname) {
			if err := routingpatch.ValidateHostname(hostname); err != nil {
				return "", "", connect.NewError(connect.CodeInvalidArgument, err)
			}
		}

		servers, err := s.store.ListServers(ctx)
		if err != nil {
			return "", "", connect.NewError(connect.CodeInternal, fmt.Errorf("failed to check hostname conflicts"))
		}
		for _, srv := range servers {
			if srv.ID != server.ID && srv.ProxyHostname == hostname {
				return "", "", connect.NewError(connect.CodeAlreadyExists, fmt.Errorf("hostname already in use by another server"))
			}
		}
	}

	listenerID := strings.TrimSpace(rawListenerID)
	if listenerID == "" && hostname != "" {
		if server.ProxyListenerID != "" {
			listenerID = server.ProxyListenerID
		} else {
			listeners, err := s.store.GetProxyListeners(ctx)
			if err == nil {
				for _, l := range listeners {
					if l.IsDefault && l.Enabled {
						listenerID = l.ID
						break
					}
				}
				if listenerID == "" {
					for _, l := range listeners {
						if l.Enabled {
							listenerID = l.ID
							break
						}
					}
				}
			}
		}
		if listenerID == "" {
			return "", "", connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("no proxy listener available"))
		}
	}

	if hostname == "" {
		listenerID = ""
	}
	return hostname, listenerID, nil
}

// StageServerRouting holds a routing transition that needs a container
// replacement in the server's existing next-restart batch. Nothing here
// touches the live route or claim: publication performs that atomically.
func (s *ProxyService) StageServerRouting(ctx context.Context, req *connect.Request[v1.StageServerRoutingRequest]) (*connect.Response[v1.StageServerRoutingResponse], error) {
	msg := req.Msg
	server, err := s.store.GetServer(ctx, msg.ServerId)
	if err != nil {
		return nil, s.readError(err, "server", "server not found")
	}
	hostname, listenerID, err := s.resolveRoutingTarget(ctx, server, msg.ProxyHostname, msg.ProxyListenerId)
	if err != nil {
		return nil, err
	}
	// The publisher validates the whole item, including a hostname that did not
	// change, so run its check here instead of failing the restart.
	if err := (routingpatch.Patch{Hostname: &hostname, ListenerID: &listenerID}).Validate(); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	plan := routingpatch.PlanFor(server.ProxyHostname, server.ProxyListenerID, hostname, listenerID)
	if !plan.HostnameChanged && !plan.ListenerChanged {
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("routing already matches the requested hostname and listener"))
	}
	if !plan.NeedsRecreation {
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("this routing change can take effect live; save it instead of scheduling a restart"))
	}

	batch, err := s.store.OpenUpdateBatch(ctx, msg.ServerId)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to read the scheduled batch: %w", err))
	}
	if batch == nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("no scheduled next-restart batch is open; add another scheduled change first"))
	}
	// These two refusals use the code and text the store gives a batch that is
	// not the reviewed one, as staged config and staged content report it.
	if msg.ExpectedBatchId != "" && msg.ExpectedBatchId != batch.ID {
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("%w: batch %s is not the reviewed batch %s", storage.ErrUpdateBatchConflict, batch.ID, msg.ExpectedBatchId))
	}
	if msg.ExpectedBatchRevision != 0 && msg.ExpectedBatchRevision != batch.Revision {
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("%w: batch %s changed since it was reviewed", storage.ErrUpdateBatchConflict, batch.ID))
	}

	patch := map[string]any{
		routingpatch.FieldHostname:   hostname,
		routingpatch.FieldListenerID: listenerID,
	}
	row, receipt, stageErr := s.store.StageServerRoutingUpdateExpectingRevisionReceipt(
		ctx, server.ID, patch, storage.UpdateWindowNextRestart, nil, 0, batch.ID, batch.Revision,
	)
	if stageErr != nil {
		switch {
		case errors.Is(stageErr, storage.ErrRoutingHostnameConflict):
			return nil, connect.NewError(connect.CodeAlreadyExists, fmt.Errorf("hostname already in use by another server"))
		case errors.Is(stageErr, storage.ErrRoutingClaimMoved):
			return nil, connect.NewError(connect.CodeAborted, fmt.Errorf("routing changed since it was reviewed: %w", stageErr))
		case errors.Is(stageErr, storage.ErrUpdateBatchConflict):
			// The store's text names the refusal. Most of them are not cured
			// by reloading the batch, so no advice is added to it.
			return nil, connect.NewError(connect.CodeFailedPrecondition, stageErr)
		case errors.Is(stageErr, storage.ErrRoutingNoChanges):
			return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("routing already matches the live hostname and listener"))
		case errors.Is(stageErr, storage.ErrRoutingWindowUnsupported):
			return nil, connect.NewError(connect.CodeFailedPrecondition, stageErr)
		default:
			return nil, connect.NewError(connect.CodeInvalidArgument, stageErr)
		}
	}

	response := &v1.StageServerRoutingResponse{
		Status:          "Routing change scheduled for the next restart; the live route is unchanged",
		BatchId:         receipt.BatchID,
		Revision:        receipt.Revision,
		Hostname:        hostname,
		ProxyListenerId: listenerID,
	}
	if row != nil {
		response.ItemId = row.ID
	} else {
		response.Status = "Routing change removed from the scheduled batch because it matches live routing"
	}
	return connect.NewResponse(response), nil
}

// confirmStoppedForRoutingRecreation mirrors the immediate Configuration
// admission policy for a routing update that will replace the container. The
// stored status is only a claim: a stale stopped row whose owning node still
// runs the container is refused, and an unreachable node cannot prove a stop.
func (s *ProxyService) confirmStoppedForRoutingRecreation(ctx context.Context, server *storage.Server) error {
	if server == nil {
		return connect.NewError(connect.CodeFailedPrecondition, errors.New("server is required"))
	}
	if server.Status != storage.StatusStopped {
		return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf(
			"server %s is %q; routing changes that recreate the container require a confirmed stop",
			server.ID, server.Status))
	}
	// A confirmed-stopped server with no container has nothing to replace.
	if server.ContainerID == "" {
		return nil
	}
	if s.pool == nil {
		return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf(
			"cannot confirm server %s is stopped: docker client pool is not configured", server.ID))
	}
	dockerCli, err := s.pool.GetClientStrict(server.NodeID)
	if err != nil || dockerCli == nil {
		if err == nil {
			err = errors.New("no Docker client available")
		}
		return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf(
			"cannot confirm server %s is stopped on node %s: %w", server.ID, server.NodeID, err))
	}
	status, err := dockerCli.GetContainerStatus(ctx, server.ContainerID)
	if err != nil {
		return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf(
			"cannot confirm server %s is stopped: %w", server.ID, err))
	}
	if status != storage.StatusStopped {
		return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf(
			"server %s is not confirmed stopped (container state %q); routing changes that recreate the container require a confirmed stop",
			server.ID, status))
	}
	return nil
}

// readError maps a failed read of one row by ID. A missing row is NotFound and
// a finished context keeps its own code, as in notFoundOrInternal. Any other
// failure is logged here and reported as a failed read without its cause.
func (s *ProxyService) readError(err error, what, notFound string) error {
	if isRecordNotFound(err) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return notFoundOrInternal(err, notFound)
	}
	s.log.Error("Failed to get %s: %v", what, err)
	return connect.NewError(connect.CodeInternal, fmt.Errorf("failed to get %s", what))
}

// routingClaimError maps the store's claim outcomes to RPC codes. A missing
// server is NotFound even though the handler read it earlier: the row can
// disappear between that read and the claim.
func routingClaimError(err error) error {
	switch {
	case errors.Is(err, storage.ErrRoutingHostnameConflict):
		return connect.NewError(connect.CodeAlreadyExists, fmt.Errorf("hostname already in use by another server"))
	case errors.Is(err, storage.ErrServerNotFound):
		return connect.NewError(connect.CodeNotFound, fmt.Errorf("server not found"))
	case errors.Is(err, storage.ErrRoutingClaimMoved):
		return connect.NewError(connect.CodeFailedPrecondition, err)
	default:
		return connect.NewError(connect.CodeInternal, fmt.Errorf("failed to claim server routing: %w", err))
	}
}

// restoreRoutingClaim compensates a definite post-claim failure with a bounded
// conditional write. It restores the pre-claim routing only while the row still
// holds this request's claimed values; a later edit or a re-claimed hostname
// wins and is reported rather than overwritten. Uncertain outcomes do not call
// this helper, leaving the claim for reconciliation.
func (s *ProxyService) restoreRoutingClaim(ctx context.Context, serverID, claimedHostname, claimedListenerID, priorHostname, priorListenerID string, cause error) error {
	restoreCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	restored, err := s.store.RestoreServerRouting(restoreCtx, serverID, claimedHostname, claimedListenerID, priorHostname, priorListenerID)
	if err != nil {
		s.log.Error("Failed to restore routing for server %s after %v: %v", serverID, cause, err)
		return errors.Join(cause, fmt.Errorf("failed to restore prior routing: %w", err))
	}
	if !restored {
		s.log.Error("Routing for server %s changed or its old hostname was reclaimed; prior routing not restored after %v", serverID, cause)
		return errors.Join(cause, errors.New("prior routing was not restored because the row changed or the hostname was reclaimed"))
	}
	return cause
}

// GetVelocitySecret retrieves or lazily auto-generates the modern forwarding secret
func (s *ProxyService) GetVelocitySecret(ctx context.Context, req *connect.Request[v1.GetVelocitySecretRequest]) (*connect.Response[v1.GetVelocitySecretResponse], error) {
	secret, err := s.store.GetSystemSetting(ctx, minecraft.SettingVelocitySecret)
	autoGen := false
	if err != nil || secret == "" {
		newSec, genErr := minecraft.GenerateVelocitySecret()
		if genErr != nil {
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to generate secret: %w", genErr))
		}
		if setErr := s.store.SetSystemSetting(ctx, minecraft.SettingVelocitySecret, newSec); setErr != nil {
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to persist secret: %w", setErr))
		}
		secret = newSec
		autoGen = true
	}

	return connect.NewResponse(&v1.GetVelocitySecretResponse{
		Secret:        secret,
		AutoGenerated: autoGen,
	}), nil
}

// RotateVelocitySecret generates a new secret (or applies a custom one) and syncs to backend Paper servers
func (s *ProxyService) RotateVelocitySecret(ctx context.Context, req *connect.Request[v1.RotateVelocitySecretRequest]) (*connect.Response[v1.RotateVelocitySecretResponse], error) {
	newSecret := req.Msg.GetCustomSecret()
	if newSecret == "" {
		generated, err := minecraft.GenerateVelocitySecret()
		if err != nil {
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to generate secret: %w", err))
		}
		newSecret = generated
	}

	if err := s.store.SetSystemSetting(ctx, minecraft.SettingVelocitySecret, newSecret); err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to save new secret: %w", err))
	}

	syncedServers := make([]string, 0)
	if req.Msg.GetSyncAllServers() {
		servers, err := s.store.ListServers(ctx)
		if err == nil {
			for _, srv := range servers {
				if srv.DataPath == "" {
					continue
				}
				// Best-effort per server: resolve the node-aware root and skip
				// servers whose storage is not reachable from the controller.
				root, rootErr := dataRootFor(ctx, s.store, srv, true)
				if rootErr != nil {
					continue
				}
				if _, syncErr := minecraft.SyncVelocitySecretToDataPath(root, newSecret); syncErr == nil {
					syncedServers = append(syncedServers, srv.ID)
				}
			}
		}
	}

	return connect.NewResponse(&v1.RotateVelocitySecretResponse{
		NewSecret:          newSecret,
		SyncedServersCount: int32(len(syncedServers)),
		SyncedServerIds:    syncedServers,
		Message:            fmt.Sprintf("Velocity secret rotated successfully and synced to %d servers", len(syncedServers)),
	}), nil
}

// SyncVelocitySecretToServer updates a specific server's config files with the active forwarding secret
func (s *ProxyService) SyncVelocitySecretToServer(ctx context.Context, req *connect.Request[v1.SyncVelocitySecretToServerRequest]) (*connect.Response[v1.SyncVelocitySecretToServerResponse], error) {
	secret, err := s.store.GetSystemSetting(ctx, minecraft.SettingVelocitySecret)
	if err != nil || secret == "" {
		newSec, genErr := minecraft.GenerateVelocitySecret()
		if genErr != nil {
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to generate secret: %w", genErr))
		}
		_ = s.store.SetSystemSetting(ctx, minecraft.SettingVelocitySecret, newSec)
		secret = newSec
	}

	server, err := s.store.GetServer(ctx, req.Msg.GetServerId())
	if err != nil {
		return nil, s.readError(err, "server", fmt.Sprintf("server not found: %s", req.Msg.GetServerId()))
	}

	root, err := dataRootFor(ctx, s.store, server, true)
	if err != nil {
		return nil, storageError(err)
	}

	updatedFile, err := minecraft.SyncVelocitySecretToDataPath(root, secret)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to sync secret to server: %w", err))
	}

	return connect.NewResponse(&v1.SyncVelocitySecretToServerResponse{
		ServerId:    server.ID,
		Success:     true,
		UpdatedFile: updatedFile,
		Message:     fmt.Sprintf("Successfully synced Velocity secret to %s", updatedFile),
	}), nil
}
