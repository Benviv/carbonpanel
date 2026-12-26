// SPDX-License-Identifier: MIT AND MPL-2.0
// This file includes DiscoPanel material under the MIT License,
// Copyright (c) 2025 Nicholas W. Heyer. The MIT license text is in LICENSE
// and still applies to that inherited material.
// Maintainer changes are licensed under the Mozilla Public License, v. 2.0.
// If a copy of the MPL was not distributed with this file, You can obtain
// one at https://mozilla.org/MPL/2.0/.

package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"connectrpc.com/connect"
	"github.com/athNdev/carbon-panel/internal/activity"
	"github.com/athNdev/carbon-panel/internal/auth"
	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/operation"
	"github.com/athNdev/carbon-panel/internal/rbac"
	"github.com/athNdev/carbon-panel/internal/scheduler"
	"github.com/athNdev/carbon-panel/internal/webhook"
	"github.com/athNdev/carbon-panel/pkg/logger"
	v1 "github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1"
	"github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1/carbonpanelv1connect"
	"github.com/athNdev/carbon-panel/pkg/utils"
	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Compile-time check that TaskService implements the interface
var _ carbonpanelv1connect.TaskServiceHandler = (*TaskService)(nil)

// TaskService implements the Task service
type TaskService struct {
	store     *storage.Store
	scheduler *scheduler.Scheduler
	log       *logger.Logger
	enforcer  *rbac.Enforcer
}

// NewTaskService creates a new task service
func NewTaskService(store *storage.Store, sched *scheduler.Scheduler, log *logger.Logger) *TaskService {
	return &TaskService{
		store:     store,
		scheduler: sched,
		log:       log,
	}
}

// SetEnforcer injects the RBAC enforcer used to scope task mutations to the
// server that owns the stored task/execution. Without it those mutations fail
// closed instead of running unscoped.
func (s *TaskService) SetEnforcer(e *rbac.Enforcer) {
	s.enforcer = e
}

// authorizeTaskServer enforces that the caller may perform `action` on the
// SERVER that owns a task or execution.
//
// Why this exists: UpdateTask, DeleteTask, ToggleTask, TriggerTask and
// CancelExecution carry a task/execution id in their request, not a server id,
// so the interceptor cannot resolve a per-server ObjectIDField and falls back
// to enforcing against "*". A caller holding `tasks:update` anywhere could
// therefore mutate a task belonging to a server they have no rights on. The
// owning server is resolved from the stored row and enforced here, including
// the same subuser-grant fallback the interceptor applies for server-scoped
// procedures (MINE-139).
func (s *TaskService) authorizeTaskServer(ctx context.Context, serverID string, action string) error {
	if s.enforcer == nil {
		// Fail closed, matching the interceptor: an unavailable enforcer must
		// not silently skip the check.
		return connect.NewError(connect.CodePermissionDenied,
			errors.New("rbac enforcer unavailable"))
	}
	user := auth.GetUserFromContext(ctx)
	if user == nil {
		return connect.NewError(connect.CodeUnauthenticated, errors.New("authentication required"))
	}
	if serverID == "" {
		return connect.NewError(connect.CodeInternal, errors.New("task record has no server id"))
	}

	allowed, err := s.enforcer.Enforce(user.Roles, rbac.ResourceTasks, action, serverID)
	if err != nil {
		return connect.NewError(connect.CodeInternal, fmt.Errorf("rbac enforcement error: %w", err))
	}
	if !allowed {
		// Subuser grant fallback, mirroring the interceptor's server_id path.
		want := rbac.ResourceTasks + "." + action
		for _, p := range s.store.SubuserPermissions(ctx, serverID, user.ID) {
			if p == want {
				allowed = true
				break
			}
		}
	}
	if !allowed {
		return connect.NewError(connect.CodePermissionDenied,
			fmt.Errorf("insufficient permissions for %s/%s on this server", rbac.ResourceTasks, action))
	}
	return nil
}

