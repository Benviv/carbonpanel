# Documentation map

| Need | Authoritative source |
| --- | --- |
| Install, configure or use the panel | [User guides](carbon-panel/src/content/docs/index.mdx), authored in the Starlight content tree |
| Connect an AI assistant / MCP server | [MCP server guide](carbon-panel/src/content/docs/guides/mcp-server.mdx), [distribution smoke](runbook-mcp-smoke.md) and [ADR 0034](adr/0034-mcp-server-distribution.md) |
| Operate or recover an installation | [Deployment modes](deployment-modes.md), [server operations](runbook-server-operations.md), [panel database recovery](runbook-panel-db-restore.md), and other `runbook-*.md` files |
| Develop and verify a change | [Contributor guide](../AGENTS.md), [development commands](development.md), and [verification](../knowledge/testing/verification.md) |
| Review advisories with no patched release | [Dependency security review](dependency-security-review.md) — weekly owner/cadence and re-check steps |
| Understand accepted architecture | [ADR register](../knowledge/decisions/adrs.md) and the records in `adr/` |
| Find subsystem constraints and code ownership | [Knowledge index](../knowledge/index.md) and [repository map](../knowledge/repo-map.md) |
| Read a dated proposal or investigation | `plans/`, `research/` and `issues/`; check each document's scope, revision and evidence limits |
| Find a historical review or verification procedure | `audits/` for revision-scoped findings and `testing/` for reusable procedures and test budgets |
| Find current work, acceptance and status | [Carbon Panel OSS Jira board](https://carbonpanel.atlassian.net/jira/software/projects/OSS/boards/2) |

Plans, reviews and historical tracker identifiers preserve the context of their
recorded revision. Current implementation status lives in Jira; historical
handoffs and checkout ledgers do not establish current branch or runtime state.

## Published documentation

The public user guides, examples and API schema describe the application commit
selected in [website-source.json](website-source.json). Website presentation
changes have a separate lifecycle. See [website publishing](website-publishing.md)
for the source pin, snapshot isolation and publication checks.

The MCP server guide is available in the [Stable documentation](https://carbonpanel.dev/docs/guides/mcp-server/) and the [Nightly documentation](https://carbonpanel.dev/docs/nightly/guides/mcp-server/).

## Deployment scope

The [deployment matrix](deployment-modes.md) defines the installation modes
shipped by this repository. Features not listed there are not part of the
supported self-hosted deployment.
