---
type: Architecture
title: Files tab listing fence
description: The Files tab fences ListFiles by request and selection so a discarded failure cannot toast or clear the active view.
status: stable
owners: [oss-runtime]
code_refs:
  - web/carbon-panel/src/lib/features/files/server-files.svelte
  - web/carbon-panel/src/lib/features/files/server-files-stale.dom.test.ts
  - web/carbon-panel/src/lib/features/files/server-files.dom.test.ts
sources:
  - title: Frontend change
    resource: ../workflows/frontend-change.md
---

# Rules

- The Files tab starts `ListFiles` for the selected server and tags the request
  with a monotonic token. Only the newest request for the still-selected server
  may replace the tree, end loading or report a failure.
- Listings pass `silentCallOptions`, so the shared RPC interceptor neither toasts
  nor shows its global loading indicator for them; the tab renders its own
  spinner. A current failure reports `Failed to load files` once, and a
  discarded server's failure stays silent.
- The component still checks `wasRpcErrorToasted` in its catch, so an error the
  interceptor already surfaced is not reported a second time.

# How to check

`bun test --conditions=browser
src/lib/features/files/server-files-stale.dom.test.ts
src/lib/features/files/server-files.dom.test.ts`
