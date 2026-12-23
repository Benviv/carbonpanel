// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package scheduler

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/docker"
	"github.com/athNdev/carbon-panel/pkg/logger"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func createGitRepo(t *testing.T) string {
	repoDir, err := os.MkdirTemp("", "git-remote-*")
	require.NoError(t, err)

	runGit := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = repoDir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@test.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@test.com",
		)
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "git %v failed: %s", args, string(out))
	}

	runGit("init", "-b", "main")
	runGit("config", "user.email", "test@test.com")
	runGit("config", "user.name", "Test")

	// Create initial file
	err = os.MkdirAll(filepath.Join(repoDir, "config"), 0755)
	require.NoError(t, err)
	err = os.WriteFile(filepath.Join(repoDir, "config", "modpack.json"), []byte(`{"version": "1.0.0"}`), 0644)
	require.NoError(t, err)

	runGit("add", ".")
	runGit("commit", "-m", "Initial commit")

	return repoDir
}

func TestModpackUpdate_CloningStagingAndSync(t *testing.T) {
	remoteRepo := createGitRepo(t)
	defer os.RemoveAll(remoteRepo)

	serverDir, err := os.MkdirTemp("", "server-data-*")
	require.NoError(t, err)
	defer os.RemoveAll(serverDir)

	store := setupTestStore(t)
	defer store.Close()

	ctx := context.Background()
	log := logger.New()

	server := &storage.Server{
		ID:       uuid.New().String(),
		Name:     "modpack-server",
		DataPath: serverDir,
		Status:   storage.StatusRunning,
	}
	require.NoError(t, store.CreateServer(ctx, server))

	s := NewScheduler(store, nil, nil, nil, nil, log)

	// The product contract is an https:// modpack URL (see the proto field and
	// the UI placeholder), so validation rejects a local path. Serve the local
	// repo through the clone seam instead of weakening the allowlist.
	origClone, origFetch := cloneFn, fetchFn
	t.Cleanup(func() { cloneFn, fetchFn = origClone, origFetch })
	// NOTE: deliberately NOT defaultGitClone. That applies
	// GIT_ALLOW_PROTOCOL=https, which (correctly) refuses the local `file`
	// transport this test needs. Using it here would defeat the hardening.
	localSource := func(ctx context.Context, _ string, _ string, dir string) ([]byte, error) {
		cmd := exec.CommandContext(ctx, "git", "clone", "-b", "main", "--", remoteRepo, dir)
		return cmd.CombinedOutput()
	}
	cloneFn = localSource
	fetchFn = func(ctx context.Context, dir, branch string) ([]byte, error) {
		cmd := exec.CommandContext(ctx, "git", "-C", dir, "fetch", "origin", "--", branch)
		return cmd.CombinedOutput()
	}

	cfg := ModpackUpdateTaskConfig{
		GitURL:             "https://example.invalid/modpack.git",
		Branch:             "main",
		RestartImmediately: false,
		StageConfigUpdates: true,
	}
	cfgJSON, err := json.Marshal(cfg)
	require.NoError(t, err)

	task := &storage.ScheduledTask{
		ID:       uuid.New().String(),
		ServerID: server.ID,
		Name:     "git-modpack-sync",
		TaskType: storage.TaskTypeModpackUpdate,
		Config:   string(cfgJSON),
	}

	// 1. Initial Clone & Sync
	out, err := s.executeModpackUpdateTask(ctx, server, task)
	require.NoError(t, err)
	assert.Contains(t, out, "Initial modpack clone successful")

	// Verify file synced to server data dir
	syncedFile := filepath.Join(serverDir, "config", "modpack.json")
	content, err := os.ReadFile(syncedFile)
	require.NoError(t, err)
	assert.Equal(t, `{"version": "1.0.0"}`, string(content))

	// 2. Check no updates when unchanged
	out, err = s.executeModpackUpdateTask(ctx, server, task)
	require.NoError(t, err)
	assert.Contains(t, out, "is up to date at commit")

	// 3. Make a commit in remote repository
	err = os.WriteFile(filepath.Join(remoteRepo, "config", "modpack.json"), []byte(`{"version": "1.1.0"}`), 0644)
	require.NoError(t, err)

	cmd := exec.Command("git", "add", ".")
	cmd.Dir = remoteRepo
	require.NoError(t, cmd.Run())

	cmd = exec.Command("git", "commit", "-m", "Bump modpack version to 1.1.0")
	cmd.Dir = remoteRepo
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@test.com",
		"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@test.com",
	)
	require.NoError(t, cmd.Run())

	// 4. Run update task and verify staging + update
	out, err = s.executeModpackUpdateTask(ctx, server, task)
	require.NoError(t, err)
	assert.Contains(t, out, "Updated modpack from commit")

	// Verify server file has new version
	newContent, err := os.ReadFile(syncedFile)
	require.NoError(t, err)
	assert.Equal(t, `{"version": "1.1.0"}`, string(newContent))

	// Verify staging manifest was created
	stagedManifestPath := filepath.Join(serverDir, ".carbon-panel_modpack_staged", "staged_manifest.json")
	manifestBytes, err := os.ReadFile(stagedManifestPath)
	require.NoError(t, err)
	assert.Contains(t, string(manifestBytes), "config/modpack.json")
	assert.Contains(t, string(manifestBytes), `"status": "staged"`)
}

