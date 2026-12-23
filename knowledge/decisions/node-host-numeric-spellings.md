---
type: Decision
title: Node host numeric spellings
description: validateNodeHost refuses non-canonical numeric hosts (hex, integer, shorthand, octal) before DNS, so the Docker node host policy gives the same answer on every platform resolver.
status: draft
owners: [oss-runtime]
code_refs:
  - internal/rpc/services/node.go
  - internal/rpc/services/node_host_encodings_test.go
sources:
  - title: Egress policy enforcement (ADR 0043)
    resource: ../../docs/adr/0043-egress-policy-enforcement.md
---

# Choice

`validateNodeHost` accepts canonical IP literals through `net.ParseIP`, then
refuses, before resolution, any remaining host whose shape is a numeric-looking
IPv4 form as a whole (`isNumericHostSpelling`, a lexical check): one to four
dot-separated parts, each all decimal digits or `0x` followed by at least one
hex digit (the inet_aton shape). It does not check ranges or base validity. A
name with any non-numeric part, such as `nas.0xbeef`, is an ordinary hostname
and goes to normal hostname resolution (`lookupNodeHostIP`, which is
`net.LookupIP` and may consult the hosts file as well as DNS). The error tells the operator
to write a dotted-decimal IPv4 or bracketed IPv6 address.
The address policy is unchanged: loopback and RFC1918 are allowed;
link-local, unspecified and multicast are refused.

# Alternatives

Leaving these spellings to `net.LookupIP` made the outcome depend on the
resolver. The macOS system resolver (and glibc getaddrinfo) parse
`0x7f000001` as `127.0.0.1`, while Go's built-in resolver sends it to DNS and
fails, so `TestValidateNodeHostEncodings` passed on Linux CI and failed on
macOS. Resolved addresses were always policy-checked, so this was not a
bypass. Normalising the spelling to an IP instead would silently accept a
form an operator is unlikely to mean and that Docker's own dialer may not
resolve the same way.

# Consequence

Do not move the numeric check after the lookup, and keep the tests in
`node_host_encodings_test.go` resolver-independent: numeric cases never reach
the resolver, and lookup-branch cases stub `lookupNodeHostIP`. Run them with
`GODEBUG=netdns=go` and `GODEBUG=netdns=cgo` when changing the validator.
Validation and the Docker client (`client.WithHost` in
`internal/docker/pool.go`) resolve a hostname separately; time-of-check versus
time-of-use and DNS rebinding are outside this decision.
