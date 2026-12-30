// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package services

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"sort"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/athNdev/carbon-panel/internal/activity"
	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/docker"
	"github.com/athNdev/carbon-panel/internal/nodescan"
	"github.com/athNdev/carbon-panel/pkg/logger"
	v1 "github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1"
	"github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1/carbonpanelv1connect"
	"google.golang.org/protobuf/types/known/timestamppb"
)

var _ carbonpanelv1connect.NodeServiceHandler = (*NodeService)(nil)

// NodeService handles Docker daemon node management RPCs
type NodeService struct {
	store *storage.Store
	pool  *docker.ClientPool
	log   *logger.Logger
	scan  func(context.Context) *v1.ScanNodesResponse
}

// NewNodeService creates a new NodeService instance
func NewNodeService(store *storage.Store, pool *docker.ClientPool, log *logger.Logger) *NodeService {
	return &NodeService{
		store: store,
		pool:  pool,
		log:   log,
		scan:  nodescan.New(store, log).Scan,
	}
}

func (s *NodeService) ScanNodes(ctx context.Context, _ *connect.Request[v1.ScanNodesRequest]) (*connect.Response[v1.ScanNodesResponse], error) {
	return connect.NewResponse(s.scan(ctx)), nil
}

// dbNodeToProto converts a database Node model to proto Node message
func dbNodeToProto(node *storage.Node) *v1.Node {
	if node == nil {
		return nil
	}

	var status v1.NodeStatus
	switch node.Status {
	case storage.NodeStatusOnline:
		status = v1.NodeStatus_NODE_STATUS_ONLINE
	case storage.NodeStatusOffline:
		status = v1.NodeStatus_NODE_STATUS_OFFLINE
	case storage.NodeStatusError:
		status = v1.NodeStatus_NODE_STATUS_ERROR
	default:
		status = v1.NodeStatus_NODE_STATUS_UNSPECIFIED
	}

	var lastHeartbeat *timestamppb.Timestamp
	if node.LastHeartbeat != nil {
		lastHeartbeat = timestamppb.New(*node.LastHeartbeat)
	}

	// Node TLS material is secret and is deliberately not copied into the
	// UI-bound proto shape. The fields stay declared for wire compatibility but
	// serialize empty; the Docker client pool reads the stored values from the
	// database directly, so server-side daemon auth is unchanged.
	// See docs/adr/0018-node-response-redaction.md.
	return &v1.Node{
		Id:                    node.ID,
		Name:                  node.Name,
		Host:                  node.Host,
		AdvertisedIp:          node.AdvertisedIP,
		TlsEnabled:            node.TLSEnabled,
		TlsSkipVerify:         node.TLSSkipVerify,
		MaxMemoryMb:           node.MaxMemoryMB,
		MaxServers:            int32(node.MaxServers),
		Enabled:               node.Enabled,
		Status:                status,
		IsLocal:               node.IsLocal,
		StorageRoot:           node.StorageRoot,
		ControllerStorageRoot: node.ControllerStorageRoot,
		LastHeartbeat:         lastHeartbeat,
		CreatedAt:             timestamppb.New(node.CreatedAt),
		UpdatedAt:             timestamppb.New(node.UpdatedAt),
		AllocatedMemoryMb:     node.AllocatedMemoryMB,
		ServerCount:           int32(node.ServerCount),
		RunningCount:          int32(node.RunningCount),
		TotalMemoryMb:         node.TotalMemoryMB,
		AvailableMemoryMb:     node.AvailableMemoryMB,
	}
}