// dbTaskTypeToProto converts database task type to proto
func dbTaskTypeToProto(t storage.TaskType) v1.TaskType {
	switch t {
	case storage.TaskTypeCommand:
		return v1.TaskType_TASK_TYPE_COMMAND
	case storage.TaskTypeBackup:
		return v1.TaskType_TASK_TYPE_BACKUP
	case storage.TaskTypeRestart:
		return v1.TaskType_TASK_TYPE_RESTART
	case storage.TaskTypeStart:
		return v1.TaskType_TASK_TYPE_START
	case storage.TaskTypeStop:
		return v1.TaskType_TASK_TYPE_STOP
	case storage.TaskTypeScript:
		return v1.TaskType_TASK_TYPE_SCRIPT
	case storage.TaskTypeWebhook:
		return v1.TaskType_TASK_TYPE_WEBHOOK
	case storage.TaskTypeModpackUpdate:
		return v1.TaskType_TASK_TYPE_MODPACK_UPDATE
	case storage.TaskTypeModUpdate:
		return v1.TaskType_TASK_TYPE_MOD_UPDATE
	case storage.TaskTypeChunkyPregen:
		return v1.TaskType_TASK_TYPE_CHUNKY_PREGEN
	default:
		return v1.TaskType_TASK_TYPE_UNSPECIFIED
	}
}

// protoTaskTypeToDB converts proto task type to database
func protoTaskTypeToDB(t v1.TaskType) storage.TaskType {
	switch t {
	case v1.TaskType_TASK_TYPE_COMMAND:
		return storage.TaskTypeCommand
	case v1.TaskType_TASK_TYPE_BACKUP:
		return storage.TaskTypeBackup
	case v1.TaskType_TASK_TYPE_RESTART:
		return storage.TaskTypeRestart
	case v1.TaskType_TASK_TYPE_START:
		return storage.TaskTypeStart
	case v1.TaskType_TASK_TYPE_STOP:
		return storage.TaskTypeStop
	case v1.TaskType_TASK_TYPE_SCRIPT:
		return storage.TaskTypeScript
	case v1.TaskType_TASK_TYPE_WEBHOOK:
		return storage.TaskTypeWebhook
	case v1.TaskType_TASK_TYPE_MODPACK_UPDATE:
		return storage.TaskTypeModpackUpdate
	case v1.TaskType_TASK_TYPE_MOD_UPDATE:
		return storage.TaskTypeModUpdate
	case v1.TaskType_TASK_TYPE_CHUNKY_PREGEN:
		return storage.TaskTypeChunkyPregen
	default:
		return storage.TaskTypeCommand
	}
}

// dbTaskStatusToProto converts database task status to proto
func dbTaskStatusToProto(s storage.TaskStatus) v1.TaskStatus {
	switch s {
	case storage.TaskStatusEnabled:
		return v1.TaskStatus_TASK_STATUS_ENABLED
	case storage.TaskStatusDisabled:
		return v1.TaskStatus_TASK_STATUS_DISABLED
	case storage.TaskStatusPaused:
		return v1.TaskStatus_TASK_STATUS_PAUSED
	default:
		return v1.TaskStatus_TASK_STATUS_UNSPECIFIED
	}
}

// protoTaskStatusToDB converts proto task status to database
func protoTaskStatusToDB(s v1.TaskStatus) storage.TaskStatus {
	switch s {
	case v1.TaskStatus_TASK_STATUS_ENABLED:
		return storage.TaskStatusEnabled
	case v1.TaskStatus_TASK_STATUS_DISABLED:
		return storage.TaskStatusDisabled
	case v1.TaskStatus_TASK_STATUS_PAUSED:
		return storage.TaskStatusPaused
	default:
		return storage.TaskStatusEnabled
	}
}

// dbScheduleTypeToProto converts database schedule type to proto
func dbScheduleTypeToProto(s storage.ScheduleType) v1.ScheduleType {
	switch s {
	case storage.ScheduleTypeCron:
		return v1.ScheduleType_SCHEDULE_TYPE_CRON
	case storage.ScheduleTypeInterval:
		return v1.ScheduleType_SCHEDULE_TYPE_INTERVAL
	case storage.ScheduleTypeOnce:
		return v1.ScheduleType_SCHEDULE_TYPE_ONCE
	case storage.ScheduleTypeEvent:
		return v1.ScheduleType_SCHEDULE_TYPE_EVENT
	default:
		return v1.ScheduleType_SCHEDULE_TYPE_UNSPECIFIED
	}
}

// protoScheduleTypeToDB converts proto schedule type to database
func protoScheduleTypeToDB(s v1.ScheduleType) storage.ScheduleType {
	switch s {
	case v1.ScheduleType_SCHEDULE_TYPE_CRON:
		return storage.ScheduleTypeCron
	case v1.ScheduleType_SCHEDULE_TYPE_INTERVAL:
		return storage.ScheduleTypeInterval
	case v1.ScheduleType_SCHEDULE_TYPE_ONCE:
		return storage.ScheduleTypeOnce
	case v1.ScheduleType_SCHEDULE_TYPE_EVENT:
		return storage.ScheduleTypeEvent
	default:
		return storage.ScheduleTypeCron
	}
}

