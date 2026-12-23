# OSS-396 regression-guard review

Reviewed commit: `860842fb5a42c4c957a8a070fe287df3f5ceb216` ("test: guard the OSS-396 spec fixes (bind replay, bluemap mount, modpack egress)")
Parent: `c37ce2b75` (docs-only)
Worktree: `C:/carbonpanel-wt/oss396-guards-review`
Environment: Windows, Go 1.27.4 windows/amd64

The commit adds 170 lines across exactly three test files and no product code:

```
 internal/bluemapdiscovery/world_preservation_test.go | 73 ++++++++++++++++++++++
 internal/rpc/services/modpack_egress_test.go         | 26 +++++++-
 internal/worldlib/binding_test.go                    | 73 ++++++++++++++++++++++
 3 files changed, 170 insertions(+), 2 deletions(-)
```

Scope note: the OSS-396 spec has four findings. SPEC-1 (module confinement at start/recreate) already had guards in `module_security_profile_authz_test.go`; this commit guards the three findings that lacked direct tests (SPEC-2 modpack egress/redaction, SPEC-3 bind replay, SPEC-4 BlueMap mount). That matches the three files.

## Verdict summary

| # | Guard | Verdict | Pre-fix result |
|---|-------|---------|----------------|
| 1 | bind replay conflict | **MEANINGFUL** | returns `nil` (inherits old binding) / `ErrUncertainOutcome` |
| 2 | BlueMap `/app/bluemap` mount | **MEANINGFUL** | mount absent (`resources == nil`) |
| 3 | modpack egress + redaction | **MEANINGFUL** | dials RFC1918 target; raw URL+token in error/log |

All three are behavior tests, not tautologies: each drives the fixed code path with data the test owns, and each fails when the fix is removed. Details and quoted assertions below.

## Guard 1 — bind replay must not inherit a different binding

Test: `internal/worldlib/binding_test.go:182` `TestBindReplayRefusesConflictingRequest`.
Fix under test: `internal/worldlib/binding.go:118-119` (`ErrBindRequestConflict`), enforced in `replayBind` at `binding.go:478-534`.

The test performs a successful bind with request ID `replay-guard`, verifies the identical replay returns the same binding ID (positive control), then:

```go
// binding_test.go:234-239  (different revision)
if _, err := binder.Bind(ctx, BindRequest{... RevisionID: otherRev.ID ... RequestID: requestID ...}); !errors.Is(err, ErrBindRequestConflict) {
    t.Fatalf("replay with different revision = %v, want ErrBindRequestConflict", err)
}

// binding_test.go:243-248  (different level)
if _, err := binder.Bind(ctx, BindRequest{... LevelName: "other" ... RequestID: requestID ...}); !errors.Is(err, ErrBindRequestConflict) {
    t.Fatalf("replay with different level = %v, want ErrBindRequestConflict", err)
}
```

Why it is not tautological: `ErrBindRequestConflict` is the fix's sentinel, but the test asserts it against the result of two real replay operations that must be rejected; the sentinel is not set by any code the test invokes directly. The identical-replay branch at `binding_test.go:227` prevents "reject every replay" from passing.

Pre-fix falsification: `44ff61b49^` (parent of the OSS-362 fix) plus a one-line compile shim defining `ErrBindRequestConflict` (the old code never references it). Running the same test body at `C:/carbonpanel-temp/oss396-falsify/bind`:

```
replay with different revision = <nil>, want ErrBindRequestConflict
replay with different level = world operation outcome is uncertain; resolve it before retrying: journal replay did not return a binding, want ErrBindRequestConflict
--- FAIL: TestBindReplayRefusesConflictingRequest (0.20s)
```

This reproduces the reported bug exactly: the revision case silently returns the *other* existing binding with no error; the level case returns `ErrUncertainOutcome`. The guard therefore fails on pre-fix code as required.

## Guard 2 — managed BlueMap must mount a writable `/app/bluemap`

Test: `internal/bluemapdiscovery/world_preservation_test.go:118` `TestManagedVolumesIncludesWritableBlueMapResourceCache`.
Fix under test: `internal/bluemapdiscovery/managed.go:370-376` (adds `{Source: base + "/resources", Target: "/app/bluemap", CreateDir: true}`).

Quoted assertions:

```go
// world_preservation_test.go:148-159
if resources == nil {
    t.Fatal("managed volumes must mount the writable /app/bluemap resource cache")
}
if want := data + "/modules/bluemap/resources"; filepath.ToSlash(resources.Source) != want {
    t.Fatalf("bluemap resources bind source = %q, want %q", resources.Source, want)
}
if resources.ReadOnly {
    t.Fatal("bluemap resources bind must be writable")
}
if !resources.CreateDir {
    t.Fatal("bluemap resources bind must create its host directory")
}
```

