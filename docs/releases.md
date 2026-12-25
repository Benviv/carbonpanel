# Releases and versioning

Carbon Panel uses Semantic Versioning 2.0.0. A **product release tag** is
`carbonpanel-vMAJOR.MINOR.PATCH[-alpha.N|-beta.N|-rc.N]`. The displayed version
and the immutable Docker tag are `MAJOR.MINOR.PATCH` with the same optional
prerelease suffix. The Git tag, SemVer, image tag and archive filename are
separate fields; tooling never infers a release from an arbitrary `v*` tag or a
filename. Plain `v*`, `mod-v*`, `docs*` and inherited tags are preserved as
historical refs in their own domains (see
[release history](release-history.md)). `v1.0.40` is the only verified
historical stable; `v3.0.0-alpha.1` was a GHCR-only preview. Prereleases are for
early testing and never move a stable alias.

- **Patch:** compatible fixes and maintenance.
- **Minor:** compatible new features.
- **Major:** incompatible operator or API changes that require migration.
- **Prerelease:** append `-alpha.N`, `-beta.N` or `-rc.N`; increment N for each published build.

## Release model

Use [Stable](https://carbonpanel.dev/docs/) for regular installations and
[Nightly](https://carbonpanel.dev/docs/nightly/) to try qualified builds from
`main`. Both `stable` and `latest` use the same tested Stable image on Docker
Hub and GHCR. Use an exact release version tag to select a release, or a digest
to pin the image bytes. Nightly can advance between Stable releases. Its docs
follow the exact commit and digest that passed promotion.

Maintain the current Stable minor line. Keep earlier releases available for
pinned installs and documented rollback. A previous line gets a maintenance
branch when there is a specific support need and a maintainer can own its
backports, validation and end date. An older-line exception must preserve the
newer Stable aliases. The current publisher requires an ancestor of `main`
with exact-commit main CI. A divergent branch needs an approved qualification
path before it can publish.

Review release readiness each month. Ship compatible fixes when they are
qualified and prioritize urgent security or regression patches through the
same gate. Group compatible features in a minor release. Use an optional
version-specific `-rc.N` prerelease for changes that benefit from wider
testing, especially an upgrade with data or configuration changes. An RC that
embeds its version has different bytes from the final release. Qualify the
final-version candidate before moving Stable.

### Mirroring published images

Install from `docker.io/carbonmine/carbon-panel` or
`ghcr.io/carbon-mine/carbonpanel`. Existing Docker Hub installations can still pull
from `docker.io/atharvnaphade/carbonpanel`. The mirror workflow copies the
same qualified digests to the Carbon Mine Docker Hub project. It verifies the public version index before
copying channel aliases. It requires a matching public release manifest before
adding a new version tag and refuses to replace a conflicting version tag.
Run **Mirror published Panel images** on `main` with `backfill=true` to copy
historical tags, including the legacy GHCR package at
`ghcr.io/athndev/carbonpanel` to `ghcr.io/carbon-mine/carbonpanel`.
If a legacy build tag is missing a source manifest, record the source error and
pass the exact `sha-<commit>` in `skip_ghcr_build_tag`. Keep the legacy tags
available for pinned installations. Verify public pulls and registry digests
on both namespaces before changing install or updater defaults.

Record the exact stage run, commit, OCI digest, download checksums and
qualification results before promotion. Use supported install paths and
disposable copies of representative existing installations for upgrade
and rollback evidence. Check GitHub Releases, both registries and the
deployed docs before announcing the release. Recover a partial publication
using the prior receipt and the pinned stage. See the [release model
research](research/release-models.md) for the comparison behind this policy.

## UPGRADE NOTES (from v1.0.40)

**2.0.1 is a MAJOR release.** An unchanged v1.0.40 configuration does not
upgrade cleanly. The Connect/HTTP wire contract and database schema are additive
and compatible; the breaks are in configuration and operating behavior. Back up
the database (db + wal + shm), configuration, worlds and backups, and rehearse on
disposable copies, before upgrading. Full evidence and the rehearsal record are
in [release-history.md](release-history.md#upgrade-notes--read-before-upgrading-from-v1040).

A recurring, read-only rehearsal runs in CI (`upgrade-rehearsal.yml`): weekly,
on PRs that change migration/config/release surfaces and on manual dispatch. It
runs two fail-closed cases on seeded disposable DB/world copies: the explicit
`v1.0.40` legacy baseline (pinned 35-table stable baseline and rollback; the
candidate count is derived from the real binary) and the current published
stable derived from the authoritative release record by the product version
contract, so the weekly check follows new stables without a hardcoded version.
Both use real `carbon-panel` binaries, require the historical model and
archive-import schema surfaces, and assert integrity, additive table growth,
row/world preservation, forced-failure refusal and both restore paths.
Exact artifact versions and SHA-256 digests are emitted in the job's evidence
report. This check is not a release approval gate: it grants no write scope,
touches no live world, host, tag, release or registry, and does not replace the
OIDC/PROXY migration go/no-go steps above. See
[ADR 0044](adr/0044-disposable-upgrade-rehearsal-ci.md).

1. **B1 — OIDC role mapping.** v1.0.40's `role_mapping: {}` example granted raw
   IdP group names directly. Current main uses raw claims only behind
   `auth.oidc.allow_raw_claim_roles` (default `false`) and refuses privileged
   names even then; the default `absent_claim_policy: deny` revokes OIDC roles.
   Add an explicit `auth.oidc.role_mapping` entry for every retained role,
   including admin, and verify a test sign-in before opening access. Setting
   `allow_raw_claim_roles: true` cannot restore a privileged raw-claim role.
2. **B2 — Explicit admin linking.** There is no implicit first-user admin.
   Keep a local administrator, explicitly link each admin's OIDC subject, and
   verify that an unlinked identity cannot gain admin.
3. **B3 — PROXY protocol trust.** PROXY v2 headers are trusted only from
   `proxy.trusted_proxy_cidrs` (default `[]` trusts nobody). Add every load
   balancer source CIDR and confirm real client IPs are preserved after upgrade.

The verified 1.0 rollback version is `1.0.40`. Version `2.0.1` introduced
the 2.x migration. See
[UPGRADE NOTES](#upgrade-notes-from-v1040) before upgrading from v1.0.40.

## Upgrade from 2.0.1 to 2.1.0

Before upgrading a 2.0.1 installation, pause server activity and make a
consistent backup of the panel database, configuration, server worlds and
backup directories. Use a SQLite backup or stop the panel before copying
database files. Keep the previous 2.0.1 image or archive available for rollback.

- **Retained BlueMap config:** An existing BlueMap module keeps its retained
  configuration. Recovery reuses retained configuration without rewriting it;
  review BlueMap's resource-download terms before changing
  `accept-download` in `modules/bluemap/config/core.conf`.
- **Map bounds and coverage:** World View opens saved Overworld terrain with
  adjustable coverage. Map bounds follow the selected map span and visible
  viewport; use Jump or coordinates to move outside the current view. Shared
  coordinate links open the same location for users with map access.
- **Backup and restore:** Take backups before upgrade and before world restore
  operations. Restoring a world invalidates old terrain sessions; reopen World
  View after restore to confirm the expected world revision and map bounds.
- **Rollback:** If 2.1.0 is not acceptable, stop the panel, restore the 2.0.1
  image/archive, and restore the pre-upgrade database/config backup on
  disposable copies first when data compatibility is uncertain. Preserve world
  and backup directories during rollback unless you intentionally restore them
  from backup.

Before changing a version convention, evaluate the public API — the Connect-RPC contracts, the HTTP
compatibility surface, CLI flags, the configuration schema and documented
operator behavior — against SemVer. `1.0.0` already defines that API; existing
published versions and Go module endpoints are never renumbered, retargeted or
unpublished. A tag identifies one source commit. Published releases and their
assets are not overwritten. Correct a bad release with a new version.
`web/carbon-panel/package.json` is a private workspace package, not a second
release-version counter. The earlier `carbonpanel-v2.0.0` tag is occupied at
`69ddb46d596aea8ed117a3dba6a1f63521572664` and stays at that commit.

## Version domains and promotion

Each artifact family owns a separate version domain. A published version is
immutable: its Git tag, release assets and image manifest are never moved.
`scripts/release.py` is the single source of truth for these rules and verifies
them in `scripts/test_release.py`.

| Domain | Tag/naming | Immutable identity | Moving aliases |
| --- | --- | --- | --- |
| Panel release | `carbonpanel-vMAJOR.MINOR.PATCH` | Full SemVer, `release-manifest.json` and its `image_digest` | `stable`, `latest` |
| Panel prerelease | `carbonpanel-vMAJOR.MINOR.PATCH-<alpha\|beta\|rc>.N` | Full prerelease version | None |
| Plain Go version / inherited panel tag | `vMAJOR.MINOR.PATCH`, `origin`, `rm` | Existing Git/Go proxy history; never a new publication | None |
| Module image | `mod-vMAJOR.MINOR.PATCH` | `mod-` version tag | `latest` |
| Documentation version | `docsMAJOR.MINOR.PATCH` | Historical docs tag; no trigger | None |
| Managed node runtime (reserved) | `runtime-vMAJOR.MINOR.PATCH` | Full version and digest; no workflow yet | `MAJOR.MINOR` only on explicit promotion |
| Development build | no version tag | OCI digest and platform revision labels | `nightly` |

Prereleases keep their full immutable version without moving the Stable aliases.
A Stable release publishes its immutable full version first,
then its documented moving aliases. Tag names are derived in that promotion
order by `scripts/release.py image-tags`; the GitHub release is exposed only
after both registries serve a complete multi-architecture index.

An explicit product publication holds ONE global, non-cancelling
**workflow-level** concurrency group, `pages-deploy`, across the
**entire** flow — immutable image publish, GitHub release/`latest`, and moving
alias promotion. This is the SAME shared lock used by the CD channel transaction
and the docs-only publisher: every Pages write and every moving-alias write is
serialized through it, so a stable alias cannot move while a docs/CD writer holds
the Pages slot. The lock is not released between phases, so two versions cannot
interleave phases. `queue: max` preserves up to 100 waiting jobs or runs, with
one running publisher. When the queue is full, GitHub cancels additional
requests. GitHub orders waiting work by lock arrival. Alias decisions still
require live preflight inside the lock, including the checks for older or
out-of-order candidates. Inspect the existing run before retrying a dispatch.
Build-only rehearsals, tag pushes and pull requests use per-run staging keys.
[GitHub Actions concurrency](https://docs.github.com/en/actions/how-tos/write-workflows/choose-when-workflows-run/control-workflow-concurrency).

Moving aliases (`latest`, `MAJOR.MINOR`, module `latest`) are conveniences, not
reproducible references. Consumers that need reproducible rollbacks pin the full
version or the `sha256:` digest in `release-manifest.json`. Before dropping or
retargeting an established alias, announce a migration window and leave the old
alias in place for that window. Do not invent aliases or move them on a
speculative classification. The managed node-runtime naming is reserved for a
future artifact; no workflow or registry destination exists for it today.

## Downloads

Download an archive from [GitHub Releases](https://github.com/carbon-mine/carbonpanel/releases).
The five targets are Linux amd64/arm64, macOS Intel/Apple Silicon, and Windows
amd64. The [Stable documentation](https://carbonpanel.dev/docs/) shows the
published channel version. Archive names follow the SemVer field (for example
`v2.1.0` for `carbonpanel-v2.1.0`):

```text
carbon-panel_v2.1.0_linux_amd64.tar.gz
carbon-panel_v2.1.0_linux_arm64.tar.gz
carbon-panel_v2.1.0_darwin_amd64.tar.gz
carbon-panel_v2.1.0_darwin_arm64.tar.gz
carbon-panel_v2.1.0_windows_amd64.zip
```

Every archive contains `carbon-panel`, `carbon-storage` (with `.exe` on
Windows), the embedded web interface, `config.example.yaml`, both license
files, a short installation guide and `BUILD-INFO.json`. The Go binaries use
the pure-Go SQLite driver and do not require a system SQLite library. Docker
is still required to run Minecraft servers. The archives are unsigned portable
programs, not installers.

The release also includes `openapi.yaml`, `release-manifest.json`, and
`checksums.txt`. The manifest records the source commit, archive hashes and
multi-architecture Docker image digest. Both command-line tools support
`--version` without starting the service or loading configuration.

Download `checksums.txt` beside the archive and verify before extracting. The
concrete commands below use the current stable 1.0.40 asset names — the files
you can actually download today. A future release uses the same pattern with
its own version:

```sh
# Linux; verifies whichever listed files you downloaded.
sha256sum --check --ignore-missing checksums.txt
# macOS: compare this output with the matching line in checksums.txt.
shasum -a 256 carbon-panel_v1.0.40_darwin_arm64.tar.gz
```

```powershell
# Windows: compare this hash with the matching line in checksums.txt.
Get-FileHash .\carbon-panel_v1.0.40_windows_amd64.zip -Algorithm SHA256
```

Checksums detect changed downloads; they are not a code-signing certificate.
Back up the database and configuration before upgrading. Preserve worlds and
data directories, and use the example configuration as a reference rather than
overwriting the existing configuration. See the
[installation guide](https://carbonpanel.dev/docs/getting-started/docker-compose/).

## Container channels

Pull released images from [Docker Hub](https://hub.docker.com/r/carbonmine/carbon-panel)
or [GitHub Container Registry](https://github.com/orgs/carbon-mine/packages/container/package/carbonpanel).
The release manifest records the tested multi-architecture digest. The
[mirror workflow](#mirroring-published-images) propagates the version and
channel tags to the Carbon Mine Docker Hub project.

The publication tool takes the Docker Hub source namespace explicitly and
derives the GHCR package from the lowercased `GITHUB_REPOSITORY`. Docker Hub
uses a personal access token stored in repository secrets. GHCR uses the
workflow's short-lived `GITHUB_TOKEN` with package-write permission.

| Tag | Registry | Meaning |
| --- | --- | --- |
| Exact release version, such as `2.2.0` or `2.3.0-rc.1` | Docker Hub + GHCR | Immutable image for the published app release |
| `stable`, `latest` | Docker Hub + GHCR | Moving aliases for the same qualified Stable release |
| `nightly` | Docker Hub + GHCR | Most recent qualifying build of `main` |

A published prerelease keeps its exact version tag and leaves both Stable aliases
alone. Development builds publish no commit, date, or branch tags. Existing
short version aliases are historical. Keep the untagged platform manifests and
attestations referenced by released images. GHCR may also expose an OCI
referrers fallback tag when a published artifact, such as the Proxmox CT, needs
it for discovery. Module images have their own publishing workflow.

## Nightly development channel

Nightly advances from accepted successful main push CI runs. A native schedule
provides catch-up, and an explicit trusted `workflow_dispatch` with
`nightly=true` uses the same qualified transaction. Automatic writes require
`NIGHTLY_SCHEDULE_PUBLISH=true`. The recovery hold disables automatic promotion.

Buildx exports an authorized candidate to GHCR by OCI digest before the
transaction. Verification-only runs build without a registry export. The
transaction independently reads the root and both Linux platform configs by
digest, checks each OCI revision against the pinned commit, and rechecks current
main and exact-commit CI before moving `nightly` in both registries. Signed-in
operator strings or descriptor annotations alone cannot establish the image
identity. Current main, prior alias identity, and staged Pages evidence must
agree before the move. The manual historical reuse option also requires
verified pinned evidence.

## OSS-413 verified channel promotion

Every docs and OCI channel move is gated on an EXACT source revision pinned
read-only from trusted `refs/heads/main` (full 40-hex commit) plus a successful
exact-commit main CI result. OCI moves additionally require one verified
multiarch digest and matching `org.opencontainers.image.revision` in both
Linux platform configs. Stable qualifies the exact version in Docker Hub and
GHCR. Nightly qualifies the staged GHCR digest and confirms both registries
after advancing its alias. Docs moves additionally require the built
site's schema_version 3 two-channel contract (`Stable` and `Nightly` only, no
`1.0.39`/`3.0.0-alpha.1` doc snapshots, full-SHA `/commit/<sha>` links) and
exact site build validation, so stale docs cannot mask a candidate. A tag ref,
short SHA, unknown/single-arch/mismatched registry or stale contract fails
closed with zero writes.

A channel move is ONE qualified transaction, not an alias write: pin the exact
source revision and qualified stage, reject older/out-of-order candidates
against the active receipt, qualify the immutable image and stage the exact docs
artifact, deploy a candidate docs build and confirm its PUBLIC marker over HTTPS
before moving aliases, then deploy the final docs and confirm both registry
aliases and the live marker/dropdown agree on the same revision and digest. A
full receipt records the revision, both digests, before/after alias state, docs
artifact hash, public marker URLs/status, run IDs and timestamps. The Nightly
receipt hashes the served version index and uses fresh observations of both
public aliases after the final site deployment. Retry uses the
exact staged digest, never a rebuild or blind alias move; partial failure
reconciles or rolls back to the prior verified receipt.

A Nightly rebuild can produce a different digest for a commit already in use.
If both registry aliases and the live docs marker still match the verified
receipt, the transaction reports `already-bound` after rechecking main and
its CI result. It skips the Pages probe, alias changes and rollback. The
existing receipt remains authoritative. The build can still stage an untagged
digest in GHCR, and the separate mirror workflow can repair drift.

`nightly` advances on each successful main on both registries at one digest and
produces NO GitHub Release. No redundant `rolling` channel is added — the user-
facing `nightly` alias and the existing supported release aliases are sufficient.
Nightly revision belongs in the published artifact/marker and the receipt only;
no mutable Nightly state is committed to main, which would self-trigger CI.
Canonical `carbonpanel-v*` builds stay immutable. A reconciliation run re-verifies
and repairs drift. The `stable` alias moves only from the verified stable digest
observed in both registries and bound to the public docs revision. `latest`
follows the same release and is advanced with `stable`.

**Selecting the next Stable.** The classified catalog records the selected
`next_stable` identity, its minor alias and its MAJOR migration boundary.
The occupied product tag `carbonpanel-v2.0.0` stays at its recorded Git
commit. The inherited plain tags `v2.0.0` and `v2.0.1` retain their
historical provenance. For `carbonpanel-v2.0.1`, the workflow renders the
canonical and versioned guides and checks both OpenAPI documents against
2.0.1. It also checks the Nightly schema against the verified Nightly commit.
The private download draft is complete before moving channel aliases.
Rerunning failed jobs uses the original staged OCI archive and checks every
existing immutable reference before copying to an absent registry.

No legacy alias-write step remains in any workflow: Nightly and Stable aliases
move only inside the qualified transaction. A stable release binds its exact
target version, both registry digests and the deployed public docs marker
together before GitHub release creation. Rollback runs under `always()` with
explicit outcome checks, restoring both aliases and docs to the prior verified
receipt; retry resumes that exact digest. Offline fixtures inject a second-
registry write failure and a final-probe failure to prove the invariant.

Rollback uses the separately verified prior receipt captured before any write, never the candidate receipt, and redeploys the exact prior docs bytes from a distinct Pages artifact (byte hash checked). When the Pages artifact of the last successful deployment is no longer retained, the Nightly transaction rebuilds the prior docs from that deployment's exact commit and compares them with the live site, as the docs-only lane does; the result is a reconstruction, and a deployment that published a probe or rollback artifact is never rebuilt this way. The stable gate consumes observed dual-registry digests and compensates a failed alias write; older release targets without the trusted gate script are refused explicitly.

The verified current Docker Hub nightly baseline (`sha256:ecc89ba9…`, commit
`d8597d4e…`) is a fact about today's registry, not a mandatory first revision.
It seeds nightly only through a bounded, recorded bootstrap that re-verifies
dual-registry parity and a matching docs marker; no shipped workflow supplies
`--bootstrap`. All channel and docs moves share ONE fixed non-cancelling
publication lock (`pages-deploy`, `cancel-in-progress: false`); no job nests a
second group and no workflow dispatches another publisher that takes the same
lock. A manual/site-only `landing.yml deploy=true` dispatch may publish ONLY an
already-active exact channel source from the receipt, never originate a new
promotion. Each move is digest-anchored and bound to the previously verified
digest and commit: an
ancestor check refuses stale/out-of-order moves, an alias already at the target
is an idempotent no-op, a partial move converges, and a candidate that loses
qualification rolls back to the previous verified digest. No immutable tag is
overwritten and no tag is deleted. See ADR 0052.

The trigger/tag-name patterns behind these channels follow the dated primary-
source research note `container-image-stable-rolling-channels-2026-11-20.md`:
Docker branch/tag/schedule examples and tag/label patterns, GitHub's
release-published and release-branch examples, and Grafana's moving `:main` tag
refreshed after each successful main build alongside immutable per-build tags.
`latest` is the omitted-tag default and a documentation convention, not an
implicit stability contract. The corrected Docker tags/labels guide URL is
`https://docs.docker.com/build/ci/github-actions/manage-tags-labels/`.

The GitHub container package links to the source repository, so it appears in
the repository's Packages sidebar. Verify visibility after first publication;
if the package is private, an owner can make it public in Package settings.
Later versions retain the package's visibility. This does not change repository
permissions or require a saved package token: publishing uses the workflow's
short-lived `GITHUB_TOKEN` with package-write permission.

GitHub omits prereleases from the repository homepage's latest-release card.
Alpha downloads are available on the Releases page and through the README's
Releases link; they remain correctly marked as prereleases.

## Maintainer workflow

1. Update the changelog and upgrade documentation for shipped changes. Merge the
   intended commit and wait for **Continuous Integration** on main to succeed.
2. Open **Actions → Carbon Panel Release → Run workflow**. Enter the canonical
   product tag (for example `carbonpanel-v2.0.1`) and the exact commit (or
   `main`). Leave **publish** off for a complete build and verification
   rehearsal. The rehearsal creates no tag or release and pushes no image; its
   downloads are retained as workflow artifacts.
3. Inspect all five native archive jobs, the image assembly job and the
   `verified-release-downloads` and `verified-release-oci` artifacts. For a
   Stable release, finish operator qualification with these retained bytes.
   Open `stage.json` in the `qualified-stable-stage` artifact. Set **staged_run**
   to its run ID and **expected_digest** to its digest. Dispatch the workflow
   on main with the same product tag and exact commit and enable **publish**.
   Stable uses those original archives and OCI index. Publication also requires a trusted `refs/heads/main` dispatch ref and exact-commit main CI,
   verified read-only by `verify-publication-ref`.

Pushing a `carbonpanel-v*` tag — like a branch push, a pull request, a CI run, a
plain `v*` tag, a documentation tag or a rehearsal tag — only stages, builds and
verifies. It never writes to a registry or a GitHub release. `mod-*` tags belong
to the separate module workflow. The publication decision is made by
`publication_allowed()` in `scripts/release.py` and requires an explicit
`workflow_dispatch` with **publish** on and a canonical product tag; inherited,
source-only, preview, name-collision and unclassified tags are rejected. Before
a requested publication, a fail-closed preflight confirms that Docker Hub and
GHCR credentials are present; staging and rehearsals neither need nor read them.

Publication refuses invalid versions, verification/test namespaces, unverified
or stale commits, moved tags, already-published versions and a second,
conflicting image digest for the same version. Module images use the same
boundary: a `mod-*` tag push builds without pushing, and publication requires an
explicit dispatch with the module version. Main CD owns the `nightly` alias.

The frontend and API schema are generated once with pinned tools. The checked-in
Go and TypeScript RPC sources are the same sources verified by main CI; schema
generation writes separately rather than replacing those licensed source files. Native
runners build each target and exercise both binaries' version commands and the
database with release settings. Archive ordering, ownership and timestamps are
normalized; the commit timestamp supplies `SOURCE_DATE_EPOCH` and the embedded
build date. Cross-OS archives are assembled into a complete set before any
GitHub release is public. The image contains the exact tested Linux binaries;
both architectures must be retrievable from both registries before publication.

Only after all of those steps pass does the workflow create or resume a draft,
upload and verify its complete local asset set, and publish it with generated
pull-request notes. A failure before publication leaves no public partial
GitHub release. Retrying an unpublished draft is supported; published versions
require a new tag. GitHub release publication does not send a Discord message.

## Scope of staged-tag safety and pending channel opt-in

Staging a tag guarantees no registry or release write, but it says nothing about
how current the target is. A `carbonpanel-v*`, `v*` or `mod-*` tag can point at
**old commits**; a tag-triggered workflow checks out that tag's target and
reflects that commit's history and configuration. A green staging run is not
proof that current `main` was verified, and the dispatch `revision` input is a
convenience, never the trusted publish gate. The authoritative gate is
`publication_allowed()` plus `verify-publication-ref` (trusted main ref) together
with a successful `ci.yml` run for the exact published commit.

Main `edge` publication and website/Pages effects belong to `cd.yml` and the
site workflows. An ordinary main merge now only builds and verifies: Docker Hub
`edge`/`sha-*` publication requires `workflow_dispatch` with `push=true`, and
Pages deployment requires `workflow_dispatch` with `deploy=true`. Both gates
also require a real successful push CI run for the exact dispatch commit (verified
read-only by `verify-main-ci`, including ancestry of `main`) and a trusted
`refs/heads/main` dispatch ref. An operator checkbox is never treated as CI
evidence; tags, feature refs, blank refs, PRs and dry runs are refused regardless
of any input. The CD job pins the checkout to the verified event SHA (or the CI
run's head SHA for `workflow_run`), fetches full history for ancestry, asserts the
actual HEAD matches, and derives tags and provenance from that same SHA.
Verification uses per-SHA cancellable concurrency groups, while opted-in
publication uses a fixed channel-wide, non-cancelling group (`cd-publish-edge`
and `pages-deploy`) with no SHA. Different commits therefore serialize on the
moving `:edge`/Pages destinations, and routine builds cannot cancel an
in-flight publication. The workflows are not disabled — they still build and
validate on their normal triggers.

IndexNow compares the previous deployed Pages commit with the new publication.
It submits changed public URLs after a successful site deployment. A build
without a verified previous deployment skips the notification. See
[Website discoverability](website-discoverability.md) for the public crawl contract.
These scoped gates still need release-auditor review before held product merges
are unblocked; until that review, product merges stay held.

## Historical tags and migration

All 84 inherited tags are classified with first-party evidence in
[release history](release-history.md) and [release-history.json](release-history.json).
The product prefix and that catalog are the only channel discovery mechanism;
`upstream-identical`, `upstream-name-collision`, `carbonpanel-published-stable`,
`carbonpanel-source-only`, `carbonpanel-legacy-preview`, `historical-component`
and `unknown` are separate from the tag's version domain and provenance. The
1.0 rollback line stays at `1.0.40`. The planned `carbonpanel-v1.0.40` alias
points at the original peeled commit without a duplicate GitHub release; the
GHCR-only `3.0.0-alpha.1` preview and the `v3.0.0-beta.4` cross-repository name
collision are recorded, not republished. No registry alias, ref or release is
changed by the policy PR.

## Recover an interrupted publication

Open the original Carbon Panel Release run. Re-run failed jobs in that run
when GitHub retains its successful build jobs and artifacts. This preserves
the tested native archives and OCI index. The final job checks both registries,
the public docs and each download before reporting success.

If Stable channel changes started and the original run ended before the draft
became public, dispatch **Recover interrupted Stable publication** on `main`.
Set `release_run` to the original numeric run ID. The workflow uses the
transaction journal and both Pages archives retained for 30 days. It checks
the current draft, previous public release, exact main CI, both immutable OCI
indexes and the active Pages deployment. It recovers each owned alias and
re-deploys the retained prior site as needed, then verifies the public bytes.
A conflicting release, deployment or alias requires investigation. If the
release is already public, retry its failed verification from the original run.

The publisher verifies exact-commit CI, tag identity, the complete download set,
local checksums and GitHub's uploaded asset digests before exposing the release.
It resolves drafts by their stable release ID; GitHub's by-tag REST endpoint
does not return unpublished drafts. Existing public releases remain immutable
under the tool's policy and require a new version for further changes.

A **resume** is stricter than an identical tag digest. The operator must supply
the verified `sha256:` image digest, and the exact Git tag must resolve to the
intended source commit. The tool then reads the existing release's
`release-manifest.json` asset and requires its version, source commit, revision
and image digest to match the requested release. Equal registry digests and
platform counts alone are never sufficient; unknown or mismatched provenance
refuses before any alias moves.

## Docker Hub repository description

The public Docker Hub `full_description` is owned by
`.github/workflows/dockerhub-description.yml`, not by image publication. It is a
byte-bounded Docker-focused view generated from `README.md` sections and the
published Stable identity in `docs/version-index.json`; the generator
(`scripts/dockerhub_description.py`) fails rather than emit a body over Docker
Hub's 25,000 UTF-8 byte limit. The workflow reconciles on affected main merges,
once daily, after a successful Stable release run and on manual
`workflow_dispatch` recovery, then verifies the public body by reading it back
from the unauthenticated Docker Hub API. It joins the same non-cancelling
`pages-deploy` concurrency group as Stable/CD publication, so a description
PATCH cannot interleave with a docs or moving-alias write.

A Stable promotion only has to update the version contract
(`docs/website-source.json`, regenerated `docs/version-index.json`). Do not add
a second Stable version to `docs/dockerhub-description.json`. Production
generation reads the **live published** version index and fails closed if it is
unavailable or older than the checked-in baseline: a temporary docs outage or a
pre-promotion identity can never put an obsolete Stable on the public page.
Offline fixtures may opt into the baseline explicitly. Before advertising a
Stable, the generator also requires a non-draft Stable release manifest and the
verified `:latest` digest/revision in both registries; a partial promotion or an
unavailable provider leaves the last published body untouched. A main-head guard
prevents an in-flight scheduled run from reverting a newly promoted Stable, and
CD/release no longer write the description. Both the README and the derived Hub
body describe the two channels: `:latest` follows controlled, tested Stable
releases and an immutable version tag pins one exactly, while `:nightly` follows
qualified main builds as a preview that may contain changes ahead of Stable. The
Stable and [Nightly](https://carbonpanel.dev/docs/nightly/) documentation routes
are published in the version index.
The immutable product tag, image and exact draft downloads remain available
after recovery. Use the verified digest and original artifacts for subsequent
qualification and promotion.
