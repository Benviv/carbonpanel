// SPDX-License-Identifier: MPL-2.0
// The local socket adapter speaks the real generated WebSocket envelopes and
// never constructs a native socket.
import test from 'node:test';
import assert from 'node:assert/strict';
import { create, fromBinary, toBinary } from '@bufbuild/protobuf';
import {
	AuthMessageSchema,
	CommandMessageSchema,
	SubscribeMessageSchema,
	WSMessageType,
	WebSocketClientMessageSchema,
	WebSocketServerMessageSchema,
	type WebSocketClientMessage,
	type WebSocketServerMessage
} from '$lib/proto/carbonpanel/v1/websocket_pb';
import { PublicDemoRuntime } from './runtime';
import { LocalDemoSocket } from './socket';

function send(socket: LocalDemoSocket, message: WebSocketClientMessage): void {
	socket.send(toBinary(WebSocketClientMessageSchema, message));
}

async function messages(
	socket: LocalDemoSocket,
	action: () => void
): Promise<WebSocketServerMessage[]> {
	const received: WebSocketServerMessage[] = [];
	socket.onmessage = (event) => {
		const data = (event as MessageEvent).data as ArrayBuffer;
		received.push(fromBinary(WebSocketServerMessageSchema, new Uint8Array(data)));
	};
	action();
	await Promise.resolve();
	return received;
}

test('auth, subscription snapshot, command refusal and pong stay local', async () => {
	const runtime = new PublicDemoRuntime();
	const socket = new LocalDemoSocket('/ws', runtime);
	await new Promise<void>((resolve) => {
		socket.onopen = () => resolve();
	});

	const auth = await messages(socket, () =>
		send(
			socket,
			create(WebSocketClientMessageSchema, {
				type: WSMessageType.WS_MESSAGE_TYPE_AUTH,
				payload: { case: 'auth', value: create(AuthMessageSchema, { token: 'demo' }) }
			})
		)
	);
	assert.equal(auth[0]?.type, WSMessageType.WS_MESSAGE_TYPE_AUTH_OK);
	assert.equal(auth[0]?.payload.case, 'authOk');

	const subscribed = await messages(socket, () =>
		send(
			socket,
			create(WebSocketClientMessageSchema, {
				type: WSMessageType.WS_MESSAGE_TYPE_SUBSCRIBE,
				payload: {
					case: 'subscribe',
					value: create(SubscribeMessageSchema, { serverId: 'demo-server-vanilla', tail: 3 })
				}
			})
		)
	);
	assert.equal(subscribed[0]?.type, WSMessageType.WS_MESSAGE_TYPE_SUBSCRIBED);
	assert.equal(subscribed[1]?.type, WSMessageType.WS_MESSAGE_TYPE_LOGS);
	assert.equal(subscribed[1]?.payload.case, 'logs');
	assert.equal(
		subscribed[1]?.payload.case === 'logs' ? subscribed[1].payload.value.logs.length : 0,
		3
	);

	const refused = await messages(socket, () =>
		send(
			socket,
			create(WebSocketClientMessageSchema, {
				type: WSMessageType.WS_MESSAGE_TYPE_COMMAND,
				payload: {
					case: 'command',
					value: create(CommandMessageSchema, {
						serverId: 'demo-server-vanilla',
						command: 'op demo'
					})
				}
			})
		)
	);
	assert.equal(refused[0]?.type, WSMessageType.WS_MESSAGE_TYPE_COMMAND_RESULT);
	assert.equal(refused[0]?.payload.case, 'commandResult');
	assert.equal(
		refused[0]?.payload.case === 'commandResult' ? refused[0].payload.value.success : true,
		false
	);
	assert.match(
		refused[0]?.payload.case === 'commandResult' ? refused[0].payload.value.error : '',
		/Only "list" and "say/
	);

	const pong = await messages(socket, () =>
		send(
			socket,
			create(WebSocketClientMessageSchema, {
				type: WSMessageType.WS_MESSAGE_TYPE_PING,
				payload: { case: undefined, value: undefined }
			})
		)
	);
	assert.equal(pong[0]?.type, WSMessageType.WS_MESSAGE_TYPE_PONG);
	socket.close();
});
