# ADR 0043: Enforce egress policy per class, not per boolean

Status: accepted (OSS-399, B-07 A1/A2/C1).

The three outbound families used to differ only by a label. `ssrf.go` returned
the same `allowPrivate` decision for provider, webhook and archive traffic, and
`ValidateURLForEgress` applied only that boolean. A user-supplied archive URL
could therefore inherit the private-network latitude that a homelab webhook
receiver legitimately needs. The named-node requirement was documentation only,
and `DISCO_ALLOW_LOOPBACK_TEST=1` was read in every build. Direct `os.Create`
on the remote-archive save path could leave a truncated target on a failed copy.

## Decision

`pkg/utils` now exposes one immutable `EgressPolicy` value per family, built by
`ProviderEgressPolicy`, `WebhookEgressPolicy` or `ArchiveEgressPolicy`:

- **Provider** carries a fixed host allowlist (known public provider hosts plus
  the trusted indexer origin) and a private-target decision derived from that
  indexer's policy. A public indexer can never point a download at a private
  host, and a private host outside the allowlist is refused.
- **Webhook** carries the explicit origin of the operator-configured receiver.
  A different origin — including a redirect to one — is refused even when both
  are loopback with different ports.
- **Archive** carries the `security.allow_private_archive_egress` flag together
  with the destination server's named node. An empty node id denies RFC1918
  targets even when the flag is set. Loopback and link-local remain blocked for
  every class.

`NewSafeHTTPClientForEgress` binds the same policy object to every outbound
request: a policy `RoundTripper` checks the initial URL, the dialer applies the
coarse private-network decision, and `CheckRedirect` revalidates each redirect.
Checking only redirects would let an indexer-supplied initial URL bypass the
provider allowlist entirely. Provider and webhook callers additionally validate
the URL before building a request so client-side errors never reflect raw indexer
or receiver URLs. The zero value and unknown classes fail closed.

The loopback test escape hatch is honoured only when `testing.Testing()` is
true **and** `DISCO_ALLOW_LOOPBACK_TEST=1`. Production binaries cannot be made
to allow loopback by setting the environment variable. Existing loopback
`httptest` fixtures keep opting in with `t.Setenv`; the pure
`loopbackTestAllowed(isTestBinary, envValue)` predicate makes the production
deny branch directly testable without a mutable production variable or a build
tag that a release build could omit.

Remote archive saves go through `pkg/files.AtomicWriter`: the download is
staged in a private `0700` directory in the destination's own parent (so the
final rename is on one filesystem), with the staged file itself mode `0600`
throughout the write. The final mode is applied only immediately before the
rename: a new destination takes the umask-masked `0666` mode exactly as the old
`os.Create` path produced, while an existing destination keeps its previous
mode and best-effort owner. No restrictive mode is broadened and no partial
content is visible during staging. A failed copy aborts the staged file and its
directory, so the old target stays intact. This is the same staged-publish
contract as the bounded storage stream (ADR 0013) applied to the
controller-local save path.

## Addendum — remote modpack imports (OSS-369 closeout)

`ImportRemoteModpack` had kept the pre-ADR bare `allowPrivate` boolean from the
request's `allow_private_network` field. A controller-scoped library import has
no destination server or node whose identity could bind that flag, so it now
uses the archive class with an empty node name: RFC1918 targets are refused no
matter what the caller requests, and the client policy revalidates redirects.
The UI and MCP tool never exposed that field; direct callers that used it to
reach a LAN host must use a public URL or the upload path. Rejected URLs and
import logs are redacted, so credentials embedded in a URL cannot be reflected.

## Addendum — explicit proxy egress (OSS-493)

