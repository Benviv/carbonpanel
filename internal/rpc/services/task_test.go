// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package services

import (
	"context"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/timestamppb"
	"gorm.io/gorm"

	"github.com/athNdev/carbon-panel/internal/activity"
	"github.com/athNdev/carbon-panel/internal/auth"
	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/operation"
	"github.com/athNdev/carbon-panel/internal/rbac"
	"github.com/athNdev/carbon-panel/internal/scheduler"
	"github.com/athNdev/carbon-panel/pkg/logger"
	v1 "github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1"
)

func setupTaskTestService(t *testing.T) (*TaskService, *storage.Server) {
	t.Helper()
	store := setupTestStore(t)
	t.Cleanup(func() { _ = store.Close() })
	log := logger.New()

	sched := scheduler.NewScheduler(store, nil, nil, nil, nil, log)
	taskSvc := NewTaskService(store, sched, log)

	server := &storage.Server{
		ID:       uuid.New().String(),
		Name:     "task-test-server",
		DataPath: t.TempDir(),
		Status:   storage.StatusStopped,
	}
	require.NoError(t, store.CreateServer(context.Background(), server))

	return taskSvc, server
}

// setupTaskTestServiceAuthorized extends the shared fixture with a real
// enforcer seeded with the default policies. Tests that mutate an existing
// task must use this because those handlers fail closed without an enforcer.
func setupTaskTestServiceAuthorized(t *testing.T) (*TaskService, *storage.Server, *rbac.Enforcer) {
	t.Helper()
	svc, server := setupTaskTestService(t)
	enforcer, err := rbac.NewEnforcer(svc.store.DB())
	require.NoError(t, err)
	require.NoError(t, enforcer.SeedDefaultPolicies(false))
	svc.SetEnforcer(enforcer)
	return svc, server, enforcer
}

func taskAdminContext() context.Context {
	return auth.WithUser(context.Background(), &auth.AuthenticatedUser{
		ID: "admin-1", Username: "root", Roles: []string{"admin"},
	})
}

func createTestTask(t *testing.T, svc *TaskService, ctx context.Context, serverID, name string) *v1.ScheduledTask {
	t.Helper()
	res, err := svc.CreateTask(ctx, connect.NewRequest(&v1.CreateTaskRequest{
		ServerId:     serverID,
		Name:         name,
		Schedule:     v1.ScheduleType_SCHEDULE_TYPE_INTERVAL,
		IntervalSecs: 3600,
		TaskType:     v1.TaskType_TASK_TYPE_BACKUP,
	}))
	require.NoError(t, err)
	return res.Msg.Task
}

func createTestServer(t *testing.T, store *storage.Store, name string) *storage.Server {
	t.Helper()
	server := &storage.Server{
		ID:       uuid.New().String(),
		Name:     name,
		DataPath: t.TempDir(),
		Status:   storage.StatusStopped,
	}
	require.NoError(t, store.CreateServer(context.Background(), server))
	return server
}

func TestModUpdateTaskCreateHonorsOptInAndPolicyEditsKeepStatus(t *testing.T) {
	svc, server, _ := setupTaskTestServiceAuthorized(t)
	ctx := taskAdminContext()
	for _, tc := range []struct {
		config string
		status v1.TaskStatus
	}{
		{`{"enabled":false,"window":"next_restart"}`, v1.TaskStatus_TASK_STATUS_DISABLED},
		{`{"enabled":true,"window":"next_restart"}`, v1.TaskStatus_TASK_STATUS_ENABLED},
	} {
		created, err := svc.CreateTask(ctx, connect.NewRequest(&v1.CreateTaskRequest{
			ServerId: server.ID, Name: "Automatic mod updates", TaskType: v1.TaskType_TASK_TYPE_MOD_UPDATE,
			Schedule: v1.ScheduleType_SCHEDULE_TYPE_CRON, CronExpr: "0 3 * * *", Config: tc.config,
		}))
		require.NoError(t, err)
		task := created.Msg.GetTask()
		require.Equal(t, tc.status, task.GetStatus())
		if tc.status == v1.TaskStatus_TASK_STATUS_DISABLED {
			require.Nil(t, task.GetNextRun())
		} else {
			require.NotNil(t, task.GetNextRun())
		}
		for _, status := range []v1.TaskStatus{v1.TaskStatus_TASK_STATUS_PAUSED, v1.TaskStatus_TASK_STATUS_DISABLED} {
			_, err := svc.ToggleTask(ctx, connect.NewRequest(&v1.ToggleTaskRequest{Id: task.GetId(), Status: status}))
			require.NoError(t, err)
			editedConfig := `{"enabled":true,"window":"idle","idle_minutes":15}`
			updated, err := svc.UpdateTask(ctx, connect.NewRequest(&v1.UpdateTaskRequest{Id: task.GetId(), Config: &editedConfig}))
			require.NoError(t, err)
			require.Equal(t, status, updated.Msg.GetTask().GetStatus())
			stored, err := svc.store.GetScheduledTask(ctx, task.GetId())
			require.NoError(t, err)
			require.Equal(t, status, dbTaskStatusToProto(stored.Status))
		}
	}
}

