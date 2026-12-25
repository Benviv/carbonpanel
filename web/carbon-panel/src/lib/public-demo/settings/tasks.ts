// SPDX-License-Identifier: MPL-2.0

import { Code, ConnectError } from '@connectrpc/connect';
import { create } from '@bufbuild/protobuf';
import { timestampFromMs } from '@bufbuild/protobuf/wkt';
import {
	type CancelExecutionRequest,
	CancelExecutionResponseSchema,
	type CreateTaskRequest,
	CreateTaskResponseSchema,
	type DeleteTaskRequest,
	DeleteTaskResponseSchema,
	ExecutionStatus,
	type GetSchedulerStatusRequest,
	GetSchedulerStatusResponseSchema,
	type GetTaskExecutionRequest,
	GetTaskExecutionResponseSchema,
	type GetTaskRequest,
	GetTaskResponseSchema,
	type ListServerExecutionsRequest,
	ListServerExecutionsResponseSchema,
	type ListTaskExecutionsRequest,
	ListTaskExecutionsResponseSchema,
	type ListTasksRequest,
	ListTasksResponseSchema,
	ScheduleType,
	ScheduledTaskSchema,
	TaskExecutionSchema,
	TaskStatus,
	type ToggleTaskRequest,
	ToggleTaskResponseSchema,
	type TriggerTaskRequest,
	TriggerTaskResponseSchema,
	type UpdateTaskRequest,
	UpdateTaskResponseSchema
} from '$lib/proto/carbonpanel/v1/task_pb';
import {
	ensureDemoServerSettings,
	type DemoSettingsSessionState,
	type DemoTaskRecord
} from './state';

function ensureServer(state: DemoSettingsSessionState, serverId: string) {
	if (!ensureDemoServerSettings(state, serverId)) {
		throw new ConnectError('server not found', Code.NotFound);
	}
}

/**
 * By-id reads (task, execution, scheduler) do not name a server, so they must
 * still re-check the fleet before resolving. Drop every settings/task/batch
 * record for a server deleted this session instead of letting a stale task or
 * next-run survive until reset.
 */
function pruneDeletedServers(state: DemoSettingsSessionState): void {
	if (!state.serverExists) return;
	for (const serverId of new Set([...state.serverConfigs.keys(), ...state.tasks.keys()])) {
		ensureDemoServerSettings(state, serverId);
	}
}

function tasksForServer(state: DemoSettingsSessionState, serverId: string): DemoTaskRecord[] {
	ensureServer(state, serverId);
	let records = state.tasks.get(serverId);
	if (!records) {
		records = [];
		state.tasks.set(serverId, records);
	}
	return records;
}

function findTask(state: DemoSettingsSessionState, id: string): DemoTaskRecord {
	pruneDeletedServers(state);
	for (const records of state.tasks.values()) {
		const found = records.find((record) => record.task.id === id);
		if (found) return found;
	}
	throw new ConnectError('task not found', Code.NotFound);
}

function nextTaskId(state: DemoSettingsSessionState, serverId: string): string {
	const id = `task-demo-${serverId}-${state.nextTaskSeq}`;
	state.nextTaskSeq += 1;
	return id;
}

function nextExecutionId(state: DemoSettingsSessionState, serverId: string): string {
	const id = `exec-demo-${serverId}-${state.nextExecutionSeq}`;
	state.nextExecutionSeq += 1;
	return id;
}

function deterministicNextRun(req: {
	schedule: ScheduleType;
	cronExpr: string;
	runAt?: { seconds: bigint } | undefined;
}) {
	if (req.schedule === ScheduleType.ONCE && req.runAt) return req.runAt;
	// Deterministic placeholder for demo - avoids current-time flakiness.
	return timestampFromMs(Date.UTC(2026, 11, 5, 3, 0, 0));
}