Proxy-only deployments need provider downloads to traverse an operator-configured
HTTP(S) proxy, but restoring `http.ProxyFromEnvironment` would let a CONNECT
tunnel hide the destination from the dial-time IP guard. `pkg/utils` therefore
adds one explicit opt-in, `NewSafeHTTPClientForEgressViaProxy`. It treats the
configured proxy endpoint as trusted infrastructure: the endpoint may be private
or loopback, and the dial guard exempts exactly the endpoint addresses resolved
during construction, on the configured port. The configured endpoint hostname is
resolved once because the dialer reports the resolved IP:port, not the hostname;
an unresolvable endpoint is a construction error that never echoes the raw URL
or its credentials. A hostname that later resolves elsewhere is not exempt: the
new address is re-checked by the normal IP policy, which allows public addresses
and allows private addresses when private dials are permitted, so operators must
pin or otherwise trust the endpoint resolver. The endpoint is not trusted as a
destination, and the proxy is never the enforcement point.
Before the transport receives a proxy URL, the client resolves the destination
and applies the complete `EgressPolicy`; a policy denial opens no proxy
connection. Redirects keep the existing `CheckRedirect` and policy
`RoundTripper` path.

The local resolution is the authoritative IP guard. Because a forward proxy
resolves the destination again, the design retains a DNS-rebinding (TOCTOU)
window between the two resolutions; deployments must use a proxy that resolves
the same hostname to the same address and must not rely on the proxy to enforce
the IP policy. `NewSafeHTTPClient` and `NewSafeHTTPClientForEgress` keep
`Proxy=nil`, so those guarded clients never honour environment proxies.

Operators opt in with the single setting `provider_egress_proxy_url`
(environment `CARBONPANEL_PROVIDER_EGRESS_PROXY_URL`). Empty keeps the historical
provider client exactly, including its existing `HTTP_PROXY`/`HTTPS_PROXY`
behaviour, so deployments that already rely on an environment proxy see no
networking change. That environment fallback is retained compatibility, not a
new policy decision. When the key is set, the Modrinth, Hangar and CurseForge
browse clients and the plugin/mod install downloads built by
`internal/rpc/handlers.ModOnlineManager` use the proxy constructor with the
existing provider host allowlist, timeout and User-Agent policy. Those clients
then use only the configured endpoint and do not consult the environment proxy
variables. The endpoint is validated without resolving it at configuration load,
so an invalid scheme or missing host fails startup with a credential-free error.
If the endpoint cannot be resolved when the client is constructed, provider
requests fail closed instead of falling back to direct egress. The configured
value may contain proxy credentials and is never logged; diagnostics carry only
the sentinel error. An injected HTTP client still takes precedence, which no
production caller uses today.

Scope and follow-up: this opt-in covers only `ModOnlineManager` clients. Several
provider-adjacent paths still construct their own clients and therefore remain
direct or environment-proxy traffic: the Fabric optimization-stack Modrinth
lookup in `internal/rpc/services/mod.go`, packwiz/provider downloads, loader
version metadata in `internal/rpc/handlers/loader_versions.go`, and datapack
downloads in `internal/minecraft/datapack.go`. Routing those through this policy
is a follow-up. Both proxy mode and default `ModOnlineManager.Install`
downloads enforce the fixed provider host allowlist, so a Hangar version that
only exposes an arbitrary external download URL is refused consistently rather
than bypassing the host policy. The shared provider/download host list includes
both `mediafile.forgecdn.net` and the official CurseForge CDN host
`mediafilez.forgecdn.net`.

## Alternatives

Keeping a single boolean with three named constants was smaller but left the
split nominal, which is the defect this ADR closes. A build-tagged loopback
bypass would require every test and release command to carry the tag; a test
binary check cannot be spoofed through process configuration. chown/chmod in
place would preserve the target metadata but would expose a truncated file
during the copy, so staging and atomic publish were preferred.

## Consequence

New outbound families must construct a named policy rather than pass a bare
boolean. Self-hosted archive downloads still need the explicit flag and a
resolved node. Provider and webhook receivers are audited as fixed lists, and
no diagnostic reflects a raw URL or its credentials. The A2 regression proves
a failed copy leaves the previous file byte-for-byte unchanged.