func (s *NodeService) populateNodeMemory(ctx context.Context, node *storage.Node, protoNode *v1.Node) {
	if protoNode == nil || node == nil {
		return
	}
	var totalMem int64
	if s.pool != nil {
		probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		if hostMem, err := s.pool.GetHostMemoryMB(probeCtx, node.ID); err == nil && hostMem > 0 {
			totalMem = hostMem
		}
	}

	if totalMem > 0 {
		protoNode.TotalMemoryMb = totalMem
	}

	effectiveLimit := protoNode.MaxMemoryMb
	if effectiveLimit == 0 && protoNode.TotalMemoryMb > 0 {
		effectiveLimit = protoNode.TotalMemoryMb
	}
	if effectiveLimit > 0 {
		avail := effectiveLimit - protoNode.AllocatedMemoryMb
		if avail < 0 {
			avail = 0
		}
		protoNode.AvailableMemoryMb = avail
	}
}

// ListNodes lists all nodes along with resource allocation stats
func (s *NodeService) ListNodes(ctx context.Context, req *connect.Request[v1.ListNodesRequest]) (*connect.Response[v1.ListNodesResponse], error) {
	nodes, err := s.store.ListNodesWithStats(ctx)
	if err != nil {
		s.log.Error("Failed to list nodes: %v", err)
		return nil, connect.NewError(connect.CodeInternal, errors.New("failed to list nodes"))
	}

	protoNodes := make([]*v1.Node, 0, len(nodes))
	for _, node := range nodes {
		pNode := dbNodeToProto(node)
		s.populateNodeMemory(ctx, node, pNode)
		protoNodes = append(protoNodes, pNode)
	}

	return connect.NewResponse(&v1.ListNodesResponse{
		Nodes: protoNodes,
	}), nil
}

// GetNode retrieves a single node by ID with stats
func (s *NodeService) GetNode(ctx context.Context, req *connect.Request[v1.GetNodeRequest]) (*connect.Response[v1.GetNodeResponse], error) {
	msg := req.Msg
	if msg.Id == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("node ID is required"))
	}

	node, err := s.store.GetNode(ctx, msg.Id)
	if err != nil {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("node not found"))
	}

	mem, count, running, err := s.store.GetNodeStats(ctx, node.ID)
	if err == nil {
		node.AllocatedMemoryMB = mem
		node.ServerCount = count
		node.RunningCount = running
	}

	pNode := dbNodeToProto(node)
	s.populateNodeMemory(ctx, node, pNode)

	return connect.NewResponse(&v1.GetNodeResponse{
		Node: pNode,
	}), nil
}

// CreateNode creates a new remote node
func (s *NodeService) CreateNode(ctx context.Context, req *connect.Request[v1.CreateNodeRequest]) (*connect.Response[v1.CreateNodeResponse], error) {
	msg := req.Msg
	if msg.Name == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("node name is required"))
	}
	if msg.Host == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("node host is required"))
	}
	if err := validateNodeHost(msg.Host); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}

	node := &storage.Node{
		Name:                  msg.Name,
		Host:                  msg.Host,
		AdvertisedIP:          msg.AdvertisedIp,
		TLSCACert:             msg.TlsCaCert,
		TLSCert:               msg.TlsCert,
		TLSKey:                msg.TlsKey,
		TLSEnabled:            msg.TlsEnabled,
		TLSSkipVerify:         msg.TlsSkipVerify,
		MaxMemoryMB:           msg.MaxMemoryMb,
		MaxServers:            int(msg.MaxServers),
		Enabled:               msg.Enabled,
		Status:                storage.NodeStatusOffline,
		IsLocal:               isLocalDockerHost(msg.Host),
		StorageRoot:           msg.StorageRoot,
		ControllerStorageRoot: msg.ControllerStorageRoot,
	}

	if err := s.store.CreateNode(ctx, node); err != nil {
		s.log.Error("Failed to create node: %v", err)
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to create node: %w", err))
	}

	writeAudit(ctx, s.store, s.log, auditFields{
		Event:      activity.EventNodeCreate,
		SubjectTyp: "node",
		SubjectID:  node.ID,
	}, map[string]any{
		"name":        node.Name,
		"is_local":    node.IsLocal,
		"tls_enabled": node.TLSEnabled,
		"enabled":     node.Enabled,
	})

	if node.Enabled && s.pool != nil {
		go func() {
			_, _ = s.pool.PingNode(context.Background(), node.ID)
		}()
	}

	return connect.NewResponse(&v1.CreateNodeResponse{
		Node: dbNodeToProto(node),
	}), nil
}