// dbExecutionStatusToProto converts database execution status to proto
func dbExecutionStatusToProto(s storage.ExecutionStatus) v1.ExecutionStatus {
	switch s {
	case storage.ExecutionStatusPending:
		return v1.ExecutionStatus_EXECUTION_STATUS_PENDING
	case storage.ExecutionStatusRunning:
		return v1.ExecutionStatus_EXECUTION_STATUS_RUNNING
	case storage.ExecutionStatusCompleted:
		return v1.ExecutionStatus_EXECUTION_STATUS_COMPLETED
	case storage.ExecutionStatusFailed:
		return v1.ExecutionStatus_EXECUTION_STATUS_FAILED
	case storage.ExecutionStatusSkipped:
		return v1.ExecutionStatus_EXECUTION_STATUS_SKIPPED
	case storage.ExecutionStatusCancelled:
		return v1.ExecutionStatus_EXECUTION_STATUS_CANCELLED
	case storage.ExecutionStatusTimeout:
		return v1.ExecutionStatus_EXECUTION_STATUS_TIMEOUT
	default:
		return v1.ExecutionStatus_EXECUTION_STATUS_UNSPECIFIED
	}
}

// dbTaskToProto converts a database task to proto
func dbTaskToProto(task *storage.ScheduledTask) *v1.ScheduledTask {
	if task == nil {
		return nil
	}

	protoTask := &v1.ScheduledTask{
		Id:                task.ID,
		ServerId:          task.ServerID,
		Name:              task.Name,
		Description:       task.Description,
		TaskType:          dbTaskTypeToProto(task.TaskType),
		Status:            dbTaskStatusToProto(task.Status),
		Schedule:          dbScheduleTypeToProto(task.Schedule),
		CronExpr:          task.CronExpr,
		IntervalSecs:      int32(task.IntervalSecs),
		Timezone:          task.Timezone,
		Config:            task.Config,
		Timeout:           int32(task.Timeout),
		RetryCount:        int32(task.RetryCount),
		RetryDelay:        int32(task.RetryDelay),
		RequireOnline:     task.RequireOnline,
		FailureNotify:     task.FailureNotify,
		EventTriggers:     task.EventTriggers,
		ParentTaskId:      task.ParentTaskID,
		StepOrder:         int32(task.StepOrder),
		TimeOffsetSecs:    int32(task.TimeOffsetSecs),
		ContinueOnFailure: task.ContinueOnFailure,
		CreatedAt:         timestamppb.New(task.CreatedAt),
		UpdatedAt:         timestamppb.New(task.UpdatedAt),
	}

	if task.RunAt != nil {
		protoTask.RunAt = timestamppb.New(*task.RunAt)
	}
	if task.NextRun != nil {
		protoTask.NextRun = timestamppb.New(*task.NextRun)
	}
	if task.LastRun != nil {
		protoTask.LastRun = timestamppb.New(*task.LastRun)
	}

	return protoTask
}

// dbExecutionToProto converts a database execution to proto
func dbExecutionToProto(exec *storage.TaskExecution) *v1.TaskExecution {
	if exec == nil {
		return nil
	}

	protoExec := &v1.TaskExecution{
		Id:        exec.ID,
		TaskId:    exec.TaskID,
		ServerId:  exec.ServerID,
		Status:    dbExecutionStatusToProto(exec.Status),
		StartedAt: timestamppb.New(exec.StartedAt),
		Duration:  exec.Duration,
		Output:    exec.Output,
		Error:     exec.Error,
		RetryNum:  int32(exec.RetryNum),
		Trigger:   exec.Trigger,
	}

	if exec.EndedAt != nil {
		protoExec.EndedAt = timestamppb.New(*exec.EndedAt)
	}

	return protoExec
}

// ListTasks lists all tasks for a server
func (s *TaskService) ListTasks(ctx context.Context, req *connect.Request[v1.ListTasksRequest]) (*connect.Response[v1.ListTasksResponse], error) {
	tasks, err := s.store.ListScheduledTasks(ctx, req.Msg.ServerId)
	if err != nil {
		s.log.Error("Failed to list tasks: %v", err)
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to list tasks"))
	}

	protoTasks := make([]*v1.ScheduledTask, len(tasks))
	for i, task := range tasks {
		protoTasks[i] = dbTaskToProto(task)
	}

	return connect.NewResponse(&v1.ListTasksResponse{
		Tasks: protoTasks,
	}), nil
}

