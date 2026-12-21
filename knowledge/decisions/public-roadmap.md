---
type: Decision
title: Public roadmap aggregate boundary
description: Serve a reviewed static roadmap and refresh candidate totals and epic progress independently of site publication.
status: stable
owners: [oss-runtime]
code_refs: [landing/roadmap, packaging/website/roadmap-worker]
sources:
  - title: Public roadmap publishing and operation
    resource: ../../docs/website-publishing.md
---

The normal Pages build validates approved roadmap copy. The dedicated Worker
can also serve that same checked directory and the aggregate through the
roadmap paths on the apex host. The browser reads the fixed same-origin
aggregate route without Jira credentials, source identifiers or query input.
The Jira dashboard and issues stay private.

The scheduled Worker checks a fixed Fix Version with status-only paginated
search and cross-checks its size against the independent version count. D1
stores the counts and freshness/ordering timestamps. An atomic conditional
write keeps the previous complete snapshot on failure and prevents a late run
from replacing a newer one. The Worker route and storage are separate from
Stable and Nightly publication.

With separate entry points, the private writer has the only scheduled handler
and Jira credential. The public reader has only the D1 response handler and
the approved assets. Both point to the same production aggregate database.

The dashboard publishes reviewed epic copy and normalized statuses, showing
recent completions for 30 days. The status pie and the epic columns use the same
public snapshot. The design system guide illustrates the shared status pie
stylesheet used by the roadmap. The writer owns the private mapping from issue
IDs to catalog slugs and checks that every mapped epic is visible. A separate
snapshot stores those slugs and UTC monthly completion counts across the
project. The public reader projects only catalog copy and validated aggregates;
it never returns raw stored JSON. The candidate endpoint keeps its existing
schema and refreshes independently of the dashboard.