func TestModpackUpdate_StageIntoBatchLeavesLiveTree(t *testing.T) {
	remoteRepo := createGitRepo(t)
	t.Cleanup(func() { _ = os.RemoveAll(remoteRepo) })

	serverDir, err := os.MkdirTemp("", "server-data-*")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(serverDir) })

	store := setupTestStore(t)
	t.Cleanup(func() { _ = store.Close() })

	ctx := context.Background()
	server := &storage.Server{
		ID:       uuid.New().String(),
		Name:     "modpack-stage",
		DataPath: serverDir,
		Status:   storage.StatusRunning,
	}
	require.NoError(t, store.CreateServer(ctx, server))
	s := NewScheduler(store, nil, nil, nil, nil, logger.New())

	origClone, origFetch := cloneFn, fetchFn
	t.Cleanup(func() { cloneFn, fetchFn = origClone, origFetch })
	cloneFn = func(ctx context.Context, _ string, _ string, dir string) ([]byte, error) {
		cmd := exec.CommandContext(ctx, "git", "clone", "-b", "main", "--", remoteRepo, dir)
		return cmd.CombinedOutput()
	}
	fetchFn = func(ctx context.Context, dir, branch string) ([]byte, error) {
		cmd := exec.CommandContext(ctx, "git", "-C", dir, "fetch", "origin", "--", branch)
		return cmd.CombinedOutput()
	}

	cfg := ModpackUpdateTaskConfig{
		GitURL:             "https://example.invalid/modpack.git",
		Branch:             "main",
		RestartImmediately: true,
		StageIntoBatch:     true,
	}
	cfgJSON, err := json.Marshal(cfg)
	require.NoError(t, err)
	task := &storage.ScheduledTask{
		ID:       uuid.New().String(),
		ServerID: server.ID,
		Name:     "git-modpack-stage",
		TaskType: storage.TaskTypeModpackUpdate,
		Config:   string(cfgJSON),
	}

	out, err := s.executeModpackUpdateTask(ctx, server, task)
	require.NoError(t, err)
	assert.Contains(t, out, "staged into the open batch")
	assert.NoFileExists(t, filepath.Join(serverDir, "config", "modpack.json"))

	staged := false
	require.NoError(t, filepath.Walk(filepath.Join(serverDir, ".carbon-panel", "staged"), func(path string, info os.FileInfo, walkErr error) error {
		if walkErr == nil && info != nil && info.Name() == "modpack.json" {
			body, readErr := os.ReadFile(path)
			require.NoError(t, readErr)
			assert.Equal(t, `{"version": "1.0.0"}`, string(body))
			staged = true
		}
		return nil
	}))
	assert.True(t, staged)
	stored, err := store.GetServer(ctx, server.ID)
	require.NoError(t, err)
	assert.Equal(t, storage.StatusRunning, stored.Status)
	batch, err := store.OpenUpdateBatch(ctx, server.ID)
	require.NoError(t, err)
	require.NotNil(t, batch)
	rows, err := store.ListBatchContent(ctx, batch.ID)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.Equal(t, storage.StagedKindModpack, rows[0].Kind)

	// A later pack commit must refresh the pack already staged in the same open
	// batch. The constant "modpack" target is unfenced, so the repeated-target
	// rule must not turn this scheduled refresh into a task error.
	require.NoError(t, os.WriteFile(filepath.Join(remoteRepo, "config", "modpack.json"), []byte(`{"version": "1.2.0"}`), 0o644))
	commit := exec.Command("git", "add", ".")
	commit.Dir = remoteRepo
	require.NoError(t, commit.Run())
	commit = exec.Command("git", "commit", "-m", "Bump modpack version to 1.2.0")
	commit.Dir = remoteRepo
	commit.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@test.com",
		"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@test.com",
	)
	require.NoError(t, commit.Run())

	out, err = s.executeModpackUpdateTask(ctx, server, task)
	require.NoError(t, err, "a second staged pack update must refresh the already-staged pack")
	assert.Contains(t, out, "staged into the open batch")
	rows, err = store.ListBatchContent(ctx, batch.ID)
	require.NoError(t, err)
	require.Len(t, rows, 2, "both unfenced modpack stages stay in the open batch")
	assert.Equal(t, storage.StagedKindModpack, rows[1].Kind)
}

