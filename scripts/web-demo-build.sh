#!/usr/bin/env bash
# SPDX-License-Identifier: MPL-2.0
# This Source Code Form is subject to the terms of the Mozilla Public
# License, v. 2.0. If a copy of the MPL was not distributed with this
# file, You can obtain one at https://mozilla.org/MPL/2.0/.

# Compile the public demo variant. This is a build-time profile: the ordinary
# build (scripts/web-build.sh) keeps the production transport and never sees the
# demo modules. Output stays outside web/carbon-panel/build so embed.go and the
# Panel binary cannot ship it.
set -euo pipefail

cd "$(dirname "$0")/../web/carbon-panel"

# The demo profile is the only selector. Refuse a contradictory inherited value
# instead of compiling a tree whose aliases and output directory disagree, and
# ignore the retired public-demo opt-in even if a caller still exports it.
case "${CARBONPANEL_BUILD_PROFILE:-demo}" in
	demo) export CARBONPANEL_BUILD_PROFILE=demo ;;
	*)
		echo "error: the demo build requires CARBONPANEL_BUILD_PROFILE=demo" >&2
		exit 2
		;;
esac
unset CARBONPANEL_PUBLIC_DEMO
CARBONPANEL_DEMO_SOURCE="${CARBONPANEL_DEMO_SOURCE:-$(git rev-parse HEAD 2>/dev/null || printf unknown)}"
export CARBONPANEL_DEMO_SOURCE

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

# A previous artifact must not leak stale hashed assets into the next one.
rm -rf demo-build

max_attempts=3
for attempt in $(seq 1 "$max_attempts"); do
	set +e
	run_vite_build
	rc=$?
	set -e
	if [ "$rc" -eq 0 ]; then
		UI_VERSION="${APP_VERSION:-$(git describe --tags --always 2>/dev/null || printf dev)}"
		printf '{"profile":"public-demo","sourceRevision":"%s","version":"%s","fixtureVersion":1}\n' \
			"$CARBONPANEL_DEMO_SOURCE" "$UI_VERSION" > demo-build/demo.json
		printf '{"version":"%s"}\n' "$UI_VERSION" > demo-build/version.json
		# The map iframe needs a served same-origin document. The source asset
		# lives under the demo package so the ordinary static build never emits
		# or references it.
		mkdir -p demo-build/demo/maps
		cp src/lib/public-demo/content/assets/demo-world-map.svg demo-build/demo/maps/demo-world.svg
		if printf '%s' "$CARBONPANEL_DEMO_SOURCE" | grep -Eq '^[0-9a-f]{40}$'; then
			if command -v node >/dev/null 2>&1; then
				node ../../scripts/demo-gate/write-manifest.mjs demo-build "$CARBONPANEL_DEMO_SOURCE" public-demo
			else
				bun ../../scripts/demo-gate/write-manifest.mjs demo-build "$CARBONPANEL_DEMO_SOURCE" public-demo
			fi
		fi
		# Test modules are never part of the artifact; a copied test would leak
		# the node:test harness into the public bundle. Monaco's TypeScript
		# worker embeds the Node builtin module list (including `node:test`), so
		# that third-party worker is excluded from this application assertion.
		if grep -R -I -q --exclude='ts.worker-*.js' \
			-e 'node:test' -e 'node:assert' -e '\.test\.ts' demo-build; then
			echo "error: demo-build contains node:test/test-module identifiers" >&2
			grep -R -I -l --exclude='ts.worker-*.js' \
				-e 'node:test' -e 'node:assert' -e '\.test\.ts' demo-build >&2 || true
			exit 1
		fi
		exit 0
	fi
	if [ "$rc" -ne 132 ] && [ "$rc" -ne 139 ]; then
		exit "$rc"
	fi
	echo "warn: vite build exited with signal code $rc (attempt $attempt/$max_attempts), retrying..." >&2
done

exit "$rc"