func TestModUpdatePolicyEditCannotOverwriteConcurrentPause(t *testing.T) {
	svc, server, _ := setupTaskTestServiceAuthorized(t)
	ctx, cancel := context.WithTimeout(taskAdminContext(), 10*time.Second)
	defer cancel()
	created, err := svc.CreateTask(ctx, connect.NewRequest(&v1.CreateTaskRequest{
		ServerId: server.ID, Name: "Automatic mod updates", TaskType: v1.TaskType_TASK_TYPE_MOD_UPDATE,
		Schedule: v1.ScheduleType_SCHEDULE_TYPE_CRON, CronExpr: "0 3 * * *", Config: `{"enabled":true}`,
	}))
	require.NoError(t, err)
	taskID := created.Msg.GetTask().GetId()
	var paused bool
	require.NoError(t, svc.store.DB().Callback().Update().Before("gorm:update").Register("fixture:pause-before-policy-update", func(tx *gorm.DB) {
		if paused {
			return
		}
		if _, ok := tx.Statement.Dest.(*storage.ScheduledTask); !ok {
			return
		}
		paused = true
		_, err := svc.ToggleTask(ctx, connect.NewRequest(&v1.ToggleTaskRequest{
			Id: taskID, Status: v1.TaskStatus_TASK_STATUS_PAUSED,
		}))
		require.NoError(t, err)
	}))
	editedConfig := `{"enabled":true,"window":"idle","idle_minutes":15}`
	request := connect.NewRequest(&v1.UpdateTaskRequest{Id: taskID, Config: &editedConfig})
	_, err = svc.UpdateTask(ctx, request)
	require.Equal(t, connect.CodeAborted, connect.CodeOf(err))
	require.True(t, paused)
	stored, err := svc.store.GetScheduledTask(ctx, taskID)
	require.NoError(t, err)
	require.Equal(t, storage.TaskStatusPaused, stored.Status)
	require.Equal(t, `{"enabled":true}`, stored.Config)
	updated, err := svc.UpdateTask(ctx, request)
	require.NoError(t, err)
	require.Equal(t, v1.TaskStatus_TASK_STATUS_PAUSED, updated.Msg.GetTask().GetStatus())
	require.Nil(t, updated.Msg.GetTask().GetNextRun())
}

func TestModUpdatePolicyEditPreservesConcurrentDeadline(t *testing.T) {
	svc, server, _ := setupTaskTestServiceAuthorized(t)
	ctx, cancel := context.WithTimeout(taskAdminContext(), 10*time.Second)
	defer cancel()
	created, err := svc.CreateTask(ctx, connect.NewRequest(&v1.CreateTaskRequest{
		ServerId: server.ID, Name: "Automatic mod updates", TaskType: v1.TaskType_TASK_TYPE_MOD_UPDATE,
		Schedule: v1.ScheduleType_SCHEDULE_TYPE_INTERVAL, IntervalSecs: 60, Config: `{"enabled":true}`,
	}))
	require.NoError(t, err)
	before, err := svc.store.GetScheduledTask(ctx, created.Msg.GetTask().GetId())
	require.NoError(t, err)
	run := time.Now().UTC().Truncate(time.Second)
	next := run.Add(2 * time.Hour)
	var advanced bool
	require.NoError(t, svc.store.DB().Callback().Update().Before("gorm:update").Register("fixture:advance-before-policy-update", func(tx *gorm.DB) {
		if advanced {
			return
		}
		if _, ok := tx.Statement.Dest.(*storage.ScheduledTask); !ok {
			return
		}
		advanced = true
		require.NoError(t, svc.store.AdvanceModUpdateSchedule(ctx, before, &next, run, "", nil))
	}))
	config := `{"enabled":true,"window":"idle","idle_minutes":18}`
	unchangedInterval := int32(60)
	response, err := svc.UpdateTask(ctx, connect.NewRequest(&v1.UpdateTaskRequest{
		Id: before.ID, IntervalSecs: &unchangedInterval, Config: &config,
	}))
	require.NoError(t, err)
	require.True(t, advanced)
	require.True(t, next.Equal(response.Msg.GetTask().GetNextRun().AsTime()))
	require.True(t, run.Equal(response.Msg.GetTask().GetLastRun().AsTime()))
	require.Equal(t, config, response.Msg.GetTask().GetConfig())

	newInterval := int32(900)
	response, err = svc.UpdateTask(ctx, connect.NewRequest(&v1.UpdateTaskRequest{
		Id: before.ID, IntervalSecs: &newInterval,
	}))
	require.NoError(t, err)
	recalculated := response.Msg.GetTask().GetNextRun().AsTime()
	require.WithinDuration(t, time.Now().Add(15*time.Minute), recalculated, time.Minute)
	require.ErrorIs(t, svc.store.AdvanceModUpdateSchedule(ctx, before, &next, run, "", nil), storage.ErrModUpdateScheduleChanged)
	stored, err := svc.store.GetScheduledTask(ctx, before.ID)
	require.NoError(t, err)
	require.True(t, recalculated.Equal(*stored.NextRun))
}

