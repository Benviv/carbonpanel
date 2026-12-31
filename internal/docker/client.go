// SPDX-License-Identifier: MIT AND MPL-2.0
// This file includes DiscoPanel material under the MIT License,
// Copyright (c) 2025 Nicholas W. Heyer. The MIT license text is in LICENSE
// and still applies to that inherited material.
// Maintainer changes are licensed under the Mozilla Public License, v. 2.0.
// If a copy of the MPL was not distributed with this file, You can obtain
// one at https://mozilla.org/MPL/2.0/.

package docker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	models "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/hostmount"
	"github.com/athNdev/carbon-panel/internal/minecraft"
	"github.com/athNdev/carbon-panel/internal/nodestorage"
	"github.com/athNdev/carbon-panel/pkg/files"
	"github.com/athNdev/carbon-panel/pkg/logger"
	v1 "github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1"
	"github.com/athNdev/carbon-panel/pkg/runtimeprofile"
	"github.com/athNdev/carbon-panel/pkg/utils"
	"github.com/containerd/errdefs"
	stdcopy "github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"
)

// parseDNSAddrs converts DNS server address strings to netip.Addr values for
// container.HostConfig.DNS. Entries that fail to parse are skipped: the daemon
// would reject the whole create call for one bad address, and an empty result
// falls back to the daemon default.
func parseDNSAddrs(servers []string) []netip.Addr {
	addrs := make([]netip.Addr, 0, len(servers))
	for _, s := range servers {
		if addr, err := netip.ParseAddr(strings.TrimSpace(s)); err == nil {
			addrs = append(addrs, addr)
		}
	}
	return addrs
}

const (
	// Docker images manifest URL from itzg/docker-minecraft-server repo
	dockerImagesURL = "https://raw.githubusercontent.com/itzg/docker-minecraft-server/refs/heads/master/images.json"

	// Cache for 1 hour
	dockerImagesCacheDuration = time.Hour

	// Default Minecraft server port inside containers
	DefaultMinecraftPort = 25565

	// Default RCON port inside containers
	DefaultRCONPort = 25575

	// Offset added to game port for RCON host binding
	RCONPortOffset = 10

	// defaultAPITimeout bounds a single Docker API call when the caller has no
	// deadline of its own. Without it, a daemon that blackholes connections
	// (e.g. a node whose TCP endpoint is filtered) blocks the caller until the
	// OS-level connect timeout — long past the panel's HTTP write timeout — and
	// the client sees the connection dropped ("socket hang up") instead of an
	// error response.
	defaultAPITimeout = 5 * time.Second

	// negotiationTimeout bounds the eager API-version ping performed by
	// NewAPIClient. Kept short so a client built for an unresponsive node adds
	// little latency before the caller's own bounded request runs.
	negotiationTimeout = 3 * time.Second

	// recreateRestoreTimeout bounds each step that puts the old container back
	// after a failed recreation, or that removes the container that is not kept.
	// These steps go on when the caller has left.
	recreateRestoreTimeout = 90 * time.Second
)

// boundedCall applies defaultAPITimeout to ctx unless the caller already
// supplied a deadline (or cancellation), in which case that budget wins.
// Long-running operations (image pulls, container start/stop, log/exec
// streaming) pass an explicit context and are therefore unaffected.
func boundedCall(ctx context.Context) (context.Context, context.CancelFunc) {
	if _, ok := ctx.Deadline(); ok {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, defaultAPITimeout)
}

// NewAPIClient creates a Docker API client and negotiates the API version
// eagerly, with a bounded ping, before returning it.
//
// The SDK's lazy negotiation (client.WithAPIVersionNegotiation) runs that ping
// while holding negotiateLock — a plain, non-cancellable mutex. One unreachable
// daemon therefore blocks every subsequent caller of that client until the OS
// connect timeout, regardless of their own deadlines, which is what turns a
// single dead node into "socket hang up" on unrelated RPCs. Negotiating here
// keeps that lock off the request path entirely; callers must not pass
// client.WithAPIVersionNegotiation, or the SDK re-enters the lazy path whenever
// this eager ping fails.
func NewAPIClient(opts ...client.Opt) (*client.Client, error) {
	return NewAPIClientContext(context.Background(), opts...)
}

// NewAPIClientContext carries the caller's lifetime through eager negotiation.
// A canceled construction closes its client rather than caching a live handle.
func NewAPIClientContext(parent context.Context, opts ...client.Opt) (*client.Client, error) {
	if err := parent.Err(); err != nil {
		return nil, err
	}
	cli, err := client.New(opts...)
	if err != nil {
		return nil, err
	}

	ctx, cancel := context.WithTimeout(parent, negotiationTimeout)
	defer cancel()

	ping, err := cli.Ping(ctx, client.PingOptions{NegotiateAPIVersion: true})
	if cancelErr := parent.Err(); cancelErr != nil {
		return nil, errors.Join(cancelErr, cli.Close())
	}
	if err != nil {
		// Leave the client at its default API version; requests still fail
		// fast with their own bounded contexts rather than hanging.
		return cli, nil
	}
	_ = ping

	return cli, nil
}

func applyContainerHardening(hostConfig *container.HostConfig) {
	pidsLimit := int64(512)
	hostConfig.CapDrop = []string{"ALL"}
	// The itzg entrypoint starts as root to prepare /data, then uses gosu to
	// drop to minecraft. Keep only the capabilities that bootstrap requires.
	hostConfig.CapAdd = minecraftBootstrapCapabilities()
	hostConfig.SecurityOpt = []string{"no-new-privileges:true"}
	hostConfig.PidsLimit = &pidsLimit
}

func minecraftBootstrapCapabilities() []string {
	return runtimeprofile.MinecraftBootstrapCapabilities()
}

// DefaultRestartPolicy is the Docker restart policy applied to every
// Carbon Panel container. "on-failure:5" lets the daemon re-attempt
// crashed containers up to 5 times while honouring an explicit
// operator /stop (exit 0) — desired-state authority stays with the
// panel's reconciler which self-heals missing containers.
// Pinned by TestDefaultRestartPolicy — change deliberately.
var DefaultRestartPolicy = container.RestartPolicy{
	Name:              "on-failure",
	MaximumRetryCount: 5,
}

type ContainerStats struct {
	CPUPercent  float64 `json:"cpu_percent"`
	MemoryUsage float64 `json:"memory_usage"` // in MB
	MemoryLimit float64 `json:"memory_limit"` // in MB
}

type DockerImageTag struct {
	Tag           string   `json:"tag"`           // Docker tag name (e.g., "latest", "java21", etc.)
	Java          string   `json:"java"`          // Java version number
	Distribution  string   `json:"distribution"`  // Linux distribution (ubuntu, alpine, oracle)
	JVM           string   `json:"jvm"`           // JVM type (hotspot, graalvm)
	Architectures []string `json:"architectures"` // Supported architectures
	Deprecated    bool     `json:"deprecated"`    // Whether this tag is deprecated
	LTS           bool     `json:"lts"`           // Whether this is an LTS version
	JDK           bool     `json:"jdk"`           // Whether this includes JDK
	Notes         string   `json:"notes"`         // Additional notes about the tag
}

// Cached docker images data
type dockerImagesCache struct {
	mu            sync.RWMutex
	images        []DockerImageTag
	lastFetchTime time.Time
}

var dockerCache = &dockerImagesCache{}

// TranslateToHostPath converts a path this process sees into the path the
// Docker daemon understands.
//
// The mapping is resolved once at startup from the panel's own container mounts
// (see internal/hostmount), so no environment variable has to restate the
// volume mapping. A process that has not resolved one keeps the historical
// environment fallback; when nothing is configured the path is returned
// unchanged, which is correct for a panel running directly on the host.
func TranslateToHostPath(containerPath string) string {
	return hostmount.Translate(containerPath)
}

// bindSource translates a bind source for the daemon this client talks to.
// A node that declares a storage root sees its own layout (ADR 0005): paths
// under the server data root map to the node-side storage root. Other
// daemons keep the panel-in-container translation. ok reports whether the
// source can be represented on the daemon at all: sources outside the server
// data root cannot be mapped onto a node with its own storage layout.
func (c *Client) bindSource(serverDataPath, source string) (string, bool) {
	if c.nodeStorage.IsLocal || c.nodeStorage.StorageRoot == "" {
		return TranslateToHostPath(source), true
	}
	if _, ok := relativeBindSource(serverDataPath, source); !ok {
		return source, false
	}
	return nodestorage.NodePath(c.nodeStorage, serverDataPath, source), true
}

func relativeBindSource(serverDataPath, source string) (string, bool) {
	rel, err := filepath.Rel(serverDataPath, source)
	return rel, serverDataPath != "" && source != "" && err == nil && filepath.IsLocal(rel)
}

// prepareServerDataDirs creates the server data directory and its work temp on
// a filesystem this process can actually see.
//
// A local node and a remote node with no declared storage layout use the panel
// path directly (the historical behavior). A remote node on shared storage is
// visible through the controller's mount of that storage, so the mapped
// controller-side path is the one to create — creating the node-side path
// would only put an unrelated directory on the panel host. Storage that lives
// only on the node has no controller-visible path; the container mount creates
// the tree there, and creation is skipped rather than guessed.
func (c *Client) prepareServerDataDirs(serverDataPath string) error {
	if c.nodeStorage.IsLocal || (c.nodeStorage.StorageRoot == "" && c.nodeStorage.ControllerStorageRoot == "") {
		// A remote daemon does not share this process's filesystem. Creating
		// the panel-side path would only make an unrelated directory and
		// would also make a data root look measurable when the controller
		// cannot actually see the daemon's world. Docker's CreateMountpoint
		// owns the bind source on that node.
		if c.IsRemote() {
			return nil
		}
		if err := os.MkdirAll(serverDataPath, 0755); err != nil {
			return fmt.Errorf("failed to create server data directory: %w", err)
		}
		if err := ensureServerWorkTemp(serverDataPath); err != nil {
			return fmt.Errorf("failed to create server work temp directory: %w", err)
		}
		return nil
	}

	if nodestorage.RequiresRemoteTransport(c.nodeStorage) {
		// Docker creates the bind source and work temp on the remote node.
		return nil
	}
	visiblePath, err := nodestorage.EnsureDataRoot(c.nodeStorage, serverDataPath)
	if err == nil {
		err = ensureServerWorkTemp(visiblePath)
	}
	if errors.Is(err, os.ErrPermission) || errors.Is(err, syscall.EROFS) {
		// A verified controller view may be read-only. The owning daemon can
		// prepare the directory on its writable view of the same export.
		_, verifyErr := nodestorage.MapDataPath(c.nodeStorage, serverDataPath)
		return verifyErr
	}
	return err
}

// worldQuotaRoot returns the controller-visible directory whose measured bytes
// are compared with storage.world_quota_mb. The daemon bind source is not
// necessarily visible to this process (a containerised panel sees the volume
// mount, not the host path; a remote node sees its own storage root), so
// measuring the bind source returns zero and silently disables admission.
// Local, legacy and identical-path clients measure the server data path as
// this process sees it; only a node with its own storage layout (a non-empty
// StorageRoot, as in bindSource) is mapped through the controller's mount. A
// root that is not visible is reported as unknown so the quota fails closed
// instead of admitting a world it did not measure.
func (c *Client) worldQuotaRoot(server *models.Server) (string, bool) {
	if c == nil || server == nil || strings.TrimSpace(server.DataPath) == "" {
		return "", false
	}
	root := server.DataPath
	if node := c.nodeStorage; !node.IsLocal && (node.StorageRoot != "" || node.ControllerStorageRoot != "") {
		mapped, err := nodestorage.MapDataPath(node, server.DataPath)
		if err != nil {
			return "", false
		}
		root = mapped
	}
	info, err := os.Stat(root)
	if err != nil || !info.IsDir() {
		return "", false
	}
	return root, true
}

// Fetches the docker images manifest from itzg
func fetchDockerImages() ([]DockerImageTag, error) {
	// Check cache first
	dockerCache.mu.RLock()
	if len(dockerCache.images) > 0 && time.Since(dockerCache.lastFetchTime) < dockerImagesCacheDuration {
		images := dockerCache.images
		dockerCache.mu.RUnlock()
		return images, nil
	}
	dockerCache.mu.RUnlock()

	// Fetch new manifest. Resolve the host with address-family fallback so a
	// resolved but unreachable IPv6 address cannot block a working IPv4 route.
	client := &http.Client{
		Timeout:   10 * time.Second,
		Transport: utils.NewFamilyFallbackTransport(),
	}

	resp, err := client.Get(dockerImagesURL)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch docker images manifest: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("failed to fetch docker images manifest: status code %d", resp.StatusCode)
	}

	var images []DockerImageTag
	if err := json.NewDecoder(resp.Body).Decode(&images); err != nil {
		return nil, fmt.Errorf("failed to decode docker images manifest: %w", err)
	}

	// Update cache
	dockerCache.mu.Lock()
	dockerCache.images = images
	dockerCache.lastFetchTime = time.Now()
	dockerCache.mu.Unlock()

	return images, nil
}

