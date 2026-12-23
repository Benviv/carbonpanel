// SPDX-License-Identifier: MPL-2.0

import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { DatabaseSync } from "node:sqlite";
import test from "node:test";
import publicWorker from "./public.mjs";
import scheduledWorker from "./scheduled.mjs";
import worker, { refreshSnapshot } from "./worker.mjs";

const route = "https://roadmap.test/api/roadmap/next-stable";
const migration = readFileSync(new URL("./migrations/0001_snapshot.sql", import.meta.url), "utf8");
const synthetic = "PRIVATE_FIXTURE_ONLY";

test("the production Worker routes are restricted to the roadmap page and API", () => {
  const config = JSON.parse(readFileSync(new URL("./wrangler.example.json", import.meta.url), "utf8"));
  assert.deepEqual(config.routes, ["/roadmap", "/roadmap/*", "/api/roadmap/*"].map((path) => ({
    pattern: "carbonpanel.dev" + path,
    zone_name: "carbonpanel.dev",
  })));
  assert.deepEqual(config.assets.run_worker_first, ["/api/roadmap/*"]);
  assert.deepEqual(config.triggers.crons, ["*/15 * * * *"]);
  assert.equal(config.workers_dev, false);
  assert.equal(config.preview_urls, false);
});

test("the split deployment gives the public Worker only the snapshot handler", async (t) => {
  assert.deepEqual(Object.keys(scheduledWorker), ["scheduled"]);
  assert.deepEqual(Object.keys(publicWorker), ["fetch"]);
  const env = makeEnv(t);
  await refreshSnapshot(env, 1000, fixture([issue(1, "new")]).fetch);
  const response = await publicWorker.fetch(new Request(route), { ROADMAP_DB: env.ROADMAP_DB });
  assert.equal(response.status, 200);
  assert.equal((await response.json()).remaining, 1);
});

function makeEnv(t) {
  const db = new DatabaseSync(":memory:");
  db.exec(migration);
  db.exec(readFileSync(new URL("./migrations/0002_dashboard.sql", import.meta.url), "utf8"));
  t.after(() => db.close());
  return {
    JIRA_CLOUD_ID: "11111111-1111-1111-1111-111111111111",
    JIRA_PROJECT_KEY: "SYNTHETIC",
    JIRA_FIX_VERSION_ID: "123",
    JIRA_ACCOUNT_EMAIL: "fixture@example.test",
    JIRA_API_TOKEN: synthetic,
    ROADMAP_DB: {
      prepare(sql) {
        const statement = db.prepare(sql);
        return {
          first: async () => statement.get(),
          bind: (...values) => ({ run: async () => ({ success: !!statement.run(...values) }) }),
        };
      },
    },
  };
}

function issue(id, category) {
  return {
    id: String(id),
    key: "SYNTHETIC-" + id,
    self: "https://private.invalid/" + id,
    fields: {
      status: { name: synthetic, statusCategory: { key: category } },
      summary: synthetic,
      description: synthetic,
    },
  };
}

function fixture(issues, split = issues.length, count = issues.length) {
  const requests = [];
  return {
    requests,
    async fetch(input, options) {
      const url = new URL(input);
      requests.push(url);
      assert.equal(url.origin, "https://api.atlassian.com");
      assert.equal(options.method, "GET");
      assert.equal(options.redirect, "manual");
      assert.equal(options.headers.Authorization, "Basic " + btoa("fixture@example.test:" + synthetic));
      if (url.pathname.endsWith("/version/123/relatedIssueCounts")) {
        return Response.json({ issuesFixedCount: count, self: synthetic });
      }
      assert.match(url.pathname, /\/rest\/api\/3\/search\/jql$/);
      assert.equal(url.searchParams.get("jql"), "project = SYNTHETIC AND fixVersion = 123 ORDER BY key ASC");
      assert.equal(url.searchParams.get("fields"), "status");
      if (url.searchParams.get("nextPageToken")) {
        assert.equal(url.searchParams.get("nextPageToken"), "next-fixture-page");
        return Response.json({ issues: issues.slice(split), isLast: true });
      }
      const isLast = split >= issues.length;
      return Response.json({ issues: issues.slice(0, split), isLast, ...(!isLast && { nextPageToken: "next-fixture-page" }) });
    },
  };
}

