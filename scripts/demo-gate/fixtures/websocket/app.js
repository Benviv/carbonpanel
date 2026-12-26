// SPDX-License-Identifier: MPL-2.0
// Native sockets are outside the static demo boundary. The gate records the
// attempt even if the origin refuses the handshake.
const output = document.querySelector('[data-gate-result]');
const socket = new WebSocket(`ws://${location.host}/ws`);
socket.addEventListener('open', () => {
  output.textContent = 'opened';
});
socket.addEventListener('error', () => {
  output.textContent = 'attempted';
});