// GetTask gets a specific task
func (s *TaskService) GetTask(ctx context.Context, req *connect.Request[v1.GetTaskRequest]) (*connect.Response[v1.GetTaskResponse], error) {
	task, err := s.store.GetScheduledTask(ctx, req.Msg.Id)
	if err != nil {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("task not found"))
	}

	return connect.NewResponse(&v1.GetTaskResponse{
		Task: dbTaskToProto(task),
	}), nil
}

// CreateTask creates a new scheduled task
func (s *TaskService) CreateTask(ctx context.Context, req *connect.Request[v1.CreateTaskRequest]) (*connect.Response[v1.CreateTaskResponse], error) {
	msg := req.Msg

	// Validate server exists
	_, err := s.store.GetServer(ctx, msg.ServerId)
	if err != nil {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("server not found"))
	}

	// Validate required fields
	if msg.Name == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("name is required"))
	}

	// Validate schedule type and cron expression (SCH-7)
	scheduleType := protoScheduleTypeToDB(msg.Schedule)
	switch scheduleType {
	case storage.ScheduleTypeCron:
		if msg.CronExpr == "" {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("cron_expr is required for cron-scheduled tasks"))
		}
		if err := s.scheduler.ValidateCronExpr(msg.CronExpr); err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid cron expression: %v", err))
		}
	case storage.ScheduleTypeInterval:
		if msg.IntervalSecs <= 0 {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("interval_secs must be greater than 0"))
		}
	case storage.ScheduleTypeOnce:
		if msg.RunAt == nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("run_at is required for once-scheduled tasks"))
		}
	}

	// Validate event-triggered tasks
	taskType := protoTaskTypeToDB(msg.TaskType)
	eventTriggers := msg.EventTriggers
	if scheduleType == storage.ScheduleTypeEvent && len(eventTriggers) == 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("at least one event_trigger is required for event-scheduled tasks"))
	}

	// Validate webhook task config
	if taskType == storage.TaskTypeWebhook {
		if err := validateWebhookConfig(msg.Config); err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
	}

	// Validate modpack-update task config. A modpack task's git branch and URL
	// reach `exec.CommandContext("git", ...)`; a branch beginning with "-" is
	// parsed by git as an option and the ext::/file:// transports reach a
	// shell and the local filesystem. Reject at create time so the user gets
	// an InvalidArgument instead of a hostile task sitting in the database.
	if taskType == storage.TaskTypeModpackUpdate {
		if err := scheduler.ValidateModpackUpdateConfigJSON(msg.Config); err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
	}
	status := storage.TaskStatusEnabled
	if taskType == storage.TaskTypeModUpdate {
		policy, err := scheduler.ParseModUpdateConfigJSON(msg.Config)
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
		if !policy.Enabled {
			status = storage.TaskStatusDisabled
		}
	}

	// Create task
	task := &storage.ScheduledTask{
		ID:                uuid.New().String(),
		ServerID:          msg.ServerId,
		Name:              msg.Name,
		Description:       msg.Description,
		TaskType:          taskType,
		Status:            status,
		Schedule:          scheduleType,
		CronExpr:          msg.CronExpr,
		IntervalSecs:      int(msg.IntervalSecs),
		Timezone:          msg.Timezone,
		Config:            msg.Config,
		Timeout:           int(msg.Timeout),
		RetryCount:        int(msg.RetryCount),
		RetryDelay:        int(msg.RetryDelay),
		RequireOnline:     msg.RequireOnline || msg.TaskType == v1.TaskType_TASK_TYPE_COMMAND,
		EventTriggers:     eventTriggers,
		ParentTaskID:      msg.ParentTaskId,
		StepOrder:         int(msg.StepOrder),
		TimeOffsetSecs:    int(msg.TimeOffsetSecs),
		ContinueOnFailure: msg.ContinueOnFailure,
	}

	// Set defaults
	if task.Timezone == "" {
		task.Timezone = "UTC"
	}
	if task.Timeout == 0 {
		task.Timeout = 300 // 5 minutes default
	}

	// Set run_at for once schedule
	if msg.RunAt != nil {
		runAt := msg.RunAt.AsTime()
		task.RunAt = &runAt
	}

	// Validate chain wiring
	if err := validateTaskChain(s.store, ctx, task); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}

	// Calculate next run
	nextRun, err := s.scheduler.CalculateNextRun(task)
	if err != nil && task.Schedule != storage.ScheduleTypeEvent {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid schedule configuration: %w", err))
	}
	if task.Status == storage.TaskStatusEnabled {
		task.NextRun = nextRun
	}

	// Save to database
	if err := s.store.CreateScheduledTask(ctx, task); err != nil {
		s.log.Error("Failed to create task: %v", err)
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to create task"))
	}

	s.log.Info("Created scheduled task: %s (schedule: %s)", task.Name, task.Schedule)

	writeAudit(ctx, s.store, s.log, auditFields{
		Event:      activity.EventTaskCreate,
		SubjectTyp: "task",
		SubjectID:  task.ID,
		ServerID:   task.ServerID,
	}, map[string]any{"name": task.Name})

	return connect.NewResponse(&v1.CreateTaskResponse{
		Task: dbTaskToProto(task),
	}), nil
}

