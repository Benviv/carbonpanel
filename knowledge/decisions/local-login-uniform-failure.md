---
type: Decision
title: Uniform local login failure cost
description: Every local password login performs exactly one bcrypt comparison, against a dummy hash when the account is unknown or has no usable hash, so failures do not reveal usernames.
status: draft
owners: [oss-runtime]
code_refs:
  - internal/auth/manager.go
  - internal/auth/login_timing_test.go
sources:
  - title: Security audit events (ADR 0032)
    resource: ../../docs/adr/0032-security-audit-events.md
---

# Choice

`Manager.Login` checks the submitted password through `verifyPassword`, which
always runs one bcrypt comparison. An unknown username, an empty stored hash
or a hash that `bcrypt.Cost` cannot parse is compared against
`dummyPasswordHash` (generated once at `bcrypt.DefaultCost`) and reported as a
failure whatever the comparison returns. Every failure returns
`ErrInvalidCredentials`, so the error and the response time match.

# Alternatives

Returning early for an unknown user is cheaper, but on `main` before this
choice it answered in well under a millisecond against about 50 ms for an
existing account, which let a single request confirm a username such as
`admin`. A fixed sleep cannot match bcrypt's real cost on every host. A
hard-coded hash literal would drift from `hashPassword`'s cost and looks like
a committed credential to secret scanners.

# Consequence

Do not add an early return before `verifyPassword` on the login path, and keep
the dummy hash at the cost `hashPassword` uses. `TestLoginFailuresCostOneBcryptComparison`
fails if any login outcome performs zero or two comparisons. The extra
comparison for unknown users is bounded by the existing per-username and
per-IP login throttles applied before `Login`. `ChangePassword` runs only for
an authenticated user and keeps the plain comparison. Out of scope here:
`Register` answers a taken username with `AlreadyExists` when registration is
open or an invite is held, and invite codes and PINs report their own errors.
Those are explicit responses, not timing differences.