export function createDemoTaskHandlers(state: DemoSettingsSessionState) {
	return {
		async listTasks(req: ListTasksRequest) {
			const records = tasksForServer(state, req.serverId);
			return create(ListTasksResponseSchema, {
				tasks: records.map((record) => record.task)
			});
		},

		async getTask(req: GetTaskRequest) {
			const record = findTask(state, req.id);
			return create(GetTaskResponseSchema, { task: record.task });
		},

		async createTask(req: CreateTaskRequest) {
			const records = tasksForServer(state, req.serverId);
			if (req.name.trim() === '') {
				throw new ConnectError('task name is required', Code.InvalidArgument);
			}
			const now = timestampFromMs(Date.UTC(2026, 11, 4, 12, 0, 0));
			const task = create(ScheduledTaskSchema, {
				id: nextTaskId(state, req.serverId),
				serverId: req.serverId,
				name: req.name,
				description: req.description,
				taskType: req.taskType,
				status: TaskStatus.ENABLED,
				schedule: req.schedule,
				cronExpr: req.cronExpr,
				intervalSecs: req.intervalSecs,
				runAt: req.runAt,
				nextRun: deterministicNextRun(req),
				timezone: req.timezone || 'UTC',
				config: req.config,
				timeout: req.timeout,
				retryCount: req.retryCount,
				retryDelay: req.retryDelay,
				requireOnline: req.requireOnline,
				failureNotify: false,
				createdAt: now,
				updatedAt: now,
				eventTriggers: req.eventTriggers,
				parentTaskId: req.parentTaskId,
				stepOrder: req.stepOrder,
				timeOffsetSecs: req.timeOffsetSecs,
				continueOnFailure: req.continueOnFailure
			});
			records.push({ task, executions: [] });
			return create(CreateTaskResponseSchema, { task });
		},

		async updateTask(req: UpdateTaskRequest) {
			const record = findTask(state, req.id);
			const current = record.task;
			if (req.name !== undefined && req.name.trim() === '') {
				throw new ConnectError('task name is required', Code.InvalidArgument);
			}
			const next = create(ScheduledTaskSchema, {
				id: current.id,
				serverId: current.serverId,
				name: req.name ?? current.name,
				description: req.description ?? current.description,
				taskType: req.taskType ?? current.taskType,
				status: current.status,
				schedule: req.schedule ?? current.schedule,
				cronExpr: req.cronExpr ?? current.cronExpr,
				intervalSecs: req.intervalSecs ?? current.intervalSecs,
				runAt: req.runAt ?? current.runAt,
				nextRun: current.nextRun,
				lastRun: current.lastRun,
				timezone: req.timezone ?? current.timezone,
				config: req.config ?? current.config,
				timeout: req.timeout ?? current.timeout,
				retryCount: req.retryCount ?? current.retryCount,
				retryDelay: req.retryDelay ?? current.retryDelay,
				requireOnline: req.requireOnline ?? current.requireOnline,
				failureNotify: current.failureNotify,
				createdAt: current.createdAt,
				updatedAt: timestampFromMs(Date.UTC(2026, 11, 4, 12, 0, 0)),
				eventTriggers: req.clearEventTriggers
					? (req.eventTriggers ?? [])
					: req.eventTriggers.length > 0
						? req.eventTriggers
						: current.eventTriggers,
				parentTaskId: req.clearParentTaskId
					? undefined
					: (req.parentTaskId ?? current.parentTaskId),
				stepOrder: req.stepOrder ?? current.stepOrder,
				timeOffsetSecs: req.timeOffsetSecs ?? current.timeOffsetSecs,
				continueOnFailure: req.continueOnFailure ?? current.continueOnFailure
			});
			record.task = next;
			return create(UpdateTaskResponseSchema, { task: next });
		},

		async deleteTask(req: DeleteTaskRequest) {
			pruneDeletedServers(state);
			for (const [serverId, records] of state.tasks.entries()) {
				const index = records.findIndex((record) => record.task.id === req.id);
				if (index >= 0) {
					records.splice(index, 1);
					state.tasks.set(serverId, records);
					return create(DeleteTaskResponseSchema, {});
				}
			}
			throw new ConnectError('task not found', Code.NotFound);
		},

		async toggleTask(req: ToggleTaskRequest) {
			const record = findTask(state, req.id);
			if (req.status === TaskStatus.UNSPECIFIED) {
				throw new ConnectError('task status is required', Code.InvalidArgument);
			}
			record.task = create(ScheduledTaskSchema, {
				id: record.task.id,
				serverId: record.task.serverId,
				name: record.task.name,
				description: record.task.description,
				taskType: record.task.taskType,
				status: req.status,
				schedule: record.task.schedule,
				cronExpr: record.task.cronExpr,
				intervalSecs: record.task.intervalSecs,
				runAt: record.task.runAt,
				nextRun: record.task.nextRun,
				lastRun: record.task.lastRun,
				timezone: record.task.timezone,
				config: record.task.config,
				timeout: record.task.timeout,
				retryCount: record.task.retryCount,
				retryDelay: record.task.retryDelay,
				requireOnline: record.task.requireOnline,
				failureNotify: record.task.failureNotify,
				createdAt: record.task.createdAt,
				updatedAt: timestampFromMs(Date.UTC(2026, 11, 4, 12, 0, 0)),
				eventTriggers: record.task.eventTriggers,
				parentTaskId: record.task.parentTaskId,
				stepOrder: record.task.stepOrder,
				timeOffsetSecs: record.task.timeOffsetSecs,
				continueOnFailure: record.task.continueOnFailure
			});
			return create(ToggleTaskResponseSchema, { task: record.task });
		},

		async triggerTask(req: TriggerTaskRequest) {
			const record = findTask(state, req.id);
			const execution = create(TaskExecutionSchema, {
				id: nextExecutionId(state, record.task.serverId),
				taskId: record.task.id,
				serverId: record.task.serverId,
				status: ExecutionStatus.COMPLETED,
				startedAt: timestampFromMs(Date.UTC(2026, 11, 4, 12, 0, 0)),
				endedAt: timestampFromMs(Date.UTC(2026, 11, 4, 12, 0, 1)),
				duration: 1000n,
				output: 'Demo task executed.',
				error: '',
				retryNum: 0,
				trigger: 'manual'
			});
			record.executions.unshift(execution);
			return create(TriggerTaskResponseSchema, { execution });
		},

		async listTaskExecutions(req: ListTaskExecutionsRequest) {
			const record = findTask(state, req.taskId);
			const limit = req.limit > 0 ? req.limit : record.executions.length;
			return create(ListTaskExecutionsResponseSchema, {
				executions: record.executions.slice(0, limit)
			});
		},

		async listServerExecutions(req: ListServerExecutionsRequest) {
			const records = tasksForServer(state, req.serverId);
			const executions = records
				.flatMap((record) => record.executions)
				.sort((a, b) => Number((b.startedAt?.seconds ?? 0n) - (a.startedAt?.seconds ?? 0n)));
			const limit = req.limit > 0 ? req.limit : executions.length;
			return create(ListServerExecutionsResponseSchema, { executions: executions.slice(0, limit) });
		},

		async getTaskExecution(req: GetTaskExecutionRequest) {
			pruneDeletedServers(state);
			for (const records of state.tasks.values()) {
				for (const record of records) {
					const execution = record.executions.find((e) => e.id === req.id);
					if (execution) {
						return create(GetTaskExecutionResponseSchema, { execution });
					}
				}
			}
			throw new ConnectError('execution not found', Code.NotFound);
		},

		async cancelExecution(req: CancelExecutionRequest) {
			pruneDeletedServers(state);
			for (const records of state.tasks.values()) {
				for (const record of records) {
					const execution = record.executions.find((e) => e.id === req.id);
					if (execution) {
						const cancelled = create(TaskExecutionSchema, {
							id: execution.id,
							taskId: execution.taskId,
							serverId: execution.serverId,
							status: ExecutionStatus.CANCELLED,
							startedAt: execution.startedAt,
							endedAt: execution.endedAt,
							duration: execution.duration,
							output: execution.output,
							error: execution.error,
							retryNum: execution.retryNum,
							trigger: execution.trigger
						});
						record.executions = record.executions.map((e) => (e.id === req.id ? cancelled : e));
						return create(CancelExecutionResponseSchema, { execution: cancelled });
					}
				}
			}
			throw new ConnectError('execution not found', Code.NotFound);
		},

		async getSchedulerStatus(_req: GetSchedulerStatusRequest) {
			pruneDeletedServers(state);
			let activeTasks = 0;
			for (const records of state.tasks.values()) {
				activeTasks += records.filter((r) => r.task.status === TaskStatus.ENABLED).length;
			}
			return create(GetSchedulerStatusResponseSchema, {
				running: true,
				activeTasks,
				runningExecutions: 0,
				lastCheck: timestampFromMs(Date.UTC(2026, 11, 4, 12, 0, 0)),
				nextCheck: timestampFromMs(Date.UTC(2026, 11, 4, 12, 1, 0))
			});
		}
	};
}

export type DemoTaskHandlers = ReturnType<typeof createDemoTaskHandlers>;