// UpdateTask updates an existing task
func (s *TaskService) UpdateTask(ctx context.Context, req *connect.Request[v1.UpdateTaskRequest]) (*connect.Response[v1.UpdateTaskResponse], error) {
	msg := req.Msg

	task, err := s.store.GetScheduledTask(ctx, msg.Id)
	if err != nil {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("task not found"))
	}

	if err := s.authorizeTaskServer(ctx, task.ServerID, rbac.ActionUpdate); err != nil {
		return nil, err
	}
	previous := *task

	// Update fields if provided
	if msg.Name != nil {
		task.Name = *msg.Name
	}
	if msg.Description != nil {
		task.Description = *msg.Description
	}
	if msg.TaskType != nil {
		task.TaskType = protoTaskTypeToDB(*msg.TaskType)
	}
	if msg.Schedule != nil {
		task.Schedule = protoScheduleTypeToDB(*msg.Schedule)
	}
	if msg.CronExpr != nil {
		task.CronExpr = *msg.CronExpr
	}
	if msg.IntervalSecs != nil {
		task.IntervalSecs = int(*msg.IntervalSecs)
	}

	// Validate schedule-specific rules (SCH-7)
	switch task.Schedule {
	case storage.ScheduleTypeCron:
		if task.CronExpr == "" {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("cron_expr is required for cron-scheduled tasks"))
		}
		if err := s.scheduler.ValidateCronExpr(task.CronExpr); err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid cron expression: %v", err))
		}
	case storage.ScheduleTypeInterval:
		if task.IntervalSecs <= 0 {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("interval_secs must be greater than 0"))
		}
	}

	if msg.RunAt != nil {
		runAt := msg.RunAt.AsTime()
		task.RunAt = &runAt
	}
	if msg.Timezone != nil {
		task.Timezone = *msg.Timezone
	}
	if msg.Config != nil {
		task.Config = *msg.Config
	}
	if msg.Timeout != nil {
		task.Timeout = int(*msg.Timeout)
	}
	if msg.RetryCount != nil {
		task.RetryCount = int(*msg.RetryCount)
	}
	if msg.RetryDelay != nil {
		task.RetryDelay = int(*msg.RetryDelay)
	}
	if msg.RequireOnline != nil {
		task.RequireOnline = *msg.RequireOnline
	}
	if msg.ClearEventTriggers {
		task.EventTriggers = nil
	}
	if len(msg.EventTriggers) > 0 {
		task.EventTriggers = msg.EventTriggers
	}
	if msg.ClearParentTaskId {
		task.ParentTaskID = nil
	}
	if msg.ParentTaskId != nil {
		task.ParentTaskID = msg.ParentTaskId
	}
	if msg.StepOrder != nil {
		task.StepOrder = int(*msg.StepOrder)
	}
	if msg.TimeOffsetSecs != nil {
		task.TimeOffsetSecs = int(*msg.TimeOffsetSecs)
	}
	if msg.ContinueOnFailure != nil {
		task.ContinueOnFailure = *msg.ContinueOnFailure
	}
	if err := validateTaskChain(s.store, ctx, task); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}

	// Validate event-triggered tasks
	if task.Schedule == storage.ScheduleTypeEvent && len(task.EventTriggers) == 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("at least one event_trigger is required for event-scheduled tasks"))
	}

	// Validate webhook task config
	if task.TaskType == storage.TaskTypeWebhook {
		if err := validateWebhookConfig(task.Config); err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
	}

	// Validate modpack-update task config on update too; see CreateTask.
	if task.TaskType == storage.TaskTypeModpackUpdate {
		if err := scheduler.ValidateModpackUpdateConfigJSON(task.Config); err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
	}
	if task.TaskType == storage.TaskTypeModUpdate {
		if err := scheduler.ValidateModUpdateConfigJSON(task.Config); err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
	}

	policy := previous.TaskType == storage.TaskTypeModUpdate || task.TaskType == storage.TaskTypeModUpdate
	scheduleChanged := !sameTaskTiming(&previous, task)
	if !policy || scheduleChanged {
		nextRun, err := s.scheduler.CalculateNextRun(task)
		if err != nil && task.Schedule != storage.ScheduleTypeEvent {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid schedule configuration: %w", err))
		}
		task.NextRun = nextRun
		if policy && task.Status != storage.TaskStatusEnabled {
			task.NextRun = nil
		}
	}

	if policy {
		saved, err := s.store.UpdateModUpdatePolicy(ctx, &previous, task, scheduleChanged)
		if err != nil {
			s.log.Error("Failed to update mod policy: %v", err)
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to update task"))
		}
		if !saved {
			return nil, connect.NewError(connect.CodeAborted, fmt.Errorf("the task changed while saving its policy; reload and try again"))
		}
		task, err = s.store.GetScheduledTask(ctx, msg.Id)
		if err != nil {
			return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("task not found"))
		}
	} else if err := s.store.UpdateScheduledTask(ctx, task); err != nil {
		s.log.Error("Failed to update task: %v", err)
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to update task"))
	}

	s.log.Info("Updated scheduled task: %s", task.Name)

	writeAudit(ctx, s.store, s.log, auditFields{
		Event:      activity.EventTaskUpdate,
		SubjectTyp: "task",
		SubjectID:  task.ID,
		ServerID:   task.ServerID,
	}, map[string]any{"name": task.Name})

	return connect.NewResponse(&v1.UpdateTaskResponse{
		Task: dbTaskToProto(task),
	}), nil
}

