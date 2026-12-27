---
type: Decision
title: Public demo Studio REST
description: Studio serves deterministic local packwiz records and refuses unsupported provider actions instead of faking success.
status: draft
owners: [oss-runtime]
code_refs:
  - web/carbon-panel/src/lib/public-demo/studio
  - web/carbon-panel/src/routes/modpacks
  - web/carbon-panel/src/routes/modpacks/studio
  - web/carbon-panel/src/lib/api/response-error.ts
---

# Choice

Studio's 16 pack-control calls use generated `PackwizService` over Connect
(OSS-337); adapter-only routes (import, files, loaders, `POST /updates`,
content/datapacks, `pack.toml`, export, deploy) stay REST. The demo registers
both over one per-runtime store seeded with `sample` and `demo-studio-starter`.
Reset rebuilds the seed and runtimes stay isolated. Unknown ids return one demo
sentence (`Code.NotFound` / 404), never `HTTP <status>`. Malformed or non-object
`options` JSON and invalid inputs return `Code.InvalidArgument`.

No provider is contacted. `ModpackService` reports disabled indexers and refuses
`SyncModpacks` with `FailedPrecondition`. The 5 `PackwizService` mod mutations
refuse with `FailedPrecondition`; export, deploy and REST mod/datapack actions
return one-sentence demo refusals without mutating state. Missing override
deletes return 404; applied migrations report the stored record.

Studio uploads call `UploadService.InitUpload` before any bytes move; the demo's
`FailedPrecondition` refusal stops the pre-step with one sentence ("Uploading
archives is not available in the public demo.") and never starts the XHR. The
shared helper strips transport code prefixes; routes keep the module sentence
via `actionErrorMessage`. The `/modpacks` preset is labelled `demo`/`Demo library`.

The `/modpacks` Import trigger refuses before opening the dialog ("Importing
modpacks from a URL is not available in the public demo.") and its handler
repeats the guard. Local no-ops remain deliberate: `CheckUpdates` and
`GET /updates` return empty lists, and `RefreshPack`/`POST /refresh` advances
`updated_at` without changing pack content or contacting a remote catalog.

# Alternatives

- Leaving these paths to the guard's 501 fallback rendered raw transport text on
  the Studio list, create/import and deep links.

# Consequence

New Studio REST actions need a fixture/model read-back and a demo-safe refusal
or mutation. Provider-backed sync, export archives and server deployment stay
unsupported in the browser-only demo.
