// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package scheduler

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/docker"
	"github.com/athNdev/carbon-panel/internal/snapshot"
	"github.com/athNdev/carbon-panel/pkg/logger"
	"github.com/stretchr/testify/require"
)

// copyTask adds a task that copies the pack at ref into the live folder.
func (f *modpackStageFixture) copyTask(name, ref string, rollback bool) *storage.ScheduledTask {
	f.t.Helper()
	cfgJSON, err := json.Marshal(ModpackUpdateTaskConfig{GitURL: "https://example.invalid/modpack.git", Branch: ref, AutoRollbackOnFailure: rollback})
	require.NoError(f.t, err)
	task := f.task(name)
	task.Config = string(cfgJSON)
	return task
}

// refusedCopy runs the task while another operation holds the server.
func (f *modpackStageFixture) refusedCopy(task *storage.ScheduledTask, staged []string) *storage.TaskExecution {
	f.t.Helper()
	held, err := docker.TryBeginServerTransition(f.server.ID)
	require.NoError(f.t, err)
	defer held.Release()
	run := f.run(task, storage.ExecutionStatusFailed, staged)
	require.Contains(f.t, run.Error, "modpack sync refused while another lifecycle operation owns the server")
	return run
}

// inTheWay makes every copy of the pack fail until the returned func is called.
func (f *modpackStageFixture) inTheWay() func() {
	f.t.Helper()
	live := filepath.Join(f.server.DataPath, "config", "modpack.json")
	require.NoError(f.t, os.RemoveAll(live))
	require.NoError(f.t, os.MkdirAll(filepath.Join(live, "in-the-way"), 0o755))
	return func() { require.NoError(f.t, os.RemoveAll(live)) }
}

// owed is the file that records the task's copy that did not happen, and what
// is in it: "" when there is no file.
func (f *modpackStageFixture) owed(task *storage.ScheduledTask) (string, string) {
	f.t.Helper()
	file := filepath.Join(f.cacheDir, ".git", "carbon-panel-refused", task.ID)
	record, err := os.ReadFile(file)
	if !errors.Is(err, os.ErrNotExist) {
		require.NoError(f.t, err)
	}
	return file, string(record)
}

// recordWrites replaces the write of a record. It returns the number of writes
// that were asked for, and each of them fails while the error it points to is set.
func (f *modpackStageFixture) recordWrites() (*int, *error) {
	f.t.Helper()
	write := overwriteModpackFile
	f.t.Cleanup(func() { overwriteModpackFile = write })
	asked, fails := new(int), new(error)
	overwriteModpackFile = func(path, value string) error {
		*asked++
		if *fails != nil {
			return *fails
		}
		return write(path, value)
	}
	return asked, fails
}

// logged reports whether the scheduler's log holds the text.
func (f *modpackStageFixture) logged(text string) bool {
	return strings.Contains(strings.Join(f.s.log.GetRecentLogs(), "\n"), text)
}

// recordIn reads the record of a task as a run does.
func recordIn(t *testing.T, clone, taskID string) string {
	t.Helper()
	commit, err := refusedModpackCommit(clone, taskID)
	require.NoError(t, err)
	return commit
}

const (
	copyOwedSummary = "was fetched earlier, and its copy did not happen"
	notRecorded     = "the commit that was not copied may read as up to date"
	notCleared      = "clear the record of the modpack commit that was not copied"
	notRead         = "read the record of the modpack commit that was not copied"
)

var clearedRecord = strings.Repeat("0", 40)