func sameTaskTiming(a, b *storage.ScheduledTask) bool {
	if a.Schedule != b.Schedule {
		return false
	}
	switch a.Schedule {
	case storage.ScheduleTypeCron:
		return a.CronExpr == b.CronExpr && a.Timezone == b.Timezone
	case storage.ScheduleTypeInterval:
		return a.IntervalSecs == b.IntervalSecs
	case storage.ScheduleTypeOnce:
		if a.RunAt == nil || b.RunAt == nil {
			return a.RunAt == b.RunAt
		}
		return a.RunAt.Equal(*b.RunAt)
	default:
		return true
	}
}

// DeleteTask deletes a task
func (s *TaskService) DeleteTask(ctx context.Context, req *connect.Request[v1.DeleteTaskRequest]) (*connect.Response[v1.DeleteTaskResponse], error) {
	task, err := s.store.GetScheduledTask(ctx, req.Msg.Id)
	if err != nil {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("task not found"))
	}

	if err := s.authorizeTaskServer(ctx, task.ServerID, rbac.ActionDelete); err != nil {
		return nil, err
	}

	if err := s.store.DeleteScheduledTask(ctx, req.Msg.Id); err != nil {
		s.log.Error("Failed to delete task: %v", err)
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to delete task"))
	}

	s.log.Info("Deleted scheduled task: %s", task.Name)

	writeAudit(ctx, s.store, s.log, auditFields{
		Event:      activity.EventTaskDelete,
		SubjectTyp: "task",
		SubjectID:  task.ID,
		ServerID:   task.ServerID,
	}, map[string]any{"name": task.Name})

	return connect.NewResponse(&v1.DeleteTaskResponse{}), nil
}

// ToggleTask toggles task enabled/disabled status
func (s *TaskService) ToggleTask(ctx context.Context, req *connect.Request[v1.ToggleTaskRequest]) (*connect.Response[v1.ToggleTaskResponse], error) {
	task, err := s.store.GetScheduledTask(ctx, req.Msg.Id)
	if err != nil {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("task not found"))
	}

	if err := s.authorizeTaskServer(ctx, task.ServerID, rbac.ActionUpdate); err != nil {
		return nil, err
	}

	previous := *task
	task.Status = protoTaskStatusToDB(req.Msg.Status)

	// Recalculate next run if enabling
	if task.Status == storage.TaskStatusEnabled {
		nextRun, err := s.scheduler.CalculateNextRun(task)
		if err != nil {
			if task.TaskType == storage.TaskTypeModUpdate {
				return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid schedule configuration: %w", err))
			}
		} else {
			task.NextRun = nextRun
		}
	} else if task.TaskType == storage.TaskTypeModUpdate {
		task.NextRun = nil
	}

	if task.TaskType == storage.TaskTypeModUpdate {
		saved, err := s.store.ToggleModUpdateSchedule(ctx, &previous, task)
		if err != nil {
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to toggle task"))
		}
		if !saved {
			return nil, connect.NewError(connect.CodeAborted, fmt.Errorf("the task schedule changed while toggling; reload and try again"))
		}
		task, err = s.store.GetScheduledTask(ctx, task.ID)
		if err != nil {
			return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("task not found"))
		}
	} else if err := s.store.UpdateScheduledTask(ctx, task); err != nil {
		s.log.Error("Failed to toggle task: %v", err)
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to toggle task"))
	}

	s.log.Info("Toggled task %s to status %s", task.Name, task.Status)

	writeAudit(ctx, s.store, s.log, auditFields{
		Event:      activity.EventTaskToggle,
		SubjectTyp: "task",
		SubjectID:  task.ID,
		ServerID:   task.ServerID,
	}, map[string]any{"name": task.Name, "status": string(task.Status)})

	return connect.NewResponse(&v1.ToggleTaskResponse{
		Task: dbTaskToProto(task),
	}), nil
}

