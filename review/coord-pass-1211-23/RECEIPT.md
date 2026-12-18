# Coordination pass 23 — 2026-12-11 23:00–23:35Z

Owner instruction: read `D:/carbonpanel-resume-1126/OPENCODE-CARBON-HANDOFF.md` in full, then run the
coordination pass. No new owner reply; holds, priorities and the merge freeze in the handoff were kept.

## State at start

| Item | Value |
|---|---|
| `origin/main` | `7b6758b9edbdc6640b40b81ef5de510880bfa208` |
| Open PRs | 44 (24 draft); heads unchanged from pass 22 |
| Jira open OSS items | 72 (24 To Do / 22 In Progress / 15 In Review / 4 blocked / 6 Done-to-verify / 1 other) |
| Watchdog | PID 44456, alive |
| Disk / RAM | C: 20.2 GiB free, D: 26.4 GiB free / 20.1 GiB available |
| Merge freeze | still on (owner merge hold; #930 gate unchanged) |

The pass-22 claim that research and test-only acceptance were exhausted held up, except for two things:
the OSS-440 Kreatopolis capture is a real runtime fixture if a manifest is added, and OSS-559 had no branch.
Both were turned into worker lanes.

## Lanes launched and completed

### Lane A — OSS-559 partial-install toast (code lane)

- Worktree `C:/carbonpanel-wt/oss559-toast-1211`, branch `fix/oss559-toast-1211`, base `ba62907f0`
  (PR #978 head, so the branch stacks behind it), commit `fdce916e4829d9d094356e3b66b602b4c61b7194`.
- Fix: toast title is `<server message> (<n> item(s) failed)`, per-item reasons move to the toast
  description instead of one concatenated line, `position: 'top-center'` clears the dialog footer,
  capture-phase Escape dismisses only the toast, and `DialogContent` passes
  `preventBodyPointerEvents={false}` so the sonner host is clickable while the modal is open (the
  overlay still blocks the page behind it).
- Coordinator verification: `bun run check` 0 errors/0 warnings; the focused DOM test is 18 pass with
  `bun test --conditions=browser --isolate` (plain `bun test <file>` fails all 18 with
  `lifecycle_outside_component`, so the flags matter).
- Published as draft PR **#987** (stacked on #978; merge after it).

### Lane B — OSS-303 runtime sweep with a manifest-bearing fixture (evidence lane)

- Worktree `C:/carbonpanel-wt/oss303-sweep-1211`, detached at `7b6758b9e`, no source edits.
- **Verdict: PASS on the panel path.** The published Kreatopolis zip has no `manifest.json`, which is
  exactly why import is rejected; the panel is correct. Rebuilding the same content with a CurseForge
  `manifest.json` and originals under `overrides/` produced a pack that imported, started in 57 s,
  reached 20.000 TPS in every dimension after warmup, answered an SLP handshake (protocol 767,
  `isModded: true`), and stopped cleanly (ExitCode=0, all chunks saved).
- Artifact SHAs: source `A67D50C3...B6F1A` (179,852,749 B), fixture `7C28FD7D...01DE69` (180,142,037 B).
- The claimed OSS-440 "generated manifest pack" does not exist as an archive (only `generated-world/`
  and screenshot tiles), so the fixture was rebuilt from the published pack; this is recorded explicitly
  in the receipt and tests the panel path, not the unmanifested zip.
- Extra observation: a fresh API-only panel has zero registered nodes, so the first `CreateServer` fails
  with `resource_exhausted: placement failed: no reachable Docker node has capacity ...`
  (`internal/rpc/services/server.go:584`). Enrolling the node fixes it; this is setup/UX, not an OSS-303
  defect. It is a candidate for a UI onboarding issue, not for closing OSS-303.

Both lane ledgers closed `state=finished`, `rc=0`, `dirty=false`.

## Jira

- **OSS-559** comment 15633: local commit + test evidence; status unchanged (no owner sign-off to move it).
- **OSS-303** comment 15634: sweep verdict, fixture-substitution caveat and the zero-node onboarding
  observation. Not moved to Done: the original published pack is still unimportable, so the remaining
  work belongs with the pack owner / OSS-440 lead.

## Holds and freeze (unchanged)

Owner merge hold; #986 draft stacked after #970; #951 four CodeRabbit threads + held `d6ddd5053` +
`c9e873e5c` retention pin; `9e3d89345` parked; demo lane; registry immutability; Nightly-only.

## Next pass

1. Ask the owner to choose #985 (`0418e87f5`, Go 1.26.12 patch, 7 lines) vs #977 (`9b5d4e6ee`, Go 1.27.5
   + x/net 0.64) — @dependabot rebasing still makes this the highest-leverage unblock.
2. OSS-559 PR #987 is stacked on #978: merge #978 first, then #987, inside the rehearsed order
   (#985/#977 → #958 → #970 → #972 → #973 → #975 → #962 → #978 → #987 → #979 …).
3. OSS-22 has no pack left to sweep; OSS-307/308 remain blocked on a newer Modrinth release.