func TestModpackUpdate_MaintenanceWindow(t *testing.T) {
	log := logger.New()
	s := NewScheduler(nil, nil, nil, nil, nil, log)

	now := time.Now()
	// Create a cron expression that runs every minute
	everyMinute := "* * * * *"
	assert.True(t, s.isWithinMaintenanceWindow(everyMinute, now))

	// Invalid cron expression should return false
	assert.False(t, s.isWithinMaintenanceWindow("invalid cron", now))
}

// modpackStageFixture runs modpack tasks against a local repository.
type modpackStageFixture struct {
	t          *testing.T
	s          *Scheduler
	store      *storage.Store
	server     *storage.Server
	remoteRepo string
	cacheDir   string
}

func newModpackStageFixture(t *testing.T) *modpackStageFixture {
	t.Helper()
	remoteRepo := createGitRepo(t)
	t.Cleanup(func() { _ = os.RemoveAll(remoteRepo) })
	store := setupTestStore(t)
	t.Cleanup(func() { _ = store.Close() })
	server := &storage.Server{ID: uuid.NewString(), Name: "modpack-retry", DataPath: t.TempDir(), Status: storage.StatusRunning}
	require.NoError(t, store.CreateServer(context.Background(), server))

	origClone, origFetch := cloneFn, fetchFn
	t.Cleanup(func() { cloneFn, fetchFn = origClone, origFetch })
	cloneFn = func(ctx context.Context, _ string, _ string, dir string) ([]byte, error) {
		return exec.CommandContext(ctx, "git", "clone", "-b", "main", "--", remoteRepo, dir).CombinedOutput()
	}
	fetchFn = func(ctx context.Context, dir, branch string) ([]byte, error) {
		return exec.CommandContext(ctx, "git", "-C", dir, "fetch", "origin", "--", branch).CombinedOutput()
	}
	return &modpackStageFixture{
		t: t, s: NewScheduler(store, nil, nil, nil, nil, logger.New()), store: store, server: server,
		remoteRepo: remoteRepo, cacheDir: filepath.Join(server.DataPath, ".carbon-panel_modpack_git"),
	}
}

