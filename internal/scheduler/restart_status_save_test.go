// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package scheduler

import (
	"context"
	"sync"
	"testing"
	"time"

	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

const (
	statusNotSaved = "server restarted, but its status could not be saved: the database refused"
	notSavedLogged = "was restarted, and its status and start time could not be saved: the database refused"
)

// unsavedStart makes every write of the server's row fail from the moment the
// container is started.
func (f *owedRestartFixture) unsavedStart() (off func()) {
	f.t.Helper()
	on, off := f.failRows(true, "servers")
	f.docker.onStart = on
	return off
}

// rowAsBefore checks that the server's row holds the status and the start time
// from before the restart.
func (f *owedRestartFixture) rowAsBefore() {
	f.t.Helper()
	server, err := f.store.GetServer(context.Background(), f.server.ID)
	require.NoError(f.t, err)
	require.Equal(f.t, storage.StatusRunning, server.Status)
	require.True(f.t, server.LastStarted.Before(time.Now().Add(-30*time.Minute)))
}

// A restart that started the container is made, whether or not the server's
// status can be saved after it. Before this it returned an error, and what
// follows a failed restart then stopped and started the server again.
func TestRestartWhoseStatusCannotBeSavedIsNotAFailedRestart(t *testing.T) {
	// A restart task that failed is tried again when it is set to.
	t.Run("of a restart task that retries", func(t *testing.T) {
		f := newOwedRestartFixture(t)
		task := f.restartTask(func(task *storage.ScheduledTask) { task.RetryCount, task.RetryDelay = 1, 1 })
		f.unsavedStart()

		execution := f.run(task, storage.ExecutionStatusCompleted, []string{})
		require.Equal(t, statusNotSaved, execution.Output)
		require.Zero(t, execution.RetryNum)
		require.Equal(t, []string{"stop", "start"}, f.docker.asked())
		require.True(t, f.logged(notSavedLogged))
		f.rowAsBefore()
	})

	// A modpack update whose restart failed is rolled back when it is set to,
	// which stops the server, puts the old files back and starts it.
	t.Run("after a modpack copy that is rolled back when the restart fails", func(t *testing.T) {
		f := newOwedRestartFixture(t)
		f.snapshots()
		task := f.configure(f.task("git-modpack-rollback"), ModpackUpdateTaskConfig{RestartImmediately: true, AutoRollbackOnFailure: true})
		f.unsavedStart()

		execution := f.run(task, storage.ExecutionStatusCompleted, []string{})
		require.Regexp(t, `^Initial modpack clone successful .*\n`+statusNotSaved+`$`, execution.Output)
		require.Equal(t, []string{"stop", "start"}, f.docker.asked())
		require.Equal(t, `{"version": "1.0.0"}`, f.version(f.server.DataPath))
		require.DirExists(t, f.cacheDir)
		require.True(t, f.logged(notSavedLogged))
	})

	// The run that makes a restart that was put off goes by the start time in
	// the row. That could not be written, so the next run in the window makes
	// the restart once more, as before.
	t.Run("that an earlier modpack run put off", func(t *testing.T) {
		f := newOwedRestartFixture(t)
		task := f.inWindow(f.owing("git-modpack-window"), ModpackUpdateTaskConfig{})
		off := f.unsavedStart()

		execution := f.run(task, storage.ExecutionStatusCompleted, []string{})
		require.Regexp(t, `\(no updates\)\nThe restart that was put off: `+statusNotSaved+`$`, execution.Output)
		require.Equal(t, []string{"stop", "start"}, f.docker.asked())
		f.rowAsBefore()

		off()
		f.docker.onStart = nil
		f.restarted(task)
	})
}

// The caller of a restart can leave between the start of the container and the
// save of the status, which ends its context. The status is saved all the same.
func TestRestartSavesTheStatusAfterItsCallerHasLeft(t *testing.T) {
	f := newOwedRestartFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var mu sync.Mutex
	writes := 0
	require.NoError(t, f.store.DB().Callback().Update().Before("gorm:update").Register("test:caller_leaves", func(tx *gorm.DB) {
		mu.Lock()
		defer mu.Unlock()
		if stmt := tx.Statement; stmt != nil && stmt.Parse(stmt.Model) == nil && stmt.Schema != nil && stmt.Schema.Table == "servers" {
			writes++
			cancel()
		}
	}))
	server, err := f.store.GetServer(context.Background(), f.server.ID)
	require.NoError(t, err)
	before := time.Now()

	// What follows the save still ends with the caller.
	_, err = f.s.restartServer(ctx, server, nil)
	require.ErrorIs(t, err, context.Canceled)
	require.NotContains(t, err.Error(), "could not be saved")
	require.Equal(t, []string{"stop", "start"}, f.docker.asked())
	require.Equal(t, 2, writes)
	server, err = f.store.GetServer(context.Background(), f.server.ID)
	require.NoError(t, err)
	require.Equal(t, storage.StatusStarting, server.Status)
	require.False(t, server.LastStarted.Before(before.Truncate(time.Second)))
	require.False(t, f.logged("could not be saved"))
}

// A status that is saved at the first try is not saved a second time.
func TestRestartSavesTheStatusOnce(t *testing.T) {
	f := newOwedRestartFixture(t)
	var mu sync.Mutex
	saves := 0
	require.NoError(t, f.store.DB().Callback().Update().Before("gorm:update").Register("test:count_status_saves", func(tx *gorm.DB) {
		mu.Lock()
		defer mu.Unlock()
		if fields, ok := tx.Statement.Dest.(map[string]interface{}); ok && fields["last_started"] != nil {
			saves++
		}
	}))
	server, err := f.store.GetServer(context.Background(), f.server.ID)
	require.NoError(t, err)

	out, err := f.s.restartServer(context.Background(), server, nil)
	require.NoError(t, err)
	require.Equal(t, "server restarted successfully", out)
	require.Equal(t, 1, saves)
}
