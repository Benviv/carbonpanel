// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

// Local frame adapter for the existing WebSocket client dependency seam. It
// emits the generated server envelopes and never constructs a native socket.
import { create, fromBinary, toBinary } from '@bufbuild/protobuf';
import type { MessageInitShape } from '@bufbuild/protobuf';
import {
	AuthOkMessageSchema,
	CommandResultMessageSchema,
	ErrorMessageSchema,
	LogMessageSchema,
	LogsMessageSchema,
	SubscribedMessageSchema,
	UnsubscribedMessageSchema,
	WSMessageType,
	WebSocketClientMessageSchema,
	WebSocketServerMessageSchema
} from '$lib/proto/carbonpanel/v1/websocket_pb';
import { SendCommandRequestSchema } from '$lib/proto/carbonpanel/v1/server_pb';
import type { PublicDemoRuntime } from './runtime';
import { findDemoFleet } from './fleet/registry';

type Handler = ((event: Event) => void) | null;

export class LocalDemoSocket {
	readyState = 0;
	binaryType: BinaryType = 'arraybuffer';
	bufferedAmount = 0;
	extensions = '';
	protocol = '';
	url: string;

	onopen: Handler = null;
	onclose: Handler = null;
	onerror: Handler = null;
	onmessage: Handler = null;

	private closed = false;
	private authenticated = false;
	private readonly subscriptions = new Map<string, number>();
	private readonly subscriptionCleanups = new Map<string, () => void>();
	private readonly listeners = new Map<string, Set<EventListener>>();
	private readonly unregisterTeardown: () => void;

	constructor(
		url: string,
		private readonly runtime: PublicDemoRuntime
	) {
		this.url = url;
		this.unregisterTeardown = runtime.registerTeardown(() => this.forceClose());
		queueMicrotask(() => {
			if (this.closed) return;
			this.readyState = 1;
			this.emitEvent('open', new Event('open'));
		});
	}

	addEventListener(type: string, listener: EventListener): void {
		let set = this.listeners.get(type);
		if (!set) {
			set = new Set();
			this.listeners.set(type, set);
		}
		set.add(listener);
	}

	removeEventListener(type: string, listener: EventListener): void {
		this.listeners.get(type)?.delete(listener);
	}

	send(data: string | ArrayBufferLike | Blob | ArrayBufferView): void {
		if (this.readyState !== 1) return;
		if (typeof data === 'string') return;
		const bytes =
			data instanceof Uint8Array
				? data
				: ArrayBuffer.isView(data)
					? new Uint8Array(data.buffer as ArrayBuffer, data.byteOffset, data.byteLength)
					: new Uint8Array(data as ArrayBuffer);
		try {
			this.handle(fromBinary(WebSocketClientMessageSchema, bytes));
		} catch {
			this.emitServer({
				type: WSMessageType.WS_MESSAGE_TYPE_ERROR,
				payload: {
					case: 'error',
					value: create(ErrorMessageSchema, { error: 'Malformed demo socket frame.' })
				}
			});
		}
	}

	close(code = 1000, reason = ''): void {
		if (this.closed) return;
		this.closed = true;
		this.readyState = 3;
		for (const serverId of [...this.subscriptionCleanups.keys()]) {
			this.stopSubscription(serverId);
		}
		this.unregisterTeardown();
		queueMicrotask(() => this.emitEvent('close', new CloseEvent('close', { code, reason })));
	}

	private forceClose(): void {
		this.close(1000, 'Demo reset');
	}

	private stopSubscription(serverId: string): void {
		this.subscriptionCleanups.get(serverId)?.();
		this.subscriptionCleanups.delete(serverId);
		this.subscriptions.delete(serverId);
	}

