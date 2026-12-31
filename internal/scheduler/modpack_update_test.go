// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package scheduler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/docker"
	"github.com/athNdev/carbon-panel/internal/snapshot"
	"github.com/athNdev/carbon-panel/internal/staging"
	"github.com/athNdev/carbon-panel/pkg/logger"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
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
	// On disk: a caller that leaves during a transaction can cost the store its
	// connection, and a database in memory goes with it.
	store := setupTestStoreAt(t, filepath.Join(t.TempDir(), "panel.db"))
	t.Cleanup(func() { _ = store.Close() })
	server := &storage.Server{ID: uuid.NewString(), Name: "modpack-retry", DataPath: t.TempDir(), Status: storage.StatusRunning}
	require.NoError(t, store.CreateServer(context.Background(), server))

	origClone, origFetch := cloneFn, fetchFn
	t.Cleanup(func() { cloneFn, fetchFn = origClone, origFetch })
	cloneFn = func(ctx context.Context, _ string, branch string, dir string) ([]byte, error) {
		return exec.CommandContext(ctx, "git", modpackCloneArgs(remoteRepo, branch, dir)...).CombinedOutput()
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
	out, err := cloneFn(context.Background(), "", "main", f.cacheDir)
	require.NoError(t, err, string(out))

	f.s = NewScheduler(f.store, nil, nil, nil, nil, logger.New())
	want := []string{`{"version": "1.0.0"}`}
	f.run(task, storage.ExecutionStatusCompleted, want)

	// A second restart finds the record in the clone.
	f.s = NewScheduler(f.store, nil, nil, nil, nil, logger.New())
	settled := f.run(task, storage.ExecutionStatusCompleted, want)
	require.Contains(t, settled.Output, "is up to date at commit")
}

// A new clone is marked before anything is fetched. Without the mark, an
// interrupted first clone would count as one from an earlier version.
func TestModpackUpdate_CloneIsMarkedBeforeItFetches(t *testing.T) {
	remote, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = remote.Close() })
	dir := filepath.Join(t.TempDir(), "clone")
	config := make(chan string, 1)
	go func() {
		conn, err := remote.Accept()
		if err != nil {
			return
		}
		body, _ := os.ReadFile(filepath.Join(dir, ".git", "config"))
		config <- string(body)
		_ = conn.Close()
		_ = remote.Close()
	}()
	t.Setenv("NO_PROXY", "127.0.0.1")
	_, err = defaultGitClone(context.Background(), "https://"+remote.Addr().String()+"/pack.git", "main", dir)
	require.Error(t, err, "the remote sends nothing")
	select {
	case body := <-config:
		require.Contains(t, body, "deliveryrecords = true")
	default:
		t.Fatal("Git did not contact the remote")
	}
}

// oldClone leaves the clone of a version that kept no delivery records.
func (f *modpackStageFixture) oldClone() {
	f.t.Helper()
	f.git(".", "clone", "-b", "main", "--", f.remoteRepo, f.cacheDir)
}

func (f *modpackStageFixture) git(dir string, args ...string) string {
	f.t.Helper()
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
	require.NoError(f.t, err, string(out))
	return strings.TrimSpace(string(out))
}

// refused runs the task while a restore holds the server.
func (f *modpackStageFixture) refused(task *storage.ScheduledTask, staged []string) {
	f.t.Helper()
	ctx := context.Background()
	op, _, err := f.store.BeginServerOperation(ctx, f.server.ID, f.server.NodeID, "", uuid.NewString(), "restore", "digest")
	require.NoError(f.t, err)
	run := f.run(task, storage.ExecutionStatusFailed, staged)
	require.Contains(f.t, run.Error, storage.ErrUpdateBatchConflict.Error())
	require.NoError(f.t, f.store.AdvanceServerOperation(ctx, op.ID, op.Phase, storage.ServerOperationComplete, ""))
}

// onTaskList calls fn each time the tasks of a server are listed.
func (f *modpackStageFixture) onTaskList(fn func() error) {
	f.t.Helper()
	require.NoError(f.t, f.store.DB().Callback().Query().Before("gorm:query").Register("test:task_list", func(tx *gorm.DB) {
		if _, ok := tx.Statement.Dest.(*[]*storage.ScheduledTask); ok {
			if err := fn(); err != nil {
				_ = tx.AddError(err)
			}
		}
	}))
}