func TestModUpdateTaskConversionUsesPolicyFence(t *testing.T) {
	svc, server, _ := setupTaskTestServiceAuthorized(t)
	ctx, cancel := context.WithTimeout(taskAdminContext(), 10*time.Second)
	defer cancel()
	created, err := svc.CreateTask(ctx, connect.NewRequest(&v1.CreateTaskRequest{
		ServerId: server.ID, Name: "Automatic mod updates", TaskType: v1.TaskType_TASK_TYPE_MOD_UPDATE,
		Schedule: v1.ScheduleType_SCHEDULE_TYPE_CRON, CronExpr: "0 3 * * *", Config: `{"enabled":true}`,
	}))
	require.NoError(t, err)
	taskID := created.Msg.GetTask().GetId()

	var paused bool
	const cbName = "fixture:pause-before-type-conversion"
	require.NoError(t, svc.store.DB().Callback().Update().Before("gorm:update").Register(cbName, func(tx *gorm.DB) {
		if paused {
			return
		}
		if _, ok := tx.Statement.Dest.(*storage.ScheduledTask); !ok {
			return
		}
		paused = true
		_, err := svc.ToggleTask(ctx, connect.NewRequest(&v1.ToggleTaskRequest{
			Id: taskID, Status: v1.TaskStatus_TASK_STATUS_PAUSED,
		}))
		require.NoError(t, err)
	}))
	defer func() { _ = svc.store.DB().Callback().Update().Remove(cbName) }()

	backupType := v1.TaskType_TASK_TYPE_BACKUP
	emptyCfg := `{}`
	_, err = svc.UpdateTask(ctx, connect.NewRequest(&v1.UpdateTaskRequest{
		Id: taskID, TaskType: &backupType, Config: &emptyCfg,
	}))
	require.Equal(t, connect.CodeAborted, connect.CodeOf(err), "converting away from mod_update must use the policy fence")
	require.True(t, paused)
	stored, err := svc.store.GetScheduledTask(ctx, taskID)
	require.NoError(t, err)
	require.Equal(t, storage.TaskTypeModUpdate, stored.TaskType)
	require.Equal(t, storage.TaskStatusPaused, stored.Status)
}

func TestModUpdateToggleTaskRejectsInvalidCronOnEnable(t *testing.T) {
	svc, server, _ := setupTaskTestServiceAuthorized(t)
	ctx := taskAdminContext()
	created, err := svc.CreateTask(ctx, connect.NewRequest(&v1.CreateTaskRequest{
		ServerId: server.ID, Name: "Automatic mod updates", TaskType: v1.TaskType_TASK_TYPE_MOD_UPDATE,
		Schedule: v1.ScheduleType_SCHEDULE_TYPE_CRON, CronExpr: "0 3 * * *", Config: `{"enabled":false}`,
	}))
	require.NoError(t, err)
	taskID := created.Msg.GetTask().GetId()
	require.NoError(t, svc.store.DB().Model(&storage.ScheduledTask{}).
		Where("id = ?", taskID).Update("cron_expr", "0 3 31 2 *").Error)

	_, err = svc.ToggleTask(ctx, connect.NewRequest(&v1.ToggleTaskRequest{
		Id: taskID, Status: v1.TaskStatus_TASK_STATUS_ENABLED,
	}))
	require.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
	stored, err := svc.store.GetScheduledTask(ctx, taskID)
	require.NoError(t, err)
	require.Equal(t, storage.TaskStatusDisabled, stored.Status)
	require.Nil(t, stored.NextRun)
}