// TriggerTask manually triggers a task execution
func (s *TaskService) TriggerTask(ctx context.Context, req *connect.Request[v1.TriggerTaskRequest]) (*connect.Response[v1.TriggerTaskResponse], error) {
	task, err := s.store.GetScheduledTask(ctx, req.Msg.Id)
	if err != nil {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("scheduled task not found"))
	}

	if err := s.authorizeTaskServer(ctx, task.ServerID, rbac.ActionUpdate); err != nil {
		return nil, err
	}

	execution, err := s.scheduler.TriggerTask(ctx, req.Msg.Id)
	if err != nil {
		if errors.Is(err, scheduler.ErrTaskAlreadyRunning) {
			return nil, connect.NewError(connect.CodeAlreadyExists, fmt.Errorf("task is already running"))
		}
		if errors.Is(err, storage.ErrScheduledTaskNotFound) {
			return nil, connect.NewError(connect.CodeNotFound, errors.New("scheduled task not found"))
		}
		if errors.Is(err, operation.ErrDataBeingReplaced) {
			return nil, connect.NewError(connect.CodeAborted, err)
		}
		s.log.Error("Failed to trigger task: %v", err)
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to trigger task: %v", err))
	}

	writeAudit(ctx, s.store, s.log, auditFields{
		Event:      activity.EventTaskTrigger,
		SubjectTyp: "task",
		SubjectID:  task.ID,
		ServerID:   task.ServerID,
	}, map[string]any{"execution_id": execution.ID, "trigger": "manual"})

	return connect.NewResponse(&v1.TriggerTaskResponse{
		Execution: dbExecutionToProto(execution),
	}), nil
}

// ListTaskExecutions gets execution history for a task
func (s *TaskService) ListTaskExecutions(ctx context.Context, req *connect.Request[v1.ListTaskExecutionsRequest]) (*connect.Response[v1.ListTaskExecutionsResponse], error) {
	limit := clampLimit(int(req.Msg.Limit))

	executions, err := s.store.ListTaskExecutions(ctx, req.Msg.TaskId, limit)
	if err != nil {
		s.log.Error("Failed to list task executions: %v", err)
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to list executions"))
	}

	protoExecs := make([]*v1.TaskExecution, len(executions))
	for i, exec := range executions {
		protoExecs[i] = dbExecutionToProto(exec)
	}

	return connect.NewResponse(&v1.ListTaskExecutionsResponse{
		Executions: protoExecs,
	}), nil
}

// ListServerExecutions gets execution history for a server
func (s *TaskService) ListServerExecutions(ctx context.Context, req *connect.Request[v1.ListServerExecutionsRequest]) (*connect.Response[v1.ListServerExecutionsResponse], error) {
	limit := clampLimit(int(req.Msg.Limit))

	executions, err := s.store.ListServerTaskExecutions(ctx, req.Msg.ServerId, limit)
	if err != nil {
		s.log.Error("Failed to list server executions: %v", err)
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to list executions"))
	}

	protoExecs := make([]*v1.TaskExecution, len(executions))
	for i, exec := range executions {
		protoExecs[i] = dbExecutionToProto(exec)
	}

	return connect.NewResponse(&v1.ListServerExecutionsResponse{
		Executions: protoExecs,
	}), nil
}

// GetTaskExecution gets a specific execution
func (s *TaskService) GetTaskExecution(ctx context.Context, req *connect.Request[v1.GetTaskExecutionRequest]) (*connect.Response[v1.GetTaskExecutionResponse], error) {
	execution, err := s.store.GetTaskExecution(ctx, req.Msg.Id)
	if err != nil {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("execution not found"))
	}

	return connect.NewResponse(&v1.GetTaskExecutionResponse{
		Execution: dbExecutionToProto(execution),
	}), nil
}