// A sync resets the clone to the fetched commit before it copies. When the copy
// is refused or fails, the next run of the task still has to find that commit
// due. The clone stays where the run left it.
func TestModpackUpdate_CopyThatDidNotHappenIsTriedAgain(t *testing.T) {
	for _, clone := range []string{"at the commit before", "made by this run", "of a tag", "of an annotated tag", "of an earlier version"} {
		for _, copy := range []string{"refused", "refused, with a rollback", "failed"} {
			t.Run(clone+", "+copy, func(t *testing.T) {
				f := newModpackStageFixture(t)
				if copy == "refused, with a rollback" {
					f.s.SetSnapshotEngine(snapshot.NewEngine(f.store, nil, nil, logger.New(), snapshot.Config{BackupDir: t.TempDir()}))
				}
				ref, tag := "main", []string{"tag", "-f", "v1"}
				if clone == "of an annotated tag" {
					// The tag is an object of its own, and the record holds the commit.
					tag = []string{"tag", "-f", "-a", "-m", "a release", "v1"}
				}
				if strings.HasSuffix(clone, "tag") {
					ref = "v1"
					f.git(f.remoteRepo, tag...)
				}
				task := f.copyTask("git-modpack-copy", ref, copy == "refused, with a rollback")
				want := `{"version": "1.0.0"}`
				switch clone {
				case "of an earlier version":
					f.oldClone()
				case "at the commit before", "of a tag", "of an annotated tag":
					f.run(task, storage.ExecutionStatusCompleted, []string{})
					require.Equal(t, want, f.version(f.server.DataPath))
				}
				if clone != "made by this run" {
					want = `{"version": "1.1.0"}`
					f.push(want)
					f.git(f.remoteRepo, tag...)
				}

				if copy == "failed" {
					clear := f.inTheWay()
					failed := f.run(task, storage.ExecutionStatusFailed, []string{})
					require.Contains(t, failed.Error, "failed to copy modpack files")
					clear()
				} else {
					f.refusedCopy(task, []string{})
				}
				require.False(t, f.logged(notRecorded))
				commit := f.git(f.remoteRepo, "rev-parse", "main")
				require.Equal(t, commit, f.git(f.cacheDir, "rev-parse", "HEAD"), "the clone is not where the run left it")
				_, record := f.owed(task)
				require.Equal(t, commit, record)

				again := f.run(task, storage.ExecutionStatusCompleted, []string{})
				require.Equal(t, want, f.version(f.server.DataPath), "the commit was not copied by the next run")
				require.Contains(t, again.Output, copyOwedSummary)
				_, record = f.owed(task)
				require.Equal(t, clearedRecord, record, "the record outlived the copy, or changed its length")
				settled := f.run(task, storage.ExecutionStatusCompleted, []string{})
				require.Contains(t, settled.Output, "is up to date at commit")
			})
		}
	}
}

// Only the task whose copy did not happen finds the commit due. A task that
// copies the same branch finds the clone at the commit, and a task that stages
// it goes by its own record, both as they do when no copy was refused.
func TestModpackUpdate_RefusedCopyLeavesOtherTasksAsTheyWere(t *testing.T) {
	f := newModpackStageFixture(t)
	copying, staging := f.copyTask("git-modpack-copy", "main", false), f.task("git-modpack-staging")
	beside := f.copyTask("git-modpack-copy-beside", "main", false)
	f.run(copying, storage.ExecutionStatusCompleted, []string{})
	want := []string{`{"version": "1.0.0"}`}
	f.run(staging, storage.ExecutionStatusCompleted, want)
	record := f.git(f.cacheDir, "rev-parse", deliveredModpackRef(staging.ID))
	f.push(`{"version": "1.1.0"}`)

	f.refusedCopy(copying, want)
	require.Equal(t, record, f.git(f.cacheDir, "rev-parse", deliveredModpackRef(staging.ID)))
	settled := f.run(beside, storage.ExecutionStatusCompleted, want)
	require.Contains(t, settled.Output, "is up to date at commit")
	require.Equal(t, `{"version": "1.0.0"}`, f.version(f.server.DataPath))

	want = append(want, `{"version": "1.1.0"}`)
	staged := f.run(staging, storage.ExecutionStatusCompleted, want)
	require.Contains(t, staged.Output, "with no record that this task staged it")
	settled = f.run(staging, storage.ExecutionStatusCompleted, want)
	require.Contains(t, settled.Output, "is up to date at commit")

	again := f.run(copying, storage.ExecutionStatusCompleted, want)
	require.Contains(t, again.Output, copyOwedSummary)
	require.Equal(t, `{"version": "1.1.0"}`, f.version(f.server.DataPath))
	require.Equal(t, f.git(f.cacheDir, "rev-parse", "HEAD"), f.git(f.cacheDir, "rev-parse", deliveredModpackRef(staging.ID)))
}

// The copy is still owed when other tasks moved the clone to another commit and
// back before the task runs again.
func TestModpackUpdate_CopyOwedAfterTheCloneWasMovedAndCameBack(t *testing.T) {
	f := newModpackStageFixture(t)
	copying, staging := f.copyTask("git-modpack-copy", "main", false), f.task("git-modpack-staging")
	f.run(copying, storage.ExecutionStatusCompleted, []string{})
	f.push(`{"version": "1.1.0"}`)
	f.refusedCopy(copying, []string{})
	commit := f.git(f.cacheDir, "rev-parse", "HEAD")

	want := []string{`{"version": "other"}`}
	f.run(f.otherBranch(), storage.ExecutionStatusCompleted, want)
	require.NotEqual(t, commit, f.git(f.cacheDir, "rev-parse", "HEAD"))
	want = append(want, `{"version": "1.1.0"}`)
	f.run(staging, storage.ExecutionStatusCompleted, want)
	require.Equal(t, commit, f.git(f.cacheDir, "rev-parse", "HEAD"))

	again := f.run(copying, storage.ExecutionStatusCompleted, want)
	require.Contains(t, again.Output, copyOwedSummary)
	require.Equal(t, `{"version": "1.1.0"}`, f.version(f.server.DataPath))
}