// applyNodeEdit sets what the request asks for on the node and returns the
// names of the fields that it changed.
func applyNodeEdit(node *storage.Node, msg *v1.UpdateNodeRequest) (changed []string, hostOrTLSChanged, tlsCredentialChanged, storageChanged bool) {
	if msg.Name != nil && *msg.Name != node.Name {
		node.Name = *msg.Name
		changed = append(changed, "name")
	}
	if msg.Host != nil && *msg.Host != node.Host {
		node.Host = *msg.Host
		hostOrTLSChanged = true
		changed = append(changed, "host")
	}
	if msg.AdvertisedIp != nil && *msg.AdvertisedIp != node.AdvertisedIP {
		node.AdvertisedIP = *msg.AdvertisedIp
		changed = append(changed, "advertised_ip")
	}
	// Empty TLS strings mean "unchanged", not "clear". Read responses are
	// redacted, so an edit form that echoes the response back sends empty cert
	// and key fields; treating those as a clear would silently destroy stored
	// credentials and invalidate every cached pool client. A non-empty value is
	// required to replace credentials. See docs/adr/0018-node-response-redaction.md.
	if msg.TlsCaCert != nil && *msg.TlsCaCert != "" && *msg.TlsCaCert != node.TLSCACert {
		node.TLSCACert = *msg.TlsCaCert
		hostOrTLSChanged, tlsCredentialChanged = true, true
		changed = append(changed, "tls_ca_cert")
	}
	if msg.TlsCert != nil && *msg.TlsCert != "" && *msg.TlsCert != node.TLSCert {
		node.TLSCert = *msg.TlsCert
		hostOrTLSChanged, tlsCredentialChanged = true, true
		changed = append(changed, "tls_cert")
	}
	if msg.TlsKey != nil && *msg.TlsKey != "" && *msg.TlsKey != node.TLSKey {
		node.TLSKey = *msg.TlsKey
		hostOrTLSChanged, tlsCredentialChanged = true, true
		changed = append(changed, "tls_key")
	}
	if msg.TlsEnabled != nil && *msg.TlsEnabled != node.TLSEnabled {
		node.TLSEnabled = *msg.TlsEnabled
		hostOrTLSChanged = true
		changed = append(changed, "tls_enabled")
	}
	if msg.TlsSkipVerify != nil && *msg.TlsSkipVerify != node.TLSSkipVerify {
		node.TLSSkipVerify = *msg.TlsSkipVerify
		hostOrTLSChanged = true
		changed = append(changed, "tls_skip_verify")
	}
	if msg.MaxMemoryMb != nil && *msg.MaxMemoryMb != node.MaxMemoryMB {
		node.MaxMemoryMB = *msg.MaxMemoryMb
		changed = append(changed, "max_memory_mb")
	}
	if msg.MaxServers != nil && int(*msg.MaxServers) != node.MaxServers {
		node.MaxServers = int(*msg.MaxServers)
		changed = append(changed, "max_servers")
	}
	if msg.Enabled != nil && *msg.Enabled != node.Enabled {
		node.Enabled = *msg.Enabled
		changed = append(changed, "enabled")
	}
	if msg.StorageRoot != nil && *msg.StorageRoot != node.StorageRoot {
		node.StorageRoot = *msg.StorageRoot
		storageChanged = true
		changed = append(changed, "storage_root")
	}
	if msg.ControllerStorageRoot != nil && *msg.ControllerStorageRoot != node.ControllerStorageRoot {
		node.ControllerStorageRoot = *msg.ControllerStorageRoot
		storageChanged = true
		changed = append(changed, "controller_storage_root")
	}

	sort.Strings(changed)
	return changed, hostOrTLSChanged, tlsCredentialChanged, storageChanged
}

