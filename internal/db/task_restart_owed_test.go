// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package db

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/athNdev/carbon-panel/internal/config"
	"github.com/stretchr/testify/require"
)

func newRestartOwedTask(t *testing.T, store *Store, id string) *ScheduledTask {
	t.Helper()
	task := &ScheduledTask{
		ID: id, ServerID: "server", Name: "git-modpack", TaskType: TaskTypeModpackUpdate,
		Status: TaskStatusEnabled, Schedule: ScheduleTypeInterval, IntervalSecs: 3600, Config: `{"branch":"main"}`,
	}
	require.NoError(t, store.CreateScheduledTask(context.Background(), task))
	return task
}

// The time is written by itself. An edit of the task that was saved in between
// stays, which a save of the row the run had loaded would undo.
func TestSetTaskRestartOwedSinceWritesOnlyThatTime(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	t.Cleanup(func() { _ = store.Close() })
	task := newRestartOwedTask(t, store, "task")
	require.Nil(t, task.RestartOwedSince)
	other := newRestartOwedTask(t, store, "other")

	edited, err := store.GetScheduledTask(ctx, task.ID)
	require.NoError(t, err)
	edited.Name, edited.Config = "git-modpack-renamed", `{"branch":"release"}`
	require.NoError(t, store.UpdateScheduledTask(ctx, edited))

	at := time.Now().Add(-time.Minute)
	require.NoError(t, store.SetTaskRestartOwedSince(ctx, task.ID, at))

	got, err := store.GetScheduledTask(ctx, task.ID)
	require.NoError(t, err)
	require.NotNil(t, got.RestartOwedSince)
	require.True(t, got.RestartOwedSince.Equal(at), "%s, want %s", got.RestartOwedSince, at)
	require.Equal(t, "git-modpack-renamed", got.Name)
	require.Equal(t, `{"branch":"release"}`, got.Config)
	got, err = store.GetScheduledTask(ctx, other.ID)
	require.NoError(t, err)
	require.Nil(t, got.RestartOwedSince)
}

// An edit of a task saves the row that it loaded. The time that a run wrote stays,
// whether the row was loaded before that or after.
func TestTaskSaveOfTheWholeRowAndRestartOwedSince(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	t.Cleanup(func() { _ = store.Close() })
	task := newRestartOwedTask(t, store, "task")
	at := time.Now()

	before, err := store.GetScheduledTask(ctx, task.ID)
	require.NoError(t, err)
	require.NoError(t, store.SetTaskRestartOwedSince(ctx, task.ID, at))
	after, err := store.GetScheduledTask(ctx, task.ID)
	require.NoError(t, err)

	after.Name = "loaded-after"
	require.NoError(t, store.UpdateScheduledTask(ctx, after))
	got, err := store.GetScheduledTask(ctx, task.ID)
	require.NoError(t, err)
	require.NotNil(t, got.RestartOwedSince)
	require.True(t, got.RestartOwedSince.Equal(at))

	before.Name = "loaded-before"
	require.NoError(t, store.UpdateScheduledTask(ctx, before))
	got, err = store.GetScheduledTask(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, "loaded-before", got.Name)
	require.NotNil(t, got.RestartOwedSince)
	require.True(t, got.RestartOwedSince.Equal(at))

	// A change to or from a mod update policy is saved by a method of its own.
	policy := *before
	policy.TaskType, policy.RestartOwedSince = TaskTypeModUpdate, nil
	saved, err := store.UpdateModUpdatePolicy(ctx, got, &policy, true)
	require.NoError(t, err)
	require.True(t, saved)
	got, err = store.GetScheduledTask(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, TaskTypeModUpdate, got.TaskType)
	require.NotNil(t, got.RestartOwedSince)
}

// A database from before the column gets it at the next start. Its tasks hold
// no time, which means no restart is owed.
func TestRestartOwedSinceIsAddedToAnExistingDatabase(t *testing.T) {
	ctx := context.Background()
	cfg := &config.Config{Database: config.DatabaseConfig{Path: filepath.Join(t.TempDir(), "panel.db"), AutoMigrate: true}}
	store, err := NewSQLiteStore(cfg)
	require.NoError(t, err)
	task := newRestartOwedTask(t, store, "task")
	require.NoError(t, store.DB().Exec("ALTER TABLE scheduled_tasks DROP COLUMN restart_owed_since").Error)
	require.False(t, store.DB().Migrator().HasColumn(&ScheduledTask{}, "restart_owed_since"))
	require.NoError(t, store.Close())

	store, err = NewSQLiteStore(cfg)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	got, err := store.GetScheduledTask(ctx, task.ID)
	require.NoError(t, err)
	require.Nil(t, got.RestartOwedSince)
	require.Equal(t, task.Config, got.Config)
	at := time.Now()
	require.NoError(t, store.SetTaskRestartOwedSince(ctx, task.ID, at))
	got, err = store.GetScheduledTask(ctx, task.ID)
	require.NoError(t, err)
	require.True(t, got.RestartOwedSince.Equal(at))
}

// taskBeforeRestartOwedSince is the task row as a panel from before the column
// reads and writes it: by the names of the columns that it knows.
type taskBeforeRestartOwedSince struct {
	ID       string `gorm:"primaryKey"`
	ServerID string `gorm:"not null;index;column:server_id"`
	Name     string `gorm:"not null"`
	TaskType string `gorm:"not null;column:task_type"`
	Status   string `gorm:"not null;default:enabled"`
	Schedule string `gorm:"not null"`
}

func (taskBeforeRestartOwedSince) TableName() string { return "scheduled_tasks" }

// A panel from before the column, started on a database that has it, adds and
// saves tasks as it did. A time that is there stays for the newer panel.
func TestRestartOwedSinceAndAPanelFromBeforeTheColumn(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	t.Cleanup(func() { _ = store.Close() })
	task := newRestartOwedTask(t, store, "task")
	at := time.Now()
	require.NoError(t, store.SetTaskRestartOwedSince(ctx, task.ID, at))

	var older taskBeforeRestartOwedSince
	require.NoError(t, store.DB().First(&older, "id = ?", task.ID).Error)
	older.Name = "saved-by-the-older-panel"
	require.NoError(t, store.DB().Save(&older).Error)
	added := taskBeforeRestartOwedSince{ID: "added", ServerID: "server", Name: "added-by-the-older-panel", TaskType: "modpack_update", Status: "enabled", Schedule: "interval"}
	require.NoError(t, store.DB().Create(&added).Error)

	got, err := store.GetScheduledTask(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, "saved-by-the-older-panel", got.Name)
	require.NotNil(t, got.RestartOwedSince)
	require.True(t, got.RestartOwedSince.Equal(at))
	got, err = store.GetScheduledTask(ctx, added.ID)
	require.NoError(t, err)
	require.Nil(t, got.RestartOwedSince)
}