test("the public route is unavailable before a successful sync and never fetches Jira", async (t) => {
  let accesses = 0;
  const env = makeEnv(t);
  const noStorage = { ROADMAP_DB: { prepare() { accesses++; throw new Error(synthetic); } } };
  assert.equal((await worker.fetch(new Request(route), env)).status, 503);
  assert.equal((await worker.fetch(new Request(route + "?jql=private"), noStorage)).status, 404);
  assert.equal((await worker.fetch(new Request(route + "/other"), noStorage)).status, 404);
  const write = await worker.fetch(new Request(route, { method: "POST" }), noStorage);
  assert.equal(write.status, 405);
  assert.equal(write.headers.get("Allow"), "GET, HEAD");
  assert.equal(accesses, 0);
  const unavailable = await worker.fetch(new Request(route), noStorage);
  assert.equal(unavailable.status, 503);
  assert.equal(await unavailable.text(), "");
});

test("pagination projects only status categories and scoped totals into D1 and GET/HEAD", async (t) => {
  const env = makeEnv(t);
  const upstream = fixture([issue(1, "new"), issue(2, "indeterminate"), issue(3, "done")], 1);
  await refreshSnapshot(env, 1000, upstream.fetch);
  assert.equal(upstream.requests.length, 3);
  const response = await worker.fetch(new Request(route), env);
  assert.equal(response.status, 200);
  const body = await response.text();
  assert.doesNotMatch(body, /PRIVATE|SYNTHETIC|private\.invalid|scheduled_at/);
  const { lastSyncedAt, ...counts } = JSON.parse(body);
  assert.equal(new Date(lastSyncedAt).toISOString(), lastSyncedAt);
  assert.deepEqual(counts, { notStarted: 1, inProgress: 1, done: 1, remaining: 2, total: 3 });
  const head = await worker.fetch(new Request(route, { method: "HEAD" }), env);
  assert.equal(head.status, 200);
  assert.equal(await head.text(), "");
  assert.equal(upstream.requests.length, 3);
});

test("the scheduled handler uses the runtime fetch without following redirects", async (t) => {
  const env = makeEnv(t);
  const upstream = fixture([issue(1, "new")]);
  const fetchMock = t.mock.method(globalThis, "fetch", function (url, options) {
    assert.equal(this, globalThis);
    return upstream.fetch(url, options);
  });
  await worker.scheduled({ scheduledTime: 1000 }, env);
  const before = await (await worker.fetch(new Request(route), env)).text();
  fetchMock.mock.mockImplementation(() => new Response(null, {
    status: 307,
    headers: { Location: "https://private.invalid/" + synthetic },
  }));
  await assert.rejects(worker.scheduled({ scheduledTime: 2000 }, env), {
    message: "Roadmap snapshot refresh failed (Jira status search returned HTTP 307).",
  });
  assert.equal(fetchMock.mock.callCount(), 3);
  assert.equal(await (await worker.fetch(new Request(route), env)).text(), before);
});

test("scope changes and reopens refresh counts, and a late run cannot replace a newer snapshot", async (t) => {
  const env = makeEnv(t);
  await refreshSnapshot(env, 2000, fixture([issue(1, "done"), issue(2, "new")]).fetch);
  await refreshSnapshot(env, 3000, fixture([issue(1, "indeterminate"), issue(3, "new")]).fetch);
  const current = await (await worker.fetch(new Request(route), env)).json();
  assert.deepEqual([current.notStarted, current.inProgress, current.done], [1, 1, 0]);
  await refreshSnapshot(env, 2500, fixture([issue(1, "done")]).fetch);
  assert.deepEqual(await (await worker.fetch(new Request(route), env)).json(), current);
  await refreshSnapshot(env, 4000, fixture([]).fetch);
  assert.equal((await (await worker.fetch(new Request(route), env)).json()).total, 0);
});

test("upstream failures, false zero, and incomplete or malformed results keep the last good snapshot", async (t) => {
  const env = makeEnv(t);
  await refreshSnapshot(env, 1000, fixture([issue(1, "new")]).fetch);
  const before = await (await worker.fetch(new Request(route), env)).text();
  const failures = [
    () => new Response(synthetic, { status: 401 }),
    () => new Response(synthetic, { status: 429, headers: { "Retry-After": "60" } }),
    () => new Response(synthetic, { status: 500 }),
    () => { throw new Error(synthetic); },
    fixture([], 0, 2).fetch,
    fixture([issue(1, "unrecognised")]).fetch,
    fixture([issue(1, "done"), issue(1, "new")], 1).fetch,
    () => Response.json({ issues: [], isLast: false }),
    () => Response.json({ issues: [], isLast: false, nextPageToken: "repeat" }),
  ];
  for (const fetchFailure of failures) {
    await assert.rejects(refreshSnapshot(env, 2000, fetchFailure), (error) => {
      assert.match(error.message, /^Roadmap snapshot refresh failed/);
      assert.doesNotMatch(error.message, /PRIVATE|SYNTHETIC|atlassian\.com|\/search\/jql/);
      return true;
    });
    assert.equal(await (await worker.fetch(new Request(route), env)).text(), before);
  }
});