The same checks are duplicated in `TestManagedRendererInstallPreservesWorldDataFixture` (`world_preservation_test.go:204-226`). The world mount is asserted read-only at `:145`, so the test cannot pass by making everything writable.

Why it is meaningful: the expected source path is computed independently from the server data root, and all four properties (presence, exact source, writability, directory creation) are required. A fix that mounted `/app/bluemap` read-only would still fail.

Pre-fix falsification: `e76f0806a^` with the same test body at `C:/carbonpanel-temp/oss396-falsify/bluemap`:

```
managed volumes must mount the writable /app/bluemap resource cache
--- FAIL: TestManagedVolumesIncludesWritableBlueMapResourceCache (0.00s)
```

The old mount set has no `/app/bluemap` target, so `resources` stays nil. (Dropping the whole HEAD test file into the old tree does not compile because unrelated tests use a newer `StageManagedConfig` signature; the isolated copy avoids that noise. No product behavior was changed.)

## Guard 3 — caller flag must not unlock private modpack egress; URL must be redacted

Test: `internal/rpc/services/modpack_egress_test.go:40` `TestImportRemoteModpackCallerFlagCannotUnlockPrivateEgress`.
Fix under test: `internal/rpc/services/modpack.go:781-793` — `utils.ArchiveEgressPolicy(false, "")`, `utils.ValidateURLForEgress`, `redactedURL := utils.RedactURL(rawURL)`, and logging the redacted URL only.

The request is `http://10.0.0.5/pack.zip?token=s3cr3t-egress-token` with `AllowPrivateNetwork: true`, on a config where `Security.AllowPrivateArchiveEgress` is already true (so the test also proves the caller flag is not the missing ingredient). Quoted assertions:

```go
// modpack_egress_test.go:60-67
assert.Contains(t, err.Error(), "archive egress policy blocked")
assert.Contains(t, err.Error(), "private network address")
redacted := utils.RedactURL(rawURL)
require.NotEqual(t, rawURL, redacted)
assert.Contains(t, err.Error(), redacted)
assert.NotContains(t, err.Error(), rawURL)
assert.NotContains(t, err.Error(), "s3cr3t-egress-token")

// modpack_egress_test.go:71-73
assert.Contains(t, logOutput.String(), "http://10.0.0.5/pack.zip?token=")
assert.NotContains(t, logOutput.String(), rawURL)
assert.NotContains(t, logOutput.String(), "s3cr3t-egress-token")
```

Why it is not tautological: the redaction expectation is derived through the production `RedactURL`, but the test additionally forces the *blocked* path (policy engine, not the test), checks the raw URL and secret are absent from both surfaces, and requires the log to contain the sanitized prefix. A stub that merely returned an error would fail the `RedactURL`/log checks; a redaction-only fix would still fail the private-network assertions.

Pre-fix falsification: `a94a2112a^` at `C:/carbonpanel-temp/oss396-falsify/modpack`:

```
"unavailable: failed to download modpack: Get \"http://10.0.0.5/pack.zip?token=s3cr3t-egress-token\": dial tcp 10.0.0.5:80: i/o timeout" does not contain "private network address"
... does not contain "http://10.0.0.5/pack.zip?token=%3Credacted%3E"
... should not contain "http://10.0.0.5/pack.zip?token=s3cr3t-egress-token"
... should not contain "s3cr3t-egress-token"
--- FAIL: TestImportRemoteModpackCallerFlagCannotUnlockPrivateEgress (15.07s)
```

That is the pre-fix bug: the flag permits the RFC1918 dial and the raw URL (with token) is reflected in the error and the log.

## Check results (exact)

Head during checks: `860842fb5a42c4c957a8a070fe287df3f5ceb216`; worktree clean before and after; no product/test file modified.

### gofmt

```
$ gofmt -l internal/worldlib/binding_test.go internal/bluemapdiscovery/world_preservation_test.go internal/rpc/services/modpack_egress_test.go
internal/bluemapdiscovery/world_preservation_test.go
```

Not empty. The diff is entirely pre-existing: import ordering (`internal/db` alias after `internal/docker`) and `fixtureWorld` map alignment. `git show c37ce2b75:internal/bluemapdiscovery/world_preservation_test.go | gofmt -l` also reports the file, so this commit does not introduce the violation; its 73 added lines are gofmt-clean. The other two files are clean. Nit: run gofmt on the file to make the gate green.

### go vet

```
$ go vet ./internal/worldlib ./internal/bluemapdiscovery ./internal/rpc/services
(no output, exit 0)
```

### go test (no `-race`), `-count=1`