// The clone of an earlier version is at the remote commit, and the operator has
// edited the live pack since. Scheduled runs and a restart must leave the edit.
func TestModpackUpdate_LegacyCloneKeepsLocalEdits(t *testing.T) {
	f := newModpackStageFixture(t)
	ctx := context.Background()
	task, other, direct := f.task("git-modpack-legacy"), f.task("git-modpack-legacy-other"), f.task("git-modpack-legacy-direct")
	f.setStaged(direct, false)
	backup := f.task("later-a-modpack-task")
	require.NoError(t, f.store.DB().Model(backup).Update("task_type", storage.TaskTypeBackup).Error)
	f.oldClone()
	live := filepath.Join(f.server.DataPath, "config", "modpack.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(live), 0o755))
	require.NoError(t, os.WriteFile(live, []byte("local edit"), 0o644))

	restartKeepsEdit := func() {
		t.Helper()
		undo, err := staging.CommitNextRestartFiles(ctx, f.store, f.server, nil, nil)
		require.NoError(t, err)
		if undo != nil {
			undo.Finish()
		}
		body, err := os.ReadFile(live)
		require.NoError(t, err)
		require.Equal(t, "local edit", string(body), "a scheduled run and a restart replaced the edit")
	}
	_, err := f.s.executeTask(ctx, task, "scheduled", 0, nil)
	require.NoError(t, err)
	restartKeepsEdit()

	for range 2 {
		for _, next := range []*storage.ScheduledTask{task, other, direct} {
			// A restart of the panel does not change the answer.
			f.s = NewScheduler(f.store, nil, nil, nil, nil, logger.New())
			settled := f.run(next, storage.ExecutionStatusCompleted, []string{})
			require.Contains(t, settled.Output, "is up to date at commit")
		}
	}
	require.NoDirExists(t, filepath.Join(f.cacheDir, ".git", "refs", "carbon-panel"), "nothing was delivered yet")
	// Switching a task to staging is not a new commit either.
	f.setStaged(direct, true)
	f.run(direct, storage.ExecutionStatusCompleted, []string{})
	restartKeepsEdit()

	// A modpack task that is added afterwards has delivered nothing, as in any
	// other clone. So has one that was no modpack task before.
	want := []string{`{"version": "1.0.0"}`}
	f.run(f.task("git-modpack-added"), storage.ExecutionStatusCompleted, want)
	backup.TaskType = storage.TaskTypeModpackUpdate
	want = append(want, `{"version": "1.0.0"}`)
	f.run(backup, storage.ExecutionStatusCompleted, want)
}

// The first run in a legacy clone may be the one that moves it. The other tasks
// still get the new commit, and a refused staging is still retried, also when
// the remote has gone back to the commit of the older clone.
func TestModpackUpdate_LegacyCloneStagesNewCommit(t *testing.T) {
	for _, first := range []string{"staged", "refused", "refused after the remote went back", "direct"} {
		t.Run(first, func(t *testing.T) {
			f := newModpackStageFixture(t)
			task, other := f.task("git-modpack-legacy"), f.task("git-modpack-legacy-other")
			f.oldClone()
			f.push(`{"version": "1.1.0"}`)
			want, tasks := []string{}, []*storage.ScheduledTask{task, other}
			switch first {
			case "refused":
				f.refused(task, want)
			case "refused after the remote went back":
				f.refused(task, want)
				f.git(f.remoteRepo, "reset", "--hard", "HEAD~1")
				f.refused(task, want)
				want = []string{`{"version": "1.0.0"}`}
				f.run(task, storage.ExecutionStatusCompleted, want)
				return
			case "direct":
				f.setStaged(task, false)
				f.run(task, storage.ExecutionStatusCompleted, want)
				tasks = tasks[1:]
			}
			for _, next := range tasks {
				want = append(want, `{"version": "1.1.0"}`)
				f.run(next, storage.ExecutionStatusCompleted, want)
			}
			for _, next := range []*storage.ScheduledTask{task, other} {
				settled := f.run(next, storage.ExecutionStatusCompleted, want)
				require.Contains(t, settled.Output, "is up to date at commit")
			}
		})
	}
}

// The version before the mark kept records too. A clone in which it started a
// delivery works as before, so a commit that a task has not recorded there is still due.
func TestModpackUpdate_UnmarkedCloneWithRecordsIsNoLegacyClone(t *testing.T) {
	ctx := context.Background()
	for _, state := range []string{"new commit refused", "first clone refused", "moved by another task", "packed records only"} {
		t.Run(state, func(t *testing.T) {
			f := newModpackStageFixture(t)
			task, other := f.task("git-modpack-unmarked"), f.task("git-modpack-unmarked-other")
			f.oldClone()
			want := []string{`{"version": "1.1.0"}`}
			if state == "first clone refused" {
				require.NoError(t, forgetDeliveredModpack(ctx, f.cacheDir, task.ID))
				want = []string{`{"version": "1.0.0"}`}
			} else {
				require.NoError(t, recordDeliveredModpack(ctx, f.cacheDir, task.ID, "HEAD"))
				f.push(`{"version": "1.1.0"}`)
				f.git(f.cacheDir, "fetch", "origin", "--", "main")
				f.git(f.cacheDir, "reset", "--hard", "FETCH_HEAD")
				require.NoError(t, forgetDeliveredModpack(ctx, f.cacheDir, task.ID))
			}
			switch state {
			case "moved by another task":
				require.NoError(t, recordDeliveredModpack(ctx, f.cacheDir, other.ID, "HEAD"))
			case "packed records only":
				require.NoError(t, recordDeliveredModpack(ctx, f.cacheDir, other.ID, "HEAD"))
				f.git(f.cacheDir, "pack-refs", "--all")
				require.NoError(t, os.RemoveAll(filepath.Join(f.cacheDir, ".git", "refs", "carbon-panel")))
			}
			f.run(task, storage.ExecutionStatusCompleted, want)
			settled := f.run(task, storage.ExecutionStatusCompleted, want)
			require.Contains(t, settled.Output, "is up to date at commit")
			require.NoDirExists(t, legacyModpackDir(f.cacheDir))
		})
	}
}

// A legacy clone whose first fetch never finished has delivered nothing.
func TestModpackUpdate_LegacyCloneWithoutCommitIsStaged(t *testing.T) {
	f := newModpackStageFixture(t)
	task := f.task("git-modpack-legacy-empty")
	f.git(".", "init", "-b", "main", f.cacheDir)
	f.git(f.cacheDir, "remote", "add", "origin", f.remoteRepo)
	f.refused(task, []string{})
	f.run(task, storage.ExecutionStatusCompleted, []string{`{"version": "1.0.0"}`})
}

// A direct run goes on when the task list cannot be read, and moves the older
// clone. The next run must not take the new commit for the old one, or the other
// tasks would never stage it.
func TestModpackUpdate_LegacyCloneMovedBeforeItsTasksAreRecorded(t *testing.T) {
	f := newModpackStageFixture(t)
	ctx := context.Background()
	direct, other := f.task("git-modpack-legacy-direct"), f.task("git-modpack-legacy-other")
	f.setStaged(direct, false)
	f.oldClone()
	old := f.git(f.cacheDir, "rev-parse", "HEAD")

	// Without the commit itself there is nothing to go on with.
	_, err := f.s.keepLegacyModpackCommit(ctx, f.cacheDir, "")
	require.Error(t, err)
	config := filepath.Join(f.cacheDir, ".git", "config")
	valid, err := os.ReadFile(config)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(config, []byte("[broken"), 0o644))
	_, err = f.s.keepLegacyModpackCommit(ctx, f.cacheDir, old)
	require.ErrorContains(t, err, "read the settings of the modpack clone")
	require.NoError(t, os.WriteFile(config, valid, 0o644))
	// Nor when Git cannot say whether the clone has records.
	packed := filepath.Join(f.cacheDir, ".git", "packed-refs")
	valid, err = os.ReadFile(packed)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(packed, []byte("broken\n"), 0o644))
	_, err = f.s.keepLegacyModpackCommit(ctx, f.cacheDir, old)
	require.ErrorContains(t, err, "list the delivery records of the modpack clone")
	require.NoError(t, os.WriteFile(packed, valid, 0o644))
	f.push(`{"version": "1.1.0"}`)
	kept := filepath.Join(f.cacheDir, ".git", "carbon-panel-legacy-commit")
	require.NoError(t, os.Mkdir(kept, 0o755))
	failed := f.run(direct, storage.ExecutionStatusFailed, []string{})
	require.Contains(t, failed.Error, "read the kept commit")
	require.Equal(t, old, f.git(f.cacheDir, "rev-parse", "HEAD"))
	require.NoError(t, os.Remove(kept))

	listErr := errors.New("the task list cannot be read")
	f.onTaskList(func() error { return listErr })
	f.run(direct, storage.ExecutionStatusCompleted, []string{})
	failed = f.run(other, storage.ExecutionStatusFailed, []string{})
	require.Contains(t, failed.Error, listErr.Error())
	require.NoDirExists(t, legacyModpackDir(f.cacheDir))
	// The direct run has left a trace of records, which must not count.
	require.DirExists(t, filepath.Join(f.cacheDir, ".git", "refs", "carbon-panel"))
	commit, err := f.s.keepLegacyModpackCommit(ctx, f.cacheDir, f.git(f.cacheDir, "rev-parse", "HEAD"))
	require.NoError(t, err)
	require.Equal(t, old, commit)
	listErr = nil
	body, err := os.ReadFile(filepath.Join(f.server.DataPath, "config", "modpack.json"))
	require.NoError(t, err)
	require.Equal(t, `{"version": "1.1.0"}`, string(body))
	f.run(other, storage.ExecutionStatusCompleted, []string{`{"version": "1.1.0"}`})

	// The tasks are recorded once.
	listErr = errors.New("the task list is read again")
	f.run(other, storage.ExecutionStatusCompleted, []string{`{"version": "1.1.0"}`})
}

