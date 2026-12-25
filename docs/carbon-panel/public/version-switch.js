// SPDX-License-Identifier: MPL-2.0
const versionSwitcher = document.querySelector("select[data-version-switcher]");
if (versionSwitcher) {
  versionSwitcher.addEventListener("change", () => {
    const destination = new URL(window.location.origin);
    destination.pathname = versionSwitcher.value;
    window.location.assign(destination.href);
  });
  versionSwitcher.disabled = false;
}
