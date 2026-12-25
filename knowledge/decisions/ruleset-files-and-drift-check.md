---
type: Decision
title: Ruleset files and drift check
description: Record the active GitHub rulesets as files, apply changes only in the repository's settings, and report drift with a read-only scheduled check.
status: stable
owners: [oss-runtime]
code_refs:
  - .github/rulesets
  - .github/workflows/ruleset-drift.yml
  - scripts/check_rulesets.py
  - scripts/test_check_rulesets.py
sources:
  - title: GitHub REST API for repository rulesets
    resource: https://docs.github.com/en/rest/repos/rules
  - title: Ruleset files in the development guide
    resource: ../../docs/development.md
---

# Decision

- The repository's settings are authoritative. A maintainer changes a ruleset
  there, then commits a new export to `.github/rulesets/`.
- The scheduled workflow only reads. It fails on a changed, unrecorded, deleted
  or disabled ruleset, and fails separately when it cannot read them.
- Pull request CI runs the comparison's tests, which use no network and no
  token. The scheduled workflow runs them again before it reads the live
  rulesets.
- The files leave out timestamps, links, node ids and caller-specific fields, so
  they change only when a setting or GitHub's own schema changes.
- `bypass_actors` is neither recorded nor compared. GitHub returns it only to
  callers who can edit the ruleset, and a workflow token cannot. A passing check
  says nothing about who can bypass the rules.

# Rejected alternative

An app or workflow that applies settings from these files. Anything that merges
to `main` could then rewrite the rules that protect `main`.

# Read next

- [Pull request CI scope and publication queues](ci-scope-and-publication-queues.md)