// Gets ideal docker tag for a given Minecraft version + mod loader
func GetOptimalDockerTag(mcVersion string, modLoader models.ModLoader, preferGraalVM bool) string {
	javaVersion := GetRequiredJavaVersion(mcVersion, modLoader)
	if javaVersion == "0" || javaVersion == "" {
		// Could not determine Java version, use stable
		return "stable"
	}

	// Fetch Docker images from API
	images, err := fetchDockerImages()
	if err != nil {
		// Could not fetch Docker images, use stable
		return "stable"
	}

	// Find matching tag
	for _, tag := range images {
		if tag.Java == javaVersion && !tag.Deprecated {
			if preferGraalVM && strings.Contains(tag.Tag, "graalvm") {
				return tag.Tag
			}
			// Return first matching non-special tag (not graalvm, alpine, or jdk)
			if !strings.Contains(tag.Tag, "graalvm") && !strings.Contains(tag.Tag, "alpine") && !strings.Contains(tag.Tag, "jdk") {
				return tag.Tag
			}
		}
	}

	// No matching tag found, construct one
	return fmt.Sprintf("java%s", javaVersion)
}

// Gets required Java version for a Minecraft version
func GetRequiredJavaVersion(mcVersion string, modLoader models.ModLoader) string {
	// Fetch the Java version from the Minecraft version metadata
	javaVersion, err := minecraft.GetJavaVersion(mcVersion)
	if err != nil {
		// If we can't determine the Java version, return 0 to indicate error
		return "0"
	}
	return javaVersion
}

type ClientConfig struct {
	APIVersion      string
	NetworkName     string
	NetworkMTU      int
	RegistryURL     string
	DNS             string
	Labels          map[string]string
	EnableRateLimit bool
	RateLimitPerMin int
	RateLimitBurst  int
	ProxyEnabled    bool
	// InstallationID identifies this controller installation. It is written to
	// every managed container so reconciliation and name-conflict handling can
	// distinguish this panel from another installation sharing a daemon.
	InstallationID string
	// ContainerWritableMB caps the container writable layer on a writable
	// root. It never bounds a bind-mounted world and is ignored when the root
	// is read-only.
	ContainerWritableMB int64
	// WorldQuotaMB refuses create when measured world bytes meet or exceed
	// this many mebibytes. 0 disables. Not a daemon or xfs world quota.
	WorldQuotaMB int64
	// RequirePinnedImages makes the runtime preflight fatal for an unpinned
	// Minecraft image. It is the docker.require_pinned_digests opt-in; the
	// default keeps mutable tags working.
	RequirePinnedImages bool
}

type ContainerLogStreamer interface {
	StartStreaming(containerID string) error
	StopStreaming(containerID string)
	MigrateSubscribers(oldContainerID, newContainerID string)
	RemoveContainer(containerID string)
}

type Client struct {
	docker      *client.Client
	config      ClientConfig
	host        string
	logStreamer ContainerLogStreamer
	log         *logger.Logger
	firewall    *FirewallManager
	// pulls coalesces concurrent pulls of one reference on this client.
	pulls imagePulls
	// gameStop overrides the rcon-cli stop used before Docker's timeout.
	// Production leaves it nil.
	gameStop func(ctx context.Context, containerID string) error
	// nodeStorage is the owning node's storage mapping (ADR 0005). A node
	// that declares a storage root sees bind sources in its own layout.
	nodeStorage nodestorage.NodeInfo
	// endpointGeneration is the generation of the node row this client was
	// built from. Zero on a client that was not built from a node row.
	endpointGeneration int64
}

// NodeEndpoint identifies the remote node row this client was built from, so a
// caller can tell which daemon answered it after the row has changed. It is
// empty for the controller's own client and for a node marked local.
func (c *Client) NodeEndpoint() (nodeID string, generation int64) {
	if c.nodeStorage.IsLocal {
		return "", 0
	}
	return c.nodeStorage.ID, c.endpointGeneration
}

// IsRemote reports whether this client talks to a Docker daemon whose
// filesystem is not the panel process's filesystem. Remote daemons create bind
// sources through Docker's mount handling; the panel must not create a same-
// named directory locally and accidentally treat it as server storage.
func (c *Client) IsRemote() bool {
	if c == nil {
		return false
	}
	host := strings.ToLower(strings.TrimSpace(c.host))
	return strings.HasPrefix(host, "tcp://") ||
		strings.HasPrefix(host, "ssh://") ||
		strings.HasPrefix(host, "http://") ||
		strings.HasPrefix(host, "https://")
}

// Auto manage streams at the client level when set
func (c *Client) SetLogStreamer(ls ContainerLogStreamer) {
	c.logStreamer = ls
}

func (c *Client) GetConfig() ClientConfig {
	if c == nil {
		return ClientConfig{}
	}
	return c.config
}

// SetProxyEnabled toggles the proxy mode for port isolation and proxy routing
func (c *Client) SetProxyEnabled(enabled bool) {
	if c == nil {
		return
	}
	c.config.ProxyEnabled = enabled
}

// isProxyServer determines if a server should be treated as proxied:
// proxy must be enabled globally, the server must have a proxy hostname,
// and it must be attached to a proxy listener (ProxyPort > 0) or use internal port 0.
func (c *Client) isProxyServer(server *models.Server) bool {
	if server == nil {
		return false
	}
	return c.config.ProxyEnabled && server.ProxyHostname != "" && (server.ProxyPort > 0 || server.Port == 0)
}

// detectHostMTU discovers the minimum MTU across active non-loopback, non-virtual
// network interfaces on the host. Returns 0 if unable to detect or if all interfaces
// are standard/virtual.
func detectHostMTU() int {
	ifaces, err := net.Interfaces()
	if err != nil {
		return 0
	}
	minMTU := 0
	for _, iface := range ifaces {
		if iface.Flags&net.FlagLoopback != 0 || iface.Flags&net.FlagUp == 0 {
			continue
		}
		name := strings.ToLower(iface.Name)
		if strings.HasPrefix(name, "docker") || strings.HasPrefix(name, "br-") ||
			strings.HasPrefix(name, "veth") || strings.HasPrefix(name, "flannel") ||
			strings.HasPrefix(name, "cni") {
			continue
		}
		if iface.MTU > 0 {
			if minMTU == 0 || iface.MTU < minMTU {
				minMTU = iface.MTU
			}
		}
	}
	return minMTU
}

func NewClient(host string, log *logger.Logger, config ...ClientConfig) (*Client, error) {
	opts := []client.Opt{
		client.FromEnv,
	}

	// Apply API version if provided
	if len(config) > 0 && config[0].APIVersion != "" {
		opts = append(opts, client.WithAPIVersion(config[0].APIVersion))
	}

	if host != "" && host != "unix:///var/run/docker.sock" {
		opts = append(opts, client.WithHost(host))
	}

	docker, err := NewAPIClient(opts...)
	if err != nil {
		return nil, fmt.Errorf("failed to create docker client: %w", err)
	}

	c := &Client{docker: docker, host: host, log: log}
	if len(config) > 0 {
		c.config = config[0]
	} else {
		// Set defaults
		c.config = ClientConfig{
			NetworkName:     "carbon-panel-network",
			EnableRateLimit: true,
			RateLimitPerMin: 10,
			RateLimitBurst:  20,
		}
	}
	c.firewall = NewFirewallManager(log, c.config.EnableRateLimit, c.config.RateLimitPerMin, c.config.RateLimitBurst)

	return c, nil
}

// noteFirewall records that a requested DOCKER-USER rule was not applied.
// Container creation still proceeds. A nil error means the rule is in place
// or the feature is turned off.
func (c *Client) noteFirewall(port int, what string, err error) {
	if err == nil || c == nil || c.log == nil {
		return
	}
	c.log.Warn("%s for port %d was not applied: %v", what, port, err)
}

// GetFirewallManager returns the firewall manager for DOCKER-USER rules
func (c *Client) GetFirewallManager() *FirewallManager {
	return c.firewall
}

func (c *Client) Close() error {
	if c == nil || c.docker == nil {
		return nil
	}
	return c.docker.Close()
}

// SelfMounts reports the mounts of the container this process is running in,
// so startup can work out where the daemon sees the data directory without an
// operator-maintained environment variable.
//
// A nil slice with a nil error means this process is not a container the daemon
// knows about, which is the normal case for a panel running on the host.
func (c *Client) SelfMounts(ctx context.Context) ([]hostmount.Mount, error) {
	if c == nil || c.docker == nil {
		return nil, nil
	}
	hostname, err := os.Hostname()
	if err != nil || strings.TrimSpace(hostname) == "" {
		return nil, nil
	}

	ctx, cancel := boundedCall(ctx)
	defer cancel()

	inspectResult, err := c.docker.ContainerInspect(ctx, hostname, client.ContainerInspectOptions{})
	if err != nil {
		if errdefs.IsNotFound(err) {
			// Not running in a container the daemon manages.
			return nil, nil
		}
		return nil, fmt.Errorf("inspect this container to read its mounts: %w", err)
	}

	mounts := make([]hostmount.Mount, 0, len(inspectResult.Container.Mounts))
	for _, m := range inspectResult.Container.Mounts {
		mounts = append(mounts, hostmount.Mount{
			Kind:        mountKind(m.Type),
			Source:      m.Source,
			Destination: m.Destination,
			RW:          m.RW,
		})
	}
	return mounts, nil
}

// mountKind maps the daemon's mount type onto the hostmount vocabulary.
func mountKind(t mount.Type) hostmount.Kind {
	switch t {
	case mount.TypeBind:
		return hostmount.KindBind
	case mount.TypeVolume:
		return hostmount.KindVolume
	case mount.TypeTmpfs:
		return hostmount.KindTmpfs
	default:
		return hostmount.Kind(string(t))
	}
}

// GetDockerClient returns the underlying Docker client
func (c *Client) GetDockerClient() *client.Client {
	return c.docker
}

// DaemonID is the Docker daemon id reported by Info. An empty id is an error
// so a caller cannot accept an unnamed daemon.
func (c *Client) DaemonID(ctx context.Context) (string, error) {
	if c == nil || c.docker == nil {
		return "", fmt.Errorf("docker client is nil")
	}
	ctx, cancel := boundedCall(ctx)
	defer cancel()
	result, err := c.docker.Info(ctx, client.InfoOptions{})
	if err != nil {
		return "", fmt.Errorf("failed to read Docker daemon id: %w", err)
	}
	id := strings.TrimSpace(result.Info.ID)
	if id == "" {
		return "", fmt.Errorf("docker daemon reported an empty id")
	}
	return id, nil
}

// Ping checks connectivity to the Docker daemon
func (c *Client) Ping(ctx context.Context) (client.PingResult, error) {
	if c == nil || c.docker == nil {
		return client.PingResult{}, fmt.Errorf("docker client is nil")
	}
	ctx, cancel := boundedCall(ctx)
	defer cancel()
	return c.docker.Ping(ctx, client.PingOptions{})
}

// HostMemoryMB returns the memory visible to the Docker daemon. Callers use
// this as a hard upper bound when a node has no operator-configured capacity.
func (c *Client) HostMemoryMB(ctx context.Context) (int64, error) {
	if c == nil || c.docker == nil {
		return 0, fmt.Errorf("docker client is nil")
	}
	ctx, cancel := boundedCall(ctx)
	defer cancel()
	result, err := c.docker.Info(ctx, client.InfoOptions{})
	if err != nil {
		return 0, fmt.Errorf("failed to inspect Docker host memory: %w", err)
	}
	if result.Info.MemTotal <= 0 {
		return 0, fmt.Errorf("docker host reported no available memory capacity")
	}
	return result.Info.MemTotal / (1024 * 1024), nil
}

// DaemonEnforcement reads /info and reports which limits the daemon can apply.
func (c *Client) DaemonEnforcement(ctx context.Context) (DaemonEnforcement, error) {
	if c == nil || c.docker == nil {
		return DaemonEnforcement{}, fmt.Errorf("docker client is nil")
	}
	ctx, cancel := boundedCall(ctx)
	defer cancel()
	result, err := c.docker.Info(ctx, client.InfoOptions{})
	if err != nil {
		return DaemonEnforcement{}, fmt.Errorf("failed to inspect Docker daemon: %w", err)
	}
	return DescribeDaemonEnforcement(result.Info), nil
}

// ApplyDiskQuota sets a container storage size limit when the storage driver
// supports it (overlay2 size opt). diskMB <= 0 disables the limit.
func ApplyDiskQuota(hostConfig *container.HostConfig, diskMB int64) {
	if hostConfig == nil || diskMB <= 0 {
		return
	}
	if hostConfig.StorageOpt == nil {
		hostConfig.StorageOpt = map[string]string{}
	}
	hostConfig.StorageOpt["size"] = fmt.Sprintf("%dM", diskMB)
}

