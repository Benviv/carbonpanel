// SPDX-License-Identifier: MPL-2.0
// Guards the GitHub Actions context rule that broke editor-dialog.yml: the
// `runner` context is unavailable in `jobs.<job_id>.env` (only in step-level
// env / run). See the "Context availability" table in the Actions docs.
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import { mkdtempSync, readFileSync, readdirSync, existsSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { dirname, join, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';
import { parseA11yOptions } from './manual-review/e2e/a11y-options.mjs';

const root = resolve(dirname(fileURLToPath(import.meta.url)), '..');
const workflowsDir = join(root, '.github', 'workflows');
const read = (name) => readFileSync(join(workflowsDir, name), 'utf8').replace(/\r\n/g, '\n');
const workflowNames = readdirSync(workflowsDir).filter((name) => /\.ya?ml$/.test(name));

// Job-level keys are indented four spaces; their block extends over the
// following more-indented lines. Keys such as `container.env` or a step's
// `env` are indented deeper and are intentionally not treated as job-level.
function jobEnvBlocks(source) {
	const lines = source.split('\n');
	const blocks = [];
	for (let index = 0; index < lines.length; index++) {
		if (!/^    env:\s*(?:#.*)?$/.test(lines[index])) continue;
		const block = [lines[index]];
		for (let next = index + 1; next < lines.length; next++) {
			const candidate = lines[next];
			if (/^\s*$/.test(candidate)) {
				block.push(candidate);
				continue;
			}
			if (candidate.match(/^ */)[0].length > 4) {
				block.push(candidate);
				continue;
			}
			break;
		}
		blocks.push({ line: index + 1, text: block.join('\n') });
	}
	return blocks;
}

test('workflow job-level env blocks never use the runner context', () => {
	const offenders = [];
	for (const name of workflowNames) {
		for (const block of jobEnvBlocks(read(name))) {
			if (/\brunner\s*\./.test(block.text)) offenders.push(`${name}:${block.line}`);
		}
	}
	assert.deepEqual(offenders, [], `runner context in job-level env: ${offenders.join(', ')}`);
});

test('showcase capture is read-only and publication is confined to the asset branch', () => {
  const source = read('showcase.yml');
  const captureStart = source.indexOf('\n  capture:\n');
  const publishStart = source.indexOf('\n  publish:\n');
  assert.ok(captureStart >= 0 && publishStart > captureStart, 'showcase jobs are missing');
  const capture = source.slice(captureStart, publishStart);
  const publish = source.slice(publishStart);

  // Workflow default is read-only; the write scope exists only in publish.
  assert.match(source, /permissions:\n  contents: read/);
  assert.match(publish, /permissions:\n      contents: write/);
  assert.match(publish, /github\.event_name != 'pull_request'/);
  assert.match(publish, /github\.ref == 'refs\/heads\/main'/);

  // Capture never persists write credentials.
  assert.match(capture, /persist-credentials: false/);
  assert.doesNotMatch(capture, /git push/);

  // Publish checks out ONLY the dedicated branch and never checks out main.
  assert.match(publish, /ref: showcase-assets/);
  assert.doesNotMatch(publish, /ref: main\n/);
  assert.match(publish, /ref: \$\{\{ github\.sha \}\}\n\s+path: trusted-source/);
  assert.match(publish, /git push origin HEAD:showcase-assets/);
  assert.match(publish, /rev-parse --abbrev-ref HEAD\)" != "showcase-assets"/);

  // The artifact is data only: trusted code and plan come from a pinned,
  // credential-free source checkout in a separate path.
  assert.match(publish, /path: trusted-source/);
  assert.match(publish, /ref: \$\{\{ github\.sha \}\}/);
  assert.match(publish, /persist-credentials: false/);
  assert.match(publish, /trusted-source\/scripts\/showcase_assets\.py validate/);
  assert.match(publish, /trusted-source\/scripts\/review\/plan-showcase\.json/);
  assert.doesNotMatch(publish, /python3 \/tmp\/showcase-artifact\/showcase_assets\.py/);
  assert.match(publish, /artifact may not carry executable code or a plan/);

  // Publication advances through trusted main history and needs a canonical set.
  assert.match(publish, /outside live main history/);
  assert.match(publish, /merge-base --is-ancestor/);
  assert.match(publish, /README-canonical screenshot missing/);
  assert.match(publish, /already-current=true/);
  assert.match(publish, /needs\.capture\.outputs\.canonical == 'true'/);

  // No new secret or token: the only secret reference is the built-in token.
  const secretRefs = source.match(/secrets\.[A-Z_]+/g) ?? [];
  for (const ref of secretRefs) assert.equal(ref, 'secrets.GITHUB_TOKEN');
});

test('showcase publication cannot be cancelled by a routine verification run', () => {
  const source = read('showcase.yml');
  assert.match(source, /group: showcase-publish\n      cancel-in-progress: false/);
});

test('editor dialog derives its private browser cache from RUNNER_TEMP in a step', () => {
	const source = read('editor-dialog.yml');
	for (const block of jobEnvBlocks(source)) {
		assert.doesNotMatch(block.text, /PLAYWRIGHT_BROWSERS_PATH/);
	}
	assert.match(
		source,
		/PLAYWRIGHT_BROWSERS_PATH\s*=\s*["']?\$RUNNER_TEMP\/carbonpanel-editor-browsers["']?/
	);
	assert.match(source, />>\s*["']?\$GITHUB_ENV["']?/);
});

// gh CLI authenticates from GH_TOKEN on its OWN step: a token set on another
// step or job is not inherited. The v2.0.0 publish gate failed closed because
// verify-publication-ref called gh (via scripts/release.py) without its own
// GH_TOKEN. Guard every gh-calling publication gate step in both lanes.
const GH_SUBCOMMANDS = new Set([
  'plan',
  'preflight-immutable',
  'verify-publication-ref',
  'verify-main-ci',
  'release-record',
  'publish',
  'verify-release-record',
  'alias-promotion',
  'promote-alias',
]);

function parseSteps(source) {
  const lines = source.split('\n');
  const steps = [];
  let current = null;
  let mode = 'none';
  for (let index = 0; index < lines.length; index++) {
    const line = lines[index];
    if (/^      - /.test(line)) {
      if (current) steps.push(current);
      current = { line: index + 1, name: '', env: new Set(), run: '' };
      mode = 'none';
    }
    if (!current || /^\s*$/.test(line)) continue;
    const named = line.match(/^      - name:\s*(.+?)\s*$/);
    if (named) current.name = named[1];
    if (/^        env:\s*$/.test(line)) {
      mode = 'env';
      continue;
    }
    if (/^        run:/.test(line)) {
      mode = 'run';
      current.run += line.replace(/^        run:\s*/, '') + '\n';
      continue;
    }
    if (mode === 'env') {
      const key = line.match(/^          ([A-Za-z_][A-Za-z0-9_]*):/);
      if (key) current.env.add(key[1]);
      else if (/^\s{0,10}\S/.test(line)) mode = 'none';
    } else if (mode === 'run') {
      if (/^ {10,}/.test(line)) current.run += line.trim() + '\n';
      else mode = 'none';
    }
  }
  if (current) steps.push(current);
  return steps;
}

function callsGh(step) {
  const run = step.run.split('\n').filter((line) => !/^\s*#/.test(line)).join('\n');
  if (/\bgh\s/.test(run)) return true;
  return [...run.matchAll(/scripts\/release\.py\s+([a-z0-9-]+)/g)]
    .some((match) => GH_SUBCOMMANDS.has(match[1]));
}

test('every gh-calling publication step carries its own GH_TOKEN', () => {
  const offenders = [];
  for (const name of ['release.yml', 'cd.yml']) {
    for (const step of parseSteps(read(name))) {
      if (callsGh(step) && !step.env.has('GH_TOKEN')) {
        offenders.push(`${name}:${step.line} (${step.name || 'unnamed'})`);
      }
    }
  }
  assert.deepEqual(offenders, [], `gh-calling steps without GH_TOKEN: ${offenders.join(', ')}`);
});

test('node VM arm64 acceptance runs at exact same-repo PR heads without secrets', () => {
  const source = read('node-vm-arm64-acceptance.yml');
  assert.match(source, /on:\n  workflow_dispatch:/);
  assert.match(source, /\n  pull_request:\n    paths:\n/);
  assert.doesNotMatch(source, /pull_request_target/);
  assert.match(source, /github\.event_name != 'pull_request' \|\| github\.event\.pull_request\.head\.repo\.full_name == github\.repository/);
  assert.match(source, /ref: \$\{\{ github\.event\.pull_request\.head\.sha \|\| github\.sha \}\}/);
  assert.match(source, /EVENT_SHA: \$\{\{ github\.event\.pull_request\.head\.sha \|\| github\.sha \}\}/);
  assert.match(source, /persist-credentials: false/);
  assert.match(source, /permissions:\n  contents: read/);
  assert.match(source, /disk_size:\n/);
  assert.match(source, /--disk-size "\$DISK_SIZE"/);
  assert.match(
    readFileSync(join(root, 'scripts', 'node_vm_arm64_acceptance.py'), 'utf8'),
    /--restrict-user-network/
  );
  assert.match(
    readFileSync(join(root, 'scripts', 'node_vm_arm64_acceptance.py'), 'utf8'),
    /--disk-size/
  );
  assert.equal((source.match(/secrets\./g) ?? []).length, 0);
});

test('verify-publication-ref gate sets GH_TOKEN in its own step env', () => {
  const step = parseSteps(read('release.yml')).find(
    (candidate) => candidate.name === 'Verify trusted ref and exact main CI for an explicit publication'
  );
  assert.ok(step, 'verify-publication-ref step is missing');
  assert.match(step.run, /verify-publication-ref/);
  assert.ok(
    step.env.has('GH_TOKEN'),
    'verify-publication-ref calls gh; it must set GH_TOKEN in its own step env'
  );
});

test('server archive UI rehearsal keeps the RPC job and adds a read-only disposable UI job', () => {
  const source = read('server-archive-rehearsal.yml');

  // The existing RPC receipt keeps its exact artifact name and permissions.
  assert.match(source, /permissions:\n  contents: read/);
  assert.match(
    source,
    /name: server-archive-rehearsal-\$\{\{ github\.event\.pull_request\.head\.sha \|\| github\.sha \}\}/
  );
  assert.match(source, /bash scripts\/qualify-server-archive-hosted\.sh "\$RUNNER_TEMP\/server-archive-rehearsal"/);

  const uiStart = source.indexOf('\n  ui:\n');
  assert.ok(uiStart >= 0, 'the production UI job is missing');
  const ui = source.slice(uiStart);

  // Fork PRs still cannot run PR-contributed code with a Docker socket.
  assert.match(ui, /github\.event\.pull_request\.head\.repo\.full_name == github\.repository/);
  // The UI job checks out the same PR head it builds and photographs.
  assert.match(ui, /ref: \$\{\{ github\.event\.pull_request\.head\.sha \|\| github\.sha \}\}/);
  assert.match(ui, /persist-credentials: false/);
  // The production frontend mode is explicit and uses the shared hosted wrapper.
  assert.match(ui, /ARCHIVE_UI: '1'/);
  assert.match(ui, /bash scripts\/qualify-server-archive-hosted\.sh "\$RUNNER_TEMP\/server-archive-ui"/);
  // The browser driver is validated offline before any disposable service starts.
  assert.match(ui, /node --test scripts\/qualify-archive-ui-hosted\.test\.mjs/);
  assert.match(ui, /node --check scripts\/qualify-archive-ui-hosted\.mjs/);
  // Evidence survives a failed run but no write scope or credential is added.
  assert.match(
    ui,
    /name: server-archive-ui-\$\{\{ github\.event\.pull_request\.head\.sha \|\| github\.sha \}\}/
  );
  assert.match(ui, /if: always\(\)[\s\S]*actions\/upload-artifact/);
  assert.doesNotMatch(ui, /secrets\./);
  assert.doesNotMatch(ui, /contents: write|packages: write|id-token: write/);
});

// Job ids are the only two-space keys under `jobs:`; their bodies contain
// everything indented deeper. Slice one job's body for step-level assertions.
function jobSection(source, name) {
  const marker = `\n  ${name}:\n`;
  const start = source.indexOf(marker);
  assert.ok(start >= 0, `job ${name} is missing`);
  const body = source.slice(start + marker.length);
  const next = body.search(/\n  [A-Za-z0-9_-]+:\n/);
  return next < 0 ? body : body.slice(0, next);
}

test('backend lint gate compares against a git base instead of the PR diff API', () => {
  const section = jobSection(read('ci.yml'), 'lint-backend');
  const steps = section
    .split(/\n(?=      - )/)
    .filter((part) => part.includes('golangci/golangci-lint-action'));
  const ifLine = (step) => (step.match(/^        if:\s*(.+)$/m) ?? [])[1] ?? '';

  assert.equal(steps.length, 4, 'expected event-specific lint gate steps');
  for (const step of steps) assert.match(step, /version: v2\.13\.2/);

  // Pull requests use the exact base commit, not the action's diff API (which
  // rejects PRs over 20,000 lines before linting starts).
  const pr = steps.find((step) => ifLine(step) === "github.event_name == 'pull_request'");
  assert.ok(pr, 'pull request lint step is missing');
  assert.match(pr, /only-new-issues:\s*'false'/);
  assert.match(
    pr,
    /^\s+args:\s*--new-from-rev=\$\{\{\s*github\.event\.pull_request\.base\.sha\s*\}\}\s*$/m
  );

  const mergeGroup = steps.find((step) => ifLine(step) === "github.event_name == 'merge_group'");
  assert.ok(mergeGroup, 'queued lint step is missing');
  assert.match(mergeGroup, /only-new-issues:\s*'false'/);
  assert.match(
    mergeGroup,
    /^\s+args:\s*--new-from-rev=\$\{\{\s*github\.event\.merge_group\.base_sha\s*\}\}\s*$/m
  );

  // Pushes gate the commits introduced by this push via the previous tip.
  const push = steps.find((step) => /github\.event_name == 'push'/.test(ifLine(step)));
  assert.ok(push, 'push lint step is missing');
  assert.match(push, /only-new-issues:\s*'false'/);
  assert.match(push, /github\.event\.before != ''/);
  assert.match(push, /github\.event\.before != '0000000000000000000000000000000000000000'/);
  assert.match(
    push,
    /^\s+args:\s*--new-from-rev=\$\{\{\s*github\.event\.before\s*\}\}\s*$/m
  );

  // No usable base falls back to the previous behavior rather than an empty or
  // all-zero revision.
  const fallback = steps.find((step) => ifLine(step).includes("github.event.before == ''"));
  assert.ok(fallback, 'fallback lint step is missing');
  assert.match(ifLine(fallback), /^github\.event_name == 'push' &&/);
  assert.match(fallback, /only-new-issues:\s*'true'/);
  assert.doesNotMatch(fallback, /--new-from-rev=/);

  for (const step of steps) {
    const args = (step.match(/^\s+args:\s*(.+)$/m) ?? [])[1] ?? '';
    if (!args.includes('--new-from-rev=')) continue;
    const revision = args.slice(args.indexOf('--new-from-rev=') + '--new-from-rev='.length).trim();
    assert.ok(revision, `empty --new-from-rev in step: ${step}`);
    assert.doesNotMatch(revision, /^['"]?0+['"]?$/, `all-zero --new-from-rev in step: ${step}`);
    assert.doesNotMatch(step, /only-new-issues:\s*'true'/);
  }

  // The full-debt report remains, independent of the changed-line gate.
  const report = section
    .split(/\n(?=      - )/)
    .find((part) => part.includes('- name: Record full lint debt'));
  assert.ok(report, 'full lint debt report step is missing');
  assert.match(report, /if: always\(\)/);
  assert.match(report, /golangci-lint run/);
});

// Slice one job body so a test cannot match a key from a sibling job (for
// example a non-browser job on the same workflow that legitimately stays on
// ubuntu-latest).
function jobBlock(source, id) {
  const lines = source.split('\n');
  const jobsIndex = lines.indexOf('jobs:');
  const start = lines.findIndex((line, index) => index > jobsIndex && line === `  ${id}:`);
  if (start < 0) return null;
  const end = lines.findIndex(
    (line, index) => index > start && /^  [A-Za-z0-9_-]+:\s*(?:#.*)?$/.test(line)
  );
  return lines.slice(start, end < 0 ? lines.length : end).join('\n');
}

// Playwright install-deps runs apt-get update against the Microsoft Ubuntu
// repo. ubuntu-latest moved to 26.04, where that repo returns HTTP 403, so the
// browser jobs use the newest release whose repo is published (noble/24.04).
test('browser review jobs install apt deps on an Ubuntu release the Microsoft repo publishes', () => {
  const jobs = [
    {
      workflow: 'modpacks-review.yml',
      job: 'journeys',
      install: /node scripts\/review\/setup-browser\.mjs --with-deps/,
    },
    {
      workflow: 'review-ownership.yml',
      job: 'driver',
      install: /node scripts\/review\/setup-browser\.mjs --with-deps/,
    },
    {
      workflow: 'showcase.yml',
      job: 'capture',
      install: /node scripts\/review\/setup-browser\.mjs --with-deps/,
    },
    {
      workflow: 'editor-dialog.yml',
      job: 'editor-dialog',
      install: /bunx playwright install --with-deps chromium/,
    },
  ];
  for (const { workflow, job, install } of jobs) {
    const block = jobBlock(read(workflow), job);
    assert.ok(block, `${workflow}: job ${job} is missing`);
    if (workflow === 'review-ownership.yml') {
      // The matrix still crosses OSes; only its Ubuntu leg is pinned.
      assert.match(block, /^        os: \[ubuntu-24\.04, windows-latest\]$/m);
      assert.match(block, /^    runs-on: \$\{\{ matrix\.os \}\}$/m);
    } else {
      assert.match(block, /^    runs-on: ubuntu-24\.04$/m);
    }
    assert.doesNotMatch(block, /runs-on: ubuntu-latest/);
    assert.match(block, install);
  }
});

test('server archive UI path filters cover the frontend surfaces the job builds', () => {
  const source = read('server-archive-rehearsal.yml');
  const filterStart = source.indexOf('    paths:\n');
  const permissions = source.indexOf('\npermissions:');
  assert.ok(filterStart >= 0 && permissions > filterStart, 'PR path filters are missing');
  const filters = source.slice(filterStart, permissions);
  const required = [
    'web/carbon-panel/src/routes/login/**',
    'web/carbon-panel/src/lib/components/carbon/**',
    'web/carbon-panel/src/lib/api/rpc-client.ts',
    'web/carbon-panel/src/lib/stores/auth.ts',
    // Login and the archive wizard import both config files at build time.
    'web/carbon-panel/sveltekit.config.js',
    'web/carbon-panel/vite.config.ts',
  ];
  for (const filter of required) {
    assert.ok(filters.includes(`      - '${filter}'\n`), `missing path filter: ${filter}`);
    if (!filter.includes('*')) {
      assert.ok(existsSync(join(root, filter)), `path filter does not exist: ${filter}`);
    }
  }
});

test('PR cross-engine smoke can omit the unused component fixture', () => {
  const source = read('ci.yml');
  const crossEngine = jobSection(source, 'test-frontend-a11y-cross-engine');
  const chromium = jobSection(source, 'test-frontend-a11y');
  const prOnlyOption = "${{ github.event_name == 'pull_request' && '--packaged-routes-only' || '' }}";

  for (const engine of ['firefox', 'webkit']) {
    assert.ok(crossEngine.includes(`run: node a11y-check.mjs --engine=${engine} ${prOnlyOption}\n`));
    assert.equal(parseA11yOptions([`--engine=${engine}`]).needsComponentFixture, true);
    assert.deepEqual(parseA11yOptions([`--engine=${engine}`, '--packaged-routes-only']), {
      engine, dashboardOnly: false, shellOnly: false, needsComponentFixture: false
    });
  }

  assert.match(chromium, /^        run: node a11y-check\.mjs$/m);
  assert.doesNotMatch(chromium, /--packaged-routes-only/);
  assert.deepEqual(parseA11yOptions([]), {
    engine: 'chromium', dashboardOnly: false, shellOnly: false, needsComponentFixture: true
  });
  for (const option of ['--dashboard-telemetry-only', '--shell-only']) {
    assert.equal(parseA11yOptions([option]).needsComponentFixture, false);
    assert.throws(
      () => parseA11yOptions(['--engine=firefox', '--packaged-routes-only', option]),
      /requires Firefox or WebKit route smoke/
    );
  }
  assert.throws(() => parseA11yOptions(['--packaged-routes-only']), /requires Firefox or WebKit route smoke/);
});

test('developer launcher skips only on affirmative verified PR scope', () => {
  const source = read('build-inputs.yml');
  const inspector = jobSection(source, 'module-scope');
  assert.match(inspector, /^    if: github\.event_name == 'pull_request'$/m);
  assert.match(inspector, /^      skip_launcher: \$\{\{ steps\.scope\.outputs\.skip_launcher \}\}$/m);

  const launcher = jobSection(source, 'launcher');
  assert.match(launcher, /^    needs: module-scope$/m);
  assert.equal(
    launcher.match(/^    if: \$\{\{ (.+) \}\}$/m)?.[1],
    "!cancelled() && (github.event_name != 'pull_request' || " +
      "needs.module-scope.result != 'success' || needs.module-scope.outputs.skip_launcher != 'true')"
  );
  assert.match(launcher, /^        os: \[ubuntu-latest, windows-latest\]$/m);
  for (const job of ['generated-proto', 'ignore-policy', 'panel-image']) {
    assert.doesNotMatch(jobSection(source, job), /^    (if|needs):/m);
  }
});

test('merge groups run the unfiltered CI gate on the exact combined commit', () => {
  const source = read('ci.yml');
  const jobs = source.slice(source.indexOf('\njobs:\n'));
  const entries = [...jobs.matchAll(/^  ([a-z][a-z0-9-]*):\n([\s\S]*?)(?=^  [a-z][a-z0-9-]*:|$(?![\s\S]))/gm)];
  const byId = new Map(entries.map(([, id, block]) => [id, block]));
  const gate = byId.get('merge-queue-gate');
  assert.ok(gate);
  assert.match(source, /on:\n  push:\n    branches:\n      - main\n[\s\S]*?^  pull_request:\n  merge_group:\n    types: \[checks_requested\]\n\npermissions:\n  contents: read\n\nconcurrency:/m);
  assert.match(gate, /^    name: Merge Queue Gate$/m);
  assert.match(gate, /^    if: always\(\) && \(github\.event_name == 'pull_request' \|\| github\.event_name == 'merge_group'\)$/m);
  assert.match(gate, /^    permissions: \{\}$/m);
  const dependencies = [...gate.matchAll(/^      - ([a-z][a-z0-9-]*)$/gm)].map(([, id]) => id);
  assert.deepEqual(dependencies.sort(), [...byId.keys()].filter((id) => id !== 'merge-queue-gate').sort());

  const prAndMainOnly = [];
  for (const [id, block] of byId) {
    if (id === 'merge-queue-gate') continue;
    const jobCondition = block.match(/^    if: (.+)$/m)?.[1];
    if (!jobCondition) continue;
    const expected = "github.event_name != 'merge_group'" +
      (['test-windows-compile', 'test-windows-files', 'test-race'].includes(id)
        ? " && needs.scope.outputs.presentation_only != 'true'" : "");
    assert.equal(jobCondition, expected);
    prAndMainOnly.push(id);
  }
  const allowlistedSkips = [...gate.matchAll(/^ +"([a-z][a-z0-9-]*)",$/gm)].map(([, id]) => id);
  assert.deepEqual(allowlistedSkips.sort(), prAndMainOnly.sort());
  assert.ok(!prAndMainOnly.includes('test-backend'));
  assert.ok(!prAndMainOnly.includes('test-frontend'));
  assert.ok(!prAndMainOnly.includes('mcp-coverage'));
  const scope = byId.get('scope');
  assert.match(scope, /ref: \$\{\{ github\.sha \}\}/);
  assert.match(scope, /fetch-depth: 2/);
  assert.match(scope, /persist-credentials: false/);
  assert.match(scope, /python3 scripts\/ci_scope\.py/);

  assert.match(byId.get('proto-breaking'), /BASE_SHA: \$\{\{ github\.event\.merge_group\.base_sha \}\}\n        run: buf breaking --against "\.git#ref=\$BASE_SHA"/);
});

test('the CI gate refuses failed, cancelled, or unexpectedly skipped checks', () => {
  const gate = jobSection(read('ci.yml'), 'merge-queue-gate');
  const source = gate.match(/python3 - <<'PY'\n([\s\S]*?)^ {10}PY$/m)?.[1];
  assert.ok(source, 'gate evaluator is missing');
  const script = source.replace(/^ {10}/gm, '');
  const python = process.platform === 'win32' ? 'python' : 'python3';
  const evaluate = (event, outcomes, presentation = 'false') => {
    const results = Object.fromEntries(
      Object.entries(outcomes).map(([job, result]) => [job, { result }])
    );
    const result = spawnSync(python, ['-'], {
      input: script,
      encoding: 'utf8',
      env: { ...process.env, CI_EVENT: event, CI_RESULTS: JSON.stringify(results), PRESENTATION_ONLY: presentation }
    });
    assert.ifError(result.error);
    return result;
  };

  const passing = { scope: 'success', 'test-backend': 'success', 'test-race': 'success' };
  const scheduledSkips = { ...passing, 'test-race': 'skipped' };
  assert.equal(evaluate('pull_request', passing).status, 0);
  assert.equal(evaluate('merge_group', scheduledSkips).status, 0);
  assert.match(evaluate('pull_request', scheduledSkips).stderr, /'test-race': 'skipped'/);
  for (const result of ['failure', 'cancelled', 'skipped']) {
    const failed = evaluate('merge_group', { ...scheduledSkips, 'test-backend': result });
    assert.equal(failed.status, 1);
    assert.match(failed.stderr, new RegExp(`'test-backend': '${result}'`));
  }
  assert.equal(evaluate('merge_group', { ...passing, 'test-race': 'cancelled' }).status, 1);
  assert.equal(evaluate('merge_group', {}).status, 1);
  assert.equal(evaluate('pull_request', scheduledSkips, 'true').status, 0);
  assert.equal(evaluate('pull_request', { ...scheduledSkips, scope: 'failure' }, 'true').status, 1);
  assert.equal(evaluate('pull_request', { ...scheduledSkips, 'test-backend': 'skipped' }, 'true').status, 1);
  assert.equal(evaluate('pull_request', { ...scheduledSkips, 'test-race': 'cancelled' }, 'true').status, 1);
  assert.equal(evaluate('pull_request', { ...scheduledSkips, 'test-race': 'failure' }, 'true').status, 1);
});

test('merge-group CI cannot qualify as a main publication trigger', () => {
  for (const workflow of ['cd.yml', 'docs-only-publish.yml']) {
    const source = read(workflow);
    assert.match(source, /workflow_run:\n    workflows: \["Continuous Integration"\]/);
    assert.match(
      source,
      /github\.event\.workflow_run\.event == 'push'[\s\S]{0,250}github\.event\.workflow_run\.head_branch == 'main'/
    );
    assert.doesNotMatch(source, /^  merge_group:/m);
  }
});

test('registry mirror deploy serialization matches its mutating job eligibility', () => {
  const source = read('registry-mirror.yml');
  assert.match(source, /^permissions: \{\}$/m);
  assert.doesNotMatch(source, /^concurrency:/m);
  const gate = jobSection(source, 'gate');
  const docker = jobSection(source, 'docker');
  const ghcr = jobSection(source, 'ghcr');
  assert.match(gate, /permissions:\n      actions: read/);
  assert.match(
    gate,
    /if: >-\n      github\.repository == 'carbon-mine\/carbonpanel' &&\n      \(\(github\.event_name == 'workflow_dispatch' && github\.ref == 'refs\/heads\/main'\) \|\|\n      \(github\.event_name == 'workflow_run' && github\.event\.workflow_run\.conclusion == 'success' &&\n      github\.event\.workflow_run\.head_repository\.full_name == github\.repository\)\)/
  );
  assert.doesNotMatch(gate, /\n    concurrency:/);
  assert.doesNotMatch(gate, /pages-deploy/);
  assert.doesNotMatch(gate, /\|\s*WORKFLOW_NAME=.*python3\s+-\s+<<'PY'/);
  assert.match(docker, /needs: gate/);
  assert.match(docker, /if: needs\.gate\.outputs\.publish == 'true'/);
  assert.match(docker, /concurrency:\n      group: pages-deploy\n      cancel-in-progress: false\n      queue: max/);
  assert.match(ghcr, /concurrency:\n      group: pages-deploy\n      cancel-in-progress: false\n      queue: max/);

  assert.match(gate, /attempts\/\$\{RUN_ATTEMPT\}\/jobs\?per_page=100/);
  const scriptSource = gate.match(/python3 - "\$jobs_file" <<'PY'\n([\s\S]*?)^ {10}PY$/m)?.[1];
  assert.ok(scriptSource, 'mirror gate evaluator is missing');
  const script = scriptSource.replace(/^ {10}/gm, '');
  const cd = read('cd.yml');
  const release = read('release.yml');
  assert.match(cd, /^name: Docker Hub CD$/m);
  assert.match(cd, /name: Qualified channel transaction \(both registries and docs\)/);
  assert.match(cd, /name: Confirm final alias and canonical docs agreement/);
  assert.match(release, /^name: Carbon Panel Release$/m);
  assert.match(release, /name: Publish immutable version tag after fail-closed preflight/);
  assert.match(release, /name: Verify the version tag digest and both architectures/);
  assert.match(release, /name: Qualified stable channel transaction \(docs marker bound\)/);
  assert.match(release, /name: Verify the deployed public stable marker matches the exact revision/);
  assert.match(release, /name: Promote moving aliases from the verified digest/);
  assert.match(release, /name: Verify promoted aliases by live observation before publication/);

  const python = process.platform === 'win32' ? 'python' : 'python3';
  const dir = mkdtempSync(join(tmpdir(), 'mirror-gate-test-'));
  try {
    const scriptFile = join(dir, 'gate.py');
    writeFileSync(scriptFile, script, 'utf8');
    let seq = 0;
    const runScript = (workflow, pages) => {
      const payloadFile = join(dir, `jobs-${seq++}.json`);
      writeFileSync(payloadFile, JSON.stringify(pages), 'utf8');
      const result = spawnSync(python, [scriptFile, payloadFile], {
        encoding: 'utf8',
        env: { ...process.env, WORKFLOW_NAME: workflow },
      });
      assert.ifError(result.error);
      return result;
    };

    const nightlyJob = 'Qualified channel transaction (both registries and docs)';
    const nightlyProof = 'Confirm final alias and canonical docs agreement';
    const releaseProofs = {
      'Publish immutable version tag after fail-closed preflight': 'Verify the version tag digest and both architectures',
      'Qualified stable channel transaction (docs marker bound)': 'Verify the deployed public stable marker matches the exact revision',
      'Promote moving aliases from the verified digest': 'Verify promoted aliases by live observation before publication',
    };
    const jobWithStep = (name, stepName, stepConclusion = 'success', jobConclusion = 'success', jobStatus = 'completed', stepStatus = 'completed') => ({
      name,
      status: jobStatus,
      conclusion: jobConclusion,
      steps: stepName ? [{ name: stepName, status: stepStatus, conclusion: stepConclusion }] : [],
    });

    // Real Nightly publication succeeds; no-op (stale main) with skipped proof step returns false.
    assert.equal(runScript('Docker Hub CD', [{ total_count: 1, jobs: [jobWithStep(nightlyJob, nightlyProof)] }]).stdout.trim(), 'true');
    assert.equal(runScript('Docker Hub CD', [{ total_count: 1, jobs: [jobWithStep(nightlyJob, nightlyProof, 'skipped')] }]).stdout.trim(), 'false');
    assert.equal(runScript('Docker Hub CD', [{ total_count: 1, jobs: [jobWithStep(nightlyJob, 'Resolve the exact current main revision', 'success')] }]).stdout.trim(), 'false');
    assert.equal(runScript('Docker Hub CD', [{ total_count: 1, jobs: [jobWithStep(nightlyJob, nightlyProof, 'success', 'success', 'completed', 'in_progress')] }]).stdout.trim(), 'false');
    for (const bad of ['skipped', 'cancelled', 'neutral', 'failure', null]) {
      assert.equal(runScript('Docker Hub CD', [{ total_count: 1, jobs: [jobWithStep(nightlyJob, nightlyProof, 'success', bad)] }]).stdout.trim(), 'false');
      assert.equal(runScript('Docker Hub CD', [{ total_count: 1, jobs: [jobWithStep(nightlyJob, nightlyProof, bad, 'success')] }]).stdout.trim(), 'false');
    }
    assert.equal(runScript('Docker Hub CD', [{ total_count: 1, jobs: [jobWithStep(nightlyJob, nightlyProof, 'success', 'success', 'in_progress')] }]).stdout.trim(), 'false');
    assert.equal(runScript('Docker Hub CD', [{ total_count: 1, jobs: [jobWithStep('Build the Nightly image and stage its digest', nightlyProof)] }]).stdout.trim(), 'false');
    for (const [jobName, proofStep] of Object.entries(releaseProofs)) {
      assert.equal(runScript('Carbon Panel Release', [
        { total_count: 2, jobs: [jobWithStep('Validate release version and source', null)] },
        { total_count: 2, jobs: [jobWithStep(jobName, proofStep)] },
      ]).stdout.trim(), 'true');
      assert.equal(runScript('Carbon Panel Release', [
        { total_count: 2, jobs: [jobWithStep('Validate release version and source', null)] },
        { total_count: 2, jobs: [jobWithStep(jobName, proofStep, 'skipped')] },
      ]).stdout.trim(), 'false');
    }
    // Cross-workflow job name does not match.
    assert.equal(runScript('Docker Hub CD', [{ total_count: 1, jobs: [jobWithStep('Promote moving aliases from the verified digest', 'Verify promoted aliases by live observation before publication')] }]).stdout.trim(), 'false');
    // Fail closed on incomplete, changing, omitted, bool, oversized, malformed, duplicate, or unsupported payloads.
    assert.equal(runScript('Carbon Panel Release', [{ total_count: 2, jobs: [jobWithStep('Validate release version and source', null)] }]).status, 1);
    assert.equal(runScript('Carbon Panel Release', [
      { total_count: 2, jobs: [jobWithStep('Validate release version and source', null)] },
      { total_count: 3, jobs: [jobWithStep('Promote moving aliases from the verified digest', releaseProofs['Promote moving aliases from the verified digest'])] },
    ]).status, 1);
    assert.equal(runScript('Docker Hub CD', [{ jobs: [jobWithStep(nightlyJob, nightlyProof)] }]).status, 1);
    assert.equal(runScript('Docker Hub CD', [{ total_count: true, jobs: [jobWithStep(nightlyJob, nightlyProof)] }]).status, 1);
    assert.equal(runScript('Docker Hub CD', [{ total_count: 1, jobs: [jobWithStep('Validate release version and source', null), jobWithStep(nightlyJob, nightlyProof)] }]).status, 1);
    assert.equal(runScript('Docker Hub CD', [{ total_count: 1, jobs: null }]).status, 1);
    assert.equal(runScript('Docker Hub CD', [{ total_count: 1, jobs: [{ name: nightlyJob, status: 'completed', conclusion: 'success', steps: null }] }]).status, 1);
    assert.equal(runScript('Docker Hub CD', [{ total_count: 1, jobs: [{ name: nightlyJob, status: 'completed', conclusion: 'success', steps: [{ name: nightlyProof, status: 'completed', conclusion: 'success' }, { name: nightlyProof, status: 'completed', conclusion: 'skipped' }] }] }]).status, 1);
    assert.equal(runScript('Docker Hub CD', [{ total_count: 2, jobs: [jobWithStep(nightlyJob, nightlyProof), jobWithStep(nightlyJob, nightlyProof, 'skipped', 'failure')] }]).status, 1);
    assert.equal(runScript('Other Workflow', [{ total_count: 1, jobs: [jobWithStep(nightlyJob, nightlyProof)] }]).status, 1);
    assert.equal(runScript('Docker Hub CD', []).status, 1);
    assert.equal(runScript('Docker Hub CD', [{ total_count: 0, jobs: [] }]).status, 1);
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

test('PR race lanes share one aggregate dependency and main keeps the full lane', () => {
  const source = read('ci.yml');
  const race = jobSection(source, 'test-race');
  const gate = jobSection(source, 'merge-queue-gate');
  assert.match(race, /fail-fast: false/);
  assert.match(race, /fromJSON\(github\.event_name == 'pull_request' && '\["packages","services-1","services-2"\]' \|\| '\["full"\]'\)/);
  assert.match(race, /run: python3 scripts\/race_ci\.py "\$RACE_LANE"/);
  assert.match(gate, /^      - test-race$/m);
});

test('pull requests run the tests of the ruleset check', () => {
  // ruleset-drift.yml runs them on a schedule or by hand, never for a pull
  // request, so this job is what stops a change that breaks the check.
  const tools = jobSection(read('ci.yml'), 'release-tools');
  assert.doesNotMatch(tools, /^    if:/m);
  assert.match(tools, /^      - run: python3 -m unittest (?:\S+ )*scripts\.test_check_rulesets(?: \S+)*$/m);
});
