---
type: Decision
title: Distroless runtime images
description: The panel, release, MCP and status images run on a digest-pinned distroless base with no shell; Geyser stays on Alpine because it needs a Java runtime.
status: stable
owners: [oss-runtime]
code_refs:
  - docker
  - cmd/carbon-panel/healthcheck.go
  - .github/dependabot.yml
  - scripts/panel-image-smoke.sh
sources:
  - title: Docker Compose guide
    resource: ../../docs/carbon-panel/src/content/docs/getting-started/docker-compose.mdx
---

# Choice

The images whose only payload is a static Go binary use
`gcr.io/distroless/static-debian13`, pinned by digest. It supplies CA
certificates and tzdata, so no stage installs packages. `Dockerfile.release`
builds the published panel image and must stay on the same base as
`Dockerfile.carbon-panel`.

The panel image keeps `CMD` and sets no `ENTRYPOINT`: the remote storage worker
starts the same image with `/usr/local/bin/carbon-storage` as its command.

# Alternatives

Moving to a newer Alpine release clears the findings known that day, but BusyBox
and OpenSSL stay in an image that never runs them and collect new ones. A
distroless Java base for Geyser carried findings with no Debian fix, while
Alpine had a fix for each of its own.

# Consequence

Nothing may run `sh`, `wget`, `cat` or `apk` inside these images. Scripts probe
the published port or use `docker cp`, and a container health check runs
`/app/carbon-panel -healthcheck`. The probe is its own process: when the panel
is started with `-config`, the check needs the same value.
`scripts/panel-image-smoke.sh` starts the panel and release images both ways,
and the panel image job in CI runs it on amd64.

A pinned digest does not move by itself: Dependabot's `docker` entry refreshes
it.
