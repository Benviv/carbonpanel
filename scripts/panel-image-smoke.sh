#!/usr/bin/env bash
# SPDX-License-Identifier: MPL-2.0
# This Source Code Form is subject to the terms of the Mozilla Public
# License, v. 2.0. If a copy of the MPL was not distributed with this
# file, You can obtain one at https://mozilla.org/MPL/2.0/.

# Start a built panel image, and the release image made from its binaries, and
# require Docker to report them healthy through the native probe:
#
#   scripts/panel-image-smoke.sh carbon-panel:smoke
#
# Each image runs once on defaults and once with -config naming a file outside
# the default search paths and another port. The panel gets no Docker socket.

set -euo pipefail

panel_image="${1:?usage: panel-image-smoke.sh <panel image>}"
repo="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
work="$(mktemp -d)"
project="panel-image-smoke-$$"
release_image="${project}:release"

cleanup() {
	docker compose -p "${project}" -f "${work}/compose.yaml" down --volumes --timeout 10 >/dev/null 2>&1 || true
	docker rm -f "${project}-binaries" >/dev/null 2>&1 || true
	docker image rm "${release_image}" >/dev/null 2>&1 || true
	rm -rf -- "${work}"
}
trap cleanup EXIT

platform="$(docker image inspect --format '{{.Os}}/{{.Architecture}}' "${panel_image}")"
arch="${platform#*/}"
echo "platform ${platform}"

# Dockerfile.release only assembles binaries that were built before it.
context="${work}/release"
mkdir -p "${context}/linux_${arch}"
docker create --platform "${platform}" --name "${project}-binaries" "${panel_image}" >/dev/null
docker cp "${project}-binaries:/app/carbon-panel" "${context}/linux_${arch}/carbon-panel" >/dev/null
docker cp "${project}-binaries:/usr/local/bin/carbon-storage" "${context}/linux_${arch}/carbon-storage" >/dev/null
cp "${repo}/config.example.yaml" "${context}/config.example.yaml"
docker build --quiet --platform "${platform}" --build-arg "TARGETARCH=${arch}" \
	--file "${repo}/docker/Dockerfile.release" --tag "${release_image}" "${context}" >/dev/null

printf 'server:\n  port: "8099"\n' >"${work}/custom.yaml"
chmod 0644 "${work}/custom.yaml"
cat >"${work}/compose.yaml" <<'YAML'
services:
  default:
    image: ${SMOKE_IMAGE}
    platform: ${SMOKE_PLATFORM}
    volumes: ["/app/data"]
    healthcheck:
      test: ["CMD", "/app/carbon-panel", "-healthcheck"]
      interval: 2s
      timeout: 5s
      retries: 30
  custom:
    image: ${SMOKE_IMAGE}
    platform: ${SMOKE_PLATFORM}
    command: ["./carbon-panel", "-config", "/etc/panel/custom.yaml"]
    volumes: ["/app/data", "./custom.yaml:/etc/panel/custom.yaml:ro"]
    healthcheck:
      test: ["CMD", "/app/carbon-panel", "-config", "/etc/panel/custom.yaml", "-healthcheck"]
      interval: 2s
      timeout: 5s
      retries: 30
YAML

compose() {
	docker compose -p "${project}" -f "${work}/compose.yaml" "$@"
}

export SMOKE_PLATFORM="${platform}" SMOKE_IMAGE
for SMOKE_IMAGE in "${panel_image}" "${release_image}"; do
	label=panel
	[ "${SMOKE_IMAGE}" = "${release_image}" ] && label=release
	if ! compose up -d --quiet-pull --wait --wait-timeout 120 >"${work}/up.log" 2>&1; then
		cat "${work}/up.log" >&2
		compose logs --no-color >&2 || true
		echo "FAIL ${label} image did not become healthy" >&2
		exit 1
	fi
	echo "PASS ${label} image is healthy on its defaults"
	echo "PASS ${label} image is healthy with -config on both commands"
	# Without the panel's -config the probe asks the default port, so a pass
	# above can only come from the custom file.
	if compose exec -T custom /app/carbon-panel -healthcheck >/dev/null 2>&1; then
		echo "FAIL ${label} image probe ignored the configured port" >&2
		exit 1
	fi
	echo "PASS ${label} image probe fails when -config is left out"
	compose exec -T default /app/carbon-panel -version
	compose down --volumes --timeout 10 >/dev/null 2>&1
done
