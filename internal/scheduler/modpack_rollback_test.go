// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package scheduler

import (
	"context"
	"net"
	"os"
	"sync"
	"testing"

	"github.com/athNdev/carbon-panel/internal/command"
	"github.com/athNdev/carbon-panel/internal/config"
	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/snapshot"
	"github.com/athNdev/carbon-panel/pkg/logger"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

const (
	rollbackFailedToo = `; the rollback to pre-update snapshot snap-[0-9a-f-]+ failed as well: `
	rollbackLogged    = "the rollback to pre-update snapshot"
)

// loseSnapshots gives the scheduler a snapshot engine and removes the archive of
// each snapshot as soon as it is recorded, so that a rollback to it fails.
func (f *modpackStageFixture) loseSnapshots() {
	f.t.Helper()
	f.s.SetSnapshotEngine(snapshot.NewEngine(f.store, nil, nil, logger.New(), snapshot.Config{BackupDir: f.t.TempDir()}))
	require.NoError(f.t, f.store.DB().Callback().Create().After("gorm:create").Register("test:lose_snapshot", func(tx *gorm.DB) {
		if taken, ok := tx.Statement.Dest.(*storage.ServerSnapshot); ok {
			require.NoError(f.t, os.Remove(taken.FilePath))
		}
	}))
}

// snapshots gives the scheduler a snapshot engine that stops and starts the
// server's container as the scheduler does. Its commands do not reach the
// server, so it archives the data folder as it finds it.
func (f *owedRestartFixture) snapshots() {
	f.t.Helper()
	sender := command.NewSender(f.store, &config.Config{}, nil, nil)
	f.s.SetSnapshotEngine(snapshot.NewEngine(f.store, f.s.docker, sender, logger.New(), snapshot.Config{BackupDir: f.t.TempDir()}))
}

// A rollback that fails leaves the data folder as the failed update left it, and
// may have stopped the server. The run's record and the log say that it failed.
// Before this the error was dropped, and the record read as if the rollback had
// been made.
func TestModpackUpdate_RollbackThatFailsIsSaid(t *testing.T) {
	t.Run("after a copy that failed", func(t *testing.T) {
		f := newModpackStageFixture(t)
		f.loseSnapshots()
		task := f.copyTask("git-modpack-rollback", "main", true)
		f.run(task, storage.ExecutionStatusCompleted, []string{})
		f.push(`{"version": "1.1.0"}`)
		f.inTheWay()

		failed := f.run(task, storage.ExecutionStatusFailed, []string{})
		require.Regexp(t, `^failed to copy modpack files: .*`+rollbackFailedToo+`snapshot archive not found on disk at: `, failed.Error)
		require.True(t, f.logged(rollbackLogged))
		// The clone is still there, and holds the commit that was not copied.
		_, owed := f.owed(task)
		require.NotEmpty(t, owed)
	})

	// The rollback stops the server, puts the files back, and cannot start it
	// either.
	for name, cfg := range map[string]ModpackUpdateTaskConfig{
		"after a restart that failed":                {RestartImmediately: true, AutoRollbackOnFailure: true},
		"after a restart with a warning that failed": {RestartImmediately: true, AutoRollbackOnFailure: true, GracefulCountdownSeconds: 1},
	} {
		t.Run(name, func(t *testing.T) {
			f := newOwedRestartFixture(t)
			f.snapshots()
			task := f.configure(f.task("git-modpack-rollback"), cfg)
			f.docker.failStart = true

			failed := f.run(task, storage.ExecutionStatusFailed, []string{})
			require.Regexp(t, `^failed to start: .*`+rollbackFailedToo+`rollback succeeded but failed to restart container container: `, failed.Error)
			require.Regexp(t, `restart failed: failed to start: .*`+rollbackFailedToo, failed.Output)
			require.True(t, f.logged(rollbackLogged))
			require.Equal(t, []string{"stop", "start", "stop", "start"}, f.docker.asked())
		})
	}

	t.Run("after a server that did not come up", func(t *testing.T) {
		f := newModpackStageFixture(t)
		f.s.SetSnapshotEngine(snapshot.NewEngine(f.store, nil, nil, logger.New(), snapshot.Config{BackupDir: t.TempDir()}))
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		taken := &storage.ServerSnapshot{ID: "snap-0"}

		err := f.s.verifyBootAfterUpdate(ctx, f.server, f.task("git-modpack-rollback"), ModpackUpdateTaskConfig{BootGateTimeoutSecs: 1, AutoRollbackOnFailure: true}, taken)
		require.ErrorIs(t, err, context.Canceled)
		require.Regexp(t, `^server failed boot verification after update: context canceled`+rollbackFailedToo+`failed to get snapshot snap-0: `, err.Error())
		require.True(t, f.logged(rollbackLogged))

		// Without the setting no rollback is tried, and none is said to have failed.
		err = f.s.verifyBootAfterUpdate(ctx, f.server, f.task("git-modpack-no-rollback"), ModpackUpdateTaskConfig{BootGateTimeoutSecs: 1}, taken)
		require.EqualError(t, err, "server failed boot verification after update: context canceled")
	})
}

// A rollback that is made adds nothing to what the run says.
func TestModpackUpdate_RollbackThatIsMadeIsNotSaidToHaveFailed(t *testing.T) {
	f := newModpackStageFixture(t)
	f.s.SetSnapshotEngine(snapshot.NewEngine(f.store, nil, nil, logger.New(), snapshot.Config{BackupDir: t.TempDir()}))
	task := f.copyTask("git-modpack-rollback", "main", true)
	f.run(task, storage.ExecutionStatusCompleted, []string{})
	f.push(`{"version": "1.1.0"}`)
	f.inTheWay()

	failed := f.run(task, storage.ExecutionStatusFailed, []string{})
	require.Regexp(t, `^failed to copy modpack files: `, failed.Error)
	require.NotContains(t, failed.Error, "rollback")
	require.False(t, f.logged(rollbackLogged))
	require.NoDirExists(t, f.cacheDir)
}

// endedContext ends when the test says so, with the error that it is given.
type endedContext struct {
	context.Context
	once sync.Once
	done chan struct{}
	err  error
}

func (c *endedContext) end() { c.once.Do(func() { close(c.done) }) }

func (c *endedContext) Done() <-chan struct{} { return c.done }

func (c *endedContext) Err() error {
	select {
	case <-c.done:
		return c.err
	default:
		return nil
	}
}

// The record of a run that timed out or was cancelled says so in place of the
// error. The output still says that the rollback failed.
func TestModpackUpdate_RollbackThatFailsIsSaidByARunThatEnded(t *testing.T) {
	for name, tc := range map[string]struct {
		ends   error
		status storage.ExecutionStatus
		says   string
	}{
		"timed out": {context.DeadlineExceeded, storage.ExecutionStatusTimeout, "execution timed out"},
		"cancelled": {context.Canceled, storage.ExecutionStatusCancelled, "execution cancelled"},
	} {
		// ended runs the task and returns the output of its record.
		ended := func(t *testing.T, f *modpackStageFixture, task *storage.ScheduledTask, ctx context.Context) string {
			t.Helper()
			execution, _ := f.s.executeTask(ctx, task, "scheduled", 0, nil)
			require.NotNil(t, execution)
			saved, err := f.store.GetTaskExecution(context.Background(), execution.ID)
			require.NoError(t, err)
			require.Equal(t, tc.status, saved.Status, saved.Output)
			require.Equal(t, tc.says, saved.Error)
			require.True(t, f.logged(rollbackLogged))
			return saved.Output
		}

		t.Run(name+" in the copy", func(t *testing.T) {
			f := newModpackStageFixture(t)
			f.loseSnapshots()
			task := f.copyTask("git-modpack-rollback", "main", true)
			f.run(task, storage.ExecutionStatusCompleted, []string{})
			f.push(`{"version": "1.1.0"}`)
			f.inTheWay()
			ctx := &endedContext{Context: context.Background(), done: make(chan struct{}), err: tc.ends}
			// The rollback begins with a read of the snapshot.
			require.NoError(t, f.store.DB().Callback().Query().Before("gorm:query").Register("test:end_run", func(tx *gorm.DB) {
				if _, one := tx.Statement.Dest.(*storage.ServerSnapshot); one {
					ctx.end()
					<-tx.Statement.Context.Done()
				}
			}))

			require.Regexp(t, `failed to copy modpack files: .*`+rollbackFailedToo+`failed to get snapshot `, ended(t, f, task, ctx))
		})

		for warned, seconds := range map[string]int{"": 0, " with a warning": 1} {
			t.Run(name+" in the boot check after a restart"+warned, func(t *testing.T) {
				f := newOwedRestartFixture(t)
				f.snapshots()
				ctx := &endedContext{Context: context.Background(), done: make(chan struct{}), err: tc.ends}
				// The boot check is the first to connect to the server's port.
				port, err := net.Listen("tcp", "127.0.0.1:0")
				require.NoError(t, err)
				t.Cleanup(func() { _ = port.Close() })
				go func() {
					if conn, err := port.Accept(); err == nil {
						ctx.end()
						_ = conn.Close()
					}
				}()
				f.set(map[string]any{"port": port.Addr().(*net.TCPAddr).Port})
				task := f.configure(f.task("git-modpack-rollback"), ModpackUpdateTaskConfig{
					RestartImmediately: true, GracefulCountdownSeconds: seconds, AutoRollbackOnFailure: true, BootGateTimeoutSecs: 60,
				})

				require.Regexp(t, `\nserver restarted successfully\nserver failed boot verification after update: `+tc.ends.Error()+rollbackFailedToo+`failed to get snapshot `, ended(t, f.modpackStageFixture, task, ctx))
				require.Equal(t, []string{"stop", "start"}, f.docker.asked())
			})
		}
	}
}
