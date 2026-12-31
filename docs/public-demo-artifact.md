# Public demo artifact packaging

This lane packages the browser-only Carbon Panel demo as a read-only,
host-neutral static artifact from an exact trusted-main commit. It is deliberately
separate from Stable, docs, Nightly and Pages publication. It does not deploy,
write a registry alias, create a GitHub release, use a deployment credential, or
assume a DNS name or public path.

The decision and its consequences are in
[ADR 0059](adr/0059-public-demo-nightly-artifact.md). The distribution profile is
named `public-demo`; the foundation selects it at compile time with
`CARBONPANEL_BUILD_PROFILE=demo` through `scripts/web-demo-build.sh`.

## Build contract

| Input | Contract |
| --- | --- |
| Build selector | `CARBONPANEL_BUILD_PROFILE=demo`, set by `scripts/web-demo-build.sh`. |
| Build script | `scripts/web-demo-build.sh`; it clears the previous output and stamps the demo identity. |
| Output | `web/carbon-panel/demo-build`. The ordinary `web/carbon-panel/build` is never packaged. |
| Distribution profile | `public-demo`. |
| Base path | Empty (`paths.base` remains `""`). The artifact is served at the root of a selected static HTTPS origin. |
| Routing | SvelteKit `index.html` SPA fallback. The host, not the build, owns the navigation rewrite. |
| Source | Full 40-hex commit from `refs/heads/main` with an observed completed successful push CI run id for that exact SHA. |
| Host | No hostname, origin, DNS record or deployment credential is committed. |

The ordinary build refuses `CARBONPANEL_BUILD_PROFILE=demo`, unsets it, and
embeds only `web/carbon-panel/build`. The demo build writes only
`web/carbon-panel/demo-build`. A publication tree without the demo identity
files described below is refused, so the two outputs cannot be confused.

