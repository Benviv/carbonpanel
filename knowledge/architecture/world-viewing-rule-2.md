---
type: Architecture
title: "Map viewing — Rule (part 2)"
description: "Managed BlueMap install and private discovery share one node eligibility"
status: stable
owners: [oss-runtime]
code_refs: [proto/carbonpanel/v1/worldview.proto, internal/worldview, internal/bluemapdiscovery, internal/bluemapsetup, internal/rpc/services/module_bluemap.go, third_party/bluemapweb, web/carbon-panel/src/routes/worlds, web/carbon-panel/src/lib/components/worldview]
sources:
  - title: Parent concept
    resource: world-viewing.md
  - title: Installed BlueMap discovery
    resource: ../../docs/adr/0040-bluemap-installed-module-discovery.md
  - title: World View operations
    resource: ../../docs/world-viewing.md
---
Managed BlueMap install and private discovery share one node eligibility
check. It accepts legacy controller aliases and enabled registered nodes
marked local in persisted state. Discovery uses the controller Docker client,
checks the server's current node assignment and opens only its confined storage.
Managed startup holds the server transition through its bounded Docker call
and terminal state write. Manual Start, Restart, Recreate and managed updates
share that lease and recheck node eligibility. Async recreation keeps the lease.
Only the guarded installer sets the persisted managed marker. Module metadata
updates preserve that decision. A canceled post-create write records the known
container ID and stopped state so a later Start can reuse it.

Fresh managed BlueMap maps point to the mounted save root `/app/world` and
supply the explicit dimension key separately. BlueMap resolves the dimension
folder from that pair. The installer preserves retained config files.

Fresh managed installs seed one checksum-verified webapp into an absent webroot
and publish `index.html` last. Staging and existing target directories must
support exclusive hard links. A private quarantine under staging receives live
probes and seeded rollback files before inode and content checks permit removal.
The original path is recorded before moving it. Retry checks that record and
retains unresolved operator files in staging. Rollback leaves directories in place.
Server-owned phases resume
verified files and first container creation or start with renewed authorization.
Adoption records the verified first container ID and observed status atomically.
Once setup settles, clearing the container ID does not reopen the first-install phase.
World View offers recovery from the scoped ModuleService projection. A created
first container without a lifecycle transition is stopped, so a crash does not
leave the view waiting for an installer that exited.
Provisioning and discovery require
the paired immutable v5.29 image and effective writable web bind. Stored
managed bind sources use controller paths and translate once for the daemon.
Recreate can remove an unrecorded incompatible container only with verified
ownership and retains its volumes. Start and recreation refuse altered or
incomplete seeded assets. Retained configs, retained webroots
and adopted modules keep their previous behavior. See
[ADR 0048](../../docs/adr/0048-bluemap-asset-routing-and-csp.md).