// A legacy clone does not move, and nothing is staged from it, until its commit
// is kept and counted.
func TestModpackUpdate_LegacyCommitThatCannotBeWritten(t *testing.T) {
	f := newModpackStageFixture(t)
	direct, staged := f.task("git-modpack-legacy-direct"), f.task("git-modpack-legacy-staged")
	f.setStaged(direct, false)
	f.oldClone()
	old := f.git(f.cacheDir, "rev-parse", "HEAD")
	write := writeLegacyModpackFile
	t.Cleanup(func() { writeLegacyModpackFile = write })

	f.push(`{"version": "1.1.0"}`)
	writeLegacyModpackFile = func(string, string) error {
		lock, ok := f.s.legacyModpackLocks.Load(f.cacheDir)
		require.True(t, ok)
		require.False(t, lock.(*sync.Mutex).TryLock(), "another run could write the file as well")
		return errors.New("disk full")
	}
	failed := f.run(direct, storage.ExecutionStatusFailed, []string{})
	require.Contains(t, failed.Error, "keep the commit of the modpack clone: disk full")
	require.Equal(t, old, f.git(f.cacheDir, "rev-parse", "HEAD"))
	f.git(f.remoteRepo, "reset", "--hard", "HEAD~1")

	inDir := func(path string) bool { return filepath.Base(path) == staged.ID }
	writeLegacyModpackFile = func(path, commit string) error {
		if inDir(path) {
			return errors.New("disk full")
		}
		return write(path, commit)
	}
	failed = f.run(staged, storage.ExecutionStatusFailed, []string{})
	require.Contains(t, failed.Error, "record the commit of a legacy modpack clone: disk full")
	writeLegacyModpackFile = func(path, commit string) error {
		if inDir(path) {
			return os.RemoveAll(filepath.Dir(path)) // the rename that follows fails
		}
		return nil
	}
	failed = f.run(staged, storage.ExecutionStatusFailed, []string{})
	require.Contains(t, failed.Error, "record the commit of a legacy modpack clone: rename")

	writeLegacyModpackFile = write
	f.run(staged, storage.ExecutionStatusCompleted, []string{})
}

