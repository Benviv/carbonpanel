---
type: Decision
title: Local two-factor sign-in
description: Local accounts can require a TOTP code or single-use recovery code after the password; the password step issues an in-memory challenge, never a session.
status: draft
owners: [oss-runtime]
code_refs:
  - internal/auth/two_factor.go
  - internal/auth/totp.go
  - internal/auth/manager.go
  - internal/db/two_factor.go
  - internal/rpc/services/auth_two_factor.go
  - internal/rpc/services/user.go
  - internal/auth/two_factor_test.go
  - internal/rpc/services/auth_two_factor_test.go
sources:
  - title: Two-factor authentication guide
    resource: ../../docs/carbon-panel/src/content/docs/guides/two-factor-authentication.mdx
  - title: Security audit events (ADR 0032)
    resource: ../../docs/adr/0032-security-audit-events.md
---

# Choice

A correct password for an account with a confirmed `user_totp` row makes
`Manager.Login` return `SecondFactorRequiredError` with a single-use challenge
instead of a session. The challenge lives in memory for five minutes and five
attempts, one per account, and records the password hash it was issued
against. `VerifySecondFactor` issues the session only if the account is still
active, local, unchanged in password and still enrolled. Codes are RFC 6238
(SHA-1, six digits, 30 s, one step of drift). `last_used_step` rejects a
replayed or older step with a conditional update. Recovery codes carry 80 bits
and are stored as SHA-256 hashes, like API tokens, each redeemable once.
Wrong codes charge the same per-username and per-IP throttles as wrong
passwords. A correct password neither charges nor resets them.

Changing the factor requires a session signed in with the local password
(`SessionProvider == "local"`). API tokens and OIDC sessions are refused.
Confirming enrollment signs out the account's other sessions. An administrator
with `users:update` can reset another account's factor (`user.two_factor_reset`),
which signs that account out, but never their own.

# Alternatives

A session flagged "second factor pending" would put a usable token in the
client early; a typed error fails closed in callers that ignore it. Database
challenges would survive restarts, but the panel is one process and users can
re-enter a password. Bcrypt adds nothing for 80-bit recovery codes. No QR-code
library: dependencies stay minimal and the `otpauth://` URI plus base32 secret
work in every authenticator.

# Consequence

The secret is stored in plaintext in the panel database, like password hashes
and the JWT secret. Panel backups contain it. OIDC sign-in, including that of
a linked local account, is not challenged; the identity provider owns MFA
there. API tokens are unaffected. `UseRecoveryKey`, `DeleteUser` and
`ResetAllUsers` remove two-factor rows. The new RPCs are excluded from the MCP
gateway because its `dp_` token cannot use them. See
[uniform login failure](local-login-uniform-failure.md).
