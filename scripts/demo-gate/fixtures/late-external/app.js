// SPDX-License-Identifier: MPL-2.0
// Deliberately attempts a third-party destination after an initial idle
// period. A settle helper that only waits for network idle and one short pause
// evaluates before this fires; the quiescent-window check must still observe
// and classify it. The delay sits after the earliest network-idle completion
// (~500ms) but well inside the first quiescent window (~1000ms), leaving margin
// for a slow CI clock without lengthening the gate timeout.
const output = document.querySelector('[data-gate-result]');
setTimeout(async () => {
  try {
    await fetch('https://late-demo-gate.invalid/font.woff2');
    output.textContent = 'requested';
  } catch {
    output.textContent = 'attempted';
  }
}, 700);
