# Unprivileged LXC / Proxmox rootfs artifact lane (OSS-378)

This directory builds and qualifies the **rootfs template artifact** for a
Carbon Panel managed node running inside an **unprivileged LXC** container on
Proxmox VE. It is a sibling of the host-native, dedicated-VM and portable
installer lanes and shares the common enrollment/control contract of
[ADR 0019](../../docs/adr/0019-node-control-contract.md). **Nothing here forks,
redefines or re-implements that contract.**

> **Qualification scope.** The upstream pins in `config/provenance.json` are
> **real, immutable, dated Ubuntu 24.04 rootfs artifacts** verified against a
> GPG-signed `SHA256SUMS` (see [retrieval evidence](qualification/RETRIEVAL-EVIDENCE.md)).
> The v1 directory bundle has offline fixture coverage. The native AMD64 v2
> template can be built and verified offline from the pinned upstream bytes.
> Import, boot and managed runtime evidence require a [designated disposable
> Proxmox fixture](qualification/QUALIFICATION.md).

## Why a separate lane

An unprivileged LXC guest shares the host kernel with every other container
and needs nested user namespaces, cgroup-v2 delegation and `/dev` nesting for a
rootless captive Docker daemon. That is a materially different isolation and
host-prerequisite story from the dedicated VM lane, so the mode is documented
separately in [docs/node-lxc-mode.md](../../docs/node-lxc-mode.md). The
decision is recorded in
[ADR 0036](../../docs/adr/0036-node-lxc-template.md).

## Contents

| Path | Purpose |
| --- | --- |
| `node_lxc_artifact.py` | Cross-platform CLI implementing build, verify, signed-archive end-to-end verification, fail-closed boot/import qualification, capability gate, first-boot identity, volume import/backup/restore and staged upgrade/rollback |
| `build-rootfs.sh`, `verify-artifact.sh`, `validate-provenance.sh` | Reproducible build, fail-closed verification and provenance-profile validation entry points |
| `qualification/RETRIEVAL-EVIDENCE.md` | Exact dated upstream URLs, digests, GPG signature evidence and retrieval method |
| `qualification/SIGNED-ARCHIVE-EVIDENCE.md` | End-to-end download, byte rehash, GPG verification and canonical layout/metadata results for both architectures |
| `qualification/QUALIFICATION.md` | What is qualified, and the precise external guest-boot blocker |
| `capability-gate.sh` | Read-only nested-runtime capability gate; refuses unsupported hosts with exact reason codes |
| `first-boot-identity.sh` | Unique first-boot node identity and digest-only ADR0019 enrollment bundle |
| `volume.sh`, `upgrade.sh` | Persistent volume import/backup/recovery and artifact upgrade/rollback |
| `config/provenance.json` | REAL artifact profile: dated immutable upstream pins, signed-checksum evidence and platform matrix |
| `config/provenance.fixture.json` | SYNTHETIC fixture profile only; never usable for an artifact claim |
| `fixtures/rootfs-minimal/` | Synthetic, credential-free rootfs tree used by offline builds |
| `fixtures/capability-*.json` | Supported and unsupported host capability snapshots |
| `tests/test_node_lxc.py` | Offline and fail-closed qualification suite (including real-GPG signed-archive and read-only readiness checks) |
| `run-fixtures.sh` | Runs the suite with no host, network, root or live daemon |

## Native AMD64 Proxmox template

`build-proxmox-template` uses the same offline input directory as
`verify-signed-archive`. It verifies the pinned Canonical rootfs and matching
LXD metadata before assembly. It copies the retained upstream tar records
verbatim, including links, ownership, modes and PAX extensions. It omits exactly
the eight static character devices refused by unprivileged Proxmox extraction.
Proxmox LXC supplies `/dev` at boot. Archive inspection uses POSIX paths and
never extracts members on the build host.

Build the two Linux/AMD64 binaries with the repository-pinned Go toolchain in a
clean checkout that emits Git build metadata. A Go build in a linked worktree
can omit that metadata. Use a clean local clone if that occurs.

```sh
mkdir -p "$node_bin_dir"
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -buildvcs=true \
  -o "$node_bin_dir/" ./cmd/carbon-node ./cmd/carbon-node-installer

python3 packaging/node-lxc/node_lxc_artifact.py build-proxmox-template \
  --signed-archive-dir "$signed_source_dir" --node-bin-dir "$node_bin_dir" \
  --out-dir "$new_template_dir" --version "$version" \
  --sign-key "$operator_signing_key" --public-key "$trusted_public_key"

python3 packaging/node-lxc/node_lxc_artifact.py verify-proxmox-template \
  --artifact-dir "$new_template_dir" --expect-version "$version" \
  --public-key "$trusted_public_key"
```