// UpdateNode updates an existing node's configuration
func (s *NodeService) UpdateNode(ctx context.Context, req *connect.Request[v1.UpdateNodeRequest]) (*connect.Response[v1.UpdateNodeResponse], error) {
	msg := req.Msg
	if msg.Id == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("node ID is required"))
	}

	node, err := s.store.GetNode(ctx, msg.Id)
	if err != nil {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("node not found"))
	}

	// This can ask a name server, so it cannot wait until the row is locked.
	if msg.Host != nil && *msg.Host != node.Host {
		if err := validateNodeHost(*msg.Host); err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
	}

	var changed []string
	var hostOrTLSChanged, tlsCredentialChanged, storageChanged bool
	observedCreation := node.CreatedAt
	node, err = s.store.EditNode(ctx, msg.Id, func(node *storage.Node) ([]string, error) {
		if !node.CreatedAt.Equal(observedCreation) {
			return nil, storage.ErrNodeUpdateConflict
		}
		changed, hostOrTLSChanged, tlsCredentialChanged, storageChanged = applyNodeEdit(node, msg)
		return changed, nil
	})
	if err != nil {
		if errors.Is(err, storage.ErrNodeNotFound) {
			return nil, connect.NewError(connect.CodeNotFound, errors.New("node not found"))
		}
		if errors.Is(err, storage.ErrManagedNodeEndpointReadOnly) {
			return nil, connect.NewError(connect.CodeFailedPrecondition, err)
		}
		if errors.Is(err, storage.ErrNodeUpdateConflict) {
			return nil, connect.NewError(connect.CodeAborted, err)
		}
		s.log.Error("Failed to update node: %v", err)
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to update node: %w", err))
	}

	writeAudit(ctx, s.store, s.log, auditFields{
		Event:      activity.EventNodeUpdate,
		SubjectTyp: "node",
		SubjectID:  node.ID,
	}, map[string]any{
		"changed_fields":           strings.Join(changed, ","),
		"tls_credentials_replaced": tlsCredentialChanged,
		"endpoint_generation":      node.EndpointGeneration,
	})

	if (hostOrTLSChanged || storageChanged) && s.pool != nil {
		_ = s.pool.RemoveNode(node.ID)
	}

	mem, count, running, err := s.store.GetNodeStats(ctx, node.ID)
	if err == nil {
		node.AllocatedMemoryMB = mem
		node.ServerCount = count
		node.RunningCount = running
	}

	return connect.NewResponse(&v1.UpdateNodeResponse{
		Node: dbNodeToProto(node),
	}), nil
}

// DeleteNode removes a remote node if no servers/modules are assigned to it
func (s *NodeService) DeleteNode(ctx context.Context, req *connect.Request[v1.DeleteNodeRequest]) (*connect.Response[v1.DeleteNodeResponse], error) {
	msg := req.Msg
	if msg.Id == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("node ID is required"))
	}

	if s.pool != nil {
		_ = s.pool.RemoveNode(msg.Id)
	}

	var properties map[string]any
	if node, err := s.store.GetNode(ctx, msg.Id); err == nil && node != nil {
		properties = map[string]any{
			"name":        node.Name,
			"is_local":    node.IsLocal,
			"tls_enabled": node.TLSEnabled,
		}
	}

	if err := s.store.DeleteNode(ctx, msg.Id); err != nil {
		s.log.Error("Failed to delete node %s: %v", msg.Id, err)
		return nil, connect.NewError(connect.CodeFailedPrecondition, err)
	}

	writeAudit(ctx, s.store, s.log, auditFields{
		Event:      activity.EventNodeDelete,
		SubjectTyp: "node",
		SubjectID:  msg.Id,
	}, properties)

	return connect.NewResponse(&v1.DeleteNodeResponse{
		Success: true,
	}), nil
}

