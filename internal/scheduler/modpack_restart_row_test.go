// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package scheduler

import (
	"context"
	"errors"
	"net"
	"sync"
	"testing"

	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

const restartLeftOut = "\nThe restart after the copy was not made, because the server was stopped meanwhile"

// set writes columns of the server's row, as something else does while a run
// is under way.
func (f *owedRestartFixture) set(fields map[string]any) {
	f.t.Helper()
	require.NoError(f.t, f.store.UpdateServerFields(context.Background(), f.server.ID, fields))
}

// whileWarned calls fn once, when the players are first told of a restart.
func (f *owedRestartFixture) whileWarned(fn func()) {
	var once sync.Once
	f.sender.onSend = func() { once.Do(fn) }
}

// whileCloning calls fn when the run clones the pack, before it copies.
func (f *owedRestartFixture) whileCloning(fn func()) {
	clone := cloneFn
	cloneFn = func(ctx context.Context, url, branch, dir string) ([]byte, error) {
		fn()
		return clone(ctx, url, branch, dir)
	}
}

// failNextRead makes one read of a table fail: the first after the returned
// func is called.
func (f *owedRestartFixture) failNextRead(table string) (arm func()) {
	f.t.Helper()
	var mu sync.Mutex
	armed := false
	require.NoError(f.t, f.store.DB().Callback().Query().Before("gorm:query").Register("test:fail_next_read_"+uuid.NewString(), func(tx *gorm.DB) {
		mu.Lock()
		defer mu.Unlock()
		if stmt := tx.Statement; armed && stmt != nil && stmt.Parse(stmt.Model) == nil && stmt.Schema != nil && stmt.Schema.Table == table {
			armed = false
			_ = tx.AddError(errors.New("the database refused"))
		}
	}))
	return func() {
		mu.Lock()
		armed = true
		mu.Unlock()
	}
}

// A run reads the server's row when it begins. An operator can stop the server
// while the run fetches, copies and warns the players. The restart after the
// copy stops and starts the container, so it started that server again. It now
// goes by the row as it is once it holds the server, and leaves a server alone
// that was stopped since the run began. The next start loads the new files.
func TestModpackRestartAfterACopyLeavesAServerThatWasStoppedMeanwhile(t *testing.T) {
	stopped := map[string]any{"status": storage.StatusStopped}
	warned := ModpackUpdateTaskConfig{RestartImmediately: true, GracefulCountdownSeconds: 1}
	for name, tc := range map[string]struct {
		cfg    ModpackUpdateTaskConfig
		during func(*owedRestartFixture)
		row    map[string]any
	}{
		"while the players were warned": {warned, func(f *owedRestartFixture) { f.whileWarned(func() { f.set(stopped) }) }, stopped},
		"while the run cloned, with no warning": {ModpackUpdateTaskConfig{RestartImmediately: true}, func(f *owedRestartFixture) {
			f.whileCloning(func() { f.set(stopped) })
		}, stopped},
		// Its row can still say that it runs.
		"and its container removed": {warned, func(f *owedRestartFixture) {
			f.whileWarned(func() { f.set(map[string]any{"container_id": ""}) })
		}, map[string]any{"container_id": ""}},
		// The server is down, so a check that it came up would fail and roll the
		// copy back.
		"by a task that checks the boot and rolls back": {
			ModpackUpdateTaskConfig{RestartImmediately: true, GracefulCountdownSeconds: 1, AutoRollbackOnFailure: true, BootGateTimeoutSecs: 1},
			func(f *owedRestartFixture) {
				f.snapshots()
				f.whileWarned(func() { f.set(stopped) })
			}, stopped,
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newOwedRestartFixture(t)
			task := f.configure(f.task("git-modpack-restart"), tc.cfg)
			tc.during(f)

			execution := f.run(task, storage.ExecutionStatusCompleted, []string{})
			require.Regexp(t, `^Initial modpack clone successful [^\n]*`+restartLeftOut+`$`, execution.Output)
			require.Empty(t, f.docker.asked())
			require.Equal(t, `{"version": "1.0.0"}`, f.version(f.server.DataPath))
			require.DirExists(t, f.cacheDir)
			server, err := f.store.GetServer(context.Background(), f.server.ID)
			require.NoError(t, err)
			for column, want := range tc.row {
				if column == "status" {
					require.Equal(t, want, server.Status)
				} else {
					require.Equal(t, want, server.ContainerID)
				}
			}
		})
	}
}

// A server that was stopped when the run began is started by the restart after
// the copy, as before.
func TestModpackRestartAfterACopyStartsAServerThatWasStoppedBeforeTheRun(t *testing.T) {
	f := newOwedRestartFixture(t)
	f.set(map[string]any{"status": storage.StatusStopped})
	task := f.configure(f.task("git-modpack-restart"), ModpackUpdateTaskConfig{RestartImmediately: true, GracefulCountdownSeconds: 1})

	execution := f.run(task, storage.ExecutionStatusCompleted, []string{})
	require.Regexp(t, `\nserver restarted successfully$`, execution.Output)
	require.Equal(t, []string{"stop", "start"}, f.docker.asked())
	require.Empty(t, f.sender.said)
	server, err := f.store.GetServer(context.Background(), f.server.ID)
	require.NoError(t, err)
	require.Equal(t, storage.StatusStarting, server.Status)
}

