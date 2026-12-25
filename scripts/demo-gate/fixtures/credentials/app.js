// SPDX-License-Identifier: MPL-2.0
// A demo must not send or accept credentials. Both an Authorization header
// and a cookie are set here so either detection path is proven.
const output = document.querySelector('[data-gate-result]');
document.cookie = 'cp_session=fixture-cookie; path=/';
const response = await fetch('/data/fleet.json', {
  headers: { Authorization: 'Bearer fixture-token' },
});
output.textContent = String(response.status);