// When the remote has moved on, the task copies the new commit, as it does
// without a refused copy before it. The record ends there: when the remote goes
// back to the commit of the refused copy, that commit is copied once.
func TestModpackUpdate_RefusedCopyOfACommitThatTheRemoteLeft(t *testing.T) {
	f := newModpackStageFixture(t)
	task := f.copyTask("git-modpack-copy", "main", false)
	f.run(task, storage.ExecutionStatusCompleted, []string{})
	f.push(`{"version": "1.1.0"}`)
	f.refusedCopy(task, []string{})

	f.push(`{"version": "1.2.0"}`)
	moved := f.run(task, storage.ExecutionStatusCompleted, []string{})
	require.Contains(t, moved.Output, "Updated modpack from commit")
	require.Equal(t, `{"version": "1.2.0"}`, f.version(f.server.DataPath))
	_, record := f.owed(task)
	require.Equal(t, clearedRecord, record)

	f.git(f.remoteRepo, "reset", "--hard", "HEAD~1")
	back := f.run(task, storage.ExecutionStatusCompleted, []string{})
	require.Contains(t, back.Output, "Updated modpack from commit")
	require.Equal(t, `{"version": "1.1.0"}`, f.version(f.server.DataPath))
	settled := f.run(task, storage.ExecutionStatusCompleted, []string{})
	require.Contains(t, settled.Output, "is up to date at commit")
}

// A record counts for the commit that it names and for no other. When the remote
// went back and another task moved the clone there, the task finds nothing new,
// as it does without the record.
func TestModpackUpdate_RecordOfAnotherCommitThanTheClones(t *testing.T) {
	f := newModpackStageFixture(t)
	task, beside := f.copyTask("git-modpack-copy", "main", false), f.copyTask("git-modpack-copy-beside", "main", false)
	f.run(task, storage.ExecutionStatusCompleted, []string{})
	f.push(`{"version": "1.1.0"}`)
	f.refusedCopy(task, []string{})
	_, refused := f.owed(task)

	f.git(f.remoteRepo, "reset", "--hard", "HEAD~1")
	back := f.run(beside, storage.ExecutionStatusCompleted, []string{})
	require.Contains(t, back.Output, "Updated modpack from commit")
	edited := `{"version": "edited by the operator"}`
	require.NoError(t, os.WriteFile(filepath.Join(f.server.DataPath, "config", "modpack.json"), []byte(edited), 0o644))
	settled := f.run(task, storage.ExecutionStatusCompleted, []string{})
	require.Contains(t, settled.Output, "is up to date at commit")
	require.Equal(t, edited, f.version(f.server.DataPath))
	_, record := f.owed(task)
	require.Equal(t, refused, record)
}

// A task that is switched to staging stages the commit of its refused copy, as
// it does without this record, and the record ends with that. A record that
// cannot be cleared then does not stop the staging, and the log says that it
// stayed. When the staging is refused too, the copy is still owed after the task
// is switched back.
func TestModpackUpdate_RefusedCopyOfATaskSwitchedToStaging(t *testing.T) {
	for _, staging := range []string{"happens", "happens and leaves the record", "is refused"} {
		t.Run("the staging "+staging, func(t *testing.T) {
			f := newModpackStageFixture(t)
			_, fails := f.recordWrites()
			task := f.copyTask("git-modpack-switch", "main", false)
			f.run(task, storage.ExecutionStatusCompleted, []string{})
			f.push(`{"version": "1.1.0"}`)
			f.refusedCopy(task, []string{})

			f.setStaged(task, true)
			if staging == "is refused" {
				f.refused(task, []string{})
				f.setStaged(task, false)
				again := f.run(task, storage.ExecutionStatusCompleted, []string{})
				require.Contains(t, again.Output, copyOwedSummary)
				require.Equal(t, `{"version": "1.1.0"}`, f.version(f.server.DataPath))
				return
			}
			if staging == "happens and leaves the record" {
				*fails = errors.New("the record cannot be written")
			}
			want := []string{`{"version": "1.1.0"}`}
			staged := f.run(task, storage.ExecutionStatusCompleted, want)
			require.Contains(t, staged.Output, "with no record that this task staged it")
			require.Equal(t, *fails != nil, f.logged("ModpackTask "+task.Name+": "+notCleared))
			_, record := f.owed(task)
			require.Equal(t, *fails == nil, record == clearedRecord)
			*fails = nil

			f.setStaged(task, false)
			settled := f.run(task, storage.ExecutionStatusCompleted, want)
			require.Contains(t, settled.Output, "is up to date at commit")
			require.Equal(t, `{"version": "1.0.0"}`, f.version(f.server.DataPath))
		})
	}
}