func TestTaskService_CreateTask_CronValidation(t *testing.T) {
	svc, server := setupTaskTestService(t)
	ctx := context.Background()

	// 1. Cron task with empty CronExpr must fail with CodeInvalidArgument (SCH-7)
	_, err := svc.CreateTask(ctx, connect.NewRequest(&v1.CreateTaskRequest{
		ServerId: server.ID,
		Name:     "empty-cron-task",
		Schedule: v1.ScheduleType_SCHEDULE_TYPE_CRON,
		CronExpr: "",
		TaskType: v1.TaskType_TASK_TYPE_BACKUP,
	}))
	require.Error(t, err)
	connectErr, ok := err.(*connect.Error)
	require.True(t, ok)
	assert.Equal(t, connect.CodeInvalidArgument, connectErr.Code())
	assert.Contains(t, connectErr.Message(), "cron_expr is required")

	// 2. Cron task with invalid cron syntax must fail with CodeInvalidArgument (SCH-7)
	_, err = svc.CreateTask(ctx, connect.NewRequest(&v1.CreateTaskRequest{
		ServerId: server.ID,
		Name:     "invalid-cron-task",
		Schedule: v1.ScheduleType_SCHEDULE_TYPE_CRON,
		CronExpr: "not-a-valid-cron-spec",
		TaskType: v1.TaskType_TASK_TYPE_BACKUP,
	}))
	require.Error(t, err)
	connectErr, ok = err.(*connect.Error)
	require.True(t, ok)
	assert.Equal(t, connect.CodeInvalidArgument, connectErr.Code())
	assert.Contains(t, connectErr.Message(), "invalid cron expression")

	// 3. Cron task with valid cron syntax must succeed and calculate NextRun
	res, err := svc.CreateTask(ctx, connect.NewRequest(&v1.CreateTaskRequest{
		ServerId: server.ID,
		Name:     "valid-cron-task",
		Schedule: v1.ScheduleType_SCHEDULE_TYPE_CRON,
		CronExpr: "0 0 * * *",
		TaskType: v1.TaskType_TASK_TYPE_BACKUP,
	}))
	require.NoError(t, err)
	require.NotNil(t, res)
	assert.Equal(t, "valid-cron-task", res.Msg.Task.Name)
	assert.NotNil(t, res.Msg.Task.NextRun)
}

func TestTaskService_CreateTask_IntervalValidation(t *testing.T) {
	svc, server := setupTaskTestService(t)
	ctx := context.Background()

	// 1. Interval <= 0 must fail with CodeInvalidArgument
	_, err := svc.CreateTask(ctx, connect.NewRequest(&v1.CreateTaskRequest{
		ServerId:     server.ID,
		Name:         "bad-interval-task",
		Schedule:     v1.ScheduleType_SCHEDULE_TYPE_INTERVAL,
		IntervalSecs: 0,
		TaskType:     v1.TaskType_TASK_TYPE_BACKUP,
	}))
	require.Error(t, err)
	connectErr, ok := err.(*connect.Error)
	require.True(t, ok)
	assert.Equal(t, connect.CodeInvalidArgument, connectErr.Code())
	assert.Contains(t, connectErr.Message(), "interval_secs must be greater than 0")

	// 2. Valid interval must succeed
	res, err := svc.CreateTask(ctx, connect.NewRequest(&v1.CreateTaskRequest{
		ServerId:     server.ID,
		Name:         "valid-interval-task",
		Schedule:     v1.ScheduleType_SCHEDULE_TYPE_INTERVAL,
		IntervalSecs: 300,
		TaskType:     v1.TaskType_TASK_TYPE_BACKUP,
	}))
	require.NoError(t, err)
	require.NotNil(t, res)
	assert.Equal(t, int32(300), res.Msg.Task.IntervalSecs)
	assert.NotNil(t, res.Msg.Task.NextRun)
}

func TestTaskService_CreateTask_OnceValidation(t *testing.T) {
	svc, server := setupTaskTestService(t)
	ctx := context.Background()

	// 1. Once schedule without RunAt must fail
	_, err := svc.CreateTask(ctx, connect.NewRequest(&v1.CreateTaskRequest{
		ServerId: server.ID,
		Name:     "missing-run-at-task",
		Schedule: v1.ScheduleType_SCHEDULE_TYPE_ONCE,
		TaskType: v1.TaskType_TASK_TYPE_BACKUP,
	}))
	require.Error(t, err)
	connectErr, ok := err.(*connect.Error)
	require.True(t, ok)
	assert.Equal(t, connect.CodeInvalidArgument, connectErr.Code())
	assert.Contains(t, connectErr.Message(), "run_at is required")

	// 2. Once schedule with future RunAt must succeed
	future := time.Now().Add(2 * time.Hour)
	res, err := svc.CreateTask(ctx, connect.NewRequest(&v1.CreateTaskRequest{
		ServerId: server.ID,
		Name:     "valid-once-task",
		Schedule: v1.ScheduleType_SCHEDULE_TYPE_ONCE,
		RunAt:    timestamppb.New(future),
		TaskType: v1.TaskType_TASK_TYPE_BACKUP,
	}))
	require.NoError(t, err)
	require.NotNil(t, res)
	assert.NotNil(t, res.Msg.Task.NextRun)
}

