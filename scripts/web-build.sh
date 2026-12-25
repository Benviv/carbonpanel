#!/usr/bin/env bash
# SPDX-License-Identifier: MPL-2.0
# This Source Code Form is subject to the terms of the Mozilla Public
# License, v. 2.0. If a copy of the MPL was not distributed with this
# file, You can obtain one at https://mozilla.org/MPL/2.0/.


# Runs the SvelteKit production build with bounded heap and retry on transient
# SIGILL/SIGSEGV crashes (exit codes 132/139). Bun 1.3.x JIT on Linux x86_64
# occasionally trips an illegal instruction during heavy Vite/Rollup bundling;
# running vite via node when available avoids the Bun JIT crash path entirely,
# and bounding --max-old-space-size from MemAvailable prevents OOM on small nodes.
set -euo pipefail

cd "$(dirname "$0")/../web/carbon-panel"

# The ordinary embed build must never compile the demo profile, even when an
# inherited shell environment still has the selector set.
if [ "${CARBONPANEL_BUILD_PROFILE:-}" = "demo" ]; then
	echo "error: CARBONPANEL_BUILD_PROFILE=demo is not allowed for the ordinary build" >&2
	exit 2
fi
unset CARBONPANEL_BUILD_PROFILE
# The retired public-demo opt-in is ignored: the build profile is the only demo
# selector, so an inherited value must not reach Vite or SvelteKit.
unset CARBONPANEL_PUBLIC_DEMO

MEM_KB="$(awk '/^MemAvailable:/ {print $2}' /proc/meminfo 2>/dev/null || true)"
if [ -n "$MEM_KB" ]; then
	BUDGET_KB=$((MEM_KB * 75 / 100))
	[ "$BUDGET_KB" -lt 1572864 ] && BUDGET_KB=1572864
	[ "$BUDGET_KB" -gt 3145728 ] && BUDGET_KB=3145728
	HEAP_MB=$(((BUDGET_KB - 262144) / 1024))
	[ "$HEAP_MB" -lt 1536 ] && HEAP_MB=1536
	CAP="$HEAP_MB"
else
	CAP=2048
fi
EXIST="$(printf '%s' "${NODE_OPTIONS:-}" | sed -n 's/.*--max-old-space-size=\([0-9][0-9]*\).*/\1/p')"
if [ -n "$EXIST" ]; then
	CAP="$EXIST"
fi
REST="$(printf '%s' "${NODE_OPTIONS:-}" | sed 's/--max-old-space-size=[0-9][0-9]*//g')"
export NODE_OPTIONS="--max-old-space-size=${CAP} ${REST}"

run_vite_build() {
	local cmd
	if command -v node >/dev/null 2>&1; then
		cmd="node ./node_modules/vite/bin/vite.js build"
	else
		cmd="bun ./node_modules/vite/bin/vite.js build"
	fi

	if command -v systemd-run >/dev/null 2>&1 && systemd-run --user --scope true >/dev/null 2>&1; then
		systemd-run --user --scope -p ManagedOOMPreference=avoid bash -c "$cmd"
	else
		$cmd
	fi
}

max_attempts=3
for attempt in $(seq 1 "$max_attempts"); do
	set +e
	run_vite_build
	rc=$?
	set -e
	if [ "$rc" -eq 0 ]; then
		# The retired selector must not have compiled demo modules into the
		# ordinary output. These strings exist only in the public-demo package.
		test -s build/index.html || { echo "error: missing ordinary shell" >&2; exit 1; }
		# BusyBox grep has no --exclude. Only exit 1 is a clean no-match.
		scan=0
		matches="$(LC_ALL=C grep -r -l -F -e '__CARBON_PUBLIC_DEMO__' -e 'data-demo-badge' build)" || scan=$?
		if [ "$scan" -gt 1 ]; then
			echo "error: ordinary build scan failed (grep status $scan)" >&2
			exit "$scan"
		fi
		while IFS= read -r file; do
			case "$file" in
				''|*.map) continue ;;
			esac
			echo "error: ordinary build contains demo markers: $file" >&2
			exit 1
		done <<< "$matches"
		# Authoritative runtime UI version for release parity checks. APP_VERSION
		# is the same input that Vite defines as __APP_VERSION__; an incidental
		# version string in any built asset is not a parity proof.
		UI_VERSION="${APP_VERSION:-$(git describe --tags --always 2>/dev/null || printf dev)}"
		printf '{"version":"%s"}\n' "$UI_VERSION" > build/version.json
		touch build/.gitkeep
		exit 0
	fi
	if [ "$rc" -ne 132 ] && [ "$rc" -ne 139 ]; then
		exit "$rc"
	fi
	echo "warn: vite build exited with signal code $rc (attempt $attempt/$max_attempts), retrying..." >&2
done

exit "$rc"
