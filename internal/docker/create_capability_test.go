// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package docker

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	models "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/pkg/logger"
	v1 "github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1"
	"github.com/moby/moby/client"
)

// capabilityCreateRequest is the subset of the Docker create payload the
// preflight contract cares about. The Docker API sends Config fields inline
// and HostConfig as a nested object.
type capabilityCreateRequest struct {
	Image      string            `json:"Image"`
	User       string            `json:"User"`
	Env        []string          `json:"Env"`
	Entrypoint []string          `json:"Entrypoint"`
	Labels     map[string]string `json:"Labels"`
	HostConfig struct {
		ReadonlyRootfs bool              `json:"ReadonlyRootfs"`
		SecurityOpt    []string          `json:"SecurityOpt"`
		CapAdd         []string          `json:"CapAdd"`
		CapDrop        []string          `json:"CapDrop"`
		Tmpfs          map[string]string `json:"Tmpfs"`
		Mounts         []struct {
			Type     string `json:"Type"`
			Source   string `json:"Source"`
			Target   string `json:"Target"`
			ReadOnly bool   `json:"ReadOnly"`
		} `json:"Mounts"`
	} `json:"HostConfig"`
}

type capabilityFixture struct {
	mu          sync.Mutex
	createCalls int
	createBody  []byte
	createFail  bool
}

func (f *capabilityFixture) handler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		switch {
		case path == "/_ping":
			w.Header().Set("Api-Version", "1.45")
			w.Header().Set("Ostype", "linux")
			w.WriteHeader(http.StatusOK)
		case strings.HasSuffix(path, "/info"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"OSType":"linux","Architecture":"amd64","MemTotal":8589934592}`))
		case r.Method == http.MethodGet && strings.Contains(path, "/images/") && strings.HasSuffix(path, "/json"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"Id":"sha256:fixture","Os":"linux","Architecture":"amd64"}`))
		case r.Method == http.MethodGet && strings.HasSuffix(path, "/containers/json"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[]`))
		case r.Method == http.MethodGet && strings.HasSuffix(path, "/json"):
			http.Error(w, `{"message":"no such container"}`, http.StatusNotFound)
		case r.Method == http.MethodPost && strings.HasSuffix(path, "/containers/create"):
			body, _ := io.ReadAll(r.Body)
			f.mu.Lock()
			f.createCalls++
			f.createBody = body
			fail := f.createFail
			f.mu.Unlock()
			if fail {
				http.Error(w, `{"message":"create failed"}`, http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"Id":"capability-1","Warnings":[]}`))
		default:
			http.NotFound(w, r)
		}
	}
}

func newCapabilityClient(t *testing.T, f *capabilityFixture) *Client {
	t.Helper()
	srv := httptest.NewServer(f.handler())
	t.Cleanup(srv.Close)
	sdk, err := NewAPIClient(client.WithHost(fakeDockerHost(t, srv)))
	if err != nil {
		t.Fatalf("NewAPIClient: %v", err)
	}
	t.Cleanup(func() { _ = sdk.Close() })
	return &Client{docker: sdk, log: logger.New()}
}

func capabilityServer(t *testing.T, overrides *v1.DockerOverrides) *models.Server {
	t.Helper()
	return &models.Server{
		ID:              "srv-1",
		Name:            "capability",
		Port:            25565,
		DataPath:        t.TempDir(),
		ModLoader:       models.ModLoaderVanilla,
		MCVersion:       "1.21.1",
		DockerOverrides: overrides,
	}
}

func (f *capabilityFixture) request(t *testing.T) capabilityCreateRequest {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.createBody == nil {
		t.Fatal("no container create request was captured")
	}
	var req capabilityCreateRequest
	if err := json.Unmarshal(f.createBody, &req); err != nil {
		t.Fatalf("decode create request: %v", err)
	}
	return req
}

func (f *capabilityFixture) creates() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.createCalls
}

func mountByTarget(req capabilityCreateRequest, target string) (int, bool) {
	for i, m := range req.HostConfig.Mounts {
		if m.Target == target {
			return i, true
		}
	}
	return 0, false
}

func safeSource(t *testing.T, server *models.Server, name string) string {
	t.Helper()
	dir := filepath.Join(server.DataPath, name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("create source dir: %v", err)
	}
	return dir
}