Only the build profile selects the demo. `web/carbon-panel/vite.config.ts` and
`sveltekit.config.js` no longer read `CARBONPANEL_PUBLIC_DEMO`; the legacy
selector is retired, not an alternate compile-time path. Both build scripts
unset an inherited value, and the ordinary build additionally refuses the demo
profile, so a stale shell variable cannot select demo aliases or demo output.
See [Retired build selector](#retired-build-selector).

## Exact source and Nightly receipt

Packaging verifies the exact-commit main CI with
`python3 scripts/release.py verify-main-ci` and checks out the pinned revision;
a moving branch tip is never trusted. It then reads the public
`https://carbonpanel.dev/version-index.json` Nightly channel read-only and records
both the publish-time truth and whether that Nightly commit is the artifact
source:

- The artifact may be built from a newer main commit than the currently public
  Nightly. That is a **candidate**, not a promotable artifact.
- The manifest records the live Nightly commit, digest, promotion state and
  receipt, plus `matches_source`.
- Promotion requires a fresh recheck of the live Nightly. The candidate source
  must still be the live Nightly commit with the expected digest identity.
  A newer Nightly makes the candidate stale; a Nightly behind main is held until
  the verified Nightly publication catches up.

At the 2026-12-04 baseline the public Nightly (`173c8964…`, digest
`sha256:e017d91f…`) was behind main and its Pages rollback artifact had expired.
That is an existing Pages/Nightly-recovery problem, not something this lane
repairs. Packaging from main therefore produces a valid candidate with
`matches_source: false` and `promotion_eligible: false` until the public Nightly
receipt advances. The existing `/docs/candidate/<sha>/` staging route and every
`pages-deploy` writer remain owned by the CD/docs lanes and are not changed here.

## Automatic packaging after Nightly publication

The workflow's automatic trigger is the completed `Docker Hub CD` run, not the
mutable index: a publication that succeeds uploads the immutable
`channel-receipt-<sha>` artifact only after its live version-index verification
succeeds. A `qualify` job accepts only a successful, same-repository main
publication run triggered by successful push CI, the CD schedule or an explicit
CD dispatch. The unexpired channel receipt in that run names the published SHA,
which can differ from the workflow's own main tip. Its contents must bind to
both that SHA and the CD publication run ID. Any other CD run,
including a verify-only run, produces no artifact, so the demo job is skipped
rather than built against a stale channel.

The downloaded receipt is passed to `pin-channel-receipt`, which refuses it
unless `channel: nightly`, `verified: true`, a positive `seq`, every registry
digest equal to the Nightly digest, and (when supplied) the expected commit,
digest and publication run agree. Two identity formats are kept separate: the
numeric GitHub artifact id is recorded as immutable provenance, while the
canonical promotion receipt is the index semantic identity `final-<sha>`. Later
`verify-promotion` therefore compares against published evidence rather than a
moving label:

```sh
python3 scripts/public_demo_artifact.py pin-channel-receipt \
  --receipt channel-receipt.json \
  --artifact-id 16358367907 \
  --expect-commit <sha> \
  --expect-publication-run 48452941845 \
  --output pinned-nightly.json
```

A manual `workflow_dispatch` is unchanged: it still reads the live index
read-only into the same local receipt path. Both paths then package, validate,
archive and recheck with the existing steps; the automatic path additionally
asserts that the packaged `final-<sha>` receipt, numeric artifact id, commit and
digest match the downloaded channel receipt before staging.

## Build identity and immutable manifest

A demo build contains two identity files written by
`scripts/web-demo-build.sh` before packaging:

- `demo.json` — `profile: "public-demo"`, `sourceRevision` (the full source SHA)
  and the UI `version`.
- `demo-manifest.json` — the browser gate identity, schema
  `carbon-panel-demo-gate/v1`: `sourceCommit`, `buildProfile` and `assetDigest`.
  `assetDigest` is the gate's SHA-256 over sorted `path NUL file bytes NUL`
  records, excluding `demo-manifest.json` itself.

`package` verifies both files against the pinned source, confirms `demo.json`
and `version.json` agree, and recomputes the gate digest before copying. It then
adds the publication manifest and verifies the same identity again.

The artifact root contains:

- the compiled SPA, including `index.html` and `version.json`;
- `demo.json` and `demo-manifest.json` from the build;
- `public-demo-manifest.json` — source, build selection, gate identity, demo
  stamp, Nightly receipt, distribution identity and the complete file list.

`public-demo-manifest.json` records `build_selection` exactly as
`CARBONPANEL_BUILD_PROFILE=demo`, `scripts/web-demo-build.sh`, and
`web/carbon-panel/demo-build`. It also records `gate_manifest` and `demo_stamp`
so a consumer can recover the build identity from the packaged root; the
comparison must use the explicit exclusion list below.

`source.ci` is structured evidence, not a success claim. It records the exact
workflow (`ci.yml`), workflow run id, the SHA that CI ran on (which must equal
`source.commit`), event `push`, ref `refs/heads/main`, status `completed` and
conclusion `success`. `validate`, `validate-archive` and `recheck` reject a
missing, mismatched or non-success object, so an unverified manifest cannot be
read as if it had passed CI.

The digest has two different scopes:

- The gate digest (`demo-manifest.json:assetDigest`) covers sorted
  `path NUL file bytes NUL` records and explicitly excludes both
  `demo-manifest.json` and `public-demo-manifest.json`. That is the exclusion
  list in `scripts/demo-gate/artifact.mjs`, so the browser gate recomputes the
  same build-stamped digest from a raw demo build (only `demo-manifest.json`
  present) or a packaged root (both identity files present). Any other added,
  missing or changed file still changes the digest.
- The publication tree digest (`public-demo-manifest.json:artifact.asset_sha256`)
  hashes a canonical, path-sorted JSON listing of every file **except**
  `public-demo-manifest.json` itself. It therefore includes
  `demo-manifest.json` and the compiled bytes.

A consumer comparing packaged bytes with the build identity must exclude both
identity manifests; excluding only `demo-manifest.json` produces a different
digest. `validate` and `validate-archive` perform both comparisons. The browser
gate validates the build identity only; it does not verify the publication
manifest's own file list. The deterministic ZIP is an exact copy of the
artifact root. Its sidecar receipt (`public-demo-archive.json`) pins the archive
SHA-256, size, manifest SHA-256, artifact tree SHA-256 and source commit.

A mismatch in any file path, size or hash invalidates the artifact. Paths must be
POSIX-relative with no `..`, absolute paths or symlinks. The manifest also
requires:

- `build_profile == "public-demo"` and the exact `build_selection` above;
- a gate manifest whose source and digest match the packaged bytes;
- a demo stamp whose source revision and version match the build and source;
- source ref `refs/heads/main` and a complete exact successful push CI run
  identity (`workflow`, `run_id`, matching `sha`, `event`, `ref`, `status`,
  `conclusion`);
- a full Nightly commit and `sha256:` digest;
- an empty base path, `spa-fallback` routing and `host_neutral: true`;
- non-empty `index.html`, `version.json`, `demo.json` and `demo-manifest.json`;
- the distribution/staging artifact name `public-demo-<full-sha>`.

## Manifest schema migration (v1 to v2)

Only `carbon-panel-public-demo-artifact/v2` is accepted. `validate`,
`validate-archive` and `recheck` all use the same schema check, so a v1 manifest
is refused with `manifest schema must be carbon-panel-public-demo-artifact/v2`;
it is never upgraded in place.

- A v1 artifact must be rebuilt and repackaged from its exact source commit
  before it can be validated or promoted.
- A v1 last-good manifest passed to `recheck --last-good-manifest` fails closed:
  the command raises before producing a decision, so the candidate is not
  promoted and no last-good identity is recorded. Retain the v2 archive and
  manifest pair produced by the repackage; a v1 manifest cannot serve as the
  rollback identity.

## Latest eligible recheck and last-good rollback

Before any future promotion, run the recheck against the live Nightly. It writes a
decision but performs no deployment:

```sh
python3 scripts/public_demo_artifact.py recheck \
  --manifest public-demo-manifest.json \
  --artifact . \
  --nightly-url https://carbonpanel.dev/version-index.json \
  --last-good-manifest previous/public-demo-manifest.json \
  --require-eligible \
  --output recheck.json
```

The promotion decision is a **hold** unless the live Nightly still names the
candidate source. The last-good demo artifact is retained as its manifest,
archive and archive receipt, keyed by source commit and archive SHA-256. The
candidate must descend from that retained last-good commit. On a failed preview,
header check, route check or later verification, restore the retained last-good
archive, re-run `validate`/`validate-archive` and re-run the live recheck. Never
rebuild a historical SHA and present it as proof of the bytes that were
previously served.

The workflow keeps 90 days of staging artifacts. That is a retention aid, not a
promotion: a host deployment must still prove its own last-good artifact and
recheck the public receipt immediately before switching. If the retained archive
has expired, a deterministic rebuild from the exact SHA with fresh CI evidence
may produce a candidate, but it is not a rollback source.

## Offline promotion verification

`verify-promotion` binds an already-built v2 archive to an explicit qualified
Nightly receipt and to the retained last-good rollback identity. It never
fetches the index and never deploys: every input is a local file, so a
disagreement fails closed before any swap.

```sh
python3 scripts/public_demo_artifact.py verify-promotion \
  --archive public-demo-<sha>.zip \
  --receipt public-demo-archive.json \
  --source-commit <sha> \
  --nightly-receipt qualified-nightly-receipt.json \
  --last-good-manifest current/public-demo-manifest.json \
  --last-good-archive current/public-demo-<previous-sha>.zip \
  --last-good-archive-receipt current/public-demo-archive.json \
  --last-good-receipt receipts/last-good.json \
  --output promotion-verification.json
```

The Nightly receipt must be `state: final`, `promoted: true` and carry a
non-empty receipt id; its commit must equal `--source-commit`, and its digest
and receipt id must match what the archive's embedded manifest recorded. The
last-good manifest must name a different v2 commit; when `--last-good-receipt`
is supplied, its `source_commit`, `asset_sha256` and `manifest_sha256` must
match the retained manifest, whose hash is re-derived from disk. A `promote`
decision here is still offline: re-run `recheck` against the live index
immediately before switching, and never rebuild a historical SHA as proof.

The rollback side is proven from bytes, not assumed. `--last-good-archive` and
`--last-good-archive-receipt` are required and are checked through the same
`validate-archive` path used for any v2 archive: the receipt must pin the
archive SHA-256 and size, the embedded manifest must re-validate against the
extracted files, and the separately retained `--last-good-manifest` must be the
byte-identical file the archive carries. Its source commit, manifest SHA-256 and
artifact tree SHA-256 must all equal the retained manifest's. A missing,
truncated or altered last-good archive, a mismatched receipt, or a re-serialized
manifest fails verification. Verification never writes, rebuilds or synthesizes
a rollback archive; if the bytes were not retained, the check fails closed.

The currently deployed legacy demo predates the v2 archive lane and has no
retained v2 archive/receipt pair. It therefore cannot serve as the rollback
identity: do not fabricate a zip for the legacy bytes. Retain a real v2
manifest, archive and archive receipt for the next last-good demo before it can
back a later promotion.

Packaging order matters for the same reason. `verify-promotion` requires the
candidate archive's embedded Nightly receipt id to equal the explicit qualified
receipt, so `package` must run only after the same-SHA Nightly publication has
reached `state: final` and recorded a promotion receipt. Packaging the candidate
before that final publication records an unqualified or different receipt and
fails verification, even if the candidate bytes are correct.

## Cloudflare Workers version upload (offline)

`scripts/cloudflare_workers_version_upload.py` supplies the provider used by
`upload_qualified_version` in `scripts/cloudflare_workers_upload_proof.py`.
It requires an injected HTTP transport. It registers every qualified static
file in one asset manifest, uploads the requested hash buckets using the
session bearer, and attaches the resulting completion token to a new version.
The upload proof then reads the UUID and annotations back from the same
account and script. Creating a version leaves the active deployment in place.
[Direct uploads](https://developers.cloudflare.com/workers/static-assets/direct-upload/)
and [version creation](https://developers.cloudflare.com/api/workers/legacy/scripts/versions/methods/create/)
describe the wire contract.

The version packages the reviewed static host with one `ASSETS` binding.
Worker-first routing gives the host control of GET, HEAD, reserved paths and
the SPA fallback. The uploaded file set supplies exact static paths and inline
CSP hashes. The checked-in browser-gate matrix supplies the allowed UI routes.
The caller passes a local Git repository and a trusted full host commit to
`VersionUploadProvider`. Before registering assets, the uploader reads the
matrix from the qualified candidate commit and the Worker and routing helper
from the host commit's Git objects. The authenticated version readback must
also name the pinned host commit in `workers/message`. Asset
binding redirects and provider-level fallback are disabled, so an absent
asset or unknown route returns the host's JSON 404. Missing dotted filenames
receive the same response, with an explicit SPA exception for world keys.
The transport tests also
execute the generated host in Node with a local asset binding.

## Cloudflare Workers activation adapter (offline)

`scripts/cloudflare_workers_promotion.py` applies a `verify-promotion` decision
to a Cloudflare Workers Static Assets script without making a request in its
tests. Asset upload and archive packaging stay outside this seam: the candidate
is an already-uploaded Workers version. Workers supports only `workers/tag`,
`workers/message` and `workers/triggered_by` annotations, so the uploader writes
`workers/message` as a versioned JSON document
(`carbonpanel-public-demo/v1 {...}`) naming the source commit and the verified
archive and manifest digests. A commit-only `workers/tag` is display metadata,
not enough to activate or roll back.

`promote` refuses unless:

- the decision has the `verify-promotion` schema, is eligible, and names the
  exact `--source-commit`, its packaged Nightly receipt and a different retained
  last-good archive with valid archive and manifest digests;
- the uploaded version id preflights to `workers/message` metadata whose source
  commit and archive and manifest digests exactly match that decision; a missing,
  malformed, tag-only or legacy version is not activated;
- the active deployment serves exactly one Workers version at an explicit
  numeric percentage of 100, its version carries the retained last-good commit
  and the retained archive and manifest digests, so a deployment that moved
  after qualification, a digest mismatch, a missing/null/non-numeric percentage
  or the pre-annotation legacy rollout is rejected;
- the public `demo.json` profile and `sourceRevision` still name the pinned
  deployment, and `version.json` agrees with its stamp.

It then activates the candidate with the documented
`strategy: percentage` deployment body, reads the deployment metadata and public
identity back, and requires both to name the candidate. Read-backs are
single-shot: a deployment that has not propagated yet fails closed and is rolled
back rather than silently retried.

Both activation POSTs - the candidate and the rollback - use the documented
percentage strategy. A write whose response is lost is *ambiguous*: the adapter
observes the active deployment before deciding whether it landed. If the
candidate landed, it fails closed and rolls back only while that candidate is
still active; if the pinned version is still active, it reports the ambiguous
no-op without retrying or rolling back; if a different deployment intervened, it
refuses to overwrite it. The rollback re-reads the active deployment immediately
before writing and refuses to proceed unless it is still this adapter's write
(matching the acknowledged deployment id when the API returns one, otherwise the
candidate version) or is already the pinned version, in which case no second
write is made. If the rollback POST itself raises an ambiguous outcome, the
adapter performs a bounded authenticated read-only reconciliation instead of
retrying the mutation; it reports the deployment restored only when the provider
deployment and the public identity independently match the pinned version. A
rollback that also fails is reported with both errors.

Observe-then-write is not atomic. The caller must serialize promotions for one
script; the adapter narrows the intervening-deployment race and prefers
deployment ids for ownership but cannot remove the remaining external-writer
serialization requirement or take a distributed lock. The receipt
(`carbon-panel-public-demo-cf-promotion/v1`) records the candidate and previous
Workers version ids, their archive and manifest digests, the previous and
candidate public stamps, the acknowledged write and the verified rollback.

```sh
python3 scripts/cloudflare_workers_promotion.py promote \
  --qualification promotion-verification.json \
  --source-commit <full-sha> --version-id <workers-version-id> \
  --account-id <32-hex> --script-name carbonpanel-demo \
  --origin https://<demo-host> --output promotion-record.json
```

The API token is read from `CLOUDFLARE_API_TOKEN`. The host-dependent gate that
this checkout cannot rehearse is the live account and token, the version upload
that writes the source annotation, the public HTTPS origin and its propagation
timing. Every test injects a transport, so no account, network or deployment is
touched. A legacy deployment without the annotation cannot be pinned and fails
closed.

The focused tests for the contract and adapter are:

```sh
python3 -m unittest scripts.test_public_demo_artifact -v
python3 -m unittest scripts.test_cloudflare_workers_promotion -v
```

## Workflow and commands

`.github/workflows/public-demo-artifact.yml` runs after a qualified main Nightly
publication, or on explicit main dispatch. It has read-only `contents`/`actions`
permissions and uploads a staging package plus a separate preflight decision.
It builds with `scripts/web-demo-build.sh`, asserts that
`web/carbon-panel/build` stayed absent, and packages
`web/carbon-panel/demo-build`.

After packaging, the preflight re-reads the public Nightly index and checks
candidate ancestry against the deployed rollback source. It reads the
public demo's source and version anonymously and discovers a
`public-demo-last-good-<sha>` artifact from a completed, successful, approved
Worker rollout on this repository's main branch. Discovery checks the
producer's GitHub workflow ID and requires a successful first attempt.
A changing public identity holds the candidate. The repository variable
`PUBLIC_DEMO_LAST_GOOD_ARTIFACT_ID` is the optional operator pin for first
bootstrap or controlled recovery. A single approved receipt takes precedence.
When multiple approved receipts match the public source, discovery holds
until the operator pins one of those vetted immutable artifacts. With no
approved routine receipt, the explicit seed must match the public source.

The first CD-triggered packaging attempt can observe a new public version
while its approved rollout is still retaining the checkpoint. It waits up to
six five-second intervals when one immutable activation intent identifies the
exact public source and version and the approved rollout's activation step
has started. Each lookup checks the original CD publication and public stamp.
Only the successful first attempt of that same rollout can supply the receipt.
Missing intent evidence, multiple plausible producers, stale Nightly, or an
expired wait leaves the package on hold. All lookups run in the original
read-only packaging job.

The bundle must contain exactly one each of `public-demo-<sha>.zip`,
`public-demo-archive.json`, `public-demo-manifest.json` and
`promotion-record.json`. The Workers adapter's acknowledged record must
match the retained archive and manifest hashes and the verified
`demo.json` stamp. The selected checkpoint must also report the same public
version observed during discovery. Preflight records the immutable artifact
and run IDs with that public identity. For ambiguity recovery, choose the
artifact whose acknowledged deployment matches the actual active Worker UUID,
source and archive and manifest hashes. The protected rollout verifies that
identity and the public version before upload. A stale pin holds or fails
before upload, including when both versions report the same public source.
A first legacy rollout remains on hold
until a qualified v2 checkpoint exists. Discovery uses Actions read access
and public HTTPS only. Activation still verifies the live Worker version.

The run retains `public-demo-preflight-<run>-<attempt>` with `decision.json`
and any completed recheck or verification evidence. A missing or expired
checkpoint or stale Nightly produces a `hold`. If the checkpoint and candidate
share a source, preflight reports `already-served` only when their archive and
manifest hashes match and the anonymous public readback verifies the candidate's
source and version plus the exact `demo.json`, `version.json`, and `index.html`
bytes. It checks the public identity again after reading the files. A mismatch
or unavailable public observation holds before deployment. Invalid retained
bytes, a staging receipt in the checkpoint, or an operational failure
produce `error` and fail the job. A `promote` decision indicates that
the preflight passed. This workflow has no deployment step.

### Protected Worker rollout

A separate `public-demo-worker-rollout.yml` verifies the triggering GitHub
workflow ID before reading the exact successful CD-triggered main packaging
run. It downloads the decision for that attempt, the immutable package and
the verified channel receipt from its identified CD publication run. The
read-only job binds the receipt to the packaged source and digest, checks
them against current qualified Nightly, and runs the public gate on a
disposable origin. Manual packaging, a verification-only CD run, a packaging
hold or an out-of-date publication never enters the activation queue.

The workflow is disabled until the repository owner sets
`PUBLIC_DEMO_AUTOMATIC_ROLLOUT=true`. Configure the `public-demo` environment
with its required reviewers. Keep `PUBLIC_DEMO_WORKERS_TOKEN` scoped to
that environment and set
`PUBLIC_DEMO_WORKERS_ACCOUNT_ID` there. The job verifies configuration before
requesting approval and requires an explicit approval recorded by GitHub
before invoking the credentialed adapter. Approval covers the selected
preflight artifact and its immutable package.

Only eligible packages enter the bounded Worker queue. The serialized
workflow checks current Nightly and the served checkpoint before requesting
approval. An unchanged checkpoint reuses the original preflight. When a
preceding rollout advanced the checkpoint toward the candidate, one fresh
preflight can qualify the same archive, manifest and CD receipt against the
new rollback bytes. The reviewer sees the original and revised artifact IDs.
A superseded Nightly, an exact public readback for the approved candidate,
or an unverified checkpoint produces no deployment request. The check runs within the original
workflow run and does not enqueue another event.

The queue remains held through approval and activation. Activation downloads
the selected immutable evidence from its actual producer run, checks the CD
receipt again, and holds before upload if the checkpoint changed after review.
The upload binds the resulting Workers version to the archive, manifest and
reviewed Worker modules. Another live Nightly check precedes activation.
Rollout serializes changes to the demo Worker. After switching, it verifies
the public source and version and compares the served `demo.json`,
`version.json`, and `index.html` byte for byte with the verified archive.
It records an acknowledgement only after confirming the active transaction,
intent marker and direct predecessor again. Confirmed content mismatch uses
the adapter's ownership-checked rollback. An inconclusive read keeps the
durable intent available for reconciliation. The active origin is Cloudflare
Workers; Pages, Stable and registry aliases are separate.

An acknowledged promotion retains a new `public-demo-last-good-<sha>` bundle
and rollout evidence. Routine selection advances to that immutable receipt
when its run completes successfully and the public identity matches. A
rollback to a previously deployed source uses the receipt for the version
actually served. There is no repository-variable update in either path.

If traffic moves but the receipt is lost or its artifact producer fails, the
next preflight holds. An operator must reconcile the active Worker UUID,
archive and manifest hashes, and public stamp. Recover the genuine
acknowledged record and designate it as an immutable recovery seed, or
restore the previous verified checkpoint through the existing controlled
procedure. The [interrupted activation recovery procedure](public-demo-activation-recovery.md)
explains how to verify the original durable intent and recover separate
readback evidence. The first legacy migration still requires separate
qualification and an operator-provided seed.

### Retain an acknowledged checkpoint as evidence

Use **Retain acknowledged public demo checkpoint** on `main` when the original
acknowledged Workers promotion record still exists and that exact version is
serving the public demo. This legacy seed procedure requires completed,
first-attempt producers whose GitHub event heads and verified artifact sources
both match the served SHA.

A maintainer must separately authorize provisioning
`PUBLIC_DEMO_WORKERS_READ_TOKEN` with Workers Scripts Read for the configured
Cloudflare account and putting the byte-preserving base64 of the original
`promotion-record.json` in the `PUBLIC_DEMO_ACKNOWLEDGED_RECOVERY_RECORD` secret
in the protected `public-demo` environment. Hash the raw record bytes before
encoding. Keep both values in the protected environment.

Review the first-attempt dispatch in `public-demo` against these inputs:

| Input | Evidence |
| --- | --- |
| `source_sha` | Full commit of the currently served demo |
| `package_run_id` and `package_artifact_id` | First-attempt packaging run at the served SHA, with a successful packaging job and its exact, unexpired archive |
| `channel_run_id` and `channel_artifact_id` | Successful first-attempt historical Nightly CD at the served SHA and its exact, unexpired channel receipt |
| `promotion_record_sha256` | `sha256:<hex>` of the original acknowledged record |

The workflow checks main CI and artifact provenance, validates the original
archive and acknowledgement, and reads the active Worker deployment and public
identity and bytes. Only a passing run uploads the four unchanged checkpoint
files as `public-demo-last-good-<sha>` and logs the observed deployment and
digests. Its Cloudflare calls use GET. The workflow changes no traffic or
rollout configuration. Routine discovery continues to use approved rollout
runs. Review the recovery run and its immutable artifact ID before separately
approving a pin in `PUBLIC_DEMO_LAST_GOOD_ARTIFACT_ID`. The pin supplies the
rollback checkpoint to a later preflight.

```sh
CARBONPANEL_BUILD_PROFILE=demo CARBONPANEL_DEMO_SOURCE=<full-sha> \
  APP_VERSION=public-demo-local bash scripts/web-demo-build.sh
python3 scripts/public_demo_artifact.py nightly-receipt \
  --url https://carbonpanel.dev/version-index.json --output nightly.json
python3 scripts/public_demo_artifact.py package \
  --site web/carbon-panel/demo-build --output .public-demo/artifact \
  --source-commit <full-sha> --source-ref refs/heads/main \
  --ci-workflow ci.yml --ci-run-id <run-id> --ci-sha <full-sha> \
  --ci-event push --ci-ref refs/heads/main \
  --ci-status completed --ci-conclusion success \
  --nightly-receipt nightly.json
python3 scripts/public_demo_artifact.py validate \
  --artifact .public-demo/artifact --expect-source-commit <full-sha>
python3 scripts/public_demo_artifact.py archive \
  --artifact .public-demo/artifact --output .public-demo/public-demo.zip \
  --receipt .public-demo/public-demo-archive.json
python3 scripts/public_demo_artifact.py validate-archive \
  --archive .public-demo/public-demo.zip --receipt .public-demo/public-demo-archive.json
```

The focused tests are:

```sh
python3 -m unittest scripts.test_public_demo_artifact -v
node --test scripts/web-build-selector.test.mjs
```

## Retired build selector

The legacy `CARBONPANEL_PUBLIC_DEMO` selector is retired. Only
`CARBONPANEL_BUILD_PROFILE=demo` selects the demo aliases and the `demo-build`
output, in both `sveltekit.config.js` and `vite.config.ts`. An inherited legacy
value is ignored: `scripts/web-build.sh` unsets it and refuses the demo profile,
and `scripts/web-demo-build.sh` requires the demo profile and unsets the legacy
value. There is no remaining path that compiles demo modules into the ordinary
`web/carbon-panel/build` tree.

## CI identity

`package` no longer accepts a bare success flag. It requires the concrete
`--ci-run-id`, `--ci-sha`, `--ci-event`, `--ci-ref`, `--ci-status` and
`--ci-conclusion` values, validates them against `--source-commit`, and writes
the same object to `source.ci`. The public-demo workflow observes the pinned run
with `gh run list` for the exact SHA and passes those observed values; a missing,
mismatched or non-success run fails the package step. `validate`,
`validate-archive` and `recheck` apply the same check to the recorded object.

This is still a caller-supplied observation, not an independent live query inside
`package`: an offline first run cannot know a future CI run id, so the workflow
must have a completed, successful `ci.yml` push run for the exact main SHA before
it can package. If that run is absent, packaging is refused rather than recording
a generic success claim.