// ApplyOverrides applies DockerOverrides to container and host configs
func ApplyOverrides(overrides *v1.DockerOverrides, config *container.Config, hostConfig *container.HostConfig) {
	if overrides == nil {
		return
	}

	// Apply environment variable overrides
	if len(overrides.GetEnvironment()) > 0 {
		for key, value := range overrides.GetEnvironment() {
			if key == writableRootfsEnv || strings.EqualFold(key, skipNsswitchConfEnv) {
				continue
			}
			config.Env = append(config.Env, fmt.Sprintf("%s=%s", key, value))
		}
	}

	// Apply additional volume mounts
	for _, vol := range overrides.GetVolumes() {
		mountType := mount.Type(vol.GetType())
		if mountType == "" {
			mountType = mount.TypeBind
		}
		hostConfig.Mounts = append(hostConfig.Mounts, mount.Mount{
			Type:     mountType,
			Source:   vol.GetSource(),
			Target:   vol.GetTarget(),
			ReadOnly: vol.GetReadOnly(),
		})
	}

	// Apply restart policy override
	if overrides.GetRestartPolicy() != "" {
		hostConfig.RestartPolicy = container.RestartPolicy{
			Name: container.RestartPolicyMode(overrides.GetRestartPolicy()),
		}
	}

	// Apply resource limits
	if overrides.GetCpuLimit() > 0 {
		hostConfig.NanoCPUs = int64(overrides.GetCpuLimit() * 1e9)
	}
	if overrides.GetCpusetCpus() != "" {
		hostConfig.CpusetCpus = overrides.GetCpusetCpus()
	}
	if overrides.GetMemoryLimit() > 0 {
		memBytes := overrides.GetMemoryLimit() * 1024 * 1024
		hostConfig.Memory = memBytes
		// MINE-128: Maintain 0-swap (MemorySwap == Memory) to prevent JVM GC latency collapse
		hostConfig.MemorySwap = memBytes
	}

	// Apply additional labels. A reserved key can still be on a server stored
	// before create refused it, so leave it out here as well.
	for key, value := range overrides.GetLabels() {
		if !isReservedLabelKey(key) {
			config.Labels[key] = value
		}
	}

	// Apply capabilities
	if len(overrides.GetCapAdd()) > 0 {
		hostConfig.CapAdd = append(append([]string(nil), overrides.GetCapAdd()...), minecraftBootstrapCapabilities()...)
	}
	if len(overrides.GetCapDrop()) > 0 {
		hostConfig.CapDrop = overrides.GetCapDrop()
	}

	// Apply devices
	for _, device := range overrides.GetDevices() {
		parts := strings.Split(device, ":")
		if len(parts) >= 2 {
			hostConfig.Devices = append(hostConfig.Devices, container.DeviceMapping{
				PathOnHost:        parts[0],
				PathInContainer:   parts[1],
				CgroupPermissions: "rwm",
			})
		}
	}

	// Apply extra hosts
	if len(overrides.GetExtraHosts()) > 0 {
		hostConfig.ExtraHosts = overrides.GetExtraHosts()
	}

	// Apply security settings
	hostConfig.Privileged = overrides.GetPrivileged()
	// A stored read_only=true keeps the root read-only. The zero value must
	// not clear the Minecraft default applied by applyServerRootfs.
	if overrides.GetReadOnly() {
		hostConfig.ReadonlyRootfs = true
	}
	if len(overrides.GetSecurityOpt()) > 0 {
		// Merge instead of replace so no-new-privileges survives a custom
		// seccomp or AppArmor profile. ValidateDockerSecurityOpts refuses a
		// conflicting value before this runs.
		hostConfig.SecurityOpt = mergeSecurityOpts(hostConfig.SecurityOpt, overrides.GetSecurityOpt())
	}

	// Apply PIDs limit (fork bomb guard)
	if overrides.GetPidsLimit() > 0 {
		pids := overrides.GetPidsLimit()
		hostConfig.PidsLimit = &pids
	}

	// Apply SHM size
	if overrides.GetShmSize() > 0 {
		hostConfig.ShmSize = overrides.GetShmSize()
	}

	// Apply user
	if overrides.GetUser() != "" {
		config.User = overrides.GetUser()
	}

	// Apply working directory
	if overrides.GetWorkingDir() != "" {
		config.WorkingDir = overrides.GetWorkingDir()
	}

	// Apply entrypoint
	if len(overrides.GetEntrypoint()) > 0 {
		config.Entrypoint = overrides.GetEntrypoint()
	}

	// Apply command
	if len(overrides.GetCommand()) > 0 {
		config.Cmd = overrides.GetCommand()
	}

	// Apply network mode override
	if overrides.GetNetworkMode() != "" {
		hostConfig.NetworkMode = container.NetworkMode(overrides.GetNetworkMode())
	}

	// Apply DNS override
	if len(overrides.GetDns()) > 0 {
		hostConfig.DNS = parseDNSAddrs(overrides.GetDns())
	}
}

// applyServerRootfs is the Minecraft container filesystem default.
// The root is read-only and /tmp is a 64 MiB noexec tmpfs. Modpack
// downloads, extracts, and native-library work go to /data/.tmp on the
// world bind, which is the disk with room and is not mounted noexec.
// Images that must write outside /data (unpacking into /opt or /usr, for
// example) set CARBON_WRITABLE_ROOTFS=1. That key is an elevated Docker
// override.
func applyServerRootfs(hostConfig *container.HostConfig, config *container.Config, overrides *v1.DockerOverrides) {
	if hostConfig.Tmpfs == nil {
		hostConfig.Tmpfs = map[string]string{}
	}
	if _, ok := hostConfig.Tmpfs["/tmp"]; !ok {
		hostConfig.Tmpfs["/tmp"] = "rw,noexec,nosuid,size=64m"
	}
	hostConfig.ReadonlyRootfs = !wantsWritableRootfs(overrides)
	// The itzg image normally rewrites /etc/nsswitch.conf during startup.
	// That file is on the read-only container root, and the image provides an
	// explicit switch to skip this optional rewrite.
	filteredEnv := config.Env[:0]
	for _, env := range config.Env {
		if !strings.HasPrefix(strings.ToUpper(env), skipNsswitchConfEnv+"=") {
			filteredEnv = append(filteredEnv, env)
		}
	}
	config.Env = append(filteredEnv, skipNsswitchConfEnv+"=TRUE")
	applyServerWorkTemp(config, hostConfig)
	// The base /data bind is writable. A read-only /data override is left in
	// place so runtimeprofile refuses it before create instead of silently
	// widening the mount and letting the bootstrap fail later.
}

// validateServerPorts rejects out-of-range container-side ports before any
// daemon contact. network.Port is built from uint16, so an unchecked value
// would truncate to the wrong port; the old string-keyed maps failed loudly
// at the daemon instead. Host-side ports stay strings and are still
// validated by the daemon.
func validateServerPorts(server *models.Server) error {
	gamePort := server.Port
	if server.ProxyHostname != "" && (server.ProxyPort > 0 || server.Port == 0) {
		gamePort = DefaultMinecraftPort
	}
	if gamePort < 1 || gamePort > 65535 {
		return fmt.Errorf("invalid container port %d: must be 1-65535", gamePort)
	}
	if rconPort := server.Port + RCONPortOffset; rconPort < 1 || rconPort > 65535 {
		return fmt.Errorf("invalid RCON host port %d: must be 1-65535", rconPort)
	}
	for _, port := range server.AdditionalPorts {
		if port == nil {
			continue
		}
		if cp := int(port.GetContainerPort()); cp < 1 || cp > 65535 {
			return fmt.Errorf("invalid additional container port %d: must be 1-65535", cp)
		}
		if hp := int(port.GetHostPort()); hp < 1 || hp > 65535 {
			return fmt.Errorf("invalid additional host port %d: must be 1-65535", hp)
		}
	}
	return nil
}

// additionalPortHostIP is the address Docker publishes an extra port on.
// A proxied server keeps extra ports on loopback unless the operator marks
// the port public. An unproxied server stays on every interface, matching
// the game port.
func additionalPortHostIP(useProxy, exposePublic bool) string {
	if !useProxy || exposePublic {
		return "0.0.0.0"
	}
	return "127.0.0.1"
}

// AdditionalPortHostIP is the host address Docker publishes an extra port on.
func AdditionalPortHostIP(useProxy, exposePublic bool) string {
	return additionalPortHostIP(useProxy, exposePublic)
}

// additionalPortBindings is the host publish map for extra ports. Invalid
// container ports are skipped; CreateContainer has already rejected them.
func additionalPortBindings(ports []*v1.AdditionalPort, useProxy bool) network.PortMap {
	out := network.PortMap{}
	for _, port := range ports {
		if port == nil {
			continue
		}
		protocol := port.GetProtocol()
		if protocol == "" {
			protocol = "tcp"
		}
		key, err := network.ParsePort(fmt.Sprintf("%d/%s", port.GetContainerPort(), protocol))
		if err != nil {
			continue
		}
		out[key] = []network.PortBinding{{
			HostIP:   netip.MustParseAddr(additionalPortHostIP(useProxy, port.GetExposePublic())),
			HostPort: fmt.Sprintf("%d", port.GetHostPort()),
		}}
	}
	return out
}

// serverImageName resolves the Docker image for a server: an explicit tag
// when configured, otherwise the loader/version-derived itzg image.
func serverImageName(server *models.Server) (string, error) {
	if server == nil {
		return "", errors.New("server is required")
	}
	if strings.TrimSpace(server.DockerImage) == "" {
		return getDockerImage(server.ModLoader, server.MCVersion), nil
	}
	return ResolveServerImage(server.DockerImage)
}

// ensureServerImage makes the server's image available on the daemon (MINE-125).
// If the image is already present locally, the remote registry check is
// skipped to avoid blocking / stalling during 'Creating' state on network
// latency or Docker Hub rate limits. A pull is not success until the daemon
// reports the image present.
func (c *Client) ensureServerImage(ctx context.Context, server *models.Server) (string, string, error) {
	imageName, err := serverImageName(server)
	if err != nil {
		return "", "", err
	}
	return c.ensureImageWithDigest(ctx, imageName)
}