func TestCreateContainerDefaultPathUnchanged(t *testing.T) {
	f := &capabilityFixture{}
	server := capabilityServer(t, nil)

	eula := "TRUE"
	id, err := newCapabilityClient(t, f).CreateContainer(context.Background(), server, &models.ServerConfig{EULA: &eula})
	if err != nil {
		t.Fatalf("CreateContainer() error = %v", err)
	}
	if id != "capability-1" {
		t.Fatalf("container id = %q, want capability-1", id)
	}
	req := f.request(t)
	if !strings.HasPrefix(req.Image, "itzg/minecraft-server") {
		t.Fatalf("image = %q, want the default itzg Minecraft image", req.Image)
	}
	if !req.HostConfig.ReadonlyRootfs {
		t.Fatal("default root filesystem is writable, want read-only")
	}
	if got := envValue(req.Env, "EULA"); got != "TRUE" {
		t.Fatalf("EULA = %q, want TRUE", got)
	}
	if got := envValue(req.Env, "SKIP_NSSWITCH_CONF"); got != "TRUE" {
		t.Fatalf("SKIP_NSSWITCH_CONF = %q, want TRUE", got)
	}
	if !hasSecurityOptKey(req.HostConfig.SecurityOpt, "no-new-privileges") {
		t.Fatalf("SecurityOpt = %v, want no-new-privileges", req.HostConfig.SecurityOpt)
	}
	dataAt, ok := mountByTarget(req, "/data")
	if !ok {
		t.Fatal("missing /data mount")
	}
	if req.HostConfig.Mounts[dataAt].ReadOnly {
		t.Fatal("/data mount is read-only, want writable")
	}
	if _, ok := mountByTarget(req, "/data/.tmp"); !ok {
		t.Fatal("missing writable /data/.tmp work-temp mount")
	}
	if got := req.HostConfig.Tmpfs["/tmp"]; !strings.Contains(got, "noexec") {
		t.Fatalf("/tmp tmpfs = %q, want noexec", got)
	}
}

func TestCreateContainerAcceptsCustomImageAndEntrypoint(t *testing.T) {
	f := &capabilityFixture{}
	server := capabilityServer(t, &v1.DockerOverrides{
		Entrypoint: []string{"/usr/local/bin/custom-entrypoint"},
	})
	// A custom image stays on the panel's allowlisted Minecraft repository,
	// but may select a different tag and entrypoint.
	server.DockerImage = "itzg/minecraft-server:java17"

	if _, err := newCapabilityClient(t, f).CreateContainer(context.Background(), server, &models.ServerConfig{}); err != nil {
		t.Fatalf("CreateContainer() error = %v", err)
	}
	req := f.request(t)
	if req.Image != server.DockerImage {
		t.Fatalf("image = %q, want %q", req.Image, server.DockerImage)
	}
	if len(req.Entrypoint) != 1 || req.Entrypoint[0] != "/usr/local/bin/custom-entrypoint" {
		t.Fatalf("entrypoint = %v, want the configured entrypoint", req.Entrypoint)
	}
}

func TestCreateContainerRefusesReadOnlyWorkTemp(t *testing.T) {
	f := &capabilityFixture{}
	server := capabilityServer(t, nil)
	server.DockerOverrides = &v1.DockerOverrides{Volumes: []*v1.VolumeMount{{
		Type:     "bind",
		Source:   safeSource(t, server, "tmp-ro"),
		Target:   "/data/.tmp",
		ReadOnly: true,
	}}}

	_, err := newCapabilityClient(t, f).CreateContainer(context.Background(), server, &models.ServerConfig{})
	if err == nil || !strings.Contains(err.Error(), string(RuntimeIssueWorkTempReadOnly)) {
		t.Fatalf("CreateContainer() error = %v, want %s", err, RuntimeIssueWorkTempReadOnly)
	}
	if got := f.creates(); got != 0 {
		t.Fatalf("container create calls = %d, want 0 before refusal", got)
	}
}

func TestCreateContainerRefusesReadOnlyData(t *testing.T) {
	f := &capabilityFixture{}
	server := capabilityServer(t, nil)
	server.DockerOverrides = &v1.DockerOverrides{Volumes: []*v1.VolumeMount{{
		Type:     "bind",
		Source:   server.DataPath,
		Target:   "/data",
		ReadOnly: true,
	}}}

	_, err := newCapabilityClient(t, f).CreateContainer(context.Background(), server, &models.ServerConfig{})
	if err == nil || !strings.Contains(err.Error(), string(RuntimeIssueDataMountReadOnly)) {
		t.Fatalf("CreateContainer() error = %v, want %s", err, RuntimeIssueDataMountReadOnly)
	}
	if got := f.creates(); got != 0 {
		t.Fatalf("container create calls = %d, want 0 before refusal", got)
	}
}

func TestCreateContainerAcceptsTmpfsAtSupportedPath(t *testing.T) {
	f := &capabilityFixture{}
	server := capabilityServer(t, &v1.DockerOverrides{Volumes: []*v1.VolumeMount{{
		Type:   "tmpfs",
		Target: "/run",
	}}})

	if _, err := newCapabilityClient(t, f).CreateContainer(context.Background(), server, &models.ServerConfig{}); err != nil {
		t.Fatalf("CreateContainer() error = %v", err)
	}
	req := f.request(t)
	at, ok := mountByTarget(req, "/run")
	if !ok {
		t.Fatal("missing /run tmpfs mount")
	}
	if req.HostConfig.Mounts[at].Type != "tmpfs" {
		t.Fatalf("/run mount type = %q, want tmpfs", req.HostConfig.Mounts[at].Type)
	}
	if req.HostConfig.Mounts[at].ReadOnly {
		t.Fatal("/run tmpfs is read-only, want writable")
	}
}