test("the scheduled dashboard projects approved epic copy and monthly totals from Jira", async (t) => {
  const env = makeEnv(t);
  const now = Date.parse("2026-12-21T06:00:00Z");
  const dashboard = "https://roadmap.test/api/roadmap/dashboard";
  const candidate = fixture([issue(1, "new")]);
  env.ROADMAP_EPIC_MAP = JSON.stringify({ 12: "world-library", 31: "server-portability", 32: "project-context" });
  const old = issue(32, "done");
  old.fields.resolutiondate = "2026-11-15T00:00:00Z";
  const recentlyDone = issue(31, "done");
  recentlyDone.fields.resolutiondate = "2026-12-10T00:00:00Z";
  const other = issue(40, "done");
  other.fields.resolutiondate = "2026-12-13T00:00:00Z";
  const migrated = issue(41, "done");
  migrated.fields.resolutiondate = "2026-10-24T00:00:00Z";
  let active = issue(12, "indeterminate");
  let includeActive = true;
  const requests = [];
  t.mock.method(globalThis, "fetch", async (url, options) => {
    const parsed = new URL(url);
    if (parsed.searchParams.get("fields") !== "status,resolutiondate") return candidate.fetch(url, options);
    requests.push(parsed);
    assert.equal(parsed.searchParams.get("jql"), "project = SYNTHETIC AND issuetype = Epic ORDER BY key ASC");
    assert.equal(parsed.origin, "https://api.atlassian.com");
    assert.equal(options.redirect, "manual");
    return parsed.searchParams.has("nextPageToken")
      ? Response.json({ issues: [other, migrated, old], isLast: true })
      : Response.json({ issues: includeActive ? [active, recentlyDone] : [recentlyDone], isLast: false, nextPageToken: synthetic });
  });

  assert.equal((await publicWorker.fetch(new Request(dashboard), env)).status, 503);
  await scheduledWorker.scheduled({ scheduledTime: now }, env);
  const response = await publicWorker.fetch(new Request(dashboard), { ROADMAP_DB: env.ROADMAP_DB });
  assert.equal(response.status, 200);
  const body = await response.text();
  const payload = JSON.parse(body);
  assert.doesNotMatch(body, /PRIVATE_FIXTURE|SYNTHETIC|private\.invalid|world-library|scheduled_at|resolutiondate/);
  assert.deepEqual(Object.keys(payload), ["epics", "completion", "lastSyncedAt"]);
  assert.deepEqual(payload.epics.map(({ title, status }) => [title, status]), [
    ["World Library", "inProgress"], ["Server export and import", "done"],
  ]);
  assert.ok(payload.epics.every((epic) => Object.keys(epic).join(",") === "title,description,status"));
  assert.deepEqual(payload.completion, [{ month: "2026-11", count: 1 }, { month: "2026-12", count: 2 }]);
  assert.equal(requests.length, 2);
  assert.equal((await publicWorker.fetch(new Request(dashboard + "?jql=private"), env)).status, 404);
  assert.equal((await publicWorker.fetch(new Request(dashboard, { method: "POST" }), env)).status, 405);
  assert.equal(await (await publicWorker.fetch(new Request(dashboard, { method: "HEAD" }), env)).text(), "");

  active = issue(12, "new");
  await scheduledWorker.scheduled({ scheduledTime: now - 60_000 }, env);
  assert.equal(await (await publicWorker.fetch(new Request(dashboard), env)).text(), body);
  includeActive = false;
  await assert.rejects(scheduledWorker.scheduled({ scheduledTime: now + 60_000 }, env), /dashboard refresh failed/);
  assert.equal(await (await publicWorker.fetch(new Request(dashboard), env)).text(), body);
  assert.equal((await publicWorker.fetch(new Request(route), env)).status, 200);
});
