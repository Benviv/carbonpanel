// SPDX-License-Identifier: MPL-2.0
// A stand-in for the demo app shell: it writes only to its own context and
// reads one declared static JSON file. It never contacts a backend.
const SEED = 0;
const writesKey = 'demo-gate-writes';

function renderWrites() {
  const value = Number(sessionStorage.getItem(writesKey) ?? String(SEED));
  document.querySelector('[data-gate-writes]').textContent = String(value);
}

document.querySelector('[data-gate-write]').addEventListener('click', () => {
  const next = Number(sessionStorage.getItem(writesKey) ?? String(SEED)) + 1;
  sessionStorage.setItem(writesKey, String(next));
  renderWrites();
});

renderWrites();

const response = await fetch('/data/fleet.json');
const fleet = await response.json();
document.querySelector('[data-gate-fleet]').textContent = String(fleet.servers.length);