The version is in the `runtime-vMAJOR.MINOR.PATCH` domain. The builder checks
both tools' architecture, package names and matching clean Git revision in Go
build metadata. A signed `manifest.json` binds the operator-supplied executables,
their recorded revision, the pinned upstream digests, `rootfs.tar.gz` and the
SBOM. Verify the signature, archive bytes and layout before using the archive in
native `pct create` with `--unprivileged 1`. The manifest's
binary metadata records input provenance. It does not independently reproduce
someone else's build. The original v1 directory commands continue to read
v1 bundles and remain the format for their current volume and upgrade flows.

The template adds `carbon-node` and `carbon-node-installer` in `/usr/local/bin`.
Operators qualify runtime prerequisites, set up the private daemon and enroll
using the existing managed node workflow after boot. The archive adds no
enrollment credential, enabled service or nested Docker installation.
ARM64 native templates and publication are outside this artifact path.
[Managed node installer](../../docs/node-installer.md)

## Verification gates

- **Two provenance profiles.** `config/provenance.json` is the real artifact
  profile; `config/provenance.fixture.json` is synthetic and used only with
  `build --fixture`. `validate-provenance.sh --expect-profile artifact` accepts
  the real pins and refuses synthetic profiles, placeholder digests, unverified
  digests, missing signature evidence and moving/undated URLs. A fixture build
  refuses the artifact profile and vice versa.
- **Signed upstream archive.** `node_lxc_artifact.py verify-signed-archive`
  verifies the real dated release in an owned disposable path: it refuses
  synthetic/placeholder/moving-URL pins, checks the staged control-file digests,
  verifies the detached GPG signature of `SHA256SUMS` against the pinned key
  fingerprint, matches the signed sum to the pin, rehashes the **full downloaded
  root and LXD tarballs**, checks the pinned content length, and inspects the
  usrmerged `os-release` and LXD `metadata.yaml` for Ubuntu 24.04 and the
  requested architecture. `--fetch` performs the direct HTTPS GET first. Real
  byte-level results for amd64 and arm64 are in
  [SIGNED-ARCHIVE-EVIDENCE.md](qualification/SIGNED-ARCHIVE-EVIDENCE.md); this
  is not boot evidence.
- **Pinned provenance.** A fixture build accepts a source tree only when its
  canonical digest equals the pinned `fixture.manifest_sha256`. An artifact build
  requires `--base-tarball` whose canonical sha256 matches the dated image's
  `expected_sha256` from the signed upstream `SHA256SUMS`. Canonical digests and
  sizes normalize CRLF to LF, so the pin is identical on a Linux (LF) and
  Windows (CRLF) checkout; the same normalization covers `SHA256SUMS` and the
  detached signature.
- **Supported platform/version matrix.** `--platform` must be present in
  `platform_matrix`; versions use the reserved `runtime-vMAJOR.MINOR.PATCH`
  domain from ADR 0033 and are checked explicitly.
- **Checksums.** Every payload file plus `manifest.json` is listed in
  `SHA256SUMS`; verification recomputes all of them and refuses on any mismatch.
- **Signing.** An operator-supplied RSA key produces a detached SHA-256
  signature embedded in `signature.json`. Verification requires a public key
  and refuses unsigned artifacts, stale signatures, wrong keys and unsupported
  algorithms. Keys are never stored in the artifact or this repository.
- **SBOM.** A CycloneDX 1.5 document pins every component by purl, version and
  sha256 and binds the artifact payload digest. Verification refuses a missing,
  invalid, empty or non-binding SBOM.
- **No secrets in the template.** A content/field scan refuses private-key PEM
  markers and secret/token/password fields in both the source and the built
  artifact and in first-boot enrollment/identity metadata. The node's private
  key and enrollment secret are created at boot under `secrets/` on the
  persistent volume with mode `0600` and never enter the template.
- **Capability gate.** Unsupported hosts are refused with explicit reason
  codes (privileged LXC, user namespaces disabled, cgroup v1, missing
  controllers or MAC profile, missing `/dev/fuse` or `/dev/net/tun`, nested
  runtime not attested, visible host Docker socket/data root). The gate is
  read-only and never changes global host configuration.
- **Persistent data.** Import/backup restore verify checksums and signatures,
  reject path traversal and refuse to overwrite a non-empty volume unless the
  recovery action is explicit. Backups are controller-owned encrypted storage
  and legitimately contain the volume identity key; this is declared in
  `backup.json` and is distinct from a provisioning artifact.
- **Upgrade/rollback.** Artifacts are staged into two slots. An invalid or
  unsigned artifact is refused before any state change; rollback only switches
  to a verified previous slot.

## Run

```sh
sh run-fixtures.sh
```

The suite checks signed upstream evidence and fail-closed Proxmox readiness.
`boot-qualify` verifies real signed upstream archive bytes in an owned
disposable path, checks Proxmox prerequisites without launching guest
management tools, and reports the block on guest qualification in JSON. The
manual workflow `.github/workflows/lxc-boot-qualification.yml` uploads that
report. See [signed-archive evidence](qualification/SIGNED-ARCHIVE-EVIDENCE.md)
and [qualification status](qualification/QUALIFICATION.md).