// The container that is stopped and started is the one of the row as it is
// then. With the row from the beginning of the run, a container that had been
// replaced since was not found, and the row lost the new one.
func TestModpackRestartAfterACopyGoesByTheContainerOfTheRowAsItIsNow(t *testing.T) {
	f := newOwedRestartFixture(t)
	task := f.configure(f.task("git-modpack-restart"), ModpackUpdateTaskConfig{RestartImmediately: true})
	loaded, err := f.store.GetServer(context.Background(), f.server.ID)
	require.NoError(t, err)
	loaded.ContainerID = "replaced-since"

	out, err := f.s.executeModpackUpdateTask(context.Background(), loaded, task)
	require.NoError(t, err)
	require.Regexp(t, `\nserver restarted successfully$`, out)
	require.Equal(t, []string{"stop", "start"}, f.docker.asked())
	server, err := f.store.GetServer(context.Background(), f.server.ID)
	require.NoError(t, err)
	require.Equal(t, "container", server.ContainerID)
	require.Equal(t, storage.StatusStarting, server.Status)
}

// What follows the restart goes by the row that the restart went by: the check
// that the server came up, and the rollback when it did not. With the row from
// the beginning of the run, a server that was given its container since had
// its files put back under the running container.
func TestModpackRestartAfterACopyIsFollowedByTheRowItWentBy(t *testing.T) {
	f := newOwedRestartFixture(t)
	f.snapshots()
	unused, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	f.set(map[string]any{"port": unused.Addr().(*net.TCPAddr).Port})
	require.NoError(t, unused.Close())
	task := f.configure(f.task("git-modpack-restart"), ModpackUpdateTaskConfig{RestartImmediately: true, AutoRollbackOnFailure: true, BootGateTimeoutSecs: 1})
	loaded, err := f.store.GetServer(context.Background(), f.server.ID)
	require.NoError(t, err)
	loaded.ContainerID = ""

	_, err = f.s.executeModpackUpdateTask(context.Background(), loaded, task)
	require.ErrorContains(t, err, "server failed boot verification after update: boot gate timed out")
	require.NotContains(t, err.Error(), "rollback")
	// The restart, and then the rollback, which stops the server for the files.
	require.Equal(t, []string{"stop", "start", "stop", "start"}, f.docker.asked())
	require.NoDirExists(t, f.cacheDir)
}

// A row that cannot be read when the restart holds the server does not stop the
// restart: the copied files would stay unloaded, and a task that rolls back
// would undo the copy. The restart goes by the row from the beginning of the
// run, as before, and the log says so.
func TestModpackRestartAfterACopyWhoseRowCannotBeReadThen(t *testing.T) {
	f := newOwedRestartFixture(t)
	task := f.configure(f.task("git-modpack-restart"), ModpackUpdateTaskConfig{RestartImmediately: true, GracefulCountdownSeconds: 1})
	arm := f.failNextRead("servers")
	f.whileWarned(func() {
		f.set(map[string]any{"status": storage.StatusStopped})
		arm()
	})

	execution := f.run(task, storage.ExecutionStatusCompleted, []string{})
	require.Regexp(t, `\nserver restarted successfully$`, execution.Output)
	require.Equal(t, []string{"stop", "start"}, f.docker.asked())
	require.True(t, f.logged("the restart goes by the server as it was when the run began, because its row cannot be read now: the database refused"))
}

// A server that had no container when the run began has none to restart, and
// the run fails, as before.
func TestModpackRestartAfterACopyOfAServerThatNeverHadAContainer(t *testing.T) {
	f := newOwedRestartFixture(t)
	f.set(map[string]any{"container_id": ""})
	task := f.configure(f.task("git-modpack-restart"), ModpackUpdateTaskConfig{RestartImmediately: true})

	execution := f.run(task, storage.ExecutionStatusFailed, []string{})
	require.Equal(t, "server has no container", execution.Error)
	require.Regexp(t, `\nModpack synced, but server restart failed: server has no container$`, execution.Output)
	require.Empty(t, f.docker.asked())
}

// The restart that an earlier run put off is not made from a row that cannot be
// read once the restart holds the server. It stays owed, and the next run in
// the window makes it.
func TestOwedModpackRestartWhoseRowCannotBeReadOnceItHoldsTheServer(t *testing.T) {
	f := newOwedRestartFixture(t)
	task := f.inWindow(f.owing("git-modpack-window"), ModpackUpdateTaskConfig{GracefulCountdownSeconds: 1})
	f.whileWarned(f.failNextRead("servers"))

	execution := f.run(task, storage.ExecutionStatusFailed, []string{})
	require.Equal(t, "the restart that an earlier run put off: the database refused", execution.Error)
	require.Empty(t, f.docker.asked())

	f.sender.onSend = nil
	f.restarted(task)
}