func TestTaskService_UpdateTask_CronValidation(t *testing.T) {
	svc, server, _ := setupTaskTestServiceAuthorized(t)
	ctx := taskAdminContext()

	// Create valid initial task
	res, err := svc.CreateTask(ctx, connect.NewRequest(&v1.CreateTaskRequest{
		ServerId: server.ID,
		Name:     "updatable-task",
		Schedule: v1.ScheduleType_SCHEDULE_TYPE_CRON,
		CronExpr: "0 12 * * *",
		TaskType: v1.TaskType_TASK_TYPE_BACKUP,
	}))
	require.NoError(t, err)
	taskID := res.Msg.Task.Id

	// 1. Update with invalid cron expression must fail with CodeInvalidArgument
	invalidCron := "bad-cron"
	_, err = svc.UpdateTask(ctx, connect.NewRequest(&v1.UpdateTaskRequest{
		Id:       taskID,
		CronExpr: &invalidCron,
	}))
	require.Error(t, err)
	connectErr, ok := err.(*connect.Error)
	require.True(t, ok)
	assert.Equal(t, connect.CodeInvalidArgument, connectErr.Code())

	// 2. Update with valid cron expression must succeed
	validCron := "*/10 * * * *"
	updateRes, err := svc.UpdateTask(ctx, connect.NewRequest(&v1.UpdateTaskRequest{
		Id:       taskID,
		CronExpr: &validCron,
	}))
	require.NoError(t, err)
	assert.Equal(t, validCron, updateRes.Msg.Task.CronExpr)
}

func TestTaskService_TriggerTask_MissingMapsToNotFound(t *testing.T) {
	svc, _ := setupTaskTestService(t)
	ctx := context.Background()

	_, err := svc.TriggerTask(ctx, connect.NewRequest(&v1.TriggerTaskRequest{
		Id: "no-such-task",
	}))
	require.Error(t, err)
	connectErr, ok := err.(*connect.Error)
	require.True(t, ok, "expected connect error, got %T", err)
	assert.Equal(t, connect.CodeNotFound, connectErr.Code())
}

// Regression: backing up a stopped server must not be gated on the server
// being online. require_online is unset for most task types and must default
// per type (only RCON commands need a live server) instead of a blanket true.
func TestTaskService_CreateTask_RequireOnlineDefaults(t *testing.T) {
	svc, server := setupTaskTestService(t)
	ctx := context.Background()

	backup, err := svc.CreateTask(ctx, connect.NewRequest(&v1.CreateTaskRequest{
		ServerId: server.ID, Name: "backup", Schedule: v1.ScheduleType_SCHEDULE_TYPE_INTERVAL,
		IntervalSecs: 3600, TaskType: v1.TaskType_TASK_TYPE_BACKUP,
	}))
	require.NoError(t, err)
	assert.False(t, backup.Msg.Task.RequireOnline, "backups must run while the server is stopped")

	cmd, err := svc.CreateTask(ctx, connect.NewRequest(&v1.CreateTaskRequest{
		ServerId: server.ID, Name: "cmd", Schedule: v1.ScheduleType_SCHEDULE_TYPE_INTERVAL,
		IntervalSecs: 3600, TaskType: v1.TaskType_TASK_TYPE_COMMAND, Config: `{"command":"list"}`,
	}))
	require.NoError(t, err)
	assert.True(t, cmd.Msg.Task.RequireOnline, "RCON commands need a live server")

	cmd2, err := svc.CreateTask(ctx, connect.NewRequest(&v1.CreateTaskRequest{
		ServerId: server.ID, Name: "cmd2", Schedule: v1.ScheduleType_SCHEDULE_TYPE_INTERVAL,
		IntervalSecs: 3600, TaskType: v1.TaskType_TASK_TYPE_COMMAND, Config: `{"command":"list"}`,
		RequireOnline: false,
	}))
	require.NoError(t, err)
	assert.True(t, cmd2.Msg.Task.RequireOnline, "RCON while offline is nonsensical and cannot be configured")
}

func TestUpdateTaskRequiresServerAuthorization(t *testing.T) {
	svc, ownServer, enforcer := setupTaskTestServiceAuthorized(t)
	otherServer := createTestServer(t, svc.store, "other-task-server")
	ctx := taskAdminContext()

	ownTask := createTestTask(t, svc, ctx, ownServer.ID, "own-task")
	otherTask := createTestTask(t, svc, ctx, otherServer.ID, "other-task")

	require.NoError(t, enforcer.SetPermissionsForRole("scoped-task-editor", []rbac.Permission{
		{Resource: rbac.ResourceTasks, Action: rbac.ActionUpdate, ObjectID: ownServer.ID},
	}))
	scoped := auth.WithUser(context.Background(), &auth.AuthenticatedUser{
		ID: "u-scoped", Username: "scoped", Roles: []string{"scoped-task-editor"},
	})

	// The caller may update tasks on ownServer only. The request carries the
	// task id, so a client cannot widen access by naming another server.
	hijacked := "hijacked"
	_, err := svc.UpdateTask(scoped, connect.NewRequest(&v1.UpdateTaskRequest{
		Id: otherTask.Id, Name: &hijacked,
	}))
	require.Error(t, err)
	assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err))

	stored, err := svc.store.GetScheduledTask(context.Background(), otherTask.Id)
	require.NoError(t, err)
	assert.Equal(t, "other-task", stored.Name, "denied update must not persist")

	// Positive control: the same caller can update a task on its own server.
	renamed := "renamed"
	res, err := svc.UpdateTask(scoped, connect.NewRequest(&v1.UpdateTaskRequest{
		Id: ownTask.Id, Name: &renamed,
	}))
	require.NoError(t, err)
	assert.Equal(t, renamed, res.Msg.Task.Name)
}