// A kept commit that is damaged says nothing, and the clone may have moved since.
// The runs go on as in a clone that has records, and no commit is lost.
func TestModpackUpdate_DamagedLegacyCommit(t *testing.T) {
	for _, body := range []string{"", "0123abc"} {
		f := newModpackStageFixture(t)
		task := f.task("git-modpack-legacy-damaged")
		f.oldClone()
		require.NoError(t, os.WriteFile(filepath.Join(f.cacheDir, ".git", "carbon-panel-legacy-commit"), []byte(body), 0o600))
		want := []string{`{"version": "1.0.0"}`}
		f.run(task, storage.ExecutionStatusCompleted, want)
		f.run(task, storage.ExecutionStatusCompleted, want)
		require.NoDirExists(t, legacyModpackDir(f.cacheDir))
	}
}

// The lock of a legacy clone holds up only runs that use that clone for the
// first time.
func TestModpackUpdate_LegacyLockStopsNoOtherClone(t *testing.T) {
	for _, clone := range []string{"marked", "legacy, counted", "legacy, another clone is locked"} {
		t.Run(clone, func(t *testing.T) {
			f := newModpackStageFixture(t)
			task, want := f.task("git-modpack-lock"), []string{}
			locked := f.cacheDir
			switch clone {
			case "marked":
				want = append(want, `{"version": "1.0.0"}`)
				f.run(task, storage.ExecutionStatusCompleted, want)
			case "legacy, counted":
				f.oldClone()
				f.run(task, storage.ExecutionStatusCompleted, want)
			default:
				f.oldClone()
				locked = filepath.Join(t.TempDir(), "another")
			}
			lock := &sync.Mutex{}
			lock.Lock()
			f.s.legacyModpackLocks.Store(locked, lock)
			done := make(chan error, 1)
			go func() {
				_, err := f.s.executeModpackUpdateTask(context.Background(), f.server, task)
				done <- err
			}()
			select {
			case err := <-done:
				lock.Unlock()
				require.NoError(t, err)
			case <-time.After(30 * time.Second):
				lock.Unlock()
				<-done
				t.Fatal("the run waited for the lock")
			}
		})
	}
}

