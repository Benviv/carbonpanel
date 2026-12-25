// SPDX-License-Identifier: MPL-2.0
// The app must never reach a backend/API prefix on the demo origin.
const output = document.querySelector('[data-gate-result]');
const response = await fetch('/api/v1/servers');
output.textContent = String(response.status);