// A record can outlive its copy: it could not be cleared, or a version of the
// panel that does not know it copied the commit later. The record of that copy
// says so, and the commit is not copied again.
func TestModpackUpdate_RecordOfARefusedCopyThatHappenedSince(t *testing.T) {
	f := newModpackStageFixture(t)
	task := f.copyTask("git-modpack-copy", "main", false)
	f.run(task, storage.ExecutionStatusCompleted, []string{})
	file, _ := f.owed(task)
	require.NoError(t, os.Mkdir(filepath.Dir(file), 0o755))
	require.NoError(t, os.WriteFile(file, []byte(f.git(f.cacheDir, "rev-parse", "HEAD")), 0o600))
	edited := `{"version": "edited by the operator"}`
	require.NoError(t, os.WriteFile(filepath.Join(f.server.DataPath, "config", "modpack.json"), []byte(edited), 0o644))

	settled := f.run(task, storage.ExecutionStatusCompleted, []string{})
	require.Contains(t, settled.Output, "is up to date at commit")
	require.Equal(t, edited, f.version(f.server.DataPath))
}

// A task without a record of a refused copy does not depend on the file: its
// copies are made while no record can be written, and they create none. A file
// that holds no commit id counts as no record and is left as it is. A cleared
// record is not written again by a copy that happens.
func TestModpackUpdate_CopyWithoutARecordDoesNotNeedOne(t *testing.T) {
	for _, file := range []string{"", "short", strings.Repeat("z", 40), clearedRecord} {
		t.Run("the file holds "+file, func(t *testing.T) {
			f := newModpackStageFixture(t)
			asked, fails := f.recordWrites()
			*fails = errors.New("the record cannot be written")
			task := f.copyTask("git-modpack-copy", "main", false)
			f.run(task, storage.ExecutionStatusCompleted, []string{})
			path, _ := f.owed(task)
			if file != "" {
				require.NoError(t, os.Mkdir(filepath.Dir(path), 0o755))
				require.NoError(t, os.WriteFile(path, []byte(file), 0o600))
			}

			settled := f.run(task, storage.ExecutionStatusCompleted, []string{})
			require.Contains(t, settled.Output, "is up to date at commit")
			f.push(`{"version": "1.1.0"}`)
			f.run(task, storage.ExecutionStatusCompleted, []string{})
			require.Equal(t, `{"version": "1.1.0"}`, f.version(f.server.DataPath))
			require.Zero(t, *asked)
			require.False(t, f.logged(notCleared))
			if file == "" {
				require.NoDirExists(t, filepath.Dir(path))
				return
			}
			_, record := f.owed(task)
			require.Equal(t, file, record)
		})
	}
}

// A record that is there and cannot be read may name a copy that is owed. A run
// that finds the clone at the fetched commit fails with the reason, unless the
// task has recorded a copy of that commit since. A run that has a new commit
// copies it, and the log says that the record stayed.
func TestModpackUpdate_RecordThatCannotBeRead(t *testing.T) {
	f := newModpackStageFixture(t)
	task := f.copyTask("git-modpack-copy", "main", false)
	f.run(task, storage.ExecutionStatusCompleted, []string{})
	file, _ := f.owed(task)
	require.NoError(t, os.MkdirAll(file, 0o755))

	settled := f.run(task, storage.ExecutionStatusCompleted, []string{})
	require.Contains(t, settled.Output, "is up to date at commit")
	f.push(`{"version": "1.1.0"}`)
	f.run(task, storage.ExecutionStatusCompleted, []string{})
	require.Equal(t, `{"version": "1.1.0"}`, f.version(f.server.DataPath))
	require.True(t, f.logged("ModpackTask "+task.Name+": "+notRead))

	f.push(`{"version": "1.2.0"}`)
	f.refusedCopy(task, []string{})
	require.True(t, f.logged(notRecorded))
	unread := f.run(task, storage.ExecutionStatusFailed, []string{})
	require.Contains(t, unread.Error, notRead)
	require.NotContains(t, unread.Output, copyOwedSummary, "the run cannot know that a copy is owed")
	require.Equal(t, `{"version": "1.1.0"}`, f.version(f.server.DataPath))
}

