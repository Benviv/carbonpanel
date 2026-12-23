# OSS-448 routing dirty chip (slice 5)

## Change

- `web/carbon-panel/src/lib/components/server-routing.svelte`: added a `chip` snippet to the `ServerTabPanel` matching Configuration's wording/style (`font-mono text-xs whitespace-nowrap text-warning-text`, `1 unsaved change`) driven by the existing `hasChanges` state. It renders only while the hostname is dirty and clears on revert/save.
- `web/carbon-panel/src/lib/components/server-routing.dom.test.ts`: added 3 tests covering show/clear-on-revert/clear-on-save.

## Commands/results

- `cd web/carbon-panel && bun test --conditions=browser --isolate src/lib/components/server-routing.dom.test.ts` -> 28 pass, 0 fail.
- `cd web/carbon-panel && bun run check` -> environment blocks on pre-existing tsconfig `$app/tsconfig` resolution; not attributable to this change. Svelte diagnostics for `server-routing.svelte` show only the pre-existing `state_referenced_locally` warning filter.
- `prettier --write` touched files.

## Residual

- `bun run check` cannot complete in this checkout due to pre-existing tsconfig/SvelteKit environment mismatch (`$app/tsconfig` not resolvable by svelte-check); no new errors introduced in server-routing.svelte.

## Exact head

- Local commit on branch `fix/oss448-routing-dirty-chip` (run `git rev-parse HEAD`).

Verdict: implemented inline dirty indicator and tests pass.
Verdict reasons: server-routing.svelte chip snippet added; 28/28 routing DOM tests pass; prettier applied.
