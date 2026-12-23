// SPDX-License-Identifier: MPL-2.0

package services

import (
	"context"
	"flag"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/athNdev/carbon-panel/internal/activity"
	"github.com/athNdev/carbon-panel/internal/config"
	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/nodestorage"
	"github.com/athNdev/carbon-panel/internal/operation"
	"github.com/athNdev/carbon-panel/internal/worldlib"
	v1 "github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1"
	"github.com/stretchr/testify/require"
)

type stoppedWorldObserver struct {
	containerID string
}

func (o *stoppedWorldObserver) Observe(_ context.Context, _, containerID string) (operation.Observed, error) {
	o.containerID = containerID
	return operation.Observed{Exists: true, ContainerID: containerID}, nil
}

func TestBindWorldProcessExitBeforeNetherPromotion(t *testing.T) {
	const requestID = "interrupted-family-swap"
	const crashExitCode = 47
	ctx := t.Context()
	openStore := func(root string, migrate bool) *storage.Store {
		t.Helper()
		store, err := storage.NewSQLiteStore(&config.Config{Database: config.DatabaseConfig{
			Path: filepath.Join(root, "world.db"), AutoMigrate: migrate,
		}})
		require.NoError(t, err)
		t.Cleanup(func() { _ = store.Close() })
		return store
	}

	// Only the child exits. By this rename the overworld has been promoted
	// and the old Nether retained. No deferred cleanup or journal finalization runs.
	if args := flag.Args(); len(args) == 4 && args[0] == "interrupt-bind" {
		root, serverID, revisionID := args[1], args[2], args[3]
		svc := newWorldRPCService(t, openStore(root, false), filepath.Join(root, "library"), &worldTestLifecycle{})
		svc.binder.SetAccessorDecorator(func(acc nodestorage.Accessor) nodestorage.Accessor {
			return &worldSwapObserver{Accessor: acc, rename: func(from, to string) error {
				if to == "world_nether" && strings.HasPrefix(from, ".world-library/stage-") {
					os.Exit(crashExitCode)
				}
				return nil
			}}
		})
		out, err := svc.BindWorld(ctx, connect.NewRequest(&v1.BindWorldRequest{
			ServerId: serverID, LevelName: "world", RevisionId: revisionID, RequestId: requestID,
		}))
		t.Fatalf("bind returned before the interruption: %v, %v", out, err)
	}

	root := t.TempDir()
	libraryRoot := filepath.Join(root, "library")
	require.NoError(t, os.Mkdir(libraryRoot, 0o755))
	seed := openStore(root, true)
	server := &storage.Server{
		ID: "swap-target", Name: "Swap target", NodeID: "local", Status: storage.StatusStopped,
		ContainerID: "fixture-world-container", DataPath: filepath.Join(root, "data"),
	}
	require.NoError(t, seed.CreateServer(ctx, server))
	source := filepath.Join(root, "two-families.zip")
	seedLiveWorldFamilies(t, server.DataPath, source)
	regionDir := filepath.Join(server.DataPath, "world_nether", "region")
	require.NoError(t, os.MkdirAll(regionDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(regionDir, "r.0.0.mca"), []byte("saved-nether-region"), 0o644))
	imported, err := worldlib.NewLocalImporter(seed, libraryRoot).ImportLocal(ctx, worldlib.ImportRequest{
		SHA256Checksum: sha256Hex(readFileBytes(t, source)), LicenseAttestation: "Synthetic test fixture",
	}, source)
	require.NoError(t, err)
	revision := imported.Revision
	require.NoError(t, seed.Close())

	executable, err := os.Executable()
	require.NoError(t, err)
	child := exec.CommandContext(ctx, executable, "-test.run=^"+t.Name()+"$", "--", "interrupt-bind", root, server.ID, revision.ID)
	output, err := child.CombinedOutput()
	var exit *exec.ExitError
	require.ErrorAs(t, err, &exit, "%s", output)
	require.Equal(t, crashExitCode, exit.ExitCode(), "%s", output)

	store := openStore(root, false)
	active, err := store.ListActiveServerOperations(ctx)
	require.NoError(t, err)
	require.Len(t, active, 1)
	op := active[0]
	require.Equal(t, operation.StorageKey(requestID, "world-bind"), op.RequestKey)
	require.Equal(t, storage.ServerOperationExecuting, op.Phase)

	observer := &stoppedWorldObserver{}
	summary, err := operation.RecoverInterrupted(ctx, store, observer, nil)
	require.NoError(t, err)
	require.Equal(t, server.ContainerID, observer.containerID)
	require.Equal(t, 1, summary.NeedsReview)
	svc := newWorldRPCService(t, store, libraryRoot, &worldTestLifecycle{})
	_, recoverErr := svc.binder.Recover(ctx, server.ID, server.DataPath, server.NodeID, 1)
	require.ErrorIs(t, recoverErr, worldlib.ErrUncertainOutcome)
	require.ErrorContains(t, recoverErr, storage.ErrServerOperationActive.Error())
	require.ErrorContains(t, recoverErr, op.ID)
	RecoverWorldBindings(ctx, store, svc.binder, nil)
	for _, key := range []string{requestID, "fresh-family-swap"} {
		out, err := svc.BindWorld(ctx, connect.NewRequest(&v1.BindWorldRequest{
			ServerId: server.ID, LevelName: "world", RevisionId: revision.ID, RequestId: key,
		}))
		require.NoError(t, err)
		require.Equal(t, "unknown", out.Msg.Outcome)
		require.Equal(t, op.ID, out.Msg.OperationId)
	}

	ops, err := store.ListRecentServerOperations(ctx, server.ID, 2)
	require.NoError(t, err)
	require.Len(t, ops, 1)
	require.Equal(t, op.ID, ops[0].ID)
	require.Equal(t, "world-bind", ops[0].Kind)
	require.Equal(t, storage.ServerOperationExecuting, ops[0].Phase)
	require.Equal(t, &server.ID, ops[0].ActiveServer)
	require.Contains(t, ops[0].LastError, "world bind was interrupted; confirm the live level family on the node before starting the server.")
	require.ErrorIs(t, store.AssertNoServerOperation(ctx, server.ID), storage.ErrServerOperationActive)
	require.Zero(t, countWorldEvents(t, store, activity.EventWorldBind, server.ID, ""))
	binding, err := store.GetWorldBinding(ctx, server.ID, "world")
	require.NoError(t, err)
	require.Equal(t, revision.ID, binding.RevisionID)

	data := os.DirFS(server.DataPath)
	old, err := fs.Glob(data, ".world-library/old-*")
	require.NoError(t, err)
	require.Len(t, old, 1)
	stageID := strings.TrimPrefix(path.Base(old[0]), "old-")
	staged := path.Join(".world-library", "stage-"+stageID, "extracted")
	for name, want := range map[string]string{
		"world/level.dat":                                  "new-world",
		path.Join(old[0], "world/level.dat"):               "old-world",
		path.Join(old[0], "world_nether/level.dat"):        "old-world_nether",
		path.Join(old[0], "world_nether/region/r.0.0.mca"): "saved-nether-region",
		path.Join(staged, "world_nether/level.dat"):        "new-world_nether",
	} {
		got, err := fs.ReadFile(data, name)
		require.NoError(t, err, "%s", name)
		require.Equal(t, want, string(got), "%s", name)
	}
	_, err = fs.Stat(data, "world_nether")
	require.ErrorIs(t, err, fs.ErrNotExist, "recovery must preserve the missing live Nether under the active lock")
}