func (c *Client) CreateContainer(ctx context.Context, server *models.Server, serverConfig *models.ServerConfig) (string, error) {
	// Validate container-side ports before touching the daemon: the new
	// SDK's network.Port is built from uint16, so unchecked values would
	// truncate to the wrong port instead of failing loudly (as the old
	// string-keyed maps did at the daemon). This also covers legacy rows
	// that predate RPC-side range checks.
	if err := validateServerPorts(server); err != nil {
		return "", err
	}

	imageName, err := serverImageName(server)
	if err != nil {
		return "", err
	}

	// Ensure image is available locally before creating container (MINE-125).
	if _, err = c.ensureImage(ctx, imageName); err != nil {
		return "", err
	}

	// Build environment variables
	env := buildEnvFromConfig(serverConfig)
	// A pinned loader build lives on the server row, not in the config blob,
	// because it describes the container's identity the way the Minecraft
	// version does.
	env = append(env, loaderVersionEnv(server)...)

	// Determine container port - proxy servers always use default port internally
	useProxy := c.isProxyServer(server)
	containerPort := server.Port
	if useProxy {
		containerPort = DefaultMinecraftPort
		// Override SERVER_PORT env var for proxy servers
		filtered := make([]string, 0, len(env))
		for _, e := range env {
			if !strings.HasPrefix(e, "SERVER_PORT=") {
				filtered = append(filtered, e)
			}
		}
		env = append(filtered, fmt.Sprintf("SERVER_PORT=%d", DefaultMinecraftPort))
	}

	c.log.Debug("Creating container for server %s with image %s", server.ID, imageName)

	// Build exposed ports
	tcpPort := func(num int) (network.Port, bool) {
		if num < 1 || num > 65535 {
			c.log.Error("Invalid container port %d, skipping expose", num)
			return network.Port{}, false
		}
		p, ok := network.PortFrom(uint16(num), network.TCP)
		if !ok {
			c.log.Error("Invalid container port %d, skipping expose", num)
		}
		return p, ok
	}
	protoPort := func(num int, protocol string) (network.Port, bool) {
		if num < 1 || num > 65535 {
			c.log.Error("Invalid container port %d/%s, skipping expose", num, protocol)
			return network.Port{}, false
		}
		p, err := network.ParsePort(fmt.Sprintf("%d/%s", num, protocol))
		if err != nil {
			c.log.Error("Invalid container port %d/%s, skipping expose: %v", num, protocol, err)
			return network.Port{}, false
		}
		return p, true
	}
	exposedPorts := network.PortSet{}
	if p, ok := tcpPort(containerPort); ok {
		exposedPorts[p] = struct{}{}
	}
	if p, ok := tcpPort(DefaultRCONPort); ok {
		exposedPorts[p] = struct{}{}
	}
	for _, port := range server.AdditionalPorts {
		protocol := port.GetProtocol()
		if protocol == "" {
			protocol = "tcp"
		}
		if p, ok := protoPort(int(port.GetContainerPort()), protocol); ok {
			exposedPorts[p] = struct{}{}
		}
	}

	// Build port bindings
	bindTCP := func(hostIP string, hostPort int) []network.PortBinding {
		return []network.PortBinding{
			{HostIP: netip.MustParseAddr(hostIP), HostPort: fmt.Sprintf("%d", hostPort)},
		}
	}
	portBindings := network.PortMap{}
	bindGamePort := func(hostIP string) {
		if p, ok := tcpPort(containerPort); ok {
			portBindings[p] = bindTCP(hostIP, server.Port)
		}
	}
	bindRCONPort := func() {
		if p, ok := tcpPort(DefaultRCONPort); ok {
			portBindings[p] = bindTCP("127.0.0.1", server.Port+RCONPortOffset)
		}
	}
	if !useProxy {
		// Bind game port to public host interfaces (0.0.0.0)
		bindGamePort("0.0.0.0")
		// Bind RCON to localhost only
		bindRCONPort()

		// Apply DOCKER-USER iptables rate limiting & SYN flood protection (MINE-9)
		if c.firewall != nil && server.Port > 0 {
			_ = c.firewall.RemoveProxyPortIsolation(ctx, server.Port)
			c.noteFirewall(server.Port, "DOCKER-USER rate limiting", c.firewall.ApplyPortRateLimiting(ctx, server.Port, c.config.RateLimitPerMin, c.config.RateLimitBurst))
		}
	} else {
		// Automatic Proxy Port Isolation Guard (MINE-13):
		// When routed through Velocity/proxy, bind server container port strictly to loopback (127.0.0.1)
		// so external players cannot bypass Velocity by connecting directly to the server's backend port.
		if server.Port > 0 {
			bindGamePort("127.0.0.1")
		}
		// Bind RCON to localhost only
		bindRCONPort()

		// Apply DOCKER-USER iptables proxy port isolation guard
		if c.firewall != nil && server.Port > 0 {
			_ = c.firewall.RemovePortRateLimiting(ctx, server.Port, c.config.RateLimitPerMin, c.config.RateLimitBurst)
			c.noteFirewall(server.Port, "DOCKER-USER proxy isolation", c.firewall.ApplyProxyPortIsolation(ctx, server.Port))
		}
	}
	// Add additional port bindings. Proxied servers stay on loopback unless
	// the port is marked public (MINE-205).
	maps.Copy(portBindings, additionalPortBindings(server.AdditionalPorts, useProxy))

	// Handle path translation for the owning node's storage layout (ADR 0005)
	// and when Carbon Panel runs in a container.
	dataPath, _ := c.bindSource(server.DataPath, server.DataPath)

	// A remote daemon owns the bind source path. Creating it in the panel
	// process would only create an unrelated local directory with the same
	// name; CreateMountpoint asks Docker to create it on the target node.
	// Work temp is a subdirectory of this bind. A panel whose filesystem can
	// see the server data (same host, a translated mapping, or a controller
	// mount of the node's shared storage) pre-creates the directory with the
	// sticky mode the game user can write, using the controller-side path.
	if err := c.prepareServerDataDirs(server.DataPath); err != nil {
		return "", err
	}

	config := &container.Config{
		Image:        imageName,
		Env:          env,
		Tty:          true,
		AttachStdout: true,
		AttachStderr: true,
		ExposedPorts: exposedPorts,
		Labels: map[string]string{
			"carbon-panel.server.id":      server.ID,
			"carbon-panel.server.name":    server.Name,
			"carbon-panel.server.loader":  string(server.ModLoader),
			"carbon-panel.server.version": server.MCVersion,
			"carbon-panel.managed":        "true",
			"carbon-panel.node.id":        server.NodeID,
			"carbon-panel.schema-version": "2",
			// Opt out of generic third-party auto-updaters/healers so they
			// don't fight Carbon Panel's own container lifecycle management.
			"com.centurylinklabs.watchtower.enable": "false",
			"io.containrrr.watchtower.enable":       "false",
			"autoheal":                              "false",
			"willfarrell.autoheal":                  "false",
		},
	}
	// Stamp the installation identity so startup reconciliation and name-conflict
	// handling can tell this panel's containers apart from another installation
	// sharing the same Docker daemon.
	c.applyInstallationLabel(config.Labels)

	// Apply dynamic memory headroom & OOM-kill (exit 137) guard (MINE-4)
	alloc := utils.CalculateMemoryAllocation(server.Memory)
	containerLimitBytes := alloc.ContainerLimitBytes
	if serverConfig.MaxMemory != nil && *serverConfig.MaxMemory != "" {
		if customMaxMB, err := utils.ParseMemoryMB(*serverConfig.MaxMemory); err == nil && customMaxMB > 0 {
			_, containerLimitBytes = utils.EnsureMemoryHeadroom(customMaxMB, alloc.ContainerLimitMB)
		}
	}

	hostConfig := &container.HostConfig{
		PortBindings: portBindings,
		Mounts: []mount.Mount{
			{Type: mount.TypeBind, Source: dataPath, Target: "/data", BindOptions: &mount.BindOptions{CreateMountpoint: true}},
		},
		// MINE-122 anti-flap: restart only real crashes (non-zero exit).
		// "unless-stopped" resurrects every clean exit (code 0) — operator
		// stops, RCON stops, itzg autostop, deep-sleep stops — into infinite
		// stop→boot→stop loops. Desired-state authority stays with the
		// panel: the reconciler self-heals missing containers, and repeated
		// crashes surface as error instead of spinning forever. Operators
		// can still override via DockerOverrides (see ApplyOverrides below).
		RestartPolicy: container.RestartPolicy{Name: "on-failure", MaximumRetryCount: 5},
		Resources: container.Resources{
			// MINE-128: 0-swap policy (MemorySwap == Memory).
			// Minecraft game servers suffer severe GC freeze and watchdog tick stalls
			// if JVM heap pages swap out to disk. Disabling swap enforces deterministic
			// memory limits and host stability while preventing failures on hosts without
			// swap limit cgroups. Off-heap headroom is safely guaranteed by EnsureMemoryHeadroom /
			// CalculateMemoryAllocation.
			Memory:     containerLimitBytes,
			MemorySwap: containerLimitBytes,
		},
		LogConfig: container.LogConfig{
			Type:   "json-file",
			Config: map[string]string{"max-size": "10m", "max-file": "3"},
		},
	}
	applyContainerHardening(hostConfig)

	// Apply global DNS from config
	if c.config.DNS != "" {
		hostConfig.DNS = parseDNSAddrs([]string{c.config.DNS})
	}

	// Apply global labels from config
	if c.config.Labels != nil {
		maps.Copy(config.Labels, c.config.Labels)
	}

	// Apply docker overrides with confinement re-validation (SEC-1)
	if server.DockerOverrides != nil {
		if err := ValidateDockerOverridesConfinement(server.DockerOverrides, ServerOverrideSafeRoots(server.DataPath)...); err != nil {
			return "", fmt.Errorf("invalid docker overrides for container creation: %w", err)
		}
	}
	ApplyOverrides(server.DockerOverrides, config, hostConfig)
	applyServerRootfs(hostConfig, config, server.DockerOverrides)

	// Qualify daemon capabilities once, before the create path decides whether
	// the configured writable-layer cap can actually be enforced. The same
	// snapshot feeds the runtime profile below.
	var enforcement *DaemonEnforcement
	if e, enfErr := c.DaemonEnforcement(ctx); enfErr != nil {
		c.log.Warn("Runtime qualification could not read Docker daemon capabilities: %v", enfErr)
	} else {
		enforcement = &e
	}

	// A writable-layer cap only applies to a writable root. A read-only root
	// cannot grow, and the world is a bind mount either way, so setting
	// storage-opt on a read-only container would advertise a limit that can
	// never take effect.
	quota, quotaErr := ApplyDiskQuotaIfSupported(hostConfig, c.config.ContainerWritableMB, !hostConfig.ReadonlyRootfs, enforcement)
	if quotaErr != nil {
		return "", fmt.Errorf("server %s: %w", server.ID, quotaErr)
	}
	if quota.RequestedMB > 0 {
		c.log.Debug("Writable-layer disk quota for server %s: supported=%t applied=%t reason=%s",
			server.ID, quota.Supported, quota.Applied, quota.Reason)
	}

	// Qualify the fully-resolved configuration before the daemon is asked to
	// create anything. An unsupported image/runtime combination must fail here
	// with a specific reason instead of boot-looping in the container or
	// replacing a container that was working.
	spec := runtimeSpecFor(imageName, dataPath, server, config, hostConfig, c.config.RequirePinnedImages)
	if server != nil {
		spec.RequestedMemoryMB = int64(server.Memory)
	}
	spec.WritableLayerMB = c.config.ContainerWritableMB
	spec.WorldQuotaMB = c.config.WorldQuotaMB
	if spec.WorldQuotaMB > 0 {
		if root, ok := c.worldQuotaRoot(server); !ok {
			c.log.Warn("World quota measurement failed for server %s: world data is not visible to the controller", server.ID)
		} else if n, worldErr := files.WorldBytes(root); worldErr != nil {
			c.log.Warn("World quota measurement failed for server %s: %v", server.ID, worldErr)
		} else {
			spec.WorldBytes = n
			spec.WorldBytesKnown = true
		}
	}
	spec.Daemon = enforcement
	profile := DescribeRuntime(spec)
	for _, issue := range profile.Issues {
		if issue.Severity == RuntimeWarning {
			c.log.Warn("Runtime compatibility for server %s: %v", server.ID, issue)
		}
	}
	if err := PreflightProfile(profile); err != nil {
		return "", err
	}

	// Network configuration
	networkConfig := &network.NetworkingConfig{}
	if c.config.NetworkName != "" && hostConfig.NetworkMode == "" {
		networkConfig.EndpointsConfig = map[string]*network.EndpointSettings{
			c.config.NetworkName: {},
		}
	}

	containerName := fmt.Sprintf("carbon-panel-server-%s", server.ID)

	// Idempotent create (Wings pattern, MINE-104): before attempting creation, check whether
	// a container already claims this server's identity (deterministic name / label). If it's
	// alive, adopt it instead of creating a duplicate. If it's a stale leftover, remove it so
	// the name is free for a fresh container.
	if adoptedID, ok, err := c.preflightResolveForCreate(ctx, "server", server.ID, c.ResolveContainer); err != nil {
		return "", err
	} else if ok {
		return adoptedID, nil
	}

	containerID, err := c.createContainerWithConflictRetry(ctx, config, hostConfig, networkConfig, containerName, func() (*container.Summary, error) {
		return c.ResolveContainer(ctx, server.ID)
	}, nil)
	if err != nil {
		return "", fmt.Errorf("failed to create container: %w", err)
	}

	return containerID, nil
}

// isConflictError reports whether err represents a Docker API 409 Conflict, e.g. attempting to
// create a container whose name is already in use. Prefers the containerd errdefs helper (same
// convention already used for errdefs.IsNotFound elsewhere in this file) over string matching.
func isConflictError(err error) bool {
	return errdefs.IsConflict(err)
}

func isMissingNetworkError(err error, networkName string) bool {
	if err == nil {
		return false
	}
	if !errdefs.IsNotFound(err) {
		return false
	}
	msg := strings.ToLower(err.Error())
	if !strings.Contains(msg, "network") {
		return false
	}
	if networkName == "" {
		return true
	}
	return strings.Contains(msg, strings.ToLower(networkName))
}

// preflightResolveForCreate checks, before attempting Docker container creation, whether a
// container already exists for the given identity (server or module ID) via resolve.
//
//   - If nothing is found (ErrContainerNotResolved), returns ("", false, nil) so the caller
//     proceeds to create normally.
//   - If a container is found and looks alive (running/restarting/paused), it is adopted:
//     returns (containerID, true, nil) so the caller returns that ID instead of creating a new one.
//   - If a container is found but looks stale (created/exited/dead/removing/anything else), it is
//     force-removed so its name is free, then returns ("", false, nil) so the caller proceeds to create.
//   - Any transient resolve error (not ErrContainerNotResolved) is logged and treated as "nothing
//     found" so a resolve hiccup never blocks container creation outright.
func (c *Client) preflightResolveForCreate(ctx context.Context, kind, id string, resolve func(ctx context.Context, id string) (*container.Summary, error)) (adoptedID string, adopted bool, err error) {
	existing, resolveErr := resolve(ctx, id)
	if resolveErr != nil {
		if errors.Is(resolveErr, ErrContainerNotResolved) {
			return "", false, nil
		}
		c.log.Warn("Preflight resolve for %s %s failed, proceeding with creation attempt: %v", kind, id, resolveErr)
		return "", false, nil
	}

	if isAliveContainerState(existing.State) {
		c.log.Info("Adopting existing %s container %s (name=%v, state=%s) instead of creating a duplicate", kind, existing.ID, existing.Names, existing.State)
		return existing.ID, true, nil
	}

	c.log.Warn("Found stale %s container %s (name=%v, state=%s), removing before creating a fresh one", kind, existing.ID, existing.Names, existing.State)
	if _, rmErr := c.docker.ContainerRemove(ctx, existing.ID, client.ContainerRemoveOptions{Force: true}); rmErr != nil && !errdefs.IsNotFound(rmErr) {
		return "", false, fmt.Errorf("failed to remove stale %s container %s: %w", kind, existing.ID, rmErr)
	}
	return "", false, nil
}