// The record of a copy since says whether an owed copy was made. When it cannot
// be read, the run fails and the copy stays owed: copying again could replace
// what an operator has edited.
func TestModpackUpdate_CopyOwedWhoseDeliveryRecordCannotBeRead(t *testing.T) {
	f := newModpackStageFixture(t)
	task := f.copyTask("git-modpack-copy", "main", false)
	f.run(task, storage.ExecutionStatusCompleted, []string{})
	f.push(`{"version": "1.1.0"}`)
	f.refusedCopy(task, []string{})
	_, owed := f.owed(task)

	require.NoError(t, os.MkdirAll(filepath.Join(legacyModpackDir(f.cacheDir), task.ID, "in-the-way"), 0o755))
	unread := f.run(task, storage.ExecutionStatusFailed, []string{})
	require.Contains(t, unread.Error, "read the delivered modpack commit")
	require.Equal(t, `{"version": "1.0.0"}`, f.version(f.server.DataPath))
	_, record := f.owed(task)
	require.Equal(t, owed, record)

	require.NoError(t, os.RemoveAll(legacyModpackDir(f.cacheDir)))
	again := f.run(task, storage.ExecutionStatusCompleted, []string{})
	require.Contains(t, again.Output, copyOwedSummary)
	require.Equal(t, `{"version": "1.1.0"}`, f.version(f.server.DataPath))
}

// A target_subfolder that does not resolve ends a run that has something to
// copy before it makes or moves the clone. A run that reset the clone first
// left it at a commit that it did not copy, and a run that cleared the record
// first lost an owed copy. Once the setting is corrected the commit is copied,
// with its manifest. A run that finds nothing new says so, as it did.
func TestModpackUpdate_SubfolderThatDoesNotResolve(t *testing.T) {
	for _, state := range []string{"no clone", "nothing new", "a new commit", "a copy that is owed"} {
		t.Run(state, func(t *testing.T) {
			f := newModpackStageFixture(t)
			f.s.SetSnapshotEngine(snapshot.NewEngine(f.store, nil, nil, logger.New(), snapshot.Config{BackupDir: t.TempDir()}))
			task := f.copyTask("git-modpack-subfolder", "main", false)
			right := `{"git_url":"https://example.invalid/modpack.git","branch":"main","stage_config_updates":true}`
			wrong := `{"git_url":"https://example.invalid/modpack.git","branch":"main","stage_config_updates":true,"target_subfolder":"../outside"}`
			task.Config = right
			want := `{"version": "1.0.0"}`
			if state != "no clone" {
				f.run(task, storage.ExecutionStatusCompleted, []string{})
			}
			if state == "nothing new" {
				task.Config = wrong
				settled := f.run(task, storage.ExecutionStatusCompleted, []string{})
				require.Contains(t, settled.Output, "is up to date at commit")
				return
			}
			if state != "no clone" {
				want = `{"version": "1.1.0"}`
				f.push(want)
			}
			if state == "a copy that is owed" {
				f.refusedCopy(task, []string{})
			}
			head, _ := exec.Command("git", "-C", f.cacheDir, "rev-parse", "HEAD").Output()
			_, owed := f.owed(task)
			snapshots, err := f.store.ListSnapshots(context.Background(), f.server.ID)
			require.NoError(t, err)
			manifest := filepath.Join(f.server.DataPath, ".carbon-panel_modpack_staged", "staged_manifest.json")
			written, _ := os.ReadFile(manifest)

			task.Config = wrong
			for range 2 {
				stopped := f.run(task, storage.ExecutionStatusFailed, []string{})
				require.ErrorContains(t, errors.New(stopped.Error), "must not contain '..'")
			}
			after, _ := exec.Command("git", "-C", f.cacheDir, "rev-parse", "HEAD").Output()
			require.Equal(t, string(head), string(after), "the run moved the clone")
			if state == "no clone" {
				require.NoDirExists(t, f.cacheDir)
			}
			_, record := f.owed(task)
			require.Equal(t, owed, record)
			taken, err := f.store.ListSnapshots(context.Background(), f.server.ID)
			require.NoError(t, err)
			require.Len(t, taken, len(snapshots))
			kept, _ := os.ReadFile(manifest)
			require.Equal(t, string(written), string(kept))

			task.Config = right
			f.run(task, storage.ExecutionStatusCompleted, []string{})
			require.Equal(t, want, f.version(f.server.DataPath))
			if state != "no clone" {
				commit := f.git(f.cacheDir, "rev-parse", "HEAD")
				final, err := os.ReadFile(manifest)
				require.NoError(t, err)
				require.Contains(t, string(final), `"to_commit": "`+commit+`"`)
				require.Contains(t, string(final), "config/modpack.json")
			}
			settled := f.run(task, storage.ExecutionStatusCompleted, []string{})
			require.Contains(t, settled.Output, "is up to date at commit")
		})
	}
}