func TestTaskMutationsDeniedWithoutEnforcer(t *testing.T) {
	svc, server := setupTaskTestService(t)
	ctx := taskAdminContext()
	task := createTestTask(t, svc, ctx, server.ID, "no-enforcer-task")

	name := "changed"
	_, err := svc.UpdateTask(ctx, connect.NewRequest(&v1.UpdateTaskRequest{Id: task.Id, Name: &name}))
	assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err))

	_, err = svc.DeleteTask(ctx, connect.NewRequest(&v1.DeleteTaskRequest{Id: task.Id}))
	assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err))

	_, err = svc.ToggleTask(ctx, connect.NewRequest(&v1.ToggleTaskRequest{
		Id: task.Id, Status: v1.TaskStatus_TASK_STATUS_DISABLED,
	}))
	assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err))

	_, err = svc.TriggerTask(ctx, connect.NewRequest(&v1.TriggerTaskRequest{Id: task.Id}))
	assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err))

	execution := &storage.TaskExecution{
		ID:        uuid.New().String(),
		TaskID:    task.Id,
		ServerID:  server.ID,
		Status:    storage.ExecutionStatusRunning,
		StartedAt: time.Now(),
	}
	require.NoError(t, svc.store.CreateTaskExecution(ctx, execution))
	_, err = svc.CancelExecution(ctx, connect.NewRequest(&v1.CancelExecutionRequest{Id: execution.ID}))
	assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err))
}

func TestCancelExecutionRequiresServerAuthorization(t *testing.T) {
	svc, ownServer, enforcer := setupTaskTestServiceAuthorized(t)
	otherServer := createTestServer(t, svc.store, "other-execution-server")
	ctx := taskAdminContext()

	ownTask := createTestTask(t, svc, ctx, ownServer.ID, "own-execution-task")
	otherTask := createTestTask(t, svc, ctx, otherServer.ID, "other-execution-task")

	newExecution := func(taskID, serverID string) *storage.TaskExecution {
		return &storage.TaskExecution{
			ID:        uuid.New().String(),
			TaskID:    taskID,
			ServerID:  serverID,
			Status:    storage.ExecutionStatusRunning,
			StartedAt: time.Now(),
		}
	}
	otherExecution := newExecution(otherTask.Id, otherServer.ID)
	ownExecution := newExecution(ownTask.Id, ownServer.ID)
	require.NoError(t, svc.store.CreateTaskExecution(ctx, otherExecution))
	require.NoError(t, svc.store.CreateTaskExecution(ctx, ownExecution))

	require.NoError(t, enforcer.SetPermissionsForRole("scoped-task-operator", []rbac.Permission{
		{Resource: rbac.ResourceTasks, Action: rbac.ActionUpdate, ObjectID: ownServer.ID},
	}))
	scoped := auth.WithUser(context.Background(), &auth.AuthenticatedUser{
		ID: "u-scoped", Username: "scoped", Roles: []string{"scoped-task-operator"},
	})

	_, err := svc.CancelExecution(scoped, connect.NewRequest(&v1.CancelExecutionRequest{Id: otherExecution.ID}))
	require.Error(t, err)
	assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err))

	stored, err := svc.store.GetTaskExecution(context.Background(), otherExecution.ID)
	require.NoError(t, err)
	assert.Equal(t, storage.ExecutionStatusRunning, stored.Status, "denied cancel must not stop the execution")

	// Positive control: the same caller can cancel an execution on its own server.
	_, err = svc.CancelExecution(scoped, connect.NewRequest(&v1.CancelExecutionRequest{Id: ownExecution.ID}))
	require.NoError(t, err)
	stored, err = svc.store.GetTaskExecution(context.Background(), ownExecution.ID)
	require.NoError(t, err)
	assert.Equal(t, storage.ExecutionStatusCancelled, stored.Status)
}

