// SPDX-License-Identifier: MPL-2.0
const versionSwitcher = document.querySelector("select[data-version-switcher]");
if (versionSwitcher) {
  versionSwitcher.addEventListener("change", () => {
    window.location.assign(versionSwitcher.value);
  });
  versionSwitcher.disabled = false;
}
