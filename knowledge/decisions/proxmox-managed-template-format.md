---
type: Decision
title: Native AMD64 Proxmox managed template format
description: A signed archive preserves Canonical rootfs records and stages the two managed node tools for native unprivileged Proxmox import.
status: stable
owners: [oss-runtime]
code_refs:
  - packaging/node-lxc/proxmox_template.py
  - packaging/node-lxc/node_lxc_artifact.py
  - packaging/node-lxc/tests/test_node_lxc.py
sources:
  - title: Native template build and verification
    resource: ../../packaging/node-lxc/README.md
  - title: ADR 0036 unprivileged LXC node template
    resource: ../../docs/adr/0036-node-lxc-template.md
---

A v1 directory walk cannot attest the source tar records, such as usrmerge
links, numeric ownership or extended metadata. The native import path uses a
separate v2 archive and retains the upstream POSIX tar records byte-for-byte.
It drops exactly the eight qualified static character devices. All members are
inspected without extracting files on the build host. Input bytes are verified
with Canonical's signed pins and the operator signature binds the derived bytes,
SBOM and the two tools' digests and recorded shared Git revision.

The archive adds executables only. The operator qualifies runtime capabilities,
provisions the private daemon and enrolls using the shared managed-node contract
after boot. Native import, boot and runtime acceptance remain separate checks.