func TestCreateContainerAcceptsReadOnlyBindWhereGameDoesNotWrite(t *testing.T) {
	f := &capabilityFixture{}
	server := capabilityServer(t, nil)
	server.DockerOverrides = &v1.DockerOverrides{Volumes: []*v1.VolumeMount{{
		Type:     "bind",
		Source:   safeSource(t, server, "config-ro"),
		Target:   "/data/config",
		ReadOnly: true,
	}}}

	if _, err := newCapabilityClient(t, f).CreateContainer(context.Background(), server, &models.ServerConfig{}); err != nil {
		t.Fatalf("CreateContainer() error = %v", err)
	}
	req := f.request(t)
	at, ok := mountByTarget(req, "/data/config")
	if !ok {
		t.Fatal("missing /data/config read-only bind")
	}
	if !req.HostConfig.Mounts[at].ReadOnly {
		t.Fatal("/data/config bind is writable, want read-only")
	}
}

func TestCreateContainerArbitraryUIDGIDKeepsBootstrapEnv(t *testing.T) {
	f := &capabilityFixture{}
	server := capabilityServer(t, &v1.DockerOverrides{Environment: map[string]string{
		"UID":                    "1500",
		"GID":                    "1600",
		"CARBON_WRITABLE_ROOTFS": "1",
	}})

	if _, err := newCapabilityClient(t, f).CreateContainer(context.Background(), server, &models.ServerConfig{}); err != nil {
		t.Fatalf("CreateContainer() error = %v", err)
	}
	req := f.request(t)
	if got := envValue(req.Env, "UID"); got != "1500" {
		t.Fatalf("UID = %q, want 1500", got)
	}
	if got := envValue(req.Env, "GID"); got != "1600" {
		t.Fatalf("GID = %q, want 1600", got)
	}
	if req.User != "" {
		t.Fatalf("container user = %q, want root bootstrap so it can chown /data", req.User)
	}
	if envHasKey(req.Env, "SKIP_CHOWN") {
		t.Fatal("SKIP_CHOWN is set for a fresh data directory; the root bootstrap must chown it")
	}
	if req.HostConfig.ReadonlyRootfs {
		t.Fatal("root filesystem is read-only; the image needs a writable root to switch to UID 1500")
	}
	if got := envValue(req.Env, "CARBON_WRITABLE_ROOTFS"); got != "" {
		t.Fatalf("CARBON_WRITABLE_ROOTFS leaked into the container as %q", got)
	}
}

func TestCreateContainerReadOnlyRootKeepsWritableData(t *testing.T) {
	f := &capabilityFixture{}
	server := capabilityServer(t, &v1.DockerOverrides{ReadOnly: true})

	if _, err := newCapabilityClient(t, f).CreateContainer(context.Background(), server, &models.ServerConfig{}); err != nil {
		t.Fatalf("CreateContainer() error = %v", err)
	}
	req := f.request(t)
	if !req.HostConfig.ReadonlyRootfs {
		t.Fatal("root filesystem is writable, want read-only")
	}
	dataAt, ok := mountByTarget(req, "/data")
	if !ok {
		t.Fatal("missing /data mount")
	}
	if req.HostConfig.Mounts[dataAt].ReadOnly {
		t.Fatal("/data mount is read-only, want writable")
	}
	workAt, ok := mountByTarget(req, "/data/.tmp")
	if !ok {
		t.Fatal("missing /data/.tmp work-temp mount")
	}
	if req.HostConfig.Mounts[workAt].ReadOnly {
		t.Fatal("/data/.tmp mount is read-only, want writable")
	}
}

// A stored server can carry a reserved label key from before create refused it.
// The container is still created, without that key.
func TestCreateContainerLeavesOutReservedLabels(t *testing.T) {
	f := &capabilityFixture{}
	server := capabilityServer(t, &v1.DockerOverrides{Labels: map[string]string{
		"carbon-panel.server.name": "other",
		"carbon-panel.example":     "x",
		"com.example.team":         "blue",
	}})

	if _, err := newCapabilityClient(t, f).CreateContainer(context.Background(), server, &models.ServerConfig{}); err != nil {
		t.Fatalf("CreateContainer() error = %v", err)
	}
	labels := f.request(t).Labels
	if got := labels["carbon-panel.server.name"]; got != server.Name {
		t.Errorf("carbon-panel.server.name = %q, want the panel's own value %q", got, server.Name)
	}
	if got, ok := labels["carbon-panel.example"]; ok {
		t.Errorf("carbon-panel.example = %q, want the reserved key left out", got)
	}
	if got := labels["com.example.team"]; got != "blue" {
		t.Errorf("com.example.team = %q, want the ordinary label applied", got)
	}
}

func hasSecurityOptKey(opts []string, key string) bool {
	for _, opt := range opts {
		if k, _, ok := splitSecurityOpt(opt); ok && k == key {
			return true
		}
	}
	return false
}