// isAliveContainerState reports whether a container in this state should be adopted rather than
// treated as a stale leftover to remove.
func isAliveContainerState(state container.ContainerState) bool {
	switch state {
	case container.StateRunning, container.StateRestarting, container.StatePaused, container.StateCreated:
		return true
	default:
		return false
	}
}

// createContainerWithConflictRetry calls ContainerCreate and, on a 409 name-conflict error
// (belt-and-suspenders against a race between the preflight check and this call - e.g. another
// process created the same deterministically-named container in between), re-resolves the
// conflicting container via resolve. If an alive or created container exists, it adopts it.
// Otherwise it force-removes the stale container and retries creation.
func parseConflictingContainerID(err error) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	const marker = "is already in use by container \""
	idx := strings.Index(msg, marker)
	if idx != -1 {
		rest := msg[idx+len(marker):]
		end := strings.Index(rest, "\"")
		if end != -1 {
			return rest[:end]
		}
	}
	return ""
}

func (c *Client) createContainerWithConflictRetry(ctx context.Context, config *container.Config, hostConfig *container.HostConfig, networkConfig *network.NetworkingConfig, containerName string, resolve func() (*container.Summary, error), strictConflictLookup func() (string, error)) (string, error) {
	resp, err := c.docker.ContainerCreate(ctx, client.ContainerCreateOptions{
		Config:           config,
		HostConfig:       hostConfig,
		NetworkingConfig: networkConfig,
		Name:             containerName,
	})
	if err == nil {
		return resp.ID, nil
	}
	if isMissingNetworkError(err, c.config.NetworkName) {
		c.log.Warn("Docker network %q missing during container create (%v); ensuring network and retrying", c.config.NetworkName, err)
		if netErr := c.EnsureNetworkContext(ctx); netErr == nil {
			resp, err = c.docker.ContainerCreate(ctx, client.ContainerCreateOptions{
				Config:           config,
				HostConfig:       hostConfig,
				NetworkingConfig: networkConfig,
				Name:             containerName,
			})
			if err == nil {
				return resp.ID, nil
			}
		} else {
			err = errors.Join(err, netErr)
		}
	}
	if !isConflictError(err) {
		return "", err
	}
	if strictConflictLookup != nil {
		id, lookupErr := strictConflictLookup()
		if id != "" || lookupErr != nil {
			return id, lookupErr
		}
		return "", err
	}

	c.log.Warn("Container name %q conflicted on create (%v), resolving conflict", containerName, err)

	if conflictID := parseConflictingContainerID(err); conflictID != "" {
		inspectResult, inspectErr := c.docker.ContainerInspect(ctx, conflictID, client.ContainerInspectOptions{})
		if inspectErr == nil {
			var labels map[string]string
			if inspectResult.Container.Config != nil {
				labels = inspectResult.Container.Config.Labels
			}
			if ownErr := c.validateConflictOwnership(conflictID, labels, config.Labels); ownErr != nil {
				return "", ownErr
			}
			if inspectResult.Container.State != nil && isAliveContainerState(inspectResult.Container.State.Status) {
				c.log.Info("Adopting conflicting container %s directly from conflict error for %s", conflictID, containerName)
				return conflictID, nil
			}
			// An exited or dead container still owns the name. Adopting it
			// would skip the config this create was about to apply (MINE-104).
			c.log.Warn("Removing stale conflicting container %s for %s so create can apply the new config", conflictID, containerName)
			if _, rmErr := c.docker.ContainerRemove(ctx, conflictID, client.ContainerRemoveOptions{Force: true}); rmErr != nil && !errdefs.IsNotFound(rmErr) {
				return "", fmt.Errorf("container name %q already in use and stale container %s could not be removed: %w (original conflict: %v)", containerName, conflictID, rmErr, err)
			}
		}
	}

	if existing, resolveErr := resolve(); resolveErr == nil {
		// A 409 means the name is taken. If what holds the name is a live
		// container, adopt it rather than force-removing a running server out
		// from under it (MINE-104) — but only when it is provably ours.
		if ownErr := c.validateConflictOwnership(existing.ID, existing.Labels, config.Labels); ownErr != nil {
			return "", ownErr
		}
		if isAliveContainerState(existing.State) {
			c.log.Info("Adopting conflicting container %s (name=%s, state=%s) instead of failing", existing.ID, containerName, existing.State)
			return existing.ID, nil
		}
		if _, rmErr := c.docker.ContainerRemove(ctx, existing.ID, client.ContainerRemoveOptions{Force: true}); rmErr != nil && !errdefs.IsNotFound(rmErr) {
			return "", fmt.Errorf("container name %q already in use and stale container %s could not be removed: %w (original conflict: %v)", containerName, existing.ID, rmErr, err)
		}
	} else if !errors.Is(resolveErr, ErrContainerNotResolved) {
		c.log.Warn("Failed to resolve conflicting container %q after 409: %v", containerName, resolveErr)
	}

	resp, retryErr := c.docker.ContainerCreate(ctx, client.ContainerCreateOptions{
		Config:           config,
		HostConfig:       hostConfig,
		NetworkingConfig: networkConfig,
		Name:             containerName,
	})
	if retryErr != nil {
		if isConflictError(retryErr) {
			if existing, resolveErr := resolve(); resolveErr == nil && existing.ID != "" && isAliveContainerState(existing.State) {
				if ownErr := c.validateConflictOwnership(existing.ID, existing.Labels, config.Labels); ownErr != nil {
					return "", ownErr
				}
				c.log.Info("Adopting container %s after retry conflict on %s", existing.ID, containerName)
				return existing.ID, nil
			}
		}
		return "", retryErr
	}
	return resp.ID, nil
}

// ErrContainerNotResolved is returned by Resolve* methods when a container cannot be
// found by label or by the deterministic name convention. It signals "genuinely gone"
// (as opposed to a transient Docker API error) so callers can safely fall through to
// creating a new container.
var ErrContainerNotResolved = fmt.Errorf("no matching docker container found")

// ResolveContainer attempts to deterministically re-find the Docker container belonging
// to the given server ID, independent of any (possibly empty or stale) stored container ID.
//
// Resolution order:
//  1. ContainerList filtered by the carbon-panel.server.id label (includes stopped containers).
//  2. Fallback: ContainerInspect on the canonical deterministic name "carbon-panel-server-<id>",
//     in case the container exists but was created before labels were consistently applied,
//     or the label was somehow stripped/lost.
//
// When an installation identity is configured the label lookup is scoped to it, so a stale
// database restored from another installation cannot resolve (and operate on) that
// installation's container. Legacy containers remain reachable through the name fallback.
//
// Returns ErrContainerNotResolved (wrapped) if neither strategy finds a container. Any other
// error is a transient/unexpected Docker API failure and should NOT be treated as "not found".
func (c *Client) ResolveContainer(ctx context.Context, serverID string) (*container.Summary, error) {
	if serverID == "" {
		return nil, fmt.Errorf("resolve container: server id is empty")
	}

	ctx, cancel := boundedCall(ctx)
	defer cancel()

	containers, err := c.listServerContainers(ctx, serverID)
	if err != nil {
		return nil, err
	}
	// A container the panel has replaced but not yet removed keeps this
	// server's labels. It is a rollback artifact, not the server's current
	// container: adopting it could silently undo a recreation.
	for i := range containers {
		if !isRetainedContainerName(containers[i].Names) {
			return &containers[i], nil
		}
	}
	return c.inspectServerContainerByName(ctx, serverID)
}

func (c *Client) listServerContainers(ctx context.Context, serverID string) ([]container.Summary, error) {
	filterArgs := make(client.Filters)
	filterArgs.Add("label", fmt.Sprintf("carbon-panel.server.id=%s", serverID))
	listResult, err := c.docker.ContainerList(ctx, client.ContainerListOptions{
		All:     true,
		Filters: c.filterByInstallation(filterArgs),
	})
	if err != nil {
		return nil, fmt.Errorf("resolve container: label lookup failed: %w", err)
	}
	return listResult.Items, nil
}

func (c *Client) inspectServerContainerByName(ctx context.Context, serverID string) (*container.Summary, error) {
	name := fmt.Sprintf("carbon-panel-server-%s", serverID)
	inspectResult, err := c.docker.ContainerInspect(ctx, name, client.ContainerInspectOptions{})
	if errdefs.IsNotFound(err) {
		return nil, fmt.Errorf("%w: server %s", ErrContainerNotResolved, serverID)
	}
	if err != nil {
		return nil, fmt.Errorf("resolve container: name lookup failed: %w", err)
	}
	return inspectToSummary(inspectResult.Container), nil
}

// ErrMigrationSourceIdentity means a container other than the recorded source
// remains under the server's managed identity.
var ErrMigrationSourceIdentity = errors.New("a different source container was found")

// VerifyMigrationSourceContainer checks for unrecorded containers before a world
// copy. Unlike adoption it must also account for retained containers, which
// can be ignored here only when Docker reports that they have exited or died.
func (c *Client) VerifyMigrationSourceContainer(ctx context.Context, serverID, recordedID string) error {
	ctx, cancel := boundedCall(ctx)
	defer cancel()

	containers, err := c.listServerContainers(ctx, serverID)
	if err != nil {
		return err
	}
	for _, found := range containers {
		if found.ID != "" && found.ID == recordedID {
			continue
		}
		if isRetainedContainerName(found.Names) && (found.State == container.StateExited || found.State == container.StateDead) {
			continue
		}
		return ErrMigrationSourceIdentity
	}

	if err := c.verifyLegacyRetainedMigrationSource(ctx, serverID, recordedID); err != nil {
		return err
	}
	named, err := c.inspectServerContainerByName(ctx, serverID)
	if errors.Is(err, ErrContainerNotResolved) {
		return nil
	}
	if err != nil {
		return err
	}
	if named.ID != "" && named.ID == recordedID {
		return nil
	}
	return ErrMigrationSourceIdentity
}

// Legacy containers can lack the installation label, even after recreation
// moves them to a retained name. Check only the exact retained name family
// for this server without applying the installation label filter.
func (c *Client) verifyLegacyRetainedMigrationSource(ctx context.Context, serverID, recordedID string) error {
	name := regexp.MustCompile("^/?" + regexp.QuoteMeta(retainedContainerNamePrefix+serverID+"-") + "[0-9]+$")
	filters := make(client.Filters)
	filters.Add("name", name.String())
	listed, err := c.docker.ContainerList(ctx, client.ContainerListOptions{All: true, Filters: filters})
	if err != nil {
		return fmt.Errorf("resolve container: retained name lookup failed: %w", err)
	}
	for _, found := range listed.Items {
		if (found.ID != "" && found.ID == recordedID) || found.State == container.StateExited || found.State == container.StateDead {
			continue
		}
		for _, observedName := range found.Names {
			if name.MatchString(observedName) {
				return ErrMigrationSourceIdentity
			}
		}
	}
	return nil
}

// ResolveModuleContainer is the module-scoped analogue of ResolveContainer. It re-finds the
// Docker container belonging to a module ID via the carbon-panel.module.id label, falling back
// to the deterministic name "carbon-panel-module-<id>".
func (c *Client) ResolveModuleContainer(ctx context.Context, moduleID string) (*container.Summary, error) {
	return c.ResolveModuleContainerPreferring(ctx, moduleID, "")
}

// ResolveModuleContainerPreferring is ResolveModuleContainer with a recorded
// container id that stays preferred while it is still alive, so ports do not
// flip to a sibling labeled container.
func (c *Client) ResolveModuleContainerPreferring(ctx context.Context, moduleID, recordedID string) (*container.Summary, error) {
	if moduleID == "" {
		return nil, fmt.Errorf("resolve module container: module id is empty")
	}

	ctx, cancel := boundedCall(ctx)
	defer cancel()

	// Strategy 1: label match
	filterArgs := make(client.Filters)
	filterArgs.Add("label", fmt.Sprintf("carbon-panel.module.id=%s", moduleID))
	filterArgs = c.filterByInstallation(filterArgs)

	listResult, err := c.docker.ContainerList(ctx, client.ContainerListOptions{
		All:     true,
		Filters: filterArgs,
	})
	if err != nil {
		return nil, fmt.Errorf("resolve module container: label lookup failed: %w", err)
	}
	if picked := pickModuleContainer(listResult.Items, recordedID); picked != nil {
		return picked, nil
	}

	// Strategy 2: deterministic name fallback
	name := fmt.Sprintf("carbon-panel-module-%s", moduleID)
	inspectResult, err := c.docker.ContainerInspect(ctx, name, client.ContainerInspectOptions{})
	if err != nil {
		if errdefs.IsNotFound(err) {
			return nil, fmt.Errorf("%w: module %s", ErrContainerNotResolved, moduleID)
		}
		return nil, fmt.Errorf("resolve module container: name lookup failed: %w", err)
	}

	return inspectToSummary(inspectResult.Container), nil
}