	private handle(message: MessageInitShape<typeof WebSocketClientMessageSchema>): void {
		switch (message.type) {
			case WSMessageType.WS_MESSAGE_TYPE_AUTH: {
				this.authenticated = true;
				const session = this.runtime.currentModel.session;
				this.emitServer({
					type: WSMessageType.WS_MESSAGE_TYPE_AUTH_OK,
					payload: {
						case: 'authOk',
						value: create(AuthOkMessageSchema, {
							userId: session.user.id,
							username: session.user.username
						})
					}
				});
				return;
			}
			case WSMessageType.WS_MESSAGE_TYPE_SUBSCRIBE: {
				const payload = message.payload;
				if (!this.authenticated || !payload || payload.case !== 'subscribe') return;
				const { serverId = '', tail = 500 } = payload.value;
				const fleet = findDemoFleet(this.runtime);
				if (fleet) {
					if (!fleet.state.server(serverId)) {
						this.emitServer({
							type: WSMessageType.WS_MESSAGE_TYPE_ERROR,
							payload: {
								case: 'error',
								value: create(ErrorMessageSchema, { error: 'Unknown demo server.' })
							}
						});
						return;
					}
					this.stopSubscription(serverId);
					this.subscriptions.set(serverId, tail);
					this.emitServer({
						type: WSMessageType.WS_MESSAGE_TYPE_SUBSCRIBED,
						payload: {
							case: 'subscribed',
							value: create(SubscribedMessageSchema, { serverId })
						}
					});
					const cleanup = fleet.events.subscribeLogs(serverId, tail, (event) => {
						if (event.type === 'logs') {
							this.emitServer({
								type: WSMessageType.WS_MESSAGE_TYPE_LOGS,
								payload: {
									case: 'logs',
									value: create(LogsMessageSchema, { serverId, logs: event.logs })
								}
							});
						} else if (event.type === 'log') {
							this.emitServer({
								type: WSMessageType.WS_MESSAGE_TYPE_LOG,
								payload: {
									case: 'log',
									value: create(LogMessageSchema, { serverId, log: event.log })
								}
							});
						}
					});
					this.subscriptionCleanups.set(serverId, cleanup);
					return;
				}
				const server = this.runtime.currentModel.servers.find((entry) => entry.id === serverId);
				if (!server) {
					this.emitServer({
						type: WSMessageType.WS_MESSAGE_TYPE_ERROR,
						payload: {
							case: 'error',
							value: create(ErrorMessageSchema, { error: 'Unknown demo server.' })
						}
					});
					return;
				}
				this.subscriptions.set(serverId, tail);
				this.emitServer({
					type: WSMessageType.WS_MESSAGE_TYPE_SUBSCRIBED,
					payload: {
						case: 'subscribed',
						value: create(SubscribedMessageSchema, { serverId })
					}
				});
				const logs = this.runtime.currentModel.logs.get(serverId) ?? [];
				const snapshot = tail > 0 ? logs.slice(-tail) : logs;
				this.emitServer({
					type: WSMessageType.WS_MESSAGE_TYPE_LOGS,
					payload: {
						case: 'logs',
						value: create(LogsMessageSchema, { serverId, logs: [...snapshot] })
					}
				});
				return;
			}
			case WSMessageType.WS_MESSAGE_TYPE_UNSUBSCRIBE: {
				const payload = message.payload;
				if (!payload || payload.case !== 'unsubscribe') return;
				const { serverId = '' } = payload.value;
				this.stopSubscription(serverId);
				this.emitServer({
					type: WSMessageType.WS_MESSAGE_TYPE_UNSUBSCRIBED,
					payload: {
						case: 'unsubscribed',
						value: create(UnsubscribedMessageSchema, { serverId })
					}
				});
				return;
			}
			case WSMessageType.WS_MESSAGE_TYPE_COMMAND: {
				const payload = message.payload;
				if (!payload || payload.case !== 'command') return;
				const { serverId = '', command = '' } = payload.value;
				const fleet = findDemoFleet(this.runtime);
				if (fleet) {
					if (!fleet.state.server(serverId)) {
						this.emitCommandResult(serverId, false, '', 'Unknown demo server.');
						return;
					}
					try {
						const result = fleet.serverService.sendCommand(
							create(SendCommandRequestSchema, {
								id: serverId,
								command: command.trim(),
								silent: payload.value.silent ?? false
							})
						);
						this.emitCommandResult(serverId, result.success, result.output, result.error);
					} catch (error) {
						this.emitCommandResult(
							serverId,
							false,
							'',
							error instanceof Error ? error.message : 'Command failed.'
						);
					}
					return;
				}
				const server = this.runtime.currentModel.servers.find((entry) => entry.id === serverId);
				if (!server) {
					this.emitCommandResult(serverId, false, '', 'Unknown demo server.');
					return;
				}
				const trimmed = command.trim();
				if (/^list$/i.test(trimmed)) {
					this.emitCommandResult(
						serverId,
						true,
						'There are 2 of a max of 20 players online: demo_ada, demo_bren'
					);
					return;
				}
				if (/^say\s+\S/i.test(trimmed)) {
					this.emitCommandResult(serverId, true, 'Message broadcast to the demo console.');
					return;
				}
				this.emitCommandResult(
					serverId,
					false,
					'',
					'Only "list" and "say <message>" are available in the public demo.'
				);
				return;
			}
			case WSMessageType.WS_MESSAGE_TYPE_PING:
				this.emitServer({
					type: WSMessageType.WS_MESSAGE_TYPE_PONG,
					payload: { case: undefined, value: undefined }
				});
				return;
			default:
				this.emitServer({
					type: WSMessageType.WS_MESSAGE_TYPE_ERROR,
					payload: {
						case: 'error',
						value: create(ErrorMessageSchema, { error: 'Unsupported demo socket frame.' })
					}
				});
		}
	}

	private emitCommandResult(serverId: string, success: boolean, output: string, error = ''): void {
		this.emitServer({
			type: WSMessageType.WS_MESSAGE_TYPE_COMMAND_RESULT,
			payload: {
				case: 'commandResult',
				value: create(CommandResultMessageSchema, { serverId, success, output, error })
			}
		});
	}

	private emitServer(message: MessageInitShape<typeof WebSocketServerMessageSchema>): void {
		const encoded = toBinary(
			WebSocketServerMessageSchema,
			create(WebSocketServerMessageSchema, message)
		);
		const buffer = encoded.buffer.slice(
			encoded.byteOffset,
			encoded.byteOffset + encoded.byteLength
		) as ArrayBuffer;
		this.emitEvent('message', new MessageEvent('message', { data: buffer }));
	}

	private emitEvent(type: string, event: Event): void {
		const handler = this[`on${type}` as 'onopen' | 'onclose' | 'onerror' | 'onmessage'];
		handler?.call(this as unknown as WebSocket, event);
		for (const listener of this.listeners.get(type) ?? []) {
			listener.call(this as unknown as WebSocket, event);
		}
	}
}

export function createLocalDemoSocket(url: string, runtime: PublicDemoRuntime): WebSocket {
	return new LocalDemoSocket(url, runtime) as unknown as WebSocket;
}