```
ok   github.com/athNdev/carbon-panel/internal/worldlib          8.780s
ok   github.com/athNdev/carbon-panel/internal/bluemapdiscovery  0.879s
FAIL github.com/athNdev/carbon-panel/internal/rpc/services     147.281s
```

The `rpc/services` failure is **not** from this commit:

```
--- FAIL: TestCreateServerAllowsModrinthProjectWithServerSupport (1.93s)
    server_modpack_support_test.go:91: CreateServer: invalid_argument: port 25585/tcp is already in use on the local host
```

`server_modpack_support_test.go` is unchanged by `860842fb5`, and port 25585 is held on this host by an unrelated WSL relay:

```
TCP    127.0.0.1:25585        0.0.0.0:0    LISTENING    37400   (wslrelay.exe)
```

Re-running the package while skipping only that fixed-port test:

```
$ go test -count=1 -skip '^TestCreateServerAllowsModrinthProjectWithServerSupport$' ./internal/rpc/services
ok   github.com/athNdev/carbon-panel/internal/rpc/services  129.100s
```

Targeted runs of the three new guards (all pass):

```
TestBindReplayRefusesConflictingRequest                       PASS  1.42s  (pkg 1.749s)
TestManagedVolumesIncludesWritableBlueMapResourceCache        PASS  0.00s
TestManagedRendererInstallPreservesWorldDataFixture           PASS  0.07s  (pkg 0.375s)
TestImportRemoteModpackCallerFlagCannotUnlockPrivateEgress    PASS  0.06s  (pkg 0.315s)
```

The full `-race` suite was intentionally not run: CI run `48238977624` already times out in `internal/rpc/services` near the 25m budget, and the new tests add no concurrency.

## Isolation and determinism

- Guard 1: `t.TempDir()` for data/library roots, SQLite file DB via `newWorldTestStore`, in-memory `fakeLifecycle`; unique request ID `replay-guard`; no fixed ports, no `t.Parallel`.
- Guard 2: `t.TempDir()` only; pure `ManagedVolumes` call; no ports, no `t.Parallel`.
- Guard 3: `setupTestStore` uses `file:<t.Name()>?mode=memory&cache=shared` and the test closes it; the blocked request never opens a socket (policy rejects before dial); the loopback test uses `httptest.NewServer` (ephemeral port). No `t.Parallel` in any of the three files, so `t.Setenv` in the sibling tests is safe.
- All three are deterministic on repeat runs; the only failure observed is the pre-existing fixed-port test above.

## Findings

1. **NIT (pre-existing, not introduced here):** `internal/bluemapdiscovery/world_preservation_test.go` fails `gofmt -l` due to import order and map alignment that predate the commit. Smallest fix: `gofmt -w` that file (or a follow-up formatting commit); no behavior change.
2. **LOW (pre-existing test isolation):** `internal/rpc/services/server_modpack_support_test.go:83-94` hardcodes port 25585 for four subtests. On a host where a WSL/other listener owns 25585 the package fails through no fault of the code under test. Suggest binding a free port (or skipping with a clear message) in a separate change.
3. **INFO:** Guard 3 pins the policy error wording (`"archive egress policy blocked"`, `"private network address"`). That is the current contract and the strongest available signal at this seam; a future message change will require updating the test, which is acceptable for a security regression guard.
4. **INFO (methodology):** Reverting Guard 1's fix removes the `ErrBindRequestConflict` symbol, so the test package fails to *compile* before it can fail at runtime. The runtime falsification above used a one-line sentinel shim in a scratch copy; the old code path never referenced it. This is recorded so a future reviewer does not mistake the compile failure for the behavioral proof.

No new product defects found. The three guards cover the claimed fixes at the claimed lines and are not tautological.

## Verdict

**PASS WITH NITS.** All three guards are meaningful and demonstrably fail on pre-fix code; vet is clean and the relevant tests pass. The only blemishes are the pre-existing gofmt state of one test file and the pre-existing fixed-port test that fails on this host. Smallest remaining fix: run `gofmt -w internal/bluemapdiscovery/world_preservation_test.go` (optional, cosmetic); the port test should be fixed separately because it is unrelated to this commit.

## Coordinator handoff

Worktree: `C:/carbonpanel-wt/oss396-guards-review` (reviewed head `860842fb5`; this report is committed on top of it).
Publish: `REVIEW-396-GUARDS.md`. No product or test files changed. No push/PR/Jira/network actions were performed.
Note: the requested `py D:/carbonpanel-resume-1126/review-worker.py status ...` subcommand does not exist — `review-worker.py` takes a lane name and launches opencode. The launcher/wrapper owns `oss396-guards-review.status.jsonl` (it recorded the `running` row for pid 37716 with initial head `860842fb5`); no ledger rows were fabricated here. The wrapper will append the terminal state when this session exits.