func (f *modpackStageFixture) task(name string) *storage.ScheduledTask {
	f.t.Helper()
	task := &storage.ScheduledTask{
		ID: uuid.NewString(), ServerID: f.server.ID, Name: name, TaskType: storage.TaskTypeModpackUpdate,
		Status: storage.TaskStatusEnabled, Schedule: storage.ScheduleTypeInterval, IntervalSecs: 3600,
	}
	f.setStaged(task, true)
	require.NoError(f.t, f.store.CreateScheduledTask(context.Background(), task))
	return task
}

func (f *modpackStageFixture) setStaged(task *storage.ScheduledTask, staged bool) {
	f.t.Helper()
	cfgJSON, err := json.Marshal(ModpackUpdateTaskConfig{GitURL: "https://example.invalid/modpack.git", StageIntoBatch: staged})
	require.NoError(f.t, err)
	task.Config = string(cfgJSON)
}

func (f *modpackStageFixture) push(version string) {
	f.t.Helper()
	require.NoError(f.t, os.WriteFile(filepath.Join(f.remoteRepo, "config", "modpack.json"), []byte(version), 0o644))
	out, err := exec.Command("git", "-C", f.remoteRepo, "commit", "-am", "Bump modpack version").CombinedOutput()
	require.NoError(f.t, err, string(out))
}

// run executes the task as the schedule does and checks its status and the
// versions that are staged afterwards.
func (f *modpackStageFixture) run(task *storage.ScheduledTask, status storage.ExecutionStatus, staged []string) *storage.TaskExecution {
	f.t.Helper()
	ctx := context.Background()
	execution, _ := f.s.executeTask(ctx, task, "scheduled", 0, nil)
	require.NotNil(f.t, execution)
	require.Equal(f.t, status, execution.Status, "%s%s", execution.Output, execution.Error)
	rows, err := f.store.ListStagedContent(ctx, f.server.ID)
	require.NoError(f.t, err)
	versions := []string{}
	for _, row := range rows {
		body, err := os.ReadFile(filepath.Join(f.server.DataPath, filepath.FromSlash(row.StagePath), "config", "modpack.json"))
		require.NoError(f.t, err)
		versions = append(versions, string(body))
	}
	require.Equal(f.t, staged, versions, "%s: %s", task.Name, execution.Output)
	return execution
}

// A commit that was fetched but not staged stays due. The clone's HEAD already
// matches the remote after a refused stage, so the next scheduled run has to
// tell "fetched" from "staged" without a new Git commit.
func TestModpackUpdate_RefusedStageIsRetriedWithoutNewCommit(t *testing.T) {
	f := newModpackStageFixture(t)
	ctx := context.Background()
	task, other := f.task("git-modpack-retry"), f.task("git-modpack-other")
	want := []string{}
	refuse := func(kind string) {
		t.Helper()
		op, _, err := f.store.BeginServerOperation(ctx, f.server.ID, f.server.NodeID, "", uuid.NewString(), kind, "digest")
		require.NoError(t, err)
		refused := f.run(task, storage.ExecutionStatusFailed, want)
		require.Contains(t, refused.Error, storage.ErrUpdateBatchConflict.Error())
		require.Contains(t, refused.Error, fmt.Sprintf("server operation %s (%s)", op.ID, kind))
		require.NoError(t, f.store.AdvanceServerOperation(ctx, op.ID, op.Phase, storage.ServerOperationComplete, ""))
	}

	// The first round clones the pack, the others fetch a new commit.
	for round, kind := range []string{"restore", "restore", "apply-batch", "discard-update-batch"} {
		version := fmt.Sprintf(`{"version": "1.%d.0"}`, round)
		if round > 0 {
			f.push(version)
		}
		refuse(kind)
		want = append(want, version)
		f.run(task, storage.ExecutionStatusCompleted, want)
		settled := f.run(task, storage.ExecutionStatusCompleted, want)
		require.Contains(t, settled.Output, "is up to date at commit")
	}

	// Another task may move the shared clone on and stage a newer commit. The
	// refused task still has to stage.
	f.push(`{"version": "2.0.0"}`)
	refuse("restore")
	f.push(`{"version": "2.1.0"}`)
	for _, next := range []*storage.ScheduledTask{other, task} {
		want = append(want, `{"version": "2.1.0"}`)
		f.run(next, storage.ExecutionStatusCompleted, want)
	}
}