// A write that clears the record can fail after the zeros are in the file. The
// commit is written back, so that the copy is still owed. When that fails too,
// the error says so.
func TestModpackUpdate_ClearThatFailsAfterItWrote(t *testing.T) {
	for _, back := range []string{"the record is written back", "the record cannot be written back"} {
		t.Run(back, func(t *testing.T) {
			f := newModpackStageFixture(t)
			task := f.copyTask("git-modpack-copy", "main", false)
			f.run(task, storage.ExecutionStatusCompleted, []string{})
			f.push(`{"version": "1.1.0"}`)
			f.refusedCopy(task, []string{})
			_, owed := f.owed(task)

			write, writes := overwriteModpackFile, 0
			t.Cleanup(func() { overwriteModpackFile = write })
			overwriteModpackFile = func(path, value string) error {
				writes++
				if writes == 1 {
					return errors.Join(write(path, value), errors.New("the file could not be synced"))
				}
				if back == "the record cannot be written back" {
					return errors.New("the file cannot be written")
				}
				return write(path, value)
			}
			stuck := f.run(task, storage.ExecutionStatusFailed, []string{})
			require.Contains(t, stuck.Error, notCleared)
			require.Contains(t, stuck.Error, "the file could not be synced")
			require.Equal(t, `{"version": "1.0.0"}`, f.version(f.server.DataPath))
			_, record := f.owed(task)
			if back == "the record cannot be written back" {
				require.Contains(t, stuck.Error, "and the record could not be written back: the file cannot be written")
				require.Equal(t, clearedRecord, record)
				return
			}
			require.NotContains(t, stuck.Error, "could not be written back")
			require.Equal(t, owed, record)

			overwriteModpackFile = write
			again := f.run(task, storage.ExecutionStatusCompleted, []string{})
			require.Contains(t, again.Output, copyOwedSummary)
			require.Equal(t, `{"version": "1.1.0"}`, f.version(f.server.DataPath))
		})
	}
}

// The id of the task is the name of the file. An id that is no plain file name
// has no record, and none is written for it.
func TestModpackUpdate_RecordOfATaskWhoseIDIsNoFileName(t *testing.T) {
	clone := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(clone, ".git"), 0o755))
	commit := strings.Repeat("a", 40)
	for _, id := range []string{"", ".", "..", "../outside", "in/side", `in\side`, filepath.Join(clone, "absolute")} {
		require.Error(t, writeRefusedModpack(clone, id, commit), id)
		require.Empty(t, recordIn(t, clone, id), id)
	}
	entries, err := os.ReadDir(filepath.Join(clone, ".git"))
	require.NoError(t, err)
	require.Empty(t, entries)

	require.NoError(t, writeRefusedModpack(clone, "task", commit))
	require.Equal(t, commit, recordIn(t, clone, "task"))
	require.Error(t, writeRefusedModpack(clone, "task", "main"), "a record that is no commit id was written")
	require.Equal(t, commit, recordIn(t, clone, "task"))
}

// A record is written over the bytes that are there. The file is not emptied
// first, and a cleared record keeps its length, also for a commit id of 64
// digits: a backup that reads the file meanwhile finds as many bytes as it listed.
func TestModpackUpdate_RecordIsWrittenInPlace(t *testing.T) {
	file := filepath.Join(t.TempDir(), "record")
	require.NoError(t, overwriteModpackFile(file, strings.Repeat("a", 40)))
	require.NoError(t, overwriteModpackFile(file, "bb"))
	record, err := os.ReadFile(file)
	require.NoError(t, err)
	require.Equal(t, "bb"+strings.Repeat("a", 38), string(record))

	clone, commit := t.TempDir(), strings.Repeat("c", 64)
	require.NoError(t, os.Mkdir(filepath.Join(clone, ".git"), 0o755))
	require.NoError(t, writeRefusedModpack(clone, "task", commit))
	require.Equal(t, commit, recordIn(t, clone, "task"))
	require.NoError(t, clearRefusedModpack(clone, "task"))
	record, err = os.ReadFile(filepath.Join(clone, ".git", "carbon-panel-refused", "task"))
	require.NoError(t, err)
	require.Equal(t, strings.Repeat("0", 64), string(record))
	require.Empty(t, recordIn(t, clone, "task"))
}

// The run that copies an owed commit has no commit before it to compare with,
// so the manifest stays the one of the run that fetched the commit.
func TestModpackUpdate_CopyOwedKeepsTheManifestOfItsCommit(t *testing.T) {
	f := newModpackStageFixture(t)
	task := f.copyTask("git-modpack-manifest", "main", false)
	task.Config = `{"git_url":"https://example.invalid/modpack.git","branch":"main","stage_config_updates":true}`
	f.run(task, storage.ExecutionStatusCompleted, []string{})
	f.push(`{"version": "1.1.0"}`)
	f.refusedCopy(task, []string{})
	path := filepath.Join(f.server.DataPath, ".carbon-panel_modpack_staged", "staged_manifest.json")
	manifest, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Contains(t, string(manifest), "config/modpack.json")

	again := f.run(task, storage.ExecutionStatusCompleted, []string{})
	require.Contains(t, again.Output, copyOwedSummary)
	kept, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, string(manifest), string(kept))
}