// PingNode tests connectivity to the specified Docker node
func (s *NodeService) PingNode(ctx context.Context, req *connect.Request[v1.PingNodeRequest]) (*connect.Response[v1.PingNodeResponse], error) {
	msg := req.Msg
	if msg.Id == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("node ID is required"))
	}

	// Verify node exists
	if _, err := s.store.GetNode(ctx, msg.Id); err != nil {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("node %s not found: %w", msg.Id, err))
	}

	if s.pool == nil {
		return connect.NewResponse(&v1.PingNodeResponse{
			Success:   false,
			Message:   "docker client pool not initialized",
			Status:    v1.NodeStatus_NODE_STATUS_ERROR,
			LatencyMs: 0,
		}), nil
	}

	start := time.Now()
	_, err := s.pool.PingNode(ctx, msg.Id)
	latency := time.Since(start).Milliseconds()

	if err != nil {
		return connect.NewResponse(&v1.PingNodeResponse{
			Success:   false,
			Message:   err.Error(),
			Status:    v1.NodeStatus_NODE_STATUS_OFFLINE,
			LatencyMs: latency,
		}), nil
	}

	return connect.NewResponse(&v1.PingNodeResponse{
		Success:   true,
		Message:   "Node is online",
		Status:    v1.NodeStatus_NODE_STATUS_ONLINE,
		LatencyMs: latency,
	}), nil
}

// validateNodeHost rejects Docker daemon endpoints that would make the panel
// connect to an unintended target. Docker hosts are unix sockets, tcp://, or
// ssh://; loopback and RFC1918 addresses are legitimate (local socket and
// homelab nodes) but link-local/metadata and unspecified addresses are not.
func validateNodeHost(host string) error {
	allowedSchemes := []string{"unix", "tcp", "http", "https", "ssh", "npipe"}
	scheme := ""
	rest := host
	if idx := strings.Index(host, "://"); idx != -1 {
		scheme = strings.ToLower(host[:idx])
		rest = host[idx+3:]
	}

	switch scheme {
	case "unix", "npipe":
		if rest == "" {
			return fmt.Errorf("node host %q is missing a socket path", host)
		}
		return nil
	case "tcp", "http", "https", "ssh":
		// fall through to address validation below
	default:
		if scheme == "" {
			return fmt.Errorf("node host %q is missing a scheme (expected one of %s)", host, strings.Join(allowedSchemes, ", "))
		}
		return fmt.Errorf("node host scheme %q is not allowed (expected one of %s)", scheme, strings.Join(allowedSchemes, ", "))
	}

	// Strip optional credentials (ssh://user@host).
	if at := strings.LastIndex(rest, "@"); at != -1 {
		rest = rest[at+1:]
	}
	// Strip a trailing path (tcp://host:2375/foo).
	if slash := strings.IndexAny(rest, "/?"); slash != -1 {
		rest = rest[:slash]
	}

	hostname := rest
	if h, _, err := net.SplitHostPort(rest); err == nil {
		hostname = h
	}
	hostname = strings.Trim(hostname, "[]")
	if hostname == "" {
		return fmt.Errorf("node host %q has no address", host)
	}

	if ip := net.ParseIP(hostname); ip != nil {
		if err := validateNodeIP(ip); err != nil {
			return fmt.Errorf("node host %q is not allowed: %w", host, err)
		}
		return nil
	}

	// Refuse numeric spellings before any lookup: whether they resolve
	// depends on the platform resolver (see isNumericHostSpelling).
	if isNumericHostSpelling(hostname) {
		return fmt.Errorf("node host %q uses a non-standard numeric address %q; write it as a dotted-decimal IPv4 address (for example 10.0.0.5) or a bracketed IPv6 literal (for example [fd00::5])", host, hostname)
	}

	ips, err := lookupNodeHostIP(hostname)
	if err != nil {
		return fmt.Errorf("node host %q cannot be resolved: %w", host, err)
	}
	for _, ip := range ips {
		if err := validateNodeIP(ip); err != nil {
			return fmt.Errorf("node host %q resolves to a disallowed address: %w", host, err)
		}
	}
	return nil
}