// ListModuleContainers returns every container that carries this module's
// label within the current installation, matching the label and installation
// scope used by ResolveModuleContainerPreferring. Unlike identity resolution it
// is not trying to pick one container: it returns all matches, including a
// retained replacement, so a full delete can remove every sidecar the module
// owns without touching a foreign installation.
func (c *Client) ListModuleContainers(ctx context.Context, moduleID string) ([]string, error) {
	if strings.TrimSpace(moduleID) == "" {
		return nil, fmt.Errorf("list module containers: module id is empty")
	}

	ctx, cancel := boundedCall(ctx)
	defer cancel()

	filterArgs := make(client.Filters)
	filterArgs.Add("label", fmt.Sprintf("carbon-panel.module.id=%s", moduleID))
	filterArgs = c.filterByInstallation(filterArgs)

	listResult, err := c.docker.ContainerList(ctx, client.ContainerListOptions{
		All:     true,
		Filters: filterArgs,
	})
	if err != nil {
		return nil, fmt.Errorf("list module containers: label lookup failed: %w", err)
	}

	ids := make([]string, 0, len(listResult.Items))
	for _, item := range listResult.Items {
		if item.ID != "" {
			ids = append(ids, item.ID)
		}
	}
	return ids, nil
}

// pickModuleContainer chooses the sidecar that should be adopted when more
// than one container still carries the module label. A retained
// replaced-but-not-removed name is never the live identity. A recorded id
// that is still alive keeps its ports; otherwise the first live container
// wins so an external replace is adopted instead of the exited original.
func pickModuleContainer(items []container.Summary, recordedID string) *container.Summary {
	var recorded, live, fallback *container.Summary
	for i := range items {
		if isRetainedContainerName(items[i].Names) {
			continue
		}
		item := &items[i]
		if recordedID != "" && item.ID == recordedID {
			recorded = item
		}
		if isAliveContainerState(item.State) {
			if live == nil {
				live = item
			}
			continue
		}
		if fallback == nil {
			fallback = item
		}
	}
	if recorded != nil && isAliveContainerState(recorded.State) {
		return recorded
	}
	if live != nil {
		return live
	}
	if recorded != nil {
		return recorded
	}
	return fallback
}

// inspectToSummary adapts a ContainerInspect result into the same container.Summary shape
// returned by ContainerList, so callers of Resolve* don't need to handle two different types.
func inspectToSummary(inspect container.InspectResponse) *container.Summary {
	summary := &container.Summary{
		ID:      inspect.ID,
		Image:   inspect.Image,
		Command: "",
		Labels:  map[string]string{},
	}
	if inspect.Name != "" {
		summary.Names = []string{inspect.Name}
	}
	if inspect.Config != nil {
		summary.Image = inspect.Config.Image
		if inspect.Config.Labels != nil {
			summary.Labels = inspect.Config.Labels
		}
	}
	if inspect.State != nil {
		summary.State = container.ContainerState(inspect.State.Status)
		summary.Status = string(inspect.State.Status)
	}
	// Carry the per-network endpoint state across too. Callers that need a
	// container's address (e.g. the reconciler's route-drift check) get the same
	// view whether the container was found by label or by name fallback.
	if inspect.NetworkSettings != nil {
		summary.NetworkSettings = &container.NetworkSettingsSummary{
			Networks: inspect.NetworkSettings.Networks,
		}
	}
	return summary
}

// VerifySharedStorage checks the controller mount for this client's node.
// Restart callers can use it before stopping the running container.
func (c *Client) VerifySharedStorage() error {
	return nodestorage.VerifySharedStorage(c.nodeStorage)
}

func (c *Client) StartContainer(ctx context.Context, containerID string) error {
	if err := c.VerifySharedStorage(); err != nil {
		return err
	}
	if _, err := c.docker.ContainerStart(ctx, containerID, client.ContainerStartOptions{}); err != nil {
		if isMissingNetworkError(err, c.config.NetworkName) {
			if netErr := c.EnsureNetworkContext(ctx); netErr == nil {
				if _, retryErr := c.docker.ContainerStart(ctx, containerID, client.ContainerStartOptions{}); retryErr == nil {
					err = nil
				} else {
					err = retryErr
				}
			} else {
				err = errors.Join(err, netErr)
			}
		}
		if err != nil {
			return err
		}
	}

	// Start log streaming if configured
	if c.logStreamer != nil {
		if err := c.logStreamer.StartStreaming(containerID); err != nil {
			c.log.Warn("Failed to start log streaming for container %s: %v", containerID, err)
		}
	}

	return nil
}

// GetAllocatedHostPorts returns host ports published by running containers
// for every protocol.
func (c *Client) GetAllocatedHostPorts(ctx context.Context) (map[int]bool, error) {
	return c.AllocatedHostPorts(ctx, "")
}

// AllocatedHostPorts returns host ports published with protocol.
// protocol is "tcp" or "udp". An empty protocol includes every published port.
// A UDP publish does not occupy the same number on TCP.
func (c *Client) AllocatedHostPorts(ctx context.Context, protocol string) (map[int]bool, error) {
	if c == nil || c.docker == nil {
		return nil, nil
	}
	protocol = strings.ToLower(strings.TrimSpace(protocol))

	ctx, cancel := boundedCall(ctx)
	defer cancel()

	listResult, err := c.docker.ContainerList(ctx, client.ContainerListOptions{
		All: false,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to list containers for host ports: %w", err)
	}

	allocated := make(map[int]bool)
	for _, cont := range listResult.Items {
		for _, port := range cont.Ports {
			if port.PublicPort == 0 {
				continue
			}
			if protocol != "" && !strings.EqualFold(port.Type, protocol) {
				continue
			}
			allocated[int(port.PublicPort)] = true
		}
	}
	return allocated, nil
}

// SetRestartPolicy updates a live container's restart policy. Deep sleep sets
// "no" before stopping the JVM, and wake restores DefaultRestartPolicy.
func (c *Client) SetRestartPolicy(ctx context.Context, containerID string, policy container.RestartPolicy) error {
	if c == nil || c.docker == nil {
		return fmt.Errorf("docker client is nil")
	}
	_, err := c.docker.ContainerUpdate(ctx, containerID, client.ContainerUpdateOptions{RestartPolicy: &policy})
	if err != nil {
		return fmt.Errorf("update restart policy: %w", err)
	}
	return nil
}

// StopContainer stops a container using the default save window.
// Returns (containerFound, error). A missing container returns (false, nil).
func (c *Client) StopContainer(ctx context.Context, containerID string) (bool, error) {
	return c.StopContainerWithin(ctx, containerID, DefaultStopWindow)
}

// StopContainerWithin asks the JVM to stop, then waits window before SIGKILL.
func (c *Client) StopContainerWithin(ctx context.Context, containerID string, window time.Duration) (bool, error) {
	if c.logStreamer != nil {
		c.logStreamer.StopStreaming(containerID)
	}

	err := applyStopLadder(ctx, clientStopDriver{c: c}, containerID, window)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, errContainerGone) {
		if c.log != nil {
			c.log.Debug("Container %s not found, treating as already stopped", containerID)
		}
		return false, nil
	}
	return false, fmt.Errorf("failed to stop container: %w", err)
}

func (c *Client) RemoveContainer(ctx context.Context, containerID string) error {
	if c.logStreamer != nil {
		c.logStreamer.RemoveContainer(containerID)
	}
	_, err := c.docker.ContainerRemove(ctx, containerID, client.ContainerRemoveOptions{
		Force:         true,
		RemoveVolumes: true,
	})
	return err
}

// PauseContainer pauses all processes in the container using cgroup freezer (MINE-18)
func (c *Client) PauseContainer(ctx context.Context, containerID string) error {
	if _, err := c.docker.ContainerPause(ctx, containerID, client.ContainerPauseOptions{}); err != nil {
		return fmt.Errorf("failed to pause container %s: %w", containerID, err)
	}
	c.log.Info("Paused container %s via cgroup freezer", containerID)
	return nil
}

// UnpauseContainer resumes all processes in the container from cgroup freezer (MINE-18)
func (c *Client) UnpauseContainer(ctx context.Context, containerID string) error {
	if _, err := c.docker.ContainerUnpause(ctx, containerID, client.ContainerUnpauseOptions{}); err != nil {
		return fmt.Errorf("failed to unpause container %s: %w", containerID, err)
	}
	c.log.Info("Unpaused container %s from cgroup freezer", containerID)
	return nil
}

// Stops and starts a container with an optional delay between operations
func (c *Client) RestartContainer(ctx context.Context, containerID string, delay time.Duration) error {
	if err := c.VerifySharedStorage(); err != nil {
		return err
	}
	found, err := c.StopContainer(ctx, containerID)
	if err != nil {
		return fmt.Errorf("failed to stop container: %w", err)
	}
	if !found {
		return fmt.Errorf("%w: container %s is absent before the restart", ErrRecreatePreflight, containerID)
	}

	if delay > 0 {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
	}

	if err := c.StartContainer(ctx, containerID); err != nil {
		return fmt.Errorf("failed to start container: %w", err)
	}

	return nil
}

// ErrRecreatePreflight marks a recreation failure that happened before any
// stop, rename, create or remove request was sent. The old container is
// untouched, so callers may safely compensate staged changes.
var ErrRecreatePreflight = errors.New("container recreation preflight failed")

func recreatePreflightError(op string, err error) error {
	return fmt.Errorf("%w: %s: %w", ErrRecreatePreflight, op, err)
}

// Result of a container recreation operation
type RecreateContainerResult struct {
	// NewContainerID is the canonical container identity after the operation.
	// It is the original ID while the old container is retained — including
	// after a rollback to it — and the replacement's ID after a verified
	// cutover, or after a partial create that could not be rolled back.
	NewContainerID string
	WasRunning     bool
	// ImageID is the daemon identity of the image the replacement came up
	// with. It is empty when the old container remains the one that runs.
	ImageID string
	// RepoDigest is the registry digest of that same image, when the daemon
	// has one for the requested repository. It is not ImageID.
	RepoDigest string
}

// retainedContainerNamePrefix marks a container the panel has replaced and
// not yet removed.
const retainedContainerNamePrefix = "carbon-panel-replaced-"

// retainedContainerName is the side identity a replaced container keeps
// until the replacement is verified (OSS-230). It is unique per attempt and
// visible in the daemon so recovery can find the retained artifact.
func retainedContainerName(serverID string) string {
	return fmt.Sprintf("carbon-panel-replaced-%s-%d", serverID, time.Now().Unix())
}

// isRetainedContainerName reports whether any of a container's names is a
// retained (replaced-but-not-removed) identity. Adoption must never treat one
// as the server's container.
func isRetainedContainerName(names []string) bool {
	for _, name := range names {
		if strings.HasPrefix(strings.TrimPrefix(name, "/"), retainedContainerNamePrefix) {
			return true
		}
	}
	return false
}