// Two runs can come to a legacy clone together. The one that comes second waits
// for its turn, and must not count the commit that the first has moved the clone
// to as delivered. The first goes on when the commit was counted under it, which
// only something outside the scheduler can do now.
func TestModpackUpdate_LegacyCloneReachedByTwoRuns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newModpackStageFixture(t)
		first, second := f.task("git-modpack-first"), f.task("git-modpack-second")
		f.oldClone()
		old := f.git(f.cacheDir, "rev-parse", "HEAD")
		f.push(`{"version": "1.1.0"}`)
		var beside <-chan *storage.TaskExecution
		met := false
		f.onTaskList(func() error {
			if !met {
				met = true
				beside = f.beside(second)
				require.Empty(t, beside, "the second run did not wait")
				require.NoError(t, f.s.countLegacyModpackCommit(context.Background(), f.cacheDir, f.server.ID, old))
				require.DirExists(t, legacyModpackDir(f.cacheDir))
			}
			return nil
		})
		f.completed(first)
		require.True(t, met)
		require.Equal(t, storage.ExecutionStatusCompleted, (<-beside).Status)
		left, err := filepath.Glob(legacyModpackDir(f.cacheDir) + "-*")
		require.NoError(t, err)
		require.Empty(t, left)
		settled := f.run(second, storage.ExecutionStatusCompleted, []string{`{"version": "1.1.0"}`, `{"version": "1.1.0"}`})
		require.Contains(t, settled.Output, "is up to date at commit")
	})
}