// The record is no sign that the clone of an earlier version has delivery
// records: its tasks are still counted as having the commit that the clone was
// at, also when the count could not be made before the copy was refused.
func TestModpackUpdate_RefusedCopyInTheCloneOfAnEarlierVersion(t *testing.T) {
	f := newModpackStageFixture(t)
	copying, staging := f.copyTask("git-modpack-copy", "main", false), f.task("git-modpack-staging")
	f.oldClone()
	before := f.git(f.cacheDir, "rev-parse", "HEAD")
	f.push(`{"version": "1.1.0"}`)

	listed := errors.New("the tasks cannot be listed")
	f.onTaskList(func() error { return listed })
	f.refusedCopy(copying, []string{})
	_, record := f.owed(copying)
	require.NotEmpty(t, record)
	require.NoDirExists(t, legacyModpackDir(f.cacheDir), "the count was made before the copy was refused")
	listed = nil

	want := []string{`{"version": "1.1.0"}`}
	f.run(staging, storage.ExecutionStatusCompleted, want)
	counted, err := os.ReadFile(filepath.Join(legacyModpackDir(f.cacheDir), copying.ID))
	require.NoError(t, err)
	require.Equal(t, before, string(counted))
	f.run(copying, storage.ExecutionStatusCompleted, want)
	require.Equal(t, `{"version": "1.1.0"}`, f.version(f.server.DataPath))
}

// A task that retries makes its next attempt in the same execution. That attempt
// must not report the commit of the refused copy as up to date.
func TestModpackUpdate_RetryAfterRefusedCopy(t *testing.T) {
	for _, server := range []string{"still held", "given up before the retry"} {
		t.Run(server, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newModpackStageFixture(t)
				task := f.copyTask("git-modpack-retry", "main", false)
				task.RetryCount, task.RetryDelay = 1, 60
				f.run(task, storage.ExecutionStatusCompleted, []string{})
				f.push(`{"version": "1.1.0"}`)

				held, err := docker.TryBeginServerTransition(f.server.ID)
				require.NoError(t, err)
				if server == "still held" {
					refused := f.run(task, storage.ExecutionStatusFailed, []string{})
					held.Release()
					require.Equal(t, 1, refused.RetryNum)
					require.Contains(t, refused.Error, "modpack sync refused")
					require.Equal(t, `{"version": "1.0.0"}`, f.version(f.server.DataPath))
					return
				}
				time.AfterFunc(30*time.Second, held.Release)
				retried := f.run(task, storage.ExecutionStatusCompleted, []string{})
				require.Equal(t, 1, retried.RetryNum)
				require.Contains(t, retried.Output, "Modpack synced successfully")
				require.Equal(t, `{"version": "1.1.0"}`, f.version(f.server.DataPath))
			})
		})
	}
}

// When the record cannot be written after a refused copy, the run still returns
// the refusal and says in the log that the commit may not be copied. The next
// run finds the clone at the commit, as it does without this record.
func TestModpackUpdate_RefusedCopyThatCannotBeRecorded(t *testing.T) {
	f := newModpackStageFixture(t)
	_, fails := f.recordWrites()
	*fails = errors.New("the record cannot be written")
	task := f.copyTask("git-modpack-unwritable", "main", false)
	f.run(task, storage.ExecutionStatusCompleted, []string{})
	f.push(`{"version": "1.1.0"}`)

	refused := f.refusedCopy(task, []string{})
	require.NotContains(t, refused.Error, "the record cannot be written")
	require.True(t, f.logged(notRecorded))
	*fails = nil

	settled := f.run(task, storage.ExecutionStatusCompleted, []string{})
	require.Contains(t, settled.Output, "is up to date at commit")
}