// RecreateContainer replaces a server's container reversibly (OSS-230). The
// replacement is preflighted (ports and image) before the known-good
// container is touched; the old container is stopped and retained under a
// renamed identity until the replacement is created and started according to
// the preserved run intent. Any failure after that point rolls back to the
// old identity instead of leaving the server without an executable container.
func (c *Client) RecreateContainer(ctx context.Context, oldContainerID string, server *models.Server, serverConfig *models.ServerConfig) (*RecreateContainerResult, error) {
	result := &RecreateContainerResult{NewContainerID: oldContainerID}
	if err := c.VerifySharedStorage(); err != nil {
		return result, recreatePreflightError("verify shared storage", err)
	}

	// Preflight the replacement before touching the known-good container:
	// configuration and image failures leave the old container running.
	if err := validateServerPorts(server); err != nil {
		return result, recreatePreflightError("validate ports", err)
	}
	imageID, repoDigest, err := c.ensureServerImage(ctx, server)
	if err != nil {
		return result, recreatePreflightError("resolve image", err)
	}

	// restart starts the old container again if it was up. Its caller may have
	// left while it stopped, and must not leave the server down.
	restart := func() {
		if !result.WasRunning {
			return
		}
		restoreCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), recreateRestoreTimeout)
		defer cancel()
		if serr := c.StartContainer(restoreCtx, oldContainerID); serr != nil {
			c.log.Error("Failed to restart restored container %s: %v", oldContainerID, serr)
		}
	}

	// rollback restores the retained old container's name and run state. It is
	// a no-op until the old container has been retained.
	rollback := func() {}

	if oldContainerID != "" {
		inspectCtx, cancel := boundedCall(ctx)
		inspectResult, inspectErr := c.docker.ContainerInspect(inspectCtx, oldContainerID, client.ContainerInspectOptions{})
		cancel()
		if inspectErr != nil {
			if !errdefs.IsNotFound(inspectErr) {
				// An unavailable or timed-out inspect is not evidence that the
				// old container is absent. Keep its identity and do not send a
				// destructive call based on an unknown observation. The inspect
				// is read-only, so nothing was mutated and compensation is safe.
				return result, recreatePreflightError("inspect old container", inspectErr)
			}
			c.log.Debug("Container %s is already absent during recreation: %v", oldContainerID, inspectErr)
		} else {
			status := mapContainerState(inspectResult.Container.State)
			if status == models.StatusError {
				// A successful response without a usable state is still an
				// unknown observation. Preserve the known identity and require
				// reconciliation. Nothing has been mutated yet.
				return result, recreatePreflightError("inspect old container", errors.New("status is unknown"))
			}
			if status != models.StatusStopped {
				// Every other known state is up, also one that is still starting
				// or that Docker is restarting. A paused container cannot be
				// retained reliably until StopContainer unpauses it. Preserve
				// paused intent as not-running: its replacement should remain
				// stopped rather than unexpectedly start.
				result.WasRunning = status != models.StatusPaused
				if _, err := c.StopContainer(ctx, oldContainerID); err != nil {
					// It can have stopped all the same: Docker refuses to kill
					// one that has just exited.
					restart()
					// The original container remains the only known identity
					// when stop fails. Return it so callers do not drop a
					// still-live container reference while recording the error.
					return result, fmt.Errorf("failed to stop container: %w", err)
				}
			}

			// Retain the stopped old container under a side identity so the
			// replacement can be rolled back until cutover is verified. The
			// canonical name is freed for the replacement.
			restoreName := strings.TrimPrefix(inspectResult.Container.Name, "/")
			if restoreName == "" {
				restoreName = fmt.Sprintf("carbon-panel-server-%s", server.ID)
			}
			if _, err := c.docker.ContainerRename(ctx, oldContainerID, client.ContainerRenameOptions{NewName: retainedContainerName(server.ID)}); err != nil {
				restart()
				return result, fmt.Errorf("failed to retain old container: %w", err)
			}
			rollback = func() {
				renameCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), recreateRestoreTimeout)
				defer cancel()
				if _, rerr := c.docker.ContainerRename(renameCtx, oldContainerID, client.ContainerRenameOptions{NewName: restoreName}); rerr != nil {
					c.log.Error("Failed to restore name of retained container %s: %v", oldContainerID, rerr)
				}
				restart()
			}
		}
	}

	// Create the replacement; it takes the canonical name again.
	newContainerID, err := c.CreateContainer(ctx, server, serverConfig)
	if err != nil {
		rollback()
		return result, fmt.Errorf("failed to create container: %w", err)
	}

	// remove removes the container that is not kept, also when the caller has left.
	remove := func(containerID string) error {
		removeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), recreateRestoreTimeout)
		defer cancel()
		_, rmErr := c.docker.ContainerRemove(removeCtx, containerID, client.ContainerRemoveOptions{Force: true})
		if errdefs.IsNotFound(rmErr) {
			return nil
		}
		return rmErr
	}

	// Start if it was running before
	if result.WasRunning {
		if err := c.StartContainer(ctx, newContainerID); err != nil {
			// The replacement is unusable; roll back to the retained old
			// identity instead of leaving a half-started container tracked.
			if rmErr := remove(newContainerID); rmErr != nil {
				result.NewContainerID = newContainerID
				return result, fmt.Errorf("failed to start new container: %w (removing the replacement also failed: %v; track the replacement identity)", err, rmErr)
			}
			rollback()
			return result, fmt.Errorf("failed to start new container: %w", err)
		}
	}

	// Migrate log subscribers from old to new container
	if c.logStreamer != nil && oldContainerID != "" {
		c.logStreamer.MigrateSubscribers(oldContainerID, newContainerID)
	}

	// Cutover verified: drop the retained old container. Direct Docker
	// removal keeps migrated log subscribers intact. A retained container
	// that cannot be cleaned up is recoverable state, not data loss.
	if oldContainerID != "" {
		if rmErr := remove(oldContainerID); rmErr != nil {
			c.log.Warn("Retained replaced container %s could not be cleaned up: %v", oldContainerID, rmErr)
		}
	}

	result.NewContainerID = newContainerID
	result.ImageID = imageID
	result.RepoDigest = repoDigest
	return result, nil
}

// ContainerState is the consolidated, reconciler-relevant view of a container's
// runtime state. It captures the mapped ServerStatus plus the exit code and OOM
// flag that are only available from a full ContainerInspect, in a single Docker
// round-trip. MINE-107's level-triggered reconciler uses this to converge DB
// state with observed reality without inspecting twice.
type ContainerState struct {
	ContainerID string
	Status      models.ServerStatus
	Running     bool
	// ExitCode is the container process's last exit code. Only meaningful when
	// HasExited is true.
	ExitCode int
	// HasExited reports whether the container is not currently running, i.e.
	// ExitCode reflects a completed process rather than a live one.
	HasExited bool
	// OOMKilled reports whether Docker recorded the last exit as an OOM kill.
	OOMKilled bool
	// StartedAt is when the container process last (re)started, zero when
	// Docker did not report one. Failure detection scopes log evidence to
	// lines at or after it so a previous boot's crash cannot paint a fresh
	// boot red.
	StartedAt time.Time
}

// parseDockerTime parses a daemon timestamp (RFC3339Nano, UTC). Unparseable
// input yields the zero time; callers treat zero as "no bound available" and
// skip time-scoped work rather than guessing.
func parseDockerTime(raw string) time.Time {
	if raw == "" {
		return time.Time{}
	}
	if parsed, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return parsed
	}
	if parsed, err := time.Parse(time.RFC3339, raw); err == nil {
		return parsed
	}
	return time.Time{}
}

// mapContainerState translates a Docker container.State into the panel's
// ServerStatus vocabulary. It is the single source of truth shared by
// GetContainerStatus and ObserveContainer so the two can never drift apart.
func mapContainerState(state *container.State) models.ServerStatus {
	if state == nil {
		return models.StatusError
	}

	switch state.Status {
	case "running":
		// Check health status if available
		if state.Health != nil {
			switch state.Health.Status {
			case "healthy":
				return models.StatusRunning
			case "starting":
				return models.StatusStarting
			case "unhealthy":
				// Server process isn't responding
				return models.StatusUnhealthy
			default:
				// No health status or unknown, assume running
				return models.StatusRunning
			}
		}
		return models.StatusRunning
	case "restarting":
		return models.StatusStarting
	case "exited", "dead":
		return models.StatusStopped
	case "created", "removing":
		return models.StatusStopped
	case "paused":
		return models.StatusPaused
	default:
		return models.StatusError
	}
}

func (c *Client) GetContainerStatus(ctx context.Context, containerID string) (models.ServerStatus, error) {
	ctx, cancel := boundedCall(ctx)
	defer cancel()

	inspectResult, err := c.docker.ContainerInspect(ctx, containerID, client.ContainerInspectOptions{})
	if err != nil {
		return models.StatusError, err
	}

	return mapContainerState(inspectResult.Container.State), nil
}

// ObserveContainer inspects a container once and returns its consolidated
// runtime state. A container that does not exist is reported by the returned
// error (errdefs.IsNotFound); callers expecting it to exist should treat that
// as "container missing" rather than a transient failure.
func (c *Client) ObserveContainer(ctx context.Context, containerID string) (*ContainerState, error) {
	ctx, cancel := boundedCall(ctx)
	defer cancel()

	inspectResult, err := c.docker.ContainerInspect(ctx, containerID, client.ContainerInspectOptions{})
	if err != nil {
		return nil, err
	}
	inspect := inspectResult.Container

	st := &ContainerState{
		ContainerID: inspect.ID,
		Status:      mapContainerState(inspect.State),
	}
	if st.ContainerID == "" {
		st.ContainerID = containerID
	}
	if inspect.State != nil {
		st.StartedAt = parseDockerTime(inspect.State.StartedAt)
		st.Running = inspect.State.Running
		st.HasExited = !inspect.State.Running
		st.ExitCode = inspect.State.ExitCode
		st.OOMKilled = inspect.State.OOMKilled
	}

	return st, nil
}

func (c *Client) GetContainerStats(ctx context.Context, containerID string) (*ContainerStats, error) {
	ctx, cancel := boundedCall(ctx)
	defer cancel()

	// Get real-time stats
	statsResponse, err := c.docker.ContainerStats(ctx, containerID, client.ContainerStatsOptions{Stream: false})
	if err != nil {
		return nil, err
	}
	defer statsResponse.Body.Close()

	var stats container.StatsResponse
	if err := json.NewDecoder(statsResponse.Body).Decode(&stats); err != nil {
		return nil, err
	}

	// Calculate CPU percentage (ns)
	cpuPercent := 0.0
	cpuDelta := float64(stats.CPUStats.CPUUsage.TotalUsage) - float64(stats.PreCPUStats.CPUUsage.TotalUsage)
	systemDelta := float64(stats.CPUStats.SystemUsage) - float64(stats.PreCPUStats.SystemUsage)

	// Number of CPU cores
	cpuCount := float64(len(stats.CPUStats.CPUUsage.PercpuUsage))
	if cpuCount == 0 {
		cpuCount = float64(stats.CPUStats.OnlineCPUs)
	}
	if cpuCount == 0 {
		cpuCount = 1.0
	}

	if systemDelta > 0.0 && cpuDelta > 0.0 {
		cpuPercent = (cpuDelta / systemDelta) * cpuCount * 100.0
	}

	// Get memory usage in MB (excluding cache)
	memoryUsage := float64(stats.MemoryStats.Usage-stats.MemoryStats.Stats["cache"]) / 1024 / 1024
	memoryLimit := float64(stats.MemoryStats.Limit) / 1024 / 1024

	return &ContainerStats{
		CPUPercent:  cpuPercent,
		MemoryUsage: memoryUsage,
		MemoryLimit: memoryLimit,
	}, nil
}

// demuxExecStream copies the multiplexed output of a hijacked exec attach
// stream into out. The copy runs in its own goroutine so a stream that stalls
// after the exec has been created cannot pin the caller: cancellation closes
// the attach connection through closeStream, which unblocks the pending read,
// then waits for the copy to finish before returning ctx.Err(). A nil result
// means the stream reached EOF; the caller still inspects the exit code.
func demuxExecStream(ctx context.Context, src io.Reader, closeStream func(), out io.Writer) error {
	copied := make(chan error, 1)
	go func() {
		_, err := stdcopy.StdCopy(out, out, src)
		copied <- err
	}()

	select {
	case err := <-copied:
		return err
	case <-ctx.Done():
		closeStream()
		<-copied
		return ctx.Err()
	}
}

// Runs shell command, script, or executable inside the container and returns the output
func (c *Client) Exec(ctx context.Context, containerID string, execCmd []string) (string, error) {
	// Create exec configuration
	execConfig := client.ExecCreateOptions{
		AttachStdin:  true,
		AttachStdout: true,
		AttachStderr: true,
		TTY:          false,
		Cmd:          execCmd, //[]string{"rcon-cli", command},
	}

	// Create exec instance
	execResp, err := c.docker.ExecCreate(ctx, containerID, execConfig)
	if err != nil {
		return "", fmt.Errorf("failed to create exec: %w", err)
	}

	// Attach to exec instance
	attachResp, err := c.docker.ExecAttach(ctx, execResp.ID, client.ExecAttachOptions{TTY: false})
	if err != nil {
		return "", fmt.Errorf("failed to attach to exec: %w", err)
	}
	// The deferred close and the cancellation path in demuxExecStream share
	// this guard so the hijacked connection is never closed twice.
	var closeAttachOnce sync.Once
	closeAttach := func() {
		closeAttachOnce.Do(attachResp.Close)
	}
	defer closeAttach()

	// Read output using stdcopy to demultiplex the stream. A stalled attach
	// stream is released on context cancellation instead of leaking the exec
	// connection past the caller's deadline.
	var outputBuf bytes.Buffer
	if err := demuxExecStream(ctx, attachResp.Reader, closeAttach, &outputBuf); err != nil {
		return "", fmt.Errorf("failed to read exec output: %w", err)
	}

	// Check exec exit code
	inspectResp, err := c.docker.ExecInspect(ctx, execResp.ID, client.ExecInspectOptions{})
	if err != nil {
		return "", fmt.Errorf("failed to inspect exec: %w", err)
	}

	if inspectResp.ExitCode != 0 {
		return "", fmt.Errorf("command failed with exit code %d: %s", inspectResp.ExitCode, outputBuf.String())
	}

	return outputBuf.String(), nil
}

// ExecCommand executes a command inside the container and returns the output
func (c *Client) ExecCommand(ctx context.Context, containerID string, command string) (string, error) {
	return c.Exec(ctx, containerID, []string{"rcon-cli", command})
}