// If the kept commit of a legacy clone can be neither read nor removed, nothing
// is staged, because the next run could not tell either.
func TestModpackUpdate_UnreadableLegacyCommitStagesNothing(t *testing.T) {
	f := newModpackStageFixture(t)
	task := f.task("git-modpack-legacy-unreadable")
	f.oldClone()
	f.run(task, storage.ExecutionStatusCompleted, []string{})
	kept := filepath.Join(legacyModpackDir(f.cacheDir), task.ID)
	require.NoError(t, os.Remove(kept))
	require.NoError(t, os.MkdirAll(filepath.Join(kept, "in-the-way"), 0o755))
	unread := f.run(task, storage.ExecutionStatusFailed, []string{})
	require.Contains(t, unread.Error, "read the delivered modpack commit")
	f.push(`{"version": "1.1.0"}`)
	unremoved := f.run(task, storage.ExecutionStatusFailed, []string{})
	require.Contains(t, unremoved.Error, "remove the old record of the delivered modpack commit")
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

// otherBranch gives the remote a second branch and a task that stages it.
func (f *modpackStageFixture) otherBranch() *storage.ScheduledTask {
	f.t.Helper()
	f.git(f.remoteRepo, "checkout", "-b", "other")
	f.push(`{"version": "other"}`)
	f.git(f.remoteRepo, "checkout", "main")
	task := f.task("git-modpack-other-branch")
	task.Config = `{"git_url":"https://example.invalid/modpack.git","branch":"other","stage_into_batch":true}`
	return task
}

func (f *modpackStageFixture) version(root string) string {
	f.t.Helper()
	body, err := os.ReadFile(filepath.Join(root, "config", "modpack.json"))
	require.NoError(f.t, err)
	return string(body)
}

// beforeCopy gives the scheduler a snapshot engine and calls fn once, when a
// sync writes the record of its snapshot. The sync has reset the clone to its
// commit by then and has not copied from it yet.
func (f *modpackStageFixture) beforeCopy(fn func()) {
	f.t.Helper()
	f.s.SetSnapshotEngine(snapshot.NewEngine(f.store, nil, nil, logger.New(), snapshot.Config{BackupDir: f.t.TempDir()}))
	called := false
	require.NoError(f.t, f.store.DB().Callback().Create().Before("gorm:begin_transaction").Register("test:snapshot", func(tx *gorm.DB) {
		if _, ok := tx.Statement.Dest.(*storage.ServerSnapshot); ok && !called {
			called = true
			fn()
		}
	}))
	f.t.Cleanup(func() { require.True(f.t, called, "no snapshot was made") })
}

// beside starts a scheduled run of task next to the run that calls it. It
// returns when that run has ended or cannot go on before the caller does, and
// gives the run's record once it has ended. It needs a synctest bubble.
func (f *modpackStageFixture) beside(task *storage.ScheduledTask) <-chan *storage.TaskExecution {
	ended := make(chan *storage.TaskExecution, 1)
	go func() {
		execution, _ := f.s.executeTask(context.Background(), task, "scheduled", 0, nil)
		ended <- execution
	}()
	synctest.Wait()
	return ended
}

// completed runs the task as the schedule does. Unlike run it does not look at
// what is staged, which a run beside it may be changing.
func (f *modpackStageFixture) completed(task *storage.ScheduledTask) {
	f.t.Helper()
	execution, _ := f.s.executeTask(context.Background(), task, "scheduled", 0, nil)
	require.NotNil(f.t, execution)
	require.Equal(f.t, storage.ExecutionStatusCompleted, execution.Status, "%s%s", execution.Output, execution.Error)
}

// turnTaken reports whether a run has its turn on the clone of the server.
func (f *modpackStageFixture) turnTaken() bool {
	turn, ok := f.s.modpackCloneTurns.Load(f.cacheDir)
	return ok && len(turn.(chan struct{})) == 1
}

// A task of another branch may come due while a sync makes its snapshot. The
// sync has reset the clone to its commit by then. The other run waits, so the
// sync copies its own commit and not the one of the other branch.
func TestModpackUpdate_RunWaitsWhileAnotherCopiesFromTheClone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newModpackStageFixture(t)
		direct, other := f.task("git-modpack-direct"), f.otherBranch()
		f.setStaged(direct, false)
		f.run(direct, storage.ExecutionStatusCompleted, []string{})
		f.push(`{"version": "2.0.0"}`)

		var beside <-chan *storage.TaskExecution
		f.beforeCopy(func() { beside = f.beside(other) })
		f.completed(direct)
		require.Equal(t, storage.ExecutionStatusCompleted, (<-beside).Status)
		require.Equal(t, `{"version": "2.0.0"}`, f.version(f.server.DataPath))
		require.Equal(t, f.git(f.remoteRepo, "rev-parse", "main"), f.git(f.cacheDir, "rev-parse", deliveredModpackRef(direct.ID)))

		// The other run had its turn after the sync and staged its own commit.
		settled := f.run(other, storage.ExecutionStatusCompleted, []string{`{"version": "other"}`})
		require.Contains(t, settled.Output, "is up to date at commit")
	})
}