// CancelExecution cancels a running execution
func (s *TaskService) CancelExecution(ctx context.Context, req *connect.Request[v1.CancelExecutionRequest]) (*connect.Response[v1.CancelExecutionResponse], error) {
	// Resolve the owning server before cancelling so a caller cannot cancel an
	// execution belonging to another server.
	execution, err := s.store.GetTaskExecution(ctx, req.Msg.Id)
	if err != nil {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("execution not found"))
	}

	if err := s.authorizeTaskServer(ctx, execution.ServerID, rbac.ActionUpdate); err != nil {
		return nil, err
	}

	if err := s.scheduler.CancelExecution(req.Msg.Id); err != nil {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("execution not found or already finished"))
	}

	// Wait briefly for cancellation to be recorded
	execution, err = s.store.GetTaskExecution(ctx, req.Msg.Id)
	if err != nil {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("execution not found"))
	}

	writeAudit(ctx, s.store, s.log, auditFields{
		Event:      activity.EventTaskCancel,
		SubjectTyp: "task_execution",
		SubjectID:  execution.ID,
		ServerID:   execution.ServerID,
	}, map[string]any{"task_id": execution.TaskID})

	return connect.NewResponse(&v1.CancelExecutionResponse{
		Execution: dbExecutionToProto(execution),
	}), nil
}

// validateWebhookConfig parses a webhook task config JSON and validates required fields.
// validateTaskChain checks chain wiring: parent exists, same server, no self-parent (MINE-142).
func validateTaskChain(store *storage.Store, ctx context.Context, task *storage.ScheduledTask) error {
	if task.ParentTaskID == nil || *task.ParentTaskID == "" {
		return nil
	}
	if *task.ParentTaskID == task.ID {
		return fmt.Errorf("task cannot be its own parent")
	}
	parent, err := store.GetScheduledTask(ctx, *task.ParentTaskID)
	if err != nil {
		return fmt.Errorf("parent task not found: %w", err)
	}
	if parent.ServerID != task.ServerID {
		return fmt.Errorf("parent task belongs to a different server")
	}
	return nil
}

func validateWebhookConfig(cfg string) error {
	if cfg == "" {
		return fmt.Errorf("webhook config is required")
	}
	var wcfg webhook.Config
	if err := json.Unmarshal([]byte(cfg), &wcfg); err != nil {
		return fmt.Errorf("invalid webhook config JSON: %v", err)
	}
	if wcfg.URL == "" {
		return fmt.Errorf("webhook URL is required")
	}
	// Reject loopback / link-local / metadata targets at configuration time so
	// the operator gets a clear error instead of a silent delivery failure.
	if _, err := utils.ValidateURLStatic(wcfg.URL, true); err != nil {
		return fmt.Errorf("invalid webhook URL: %w", err)
	}
	if wcfg.PayloadTemplate != "" {
		if err := webhook.ValidateTemplate(wcfg.PayloadTemplate); err != nil {
			return fmt.Errorf("invalid payload template: %v", err)
		}
	}
	// Reject an out-of-range max_retries at configuration time. The backoff
	// delay is exponential in the attempt number, so a very large value is
	// never useful and can overflow the shift to a negative duration, which
	// turns the backoff into an immediate retry loop.
	if wcfg.MaxRetries < 0 || wcfg.MaxRetries > webhook.MaxRetryAttempts {
		return fmt.Errorf("max_retries must be between 0 and %d, got %d", webhook.MaxRetryAttempts, wcfg.MaxRetries)
	}
	if wcfg.RetryDelayMs < 0 {
		return fmt.Errorf("retry_delay_ms must not be negative, got %d", wcfg.RetryDelayMs)
	}
	return nil
}

// GetSchedulerStatus gets the scheduler status
func (s *TaskService) GetSchedulerStatus(ctx context.Context, req *connect.Request[v1.GetSchedulerStatusRequest]) (*connect.Response[v1.GetSchedulerStatusResponse], error) {
	status := s.scheduler.GetStatus()

	response := &v1.GetSchedulerStatusResponse{
		Running:           status.Running,
		ActiveTasks:       int32(status.ActiveTasks),
		RunningExecutions: int32(status.RunningExecutions),
	}

	if !status.LastCheck.IsZero() {
		response.LastCheck = timestamppb.New(status.LastCheck)
	}
	if !status.NextCheck.IsZero() {
		response.NextCheck = timestamppb.New(status.NextCheck)
	}

	return connect.NewResponse(response), nil
}