func (c *Client) pullImage(ctx context.Context, imageName string) error {
	reader, err := c.docker.ImagePull(ctx, imageName, client.ImagePullOptions{})
	if err != nil {
		return explainPullError(imageName, err)
	}
	// Docker reports some pull failures as JSON messages in an otherwise
	// successful HTTP response. The SDK's Wait consumes and decodes those
	// messages, returning embedded daemon errors, transport errors, and
	// context cancellation while still draining successful progress streams.
	if err = reader.Wait(ctx); err != nil {
		return explainPullError(imageName, err)
	}

	return nil
}

// explainPullError names a registry rate limit or an access denial and keeps
// the daemon's own message. Other failures stay a plain pull error.
func explainPullError(imageName string, err error) error {
	if err == nil {
		return nil
	}
	text := strings.ToLower(err.Error())
	switch {
	case strings.Contains(text, "toomanyrequests") || strings.Contains(text, "rate limit"):
		return fmt.Errorf("image %s was not pulled because the registry rate limit was reached: %w", imageName, err)
	case strings.Contains(text, "unauthorized") || strings.Contains(text, "authentication required") || strings.Contains(text, "pull access denied") || strings.Contains(text, "insufficient_scope"):
		return fmt.Errorf("image %s was not pulled because the registry denied access: %w", imageName, err)
	default:
		return fmt.Errorf("failed to pull image %s: %w", imageName, err)
	}
}

func (c *Client) GetDockerImages() []DockerImageTag {
	images, err := fetchDockerImages()
	if err != nil {
		c.log.Error("Failed to fetch docker images: %v", err)
		return []DockerImageTag{}
	}

	// Filter out deprecated and dedup
	seen := make(map[string]bool)
	var activeImages []DockerImageTag
	for _, img := range images {
		if !img.Deprecated && !seen[img.Tag] {
			seen[img.Tag] = true
			activeImages = append(activeImages, img)
		}
	}
	return activeImages
}

func getDockerImage(loader models.ModLoader, mcVersion string) string {
	_ = loader
	// itzg/minecraft-server supports all mod loaders through environment variables
	// We use Java version specific tags for better compatibility
	return "itzg/minecraft-server:" + GetOptimalDockerTag(mcVersion, loader, false)
}

// Creates the Docker network if it doesn't exist - attaches itself to that network when applicable
func (c *Client) EnsureNetwork() error {
	return c.EnsureNetworkContext(context.Background())
}

func (c *Client) EnsureNetworkContext(parent context.Context) error {
	if c == nil || c.docker == nil {
		return fmt.Errorf("docker client is nil")
	}
	ctx, cancel := context.WithTimeout(parent, defaultAPITimeout)
	defer cancel()

	// List existing networks
	networks, err := c.docker.NetworkList(ctx, client.NetworkListOptions{})
	if err != nil {
		return fmt.Errorf("failed to list networks: %w", err)
	}

	// Check if network already exists
	exists := false
	for _, net := range networks.Items {
		if net.Name == c.config.NetworkName {
			exists = true
			break
		}
	}

	if !exists {
		// Create network - let Docker allocate subnet from its configured default-address-pools
		driverOpts := make(map[string]string)
		targetMTU := c.config.NetworkMTU
		if targetMTU == 0 {
			if detected := detectHostMTU(); detected > 0 && detected < 1500 {
				targetMTU = detected
			}
		}
		if targetMTU > 0 {
			driverOpts["com.docker.network.driver.mtu"] = strconv.Itoa(targetMTU)
		}

		createOpts := client.NetworkCreateOptions{
			Driver:  "bridge",
			Options: driverOpts,
			Labels: map[string]string{
				"carbon-panel.managed": "true",
			},
		}

		if _, err = c.docker.NetworkCreate(ctx, c.config.NetworkName, createOpts); err != nil {
			return fmt.Errorf("failed to create network: %w", err)
		}
	}

	c.attachSelfToNetwork(ctx)
	return nil
}

// Connects Carbon Panel to its own bridge network if running as container
// NOTE: Only really needed for bridge mode though
func (c *Client) attachSelfToNetwork(ctx context.Context) {
	if c.host != "" && c.host != "unix:///var/run/docker.sock" {
		return
	}
	if _, err := os.Stat("/.dockerenv"); err != nil {
		return
	}

	hostname, err := os.Hostname()
	if err != nil {
		return
	}

	// Docker sets the container hostname to its short ID by default
	infoResult, err := c.docker.ContainerInspect(ctx, hostname, client.ContainerInspectOptions{})
	if err != nil {
		c.log.Debug("Could not inspect own container %s: %v", hostname, err)
		return
	}
	info := infoResult.Container

	if info.HostConfig != nil && info.HostConfig.NetworkMode.IsHost() {
		return
	}

	if _, ok := info.NetworkSettings.Networks[c.config.NetworkName]; ok {
		return
	}

	if _, err := c.docker.NetworkConnect(ctx, c.config.NetworkName, client.NetworkConnectOptions{Container: info.ID}); err != nil {
		c.log.Error("Failed to attach Carbon Panel container to network %s: %v", c.config.NetworkName, err)
		return
	}

	c.log.Info("Attached Carbon Panel container to network %s", c.config.NetworkName)
}

var (
	cfSlugRegex = regexp.MustCompile(`/(?:minecraft/(?:modpacks|mc-mods|customization|worlds|texture-packs)|projects)/([a-zA-Z0-9_\-]+)`)
	cfFileRegex = regexp.MustCompile(`/files/(\d+)`)
)

func extractCurseForgeSlug(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	matches := cfSlugRegex.FindStringSubmatch(raw)
	if len(matches) > 1 {
		return matches[1]
	}
	if !strings.HasPrefix(raw, "http://") && !strings.HasPrefix(raw, "https://") && !strings.Contains(raw, "/") {
		return raw
	}
	return ""
}

func extractCurseForgeFileID(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	matches := cfFileRegex.FindStringSubmatch(raw)
	if len(matches) > 1 {
		return matches[1]
	}
	return ""
}

// Builds Docker environment variables from ServerConfig struct
// loaderVersionEnv pins the mod loader to an exact build.
//
// Each image reads a different variable, so only the loader actually in use
// gets one: FORGE_VERSION on a Fabric server is ignored by the image and only
// adds noise to a support bundle. "latest" is dropped rather than passed
// through, so a server that never pinned follows the loader's current build
// instead of freezing at whatever "latest" meant when the row was written.
func loaderVersionEnv(server *models.Server) []string {
	if server == nil {
		return nil
	}
	version := strings.TrimSpace(server.LoaderVersion)
	if version == "" || strings.EqualFold(version, "latest") {
		return nil
	}
	var key string
	switch server.ModLoader {
	case models.ModLoaderNeoForge:
		key = "NEOFORGE_VERSION"
	case models.ModLoaderForge:
		key = "FORGE_VERSION"
	case models.ModLoaderFabric:
		key = "FABRIC_LOADER_VERSION"
	case models.ModLoaderQuilt:
		key = "QUILT_LOADER_VERSION"
	default:
		return nil
	}
	return []string{fmt.Sprintf("%s=%s", key, version)}
}

// BuildEnvFromConfig exposes the environment handed to the managed image so
// restore tests can assert effective startup values without starting Docker.
func BuildEnvFromConfig(config *models.ServerConfig) []string {
	return buildEnvFromConfig(config)
}

func buildEnvFromConfig(config *models.ServerConfig) []string {
	// Auto-assume CurseForge slug and file ID if CFPageURL is present
	if config.CFPageURL != nil && *config.CFPageURL != "" {
		if config.CFSlug == nil || *config.CFSlug == "" {
			if slug := extractCurseForgeSlug(*config.CFPageURL); slug != "" {
				config.CFSlug = &slug
			}
		}
		if config.CFFileID == nil || *config.CFFileID == "" {
			if fileID := extractCurseForgeFileID(*config.CFPageURL); fileID != "" {
				config.CFFileID = &fileID
			}
		}
	}
	// Sensible default for CFParallelDownloads if not explicitly set
	if config.CFParallelDownloads == nil {
		p := 4
		config.CFParallelDownloads = &p
	}

	env := []string{
		"DUMP_SERVER_PROPERTIES=true",
	}

	configValue := reflect.ValueOf(config).Elem()
	configType := configValue.Type()

	for i := 0; i < configType.NumField(); i++ {
		field := configType.Field(i)
		envTag := field.Tag.Get("env")

		// Skip fields without env tags
		if envTag == "" || envTag == "-" {
			continue
		}

		fieldValue := configValue.Field(i)

		// Handle pointer types
		if fieldValue.Kind() == reflect.Pointer {
			// Skip if nil
			if fieldValue.IsNil() {
				continue
			}
			// Dereference the pointer
			fieldValue = fieldValue.Elem()
		}

		// Handle different field types
		switch fieldValue.Kind() {
		case reflect.String:
			if str := fieldValue.String(); str != "" {
				if envTag == "TYPE" {
					str = normalizeTypeEnv(str)
				}
				if envTag == "JVM_OPTS" || envTag == "JVM_XX_OPTS" || envTag == "JVM_DD_OPTS" {
					if err := ValidateJVMOptions(str); err != nil {
						continue
					}
				}
				env = append(env, fmt.Sprintf("%s=%s", envTag, str))
			}
		case reflect.Int, reflect.Int32, reflect.Int64:
			// Always include int values (even 0) when the field is explicitly set
			env = append(env, fmt.Sprintf("%s=%d", envTag, fieldValue.Int()))
		case reflect.Bool:
			// Always include bool values when the field is explicitly set
			env = append(env, fmt.Sprintf("%s=%v", envTag, fieldValue.Bool()))
		}
	}

	// MINE-3: Generational ZGC (Java 21+) handling vs Aikar G1GC flags
	if config.UseGenerationalZgc != nil && *config.UseGenerationalZgc {
		// Override USE_AIKAR_FLAGS to false to prevent conflicting G1GC flags
		for i, e := range env {
			if strings.HasPrefix(e, "USE_AIKAR_FLAGS=") {
				env[i] = "USE_AIKAR_FLAGS=false"
			}
		}
		// Inject Generational ZGC flags into JVM_XX_OPTS
		zgcFlags := "-XX:+UseZGC -XX:+ZGenerational"
		hasXxOpts := false
		for i, e := range env {
			if strings.HasPrefix(e, "JVM_XX_OPTS=") {
				val := strings.TrimPrefix(e, "JVM_XX_OPTS=")
				if !strings.Contains(val, "UseZGC") {
					if val != "" {
						env[i] = fmt.Sprintf("JVM_XX_OPTS=%s %s", val, zgcFlags)
					} else {
						env[i] = fmt.Sprintf("JVM_XX_OPTS=%s", zgcFlags)
					}
				}
				hasXxOpts = true
				break
			}
		}
		if !hasXxOpts {
			env = append(env, fmt.Sprintf("JVM_XX_OPTS=%s", zgcFlags))
		}
	}

	return env
}

// DetectContainerJavaVersion attempts to auto-detect the Java runtime version from a running container
func (c *Client) DetectContainerJavaVersion(ctx context.Context, containerID string) (int, error) {
	ctx, cancel := boundedCall(ctx)
	defer cancel()

	inspectResult, err := c.docker.ContainerInspect(ctx, containerID, client.ContainerInspectOptions{})
	if err != nil {
		return 0, err
	}
	inspect := inspectResult.Container
	for _, e := range inspect.Config.Env {
		if strings.HasPrefix(e, "JAVA_VERSION=") {
			vStr := strings.TrimPrefix(e, "JAVA_VERSION=")
			parts := strings.Split(vStr, ".")
			if len(parts) > 0 {
				if v, err := strconv.Atoi(parts[0]); err == nil {
					return v, nil
				}
			}
		}
	}
	// Fall back to inspecting image tag
	image := inspect.Config.Image
	if strings.Contains(image, "java21") {
		return 21, nil
	} else if strings.Contains(image, "java17") {
		return 17, nil
	} else if strings.Contains(image, "java8") {
		return 8, nil
	}
	return 21, nil
}

func normalizeTypeEnv(s string) string {
	clean := strings.TrimPrefix(strings.TrimSpace(s), "MOD_LOADER_")
	switch strings.ToLower(clean) {
	case "vanilla":
		return "VANILLA"
	case "forge":
		return "FORGE"
	case "fabric":
		return "FABRIC"
	case "quilt":
		return "QUILT"
	case "paper":
		return "PAPER"
	case "folia":
		return "FOLIA"
	case "spigot":
		return "SPIGOT"
	case "bukkit":
		return "BUKKIT"
	case "purpur":
		return "PURPUR"
	case "spongevanilla", "sponge_vanilla":
		return "SPONGEVANILLA"
	case "mohist":
		return "MOHIST"
	case "catserver":
		return "CATSERVER"
	case "arclight":
		return "ARCLIGHT"
	case "auto_curseforge", "curseforge":
		return "AUTO_CURSEFORGE"
	case "modrinth":
		return "MODRINTH"
	case "neoforge":
		return "NEOFORGE"
	case "custom":
		return "CUSTOM"
	case "bedrock":
		return "BEDROCK"
	default:
		return strings.ToUpper(clean)
	}
}