// A task of another branch may come due right after a run has fetched. Its
// fetch would replace FETCH_HEAD, which the run has yet to read.
func TestModpackUpdate_RunWaitsWhileAnotherReadsItsFetch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newModpackStageFixture(t)
		direct, other := f.task("git-modpack-direct"), f.otherBranch()
		f.setStaged(direct, false)
		f.run(direct, storage.ExecutionStatusCompleted, []string{})
		f.push(`{"version": "2.0.0"}`)

		var beside <-chan *storage.TaskExecution
		fetch, met := fetchFn, false
		fetchFn = func(ctx context.Context, dir, branch string) ([]byte, error) {
			out, err := fetch(ctx, dir, branch)
			if !met {
				met = true
				beside = f.beside(other)
			}
			return out, err
		}
		f.completed(direct)
		require.Equal(t, storage.ExecutionStatusCompleted, (<-beside).Status)
		require.Equal(t, `{"version": "2.0.0"}`, f.version(f.server.DataPath))
		f.run(other, storage.ExecutionStatusCompleted, []string{`{"version": "other"}`})
	})
}

// Two tasks may come due on a server that has no clone yet. The second waits
// for the clone of the first and then fetches into it.
func TestModpackUpdate_RunWaitsWhileAnotherMakesTheClone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newModpackStageFixture(t)
		first, second := f.task("git-modpack-first"), f.task("git-modpack-second")

		var beside <-chan *storage.TaskExecution
		clone, met := cloneFn, false
		cloneFn = func(ctx context.Context, url, branch, dir string) ([]byte, error) {
			if !met {
				met = true
				beside = f.beside(second)
			}
			return clone(ctx, url, branch, dir)
		}
		f.completed(first)
		execution := <-beside
		require.Equal(t, storage.ExecutionStatusCompleted, execution.Status, "%s%s", execution.Output, execution.Error)
		require.Contains(t, execution.Output, "was fetched earlier, with no record that this task staged it")
		f.run(first, storage.ExecutionStatusCompleted, []string{`{"version": "1.0.0"}`, `{"version": "1.0.0"}`})
	})
}

// A run whose time is up before its turn says so. It has not fetched, has not
// moved the clone, and has left its delivery record and the staged content.
func TestModpackUpdate_RunOutOfTimeBeforeItsTurn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newModpackStageFixture(t)
		direct, waiting := f.task("git-modpack-direct"), f.task("git-modpack-waiting")
		f.setStaged(direct, false)
		waiting.Timeout = 60
		f.run(direct, storage.ExecutionStatusCompleted, []string{})
		want := []string{`{"version": "1.0.0"}`}
		f.run(waiting, storage.ExecutionStatusCompleted, want)
		f.push(`{"version": "2.0.0"}`)

		f.beforeCopy(func() {
			clone := func() string {
				return f.git(f.cacheDir, "rev-parse", "HEAD", "FETCH_HEAD", deliveredModpackRef(waiting.ID))
			}
			before := clone()
			late := f.run(waiting, storage.ExecutionStatusTimeout, want)
			require.Equal(t, "execution timed out", late.Error)
			require.Equal(t, "This attempt fetched, staged and copied nothing: it ended before its turn on the server's modpack clone", late.Output)
			// So does a run whose caller has left.
			gone, leave := context.WithCancel(context.Background())
			leave()
			_, err := f.s.executeModpackUpdateTask(gone, f.server, waiting)
			require.ErrorIs(t, err, context.Canceled)
			require.ErrorContains(t, err, "wait for a turn on the modpack clone")
			require.Equal(t, before, clone())
			require.Equal(t, `{"version": "1.0.0"}`, f.version(f.server.DataPath))
		})
		f.run(direct, storage.ExecutionStatusCompleted, want)
		require.Equal(t, `{"version": "2.0.0"}`, f.version(f.server.DataPath))

		// The commit is still due for the task that waited.
		f.run(waiting, storage.ExecutionStatusCompleted, append(want, `{"version": "2.0.0"}`))
	})
}

