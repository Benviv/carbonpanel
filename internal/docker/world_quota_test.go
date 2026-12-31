// SPDX-License-Identifier: MPL-2.0

package docker

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	models "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/hostmount"
	"github.com/athNdev/carbon-panel/internal/nodestorage"
	"github.com/athNdev/carbon-panel/internal/nodestorage/testmount"
)

// TestCreateContainerWorldQuotaMeasuresControllerVisibleWorld pins that a set
// storage.world_quota_mb is measured where the panel can see the world, not at
// the daemon bind source. A containerised controller, a host-path override and
// a remote node all pass the daemon a path this process cannot stat; measuring
// that path reported zero bytes and admitted a world already over the quota.
func TestCreateContainerWorldQuotaMeasuresControllerVisibleWorld(t *testing.T) {
	base := t.TempDir()
	dataPath := filepath.Join(base, "servers", "srv-1")
	world := filepath.Join(dataPath, "world")
	if err := os.MkdirAll(world, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(world, "level.dat"), []byte{1, 2, 3, 4}, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(world, "region.mca"), make([]byte, 2<<20), 0o644); err != nil {
		t.Fatal(err)
	}

	// The daemon bind source is translated to a path this process cannot see.
	daemonOnly := filepath.Join(base, "daemon-only")
	hostmount.Configure(hostmount.Mapping{
		ContainerDir: filepath.ToSlash(base),
		HostDir:      filepath.ToSlash(daemonOnly),
		Translated:   true,
	})
	t.Cleanup(func() { hostmount.Configure(hostmount.Mapping{}) })

	f := &recreateFixture{imagePresent: true}
	dockerClient := newRecreateClient(t, f)
	dockerClient.host = "tcp://fixture.invalid:2375"
	dockerClient.nodeStorage = nodestorage.NodeInfo{Name: "local-node", IsLocal: true}
	dockerClient.config = ClientConfig{WorldQuotaMB: 1}

	server := &models.Server{
		ID:          "srv-1",
		Port:        25565,
		DataPath:    dataPath,
		DockerImage: "itzg/minecraft-server:java21",
		Memory:      1024,
	}
	if _, err := dockerClient.CreateContainer(context.Background(), server, &models.ServerConfig{}); err == nil {
		t.Fatal("CreateContainer() error = nil, want world_quota_exceeded")
	} else if !strings.Contains(err.Error(), string(RuntimeIssueWorldQuotaExceeded)) {
		t.Fatalf("CreateContainer() error = %v, want %s", err, RuntimeIssueWorldQuotaExceeded)
	}
	for _, call := range f.snapshot() {
		if strings.Contains(call, "/containers/create") {
			t.Fatalf("container was created despite an over-quota world: %q", call)
		}
	}
}

func TestCreateContainerWorldQuotaRefusesUnmeasuredRoot(t *testing.T) {
	f := &recreateFixture{imagePresent: true}
	dockerClient := newRecreateClient(t, f)
	dockerClient.host = "tcp://fixture.invalid:2375"
	dockerClient.nodeStorage = nodestorage.NodeInfo{Name: "local-node", IsLocal: true}
	dockerClient.config = ClientConfig{WorldQuotaMB: 1}

	// The controller never sees this data root, so the world stays unmeasured.
	server := &models.Server{
		ID:          "srv-1",
		Port:        25565,
		DataPath:    filepath.Join(t.TempDir(), "missing", "srv-1"),
		DockerImage: "itzg/minecraft-server:java21",
		Memory:      1024,
	}
	_, err := dockerClient.CreateContainer(context.Background(), server, &models.ServerConfig{})
	if err == nil {
		t.Fatal("CreateContainer() error = nil, want world_quota_unmeasured")
	}
	if !strings.Contains(err.Error(), string(RuntimeIssueWorldQuotaUnmeasured)) {
		t.Fatalf("CreateContainer() error = %v, want %s", err, RuntimeIssueWorldQuotaUnmeasured)
	}
	for _, call := range f.snapshot() {
		if strings.Contains(call, "/containers/create") {
			t.Fatalf("container was created without a measured world: %q", call)
		}
	}
}

func TestWorldQuotaRootFollowsControllerVisibleStorage(t *testing.T) {
	base := t.TempDir()
	localData := filepath.Join(base, "local", "servers", "srv-1")
	if err := os.MkdirAll(localData, 0o755); err != nil {
		t.Fatal(err)
	}
	nodeRoot := filepath.Join(base, "node")
	controllerRoot := filepath.Join(base, "controller")
	sharedData := filepath.Join(nodeRoot, "servers", "srv-1")
	if err := os.MkdirAll(sharedData, 0o755); err != nil {
		t.Fatal(err)
	}
	wantShared := filepath.Join(controllerRoot, "srv-1")
	if err := os.MkdirAll(wantShared, 0o755); err != nil {
		t.Fatal(err)
	}
	testmount.Mark(t, controllerRoot, "r1")

	cases := []struct {
		name   string
		client *Client
		data   string
		want   string
		ok     bool
	}{
		{
			name:   "local node measures the controller data path",
			client: &Client{nodeStorage: nodestorage.NodeInfo{Name: "local", IsLocal: true}},
			data:   localData,
			want:   localData,
			ok:     true,
		},
		{
			name:   "legacy default client measures the controller data path",
			client: &Client{},
			data:   localData,
			want:   localData,
			ok:     true,
		},
		{
			name: "shared-storage node measures the controller mount",
			client: &Client{nodeStorage: nodestorage.NodeInfo{
				ID:                    "r1",
				Name:                  "r1",
				StorageRoot:           nodeRoot,
				ControllerStorageRoot: controllerRoot,
			}},
			data: sharedData,
			want: wantShared,
			ok:   true,
		},
		{
			name: "remote node without shared storage measures the controller data path",
			client: &Client{nodeStorage: nodestorage.NodeInfo{
				Name:    "remote",
				IsLocal: false,
			}},
			data: localData,
			want: localData,
			ok:   true,
		},
		{
			name: "transport-only node fails closed",
			client: &Client{nodeStorage: nodestorage.NodeInfo{
				Name:        "r1",
				StorageRoot: filepath.Join(base, "unmounted-node-root"),
			}},
			data: sharedData,
			ok:   false,
		},
		{
			name:   "missing local data path fails closed",
			client: &Client{nodeStorage: nodestorage.NodeInfo{Name: "local", IsLocal: true}},
			data:   filepath.Join(base, "missing"),
			ok:     false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := tc.client.worldQuotaRoot(&models.Server{DataPath: tc.data})
			if ok != tc.ok {
				t.Fatalf("worldQuotaRoot() ok = %v, want %v", ok, tc.ok)
			}
			if got != tc.want {
				t.Fatalf("worldQuotaRoot() = %q, want %q", got, tc.want)
			}
		})
	}
}