// A panel that stops right after the first clone leaves a clone at the remote
// commit and no record of it. That is not a commit the task has staged.
func TestModpackUpdate_InterruptedFirstCloneIsStagedAfterRestart(t *testing.T) {
	f := newModpackStageFixture(t)
	task := f.task("git-modpack-restart")
	out, err := cloneFn(context.Background(), "", "", f.cacheDir)
	require.NoError(t, err, string(out))

	f.s = NewScheduler(f.store, nil, nil, nil, nil, logger.New())
	want := []string{`{"version": "1.0.0"}`}
	f.run(task, storage.ExecutionStatusCompleted, want)

	// A second restart finds the record in the clone.
	f.s = NewScheduler(f.store, nil, nil, nil, nil, logger.New())
	settled := f.run(task, storage.ExecutionStatusCompleted, want)
	require.Contains(t, settled.Output, "is up to date at commit")
}

// A clone whose record cannot be written fails the run before it stages.
// Otherwise every scheduled run would stage the same commit again.
func TestModpackUpdate_UnwritableRecordStagesNothing(t *testing.T) {
	f := newModpackStageFixture(t)
	task := f.task("git-modpack-locked")
	want := []string{`{"version": "1.0.0"}`}
	f.run(task, storage.ExecutionStatusCompleted, want)

	lock := filepath.Join(f.cacheDir, ".git", "refs", "carbon-panel", "delivered", task.ID+".lock")
	require.NoError(t, os.WriteFile(lock, nil, 0o600))
	f.push(`{"version": "1.1.0"}`)
	for range 2 {
		f.run(task, storage.ExecutionStatusFailed, want)
	}
	require.NoError(t, os.Remove(lock))
	f.run(task, storage.ExecutionStatusCompleted, append(want, `{"version": "1.1.0"}`))
}

// A task that applies the pack directly does not need a record to be up to
// date, and leaves one so that switching to staging does not repeat the commit.
func TestModpackUpdate_SwitchFromDirectToStaged(t *testing.T) {
	f := newModpackStageFixture(t)
	task := f.task("git-modpack-switch")
	f.setStaged(task, false)
	f.run(task, storage.ExecutionStatusCompleted, []string{})

	f.setStaged(task, true)
	settled := f.run(task, storage.ExecutionStatusCompleted, []string{})
	require.Contains(t, settled.Output, "is up to date at commit")

	require.NoError(t, forgetDeliveredModpack(context.Background(), f.cacheDir, task.ID))
	f.setStaged(task, false)
	direct := f.run(task, storage.ExecutionStatusCompleted, []string{})
	require.Contains(t, direct.Output, "is up to date at commit")

	// A refused sync leaves no record of the commit that was live before it.
	f.push(`{"version": "1.1.0"}`)
	f.run(task, storage.ExecutionStatusCompleted, []string{})
	f.push(`{"version": "1.2.0"}`)
	held, err := docker.TryBeginServerTransition(f.server.ID)
	require.NoError(t, err)
	t.Cleanup(held.Release)
	f.run(task, storage.ExecutionStatusFailed, []string{})
	delivered, err := deliveredModpackCommit(context.Background(), f.cacheDir, task.ID)
	require.NoError(t, err)
	require.Empty(t, delivered)
}