// While the record cannot be cleared, the copy that it asks for is not made: it
// would be made again by every later run. The run fails before it changes or
// snapshots anything. A commit that the task would copy without the record is
// copied all the same, and the log says that the record stayed.
func TestModpackUpdate_CopyOwedWhoseRecordCannotBeCleared(t *testing.T) {
	f := newModpackStageFixture(t)
	f.s.SetSnapshotEngine(snapshot.NewEngine(f.store, nil, nil, logger.New(), snapshot.Config{BackupDir: t.TempDir()}))
	_, fails := f.recordWrites()
	task := f.copyTask("git-modpack-stuck", "main", false)
	f.run(task, storage.ExecutionStatusCompleted, []string{})
	f.push(`{"version": "1.1.0"}`)
	f.refusedCopy(task, []string{})
	snapshots, err := f.store.ListSnapshots(context.Background(), f.server.ID)
	require.NoError(t, err)
	_, owed := f.owed(task)

	*fails = errors.New("the record cannot be written")
	stuck := f.run(task, storage.ExecutionStatusFailed, []string{})
	require.Contains(t, stuck.Error, notCleared)
	require.Equal(t, `{"version": "1.0.0"}`, f.version(f.server.DataPath))
	after, err := f.store.ListSnapshots(context.Background(), f.server.ID)
	require.NoError(t, err)
	require.Len(t, after, len(snapshots))
	warned := "ModpackTask " + task.Name + ": " + notCleared
	require.False(t, f.logged(warned))

	f.push(`{"version": "1.2.0"}`)
	f.run(task, storage.ExecutionStatusCompleted, []string{})
	require.Equal(t, `{"version": "1.2.0"}`, f.version(f.server.DataPath))
	require.True(t, f.logged(warned))
	_, record := f.owed(task)
	require.Equal(t, owed, record)
	settled := f.run(task, storage.ExecutionStatusCompleted, []string{})
	require.Contains(t, settled.Output, "is up to date at commit", "a record of another commit made a copy owed")

	*fails = nil
	f.git(f.remoteRepo, "reset", "--hard", "HEAD~1")
	f.run(task, storage.ExecutionStatusCompleted, []string{})
	require.Equal(t, `{"version": "1.1.0"}`, f.version(f.server.DataPath))
	settled = f.run(task, storage.ExecutionStatusCompleted, []string{})
	require.Contains(t, settled.Output, "is up to date at commit")
}

// The record is cleared before the snapshot and the copy of the next attempt. A
// panel that stops during either leaves a clone at the commit and no record,
// which is what it leaves without this change.
func TestModpackUpdate_RecordIsClearedBeforeTheOwedCopyStarts(t *testing.T) {
	f := newModpackStageFixture(t)
	task := f.copyTask("git-modpack-copy", "main", false)
	f.run(task, storage.ExecutionStatusCompleted, []string{})
	f.push(`{"version": "1.1.0"}`)
	f.refusedCopy(task, []string{})

	var record, live string
	f.beforeCopy(func() {
		_, record = f.owed(task)
		live = f.version(f.server.DataPath)
	})
	f.run(task, storage.ExecutionStatusCompleted, []string{})
	require.Equal(t, clearedRecord, record)
	require.Equal(t, `{"version": "1.0.0"}`, live)
	require.Equal(t, `{"version": "1.1.0"}`, f.version(f.server.DataPath))
}

// The time of a run can end while its snapshot is made. A copy that is then
// refused is recorded all the same.
func TestModpackUpdate_RefusedCopyOfARunWhoseTimeHasEnded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newModpackStageFixture(t)
		task := f.copyTask("git-modpack-late", "main", false)
		f.run(task, storage.ExecutionStatusCompleted, []string{})
		f.push(`{"version": "1.1.0"}`)

		ctx, end := context.WithCancel(context.Background())
		f.beforeCopy(end)
		held, err := docker.TryBeginServerTransition(f.server.ID)
		require.NoError(t, err)
		_, err = f.s.executeModpackUpdateTask(ctx, f.server, task)
		held.Release()
		require.ErrorContains(t, err, "modpack sync refused while another lifecycle operation owns the server")
		require.Error(t, ctx.Err())
		require.False(t, f.logged(notRecorded))

		f.run(task, storage.ExecutionStatusCompleted, []string{})
		require.Equal(t, `{"version": "1.1.0"}`, f.version(f.server.DataPath))
	})
}

// A rollback after a failed copy replaces the data folder, and the clone with it.
// There is no clone left to hold a record, none is made for it, and the next run
// makes a new clone.
func TestModpackUpdate_FailedCopyThatWasRolledBack(t *testing.T) {
	f := newModpackStageFixture(t)
	f.s.SetSnapshotEngine(snapshot.NewEngine(f.store, nil, nil, logger.New(), snapshot.Config{BackupDir: t.TempDir()}))
	task := f.copyTask("git-modpack-rollback", "main", true)
	f.run(task, storage.ExecutionStatusCompleted, []string{})
	f.push(`{"version": "1.1.0"}`)

	clear := f.inTheWay()
	failed := f.run(task, storage.ExecutionStatusFailed, []string{})
	require.Contains(t, failed.Error, "failed to copy modpack files")
	require.NoDirExists(t, f.cacheDir)
	require.DirExists(t, filepath.Join(f.server.DataPath, "config", "modpack.json", "in-the-way"), "the rollback did not put the folder back")
	require.False(t, f.logged(notRecorded))

	clear()
	f.run(task, storage.ExecutionStatusCompleted, []string{})
	require.Equal(t, `{"version": "1.1.0"}`, f.version(f.server.DataPath))
}