// A run waits only for runs on the same server.
func TestModpackUpdate_RunsOfTwoServersDoNotWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newModpackStageFixture(t)
		ctx := context.Background()
		here, there := f.task("git-modpack-here"), f.task("git-modpack-there")
		elsewhere := &storage.Server{ID: uuid.NewString(), Name: "modpack-elsewhere", DataPath: t.TempDir(), Status: storage.StatusRunning}
		require.NoError(t, f.store.CreateServer(ctx, elsewhere))
		there.ServerID = elsewhere.ID
		require.NoError(t, f.store.UpdateScheduledTask(ctx, there))

		clone, met := cloneFn, false
		cloneFn = func(ctx context.Context, url, branch, dir string) ([]byte, error) {
			if !met {
				met = true
				require.True(t, f.turnTaken())
				f.completed(there)
			}
			return clone(ctx, url, branch, dir)
		}
		f.run(here, storage.ExecutionStatusCompleted, []string{`{"version": "1.0.0"}`})
		require.True(t, met)
		staged, err := f.store.ListStagedContent(ctx, elsewhere.ID)
		require.NoError(t, err)
		require.Len(t, staged, 1)
	})
}

// A run that fails ends its turn, so the next run does not wait for it.
func TestModpackUpdate_FailedRunEndsItsTurn(t *testing.T) {
	for name, fail := range map[string]func(*modpackStageFixture, *storage.ScheduledTask) string{
		"the fetch fails": func(f *modpackStageFixture, task *storage.ScheduledTask) string {
			fetch := fetchFn
			fetchFn = func(context.Context, string, string) ([]byte, error) {
				fetchFn = fetch
				return nil, errors.New("the remote does not answer")
			}
			return "git fetch failed"
		},
		"staging is refused": func(f *modpackStageFixture, task *storage.ScheduledTask) string {
			op, _, err := f.store.BeginServerOperation(context.Background(), f.server.ID, f.server.NodeID, "", uuid.NewString(), "restore", "digest")
			require.NoError(f.t, err)
			f.t.Cleanup(func() {
				require.NoError(f.t, f.store.AdvanceServerOperation(context.Background(), op.ID, op.Phase, storage.ServerOperationComplete, ""))
			})
			return "stage modpack into batch"
		},
		"the copy fails": func(f *modpackStageFixture, task *storage.ScheduledTask) string {
			f.setStaged(task, false)
			inTheWay := filepath.Join(f.server.DataPath, "config", "modpack.json", "in-the-way")
			require.NoError(f.t, os.MkdirAll(inTheWay, 0o755))
			return "failed to copy modpack files"
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newModpackStageFixture(t)
				task := f.task("git-modpack-failing")
				want := []string{`{"version": "1.0.0"}`}
				f.run(task, storage.ExecutionStatusCompleted, want)
				f.push(`{"version": "2.0.0"}`)
				reason := fail(f, task)
				failed := f.run(task, storage.ExecutionStatusFailed, want)
				require.Contains(t, failed.Error, reason)
				require.False(t, f.turnTaken())
			})
		})
	}
}

// A sync keeps its turn until its copy has ended, so no other run resets the
// work tree under the copy. It ends the turn before the restart, which can
// take long and does not use the clone.
func TestModpackUpdate_TurnEndsBetweenCopyAndRestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newModpackStageFixture(t)
		direct := f.task("git-modpack-direct")
		direct.Config = `{"git_url":"https://example.invalid/modpack.git","restart_immediately":true}`
		taken := []bool{}
		docker.SetTransitionEndNotifier(func(string) { taken = append(taken, f.turnTaken()) })
		t.Cleanup(func() { docker.SetTransitionEndNotifier(nil) })

		failed := f.run(direct, storage.ExecutionStatusFailed, []string{})
		require.Contains(t, failed.Error, "server has no container")
		require.Equal(t, `{"version": "1.0.0"}`, f.version(f.server.DataPath))
		require.Equal(t, []bool{true, false}, taken, "when the copy gives up the server, and when the restart does")
	})
}

// A run whose context has already ended gets no turn, also when the turn is
// free: select may take either ready case, so one attempt cannot show it.
func TestModpackUpdate_EndedRunGetsNoFreeTurn(t *testing.T) {
	s := &Scheduler{}
	dir := t.TempDir()
	ended, cancel := context.WithCancel(context.Background())
	cancel()
	for i := range 200 {
		endTurn, err := s.takeModpackCloneTurn(ended, dir)
		if err == nil {
			endTurn()
			t.Fatalf("attempt %d: a run whose context had ended got the turn", i)
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("attempt %d: error %v does not carry the context's", i, err)
		}
	}
	endTurn, err := s.takeModpackCloneTurn(context.Background(), dir)
	if err != nil {
		t.Fatalf("the turn was not left free: %v", err)
	}
	endTurn()
}
