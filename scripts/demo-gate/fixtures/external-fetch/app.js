// SPDX-License-Identifier: MPL-2.0
// Deliberately attempts a third-party destination. The gate must fail closed
// whether or not DNS resolves the `.invalid` name.
const output = document.querySelector('[data-gate-result]');
try {
  await fetch('https://demo-gate.invalid/telemetry.json');
  output.textContent = 'requested';
} catch {
  output.textContent = 'attempted';
}
