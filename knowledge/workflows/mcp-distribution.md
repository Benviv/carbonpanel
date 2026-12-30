---
type: Workflow
title: MCP artifact distribution
description: Build and verify the MCP image independently of Carbon Panel releases.
status: stable
owners: [oss-runtime]
code_refs: [.github/workflows/mcp-dist.yml, .github/workflows/mcp-packaged-smoke.yml, docker/Dockerfile.mcp, docker/mcp.server.json, scripts/validate_mcp_server_json.py]
sources:
  - title: Artifact distribution ADR
    resource: ../../docs/adr/0034-mcp-server-distribution.md
  - title: MCP smoke runbook
    resource: ../../docs/runbook-mcp-smoke.md
---
# Rule

Build from the pinned revision for linux/amd64 and linux/arm64. The read-only
packaging workflow verifies both entrypoint ELF headers and runs the native
container over stdio against an isolated owned fixture. The package CLI and
MCP initialize response must both report the requested artifact version.
`docker/Dockerfile.mcp` has no default version: `MCP_ARTIFACT_VERSION` is
mandatory and the image build fails when it is empty, whitespace or `unknown`.
A binary linked with an empty `-X main.version` refuses to start instead of
advertising a blank version. An unversioned development build (`go build`
without linker flags) reports `dev` through both interfaces.
Publication requires trusted-main dispatch, exact-main CI, the strict coverage
gate and the packaged smoke. GHCR must resolve the immutable digest to both
platforms and permit anonymous pull before official MCP Registry publication.

Publish under the repository organization's namespace. The workflow, OCI
label, Registry name and GitHub Packages preflight use the same owner.
The OCI package identifier carries the registry, version tag and digest.
Verify the public Registry response for the exact version and an active
record with the submitted OCI identifier. Keep the MCP version and release
workflow independent of Carbon Panel release aliases.