func TestDeleteTaskRequiresServerAuthorization(t *testing.T) {
	svc, ownServer, enforcer := setupTaskTestServiceAuthorized(t)
	otherServer := createTestServer(t, svc.store, "other-delete-server")
	ctx := taskAdminContext()

	ownTask := createTestTask(t, svc, ctx, ownServer.ID, "own-delete-task")
	otherTask := createTestTask(t, svc, ctx, otherServer.ID, "other-delete-task")

	require.NoError(t, enforcer.SetPermissionsForRole("scoped-task-deleter", []rbac.Permission{
		{Resource: rbac.ResourceTasks, Action: rbac.ActionDelete, ObjectID: ownServer.ID},
	}))
	scoped := auth.WithUser(context.Background(), &auth.AuthenticatedUser{
		ID: "u-scoped", Username: "scoped", Roles: []string{"scoped-task-deleter"},
	})

	// The request only carries the task id, so the owning server must be
	// resolved from the stored row: another server's task stays denied.
	_, err := svc.DeleteTask(scoped, connect.NewRequest(&v1.DeleteTaskRequest{Id: otherTask.Id}))
	require.Error(t, err)
	assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err))

	stored, err := svc.store.GetScheduledTask(context.Background(), otherTask.Id)
	require.NoError(t, err, "denied delete must not remove the task")
	assert.Equal(t, "other-delete-task", stored.Name)

	// Positive control: the same caller can delete a task on its own server.
	_, err = svc.DeleteTask(scoped, connect.NewRequest(&v1.DeleteTaskRequest{Id: ownTask.Id}))
	require.NoError(t, err)

	_, err = svc.store.GetScheduledTask(context.Background(), ownTask.Id)
	assert.ErrorIs(t, err, storage.ErrScheduledTaskNotFound)
}

func TestToggleTaskRequiresServerAuthorization(t *testing.T) {
	svc, ownServer, enforcer := setupTaskTestServiceAuthorized(t)
	otherServer := createTestServer(t, svc.store, "other-toggle-server")
	ctx := taskAdminContext()

	ownTask := createTestTask(t, svc, ctx, ownServer.ID, "own-toggle-task")
	otherTask := createTestTask(t, svc, ctx, otherServer.ID, "other-toggle-task")

	before, err := svc.store.GetScheduledTask(context.Background(), otherTask.Id)
	require.NoError(t, err)

	require.NoError(t, enforcer.SetPermissionsForRole("scoped-task-toggler", []rbac.Permission{
		{Resource: rbac.ResourceTasks, Action: rbac.ActionUpdate, ObjectID: ownServer.ID},
	}))
	scoped := auth.WithUser(context.Background(), &auth.AuthenticatedUser{
		ID: "u-scoped", Username: "scoped", Roles: []string{"scoped-task-toggler"},
	})

	_, err = svc.ToggleTask(scoped, connect.NewRequest(&v1.ToggleTaskRequest{
		Id: otherTask.Id, Status: v1.TaskStatus_TASK_STATUS_DISABLED,
	}))
	require.Error(t, err)
	assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err))

	stored, err := svc.store.GetScheduledTask(context.Background(), otherTask.Id)
	require.NoError(t, err)
	assert.Equal(t, before.Status, stored.Status, "denied toggle must not change the enabled flag")

	// Positive control: the same caller can toggle a task on its own server.
	res, err := svc.ToggleTask(scoped, connect.NewRequest(&v1.ToggleTaskRequest{
		Id: ownTask.Id, Status: v1.TaskStatus_TASK_STATUS_DISABLED,
	}))
	require.NoError(t, err)
	assert.Equal(t, v1.TaskStatus_TASK_STATUS_DISABLED, res.Msg.Task.Status)

	stored, err = svc.store.GetScheduledTask(context.Background(), ownTask.Id)
	require.NoError(t, err)
	assert.Equal(t, storage.TaskStatusDisabled, stored.Status)
}

func TestTriggerTaskRequiresServerAuthorization(t *testing.T) {
	svc, ownServer, enforcer := setupTaskTestServiceAuthorized(t)
	otherServer := createTestServer(t, svc.store, "other-trigger-server")
	ctx := taskAdminContext()

	// Command tasks are forced online-only at creation, so on this fixture's
	// stopped server a permitted manual trigger records a skipped execution
	// instead of touching Docker. That still proves the trigger was accepted.
	newCommandTask := func(serverID, name string) *v1.ScheduledTask {
		res, err := svc.CreateTask(ctx, connect.NewRequest(&v1.CreateTaskRequest{
			ServerId:     serverID,
			Name:         name,
			Schedule:     v1.ScheduleType_SCHEDULE_TYPE_INTERVAL,
			IntervalSecs: 3600,
			TaskType:     v1.TaskType_TASK_TYPE_COMMAND,
			Config:       `{"command":"list"}`,
		}))
		require.NoError(t, err)
		return res.Msg.Task
	}
	ownTask := newCommandTask(ownServer.ID, "own-trigger-task")
	otherTask := newCommandTask(otherServer.ID, "other-trigger-task")

	require.NoError(t, enforcer.SetPermissionsForRole("scoped-task-triggerer", []rbac.Permission{
		{Resource: rbac.ResourceTasks, Action: rbac.ActionUpdate, ObjectID: ownServer.ID},
	}))
	scoped := auth.WithUser(context.Background(), &auth.AuthenticatedUser{
		ID: "u-scoped", Username: "scoped", Roles: []string{"scoped-task-triggerer"},
	})

	_, err := svc.TriggerTask(scoped, connect.NewRequest(&v1.TriggerTaskRequest{Id: otherTask.Id}))
	require.Error(t, err)
	assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err))

	// The denial happens before the scheduler is called, so no execution row
	// may exist for the other server's task.
	executions, err := svc.store.ListTaskExecutions(context.Background(), otherTask.Id, 10)
	require.NoError(t, err)
	assert.Empty(t, executions, "denied trigger must not start an execution")

	// Positive control: the same caller can trigger a task on its own server.
	res, err := svc.TriggerTask(scoped, connect.NewRequest(&v1.TriggerTaskRequest{Id: ownTask.Id}))
	require.NoError(t, err)
	require.NotNil(t, res.Msg.Execution)
	assert.Equal(t, ownTask.Id, res.Msg.Execution.TaskId)
	assert.Equal(t, v1.ExecutionStatus_EXECUTION_STATUS_SKIPPED, res.Msg.Execution.Status)

	executions, err = svc.store.ListTaskExecutions(context.Background(), ownTask.Id, 10)
	require.NoError(t, err)
	require.Len(t, executions, 1)
	assert.Equal(t, storage.ExecutionStatusSkipped, executions[0].Status)
}

