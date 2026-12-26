---
type: Decision
title: Code scanning and contributor review coverage
description: Run static analysis on fork pull requests and automated review when pull requests are ready.
status: stable
owners: [oss-runtime]
code_refs:
  - .github/workflows/codeql.yml
  - .coderabbit.yaml
sources:
  - title: GitHub CodeQL setup types
    resource: https://docs.github.com/en/code-security/concepts/code-scanning/setup-types
  - title: GitHub CodeQL advanced setup
    resource: https://docs.github.com/en/code-security/how-tos/find-and-fix-code-vulnerabilities/configure-code-scanning/configuring-advanced-setup-for-code-scanning
  - title: CodeRabbit review configuration
    resource: https://docs.coderabbit.ai/reference/configuration
---

# Decision

- Run CodeQL on all pull requests, including forks, and on merge groups.
  Use GitHub-hosted runners and the Actions token. Compile Go with an explicit
  CI command. Use build mode `none` for the other languages. Retain the four
  existing language categories and the main branch scanning requirement.
- While rehearsing the advanced workflow, leave default setup enabled and
  keep the new workflow in artifact-only mode. After the workflow is on main
  and a rehearsal passes, switch off default setup and set the repository
  variable `CODEQL_ADVANCED_PUBLISH` to `true`. Verify a main scan and a fork
  PR scan publish all four categories. Restore default setup and clear the
  variable if the cutover fails. Rehearsal artifacts are diagnostic evidence.
  Merge protection requires published results.
- Backfill a missing scan on an open PR by dispatching CodeQL Analysis from
  main with the PR number and full head SHA. A changed head invalidates the
  run. Check the resulting analysis against that exact PR and commit.
- Run CodeRabbit on ready PRs and new pushes to them. Keep automatic
  approvals disabled and preserve owner review of restricted changes. Track
  provider limits separately from completed reviews.

# Read next

- [Pull request CI scope and publication queues](ci-scope-and-publication-queues.md)