// lookupNodeHostIP resolves a node hostname that is not an IP literal. It is
// a variable so tests can substitute a controlled resolver; production uses
// net.LookupIP, which may consult local sources (such as the hosts file) as
// well as DNS.
var lookupNodeHostIP = net.LookupIP

// isNumericHostSpelling is a lexical check for numeric-looking IPv4 forms. It
// reports whether hostname, which net.ParseIP has already rejected, has the
// shape of the inet_aton grammar as a whole: one to four dot-separated parts,
// each all decimal digits or 0x/0X followed by at least one hex digit, with
// or without one trailing dot. Examples are hex (0x7f000001), a single
// integer (2130706433), shorthand (127.1) and leading-zero octets
// (0177.0.0.1). It does not check numeric ranges or whether each part is valid
// in its base; any such shape is refused.
//
// Hosts of this shape are refused before lookup because some platform
// resolvers (the macOS system resolver, glibc getaddrinfo) parse them as
// addresses while Go's built-in resolver treats them as names, so the result
// would depend on the platform. A name with any non-numeric part, such as
// nas.0xbeef or 10.0.0.5.nip.io, is left to normal hostname resolution.
func isNumericHostSpelling(hostname string) bool {
	name := strings.TrimSuffix(hostname, ".")
	if name == "" {
		return false
	}
	parts := strings.Split(name, ".")
	if len(parts) > 4 {
		return false
	}
	for _, part := range parts {
		if !isNumericAddressPart(part) {
			return false
		}
	}
	return true
}

// isNumericAddressPart reports whether part is one inet_aton component: all
// decimal digits, or 0x/0X followed by at least one hex digit.
func isNumericAddressPart(part string) bool {
	digits, base := part, "0123456789"
	if len(part) >= 2 && part[0] == '0' && (part[1] == 'x' || part[1] == 'X') {
		digits, base = part[2:], "0123456789abcdefABCDEF"
	}
	if digits == "" {
		return false
	}
	for _, r := range digits {
		if !strings.ContainsRune(base, r) {
			return false
		}
	}
	return true
}

// validateNodeIP allows loopback (a locally exposed Docker daemon) and RFC1918
// (homelab nodes) while refusing link-local/metadata, unspecified and multicast
// addresses. utils.ValidateIP is stricter than Docker nodes need (it always
// refuses loopback), so the policy lives here.
func validateNodeIP(ip net.IP) error {
	if ip == nil {
		return errors.New("invalid IP address")
	}
	if ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() {
		return fmt.Errorf("link-local address %s is prohibited", ip)
	}
	if ip.IsUnspecified() {
		return fmt.Errorf("unspecified address %s is prohibited", ip)
	}
	if ip.IsMulticast() {
		return fmt.Errorf("multicast address %s is prohibited", ip)
	}
	return nil
}

// isLocalDockerHost reports whether a node's Docker host is the controller's
// own daemon: a unix socket or a loopback TCP address. Local daemons share the
// controller's filesystem, which is what makes direct archive restore sound;
// remote daemons need node-aware storage first (see requireLocalRestoreStorage).
func isLocalDockerHost(host string) bool {
	h := strings.TrimSpace(host)
	if strings.HasPrefix(h, "unix://") {
		return true
	}
	u, err := url.Parse(h)
	if err != nil {
		return false
	}
	if u.Hostname() == "localhost" {
		return true
	}
	if ip := net.ParseIP(u.Hostname()); ip != nil {
		return ip.IsLoopback()
	}
	return false
}