func TestTaskMutationWritesAuditRow(t *testing.T) {
	svc, server, _ := setupTaskTestServiceAuthorized(t)
	ctx := taskAdminContext()
	task := createTestTask(t, svc, ctx, server.ID, "audited-task")

	created := requireOneAdminAuditRow(t, svc.store, activity.EventTaskCreate, "task", task.Id)
	assert.Equal(t, server.ID, created.ServerID)
	assert.Equal(t, "audited-task", decodeAdminAuditProperties(t, created)["name"])

	renamed := "audited-task-renamed"
	_, err := svc.UpdateTask(ctx, connect.NewRequest(&v1.UpdateTaskRequest{Id: task.Id, Name: &renamed}))
	require.NoError(t, err)
	updated := requireOneAdminAuditRow(t, svc.store, activity.EventTaskUpdate, "task", task.Id)
	assert.Equal(t, server.ID, updated.ServerID)
	assert.Equal(t, renamed, decodeAdminAuditProperties(t, updated)["name"])

	_, err = svc.ToggleTask(ctx, connect.NewRequest(&v1.ToggleTaskRequest{
		Id: task.Id, Status: v1.TaskStatus_TASK_STATUS_DISABLED,
	}))
	require.NoError(t, err)
	toggled := requireOneAdminAuditRow(t, svc.store, activity.EventTaskToggle, "task", task.Id)
	assert.Equal(t, server.ID, toggled.ServerID)
	assert.Equal(t, string(storage.TaskStatusDisabled), decodeAdminAuditProperties(t, toggled)["status"])

	_, err = svc.DeleteTask(ctx, connect.NewRequest(&v1.DeleteTaskRequest{Id: task.Id}))
	require.NoError(t, err)
	deleted := requireOneAdminAuditRow(t, svc.store, activity.EventTaskDelete, "task", task.Id)
	assert.Equal(t, server.ID, deleted.ServerID)
	assert.Equal(t, "audited-task-renamed", decodeAdminAuditProperties(t, deleted)["name"])

	// One row per successful mutation, not one per request attempt.
	assert.Len(t, adminAuditRows(t, svc.store, activity.EventTaskUpdate), 1)
	assert.Len(t, adminAuditRows(t, svc.store, activity.EventTaskToggle), 1)
	assert.Len(t, adminAuditRows(t, svc.store, activity.EventTaskDelete), 1)
}

// TestTriggerTaskWhileDataIsReplacedIsRetryable pins the code a caller gets for
// a run that a backup restore refuses.
func TestTriggerTaskWhileDataIsReplacedIsRetryable(t *testing.T) {
	svc, server, _ := setupTaskTestServiceAuthorized(t)
	ctx := taskAdminContext()
	task := &storage.ScheduledTask{
		ID: "refused", ServerID: server.ID, Name: "refused",
		TaskType: storage.TaskTypeScript, Config: `{"script_path":"/x"}`,
		Status: storage.TaskStatusEnabled, Schedule: storage.ScheduleTypeOnce,
	}
	require.NoError(t, svc.store.CreateScheduledTask(ctx, task))
	end, err := operation.BeginDataReplacement(server.ID)
	require.NoError(t, err)
	defer end()

	_, err = svc.TriggerTask(ctx, connect.NewRequest(&v1.TriggerTaskRequest{Id: task.ID}))
	assert.Equal(t, connect.CodeAborted, connect.CodeOf(err))
	assert.ErrorIs(t, err, operation.ErrDataBeingReplaced)
}
