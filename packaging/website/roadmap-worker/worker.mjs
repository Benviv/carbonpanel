// SPDX-License-Identifier: MPL-2.0

import { dashboardEndpoint, refreshDashboard, serveDashboard } from "./dashboard.mjs";

const endpoint = "/api/roadmap/next-stable";
const categoryFields = Object.freeze({
  new: "notStarted",
  indeterminate: "inProgress",
  done: "done",
});
const pageSize = 100;
const pageLimit = 20;

class SyncError extends Error {}

const saveSnapshot = `
  INSERT INTO roadmap_snapshot
    (id, not_started, in_progress, done, synced_at, scheduled_at)
  VALUES (1, ?, ?, ?, ?, ?)
  ON CONFLICT (id) DO UPDATE SET
    not_started = excluded.not_started,
    in_progress = excluded.in_progress,
    done = excluded.done,
    synced_at = excluded.synced_at,
    scheduled_at = excluded.scheduled_at
  WHERE excluded.scheduled_at > roadmap_snapshot.scheduled_at
`;
const readSnapshot = "SELECT not_started, in_progress, done, synced_at FROM roadmap_snapshot WHERE id = 1";

function sourceSettings(env) {
  const { JIRA_CLOUD_ID, JIRA_PROJECT_KEY, JIRA_FIX_VERSION_ID, JIRA_ACCOUNT_EMAIL, JIRA_API_TOKEN } = env;
  if (
    typeof JIRA_CLOUD_ID !== "string" ||
    !/^[a-f0-9]{8}-(?:[a-f0-9]{4}-){3}[a-f0-9]{12}$/i.test(JIRA_CLOUD_ID) ||
    typeof JIRA_PROJECT_KEY !== "string" ||
    !/^[A-Z][A-Z0-9]{1,127}$/.test(JIRA_PROJECT_KEY) ||
    typeof JIRA_FIX_VERSION_ID !== "string" ||
    !/^[1-9][0-9]{0,19}$/.test(JIRA_FIX_VERSION_ID) ||
    typeof JIRA_ACCOUNT_EMAIL !== "string" ||
    !/^[^\s:@]+@[^\s:@]+$/.test(JIRA_ACCOUNT_EMAIL) ||
    typeof JIRA_API_TOKEN !== "string" ||
    !/^[!-~]+$/.test(JIRA_API_TOKEN)
  ) {
    throw new SyncError("Jira source settings are incomplete");
  }
  return {
    root: "https://api.atlassian.com/ex/jira/" + JIRA_CLOUD_ID + "/rest/api/3",
    jql: "project = " + JIRA_PROJECT_KEY + " AND fixVersion = " + JIRA_FIX_VERSION_ID + " ORDER BY key ASC",
    version: JIRA_FIX_VERSION_ID,
    project: JIRA_PROJECT_KEY,
    authorization: "Basic " + btoa(JIRA_ACCOUNT_EMAIL + ":" + JIRA_API_TOKEN),
  };
}

async function jiraRead(request, source, path, signal, operation) {
  let response;
  try {
    response = await request(source.root + path, {
      method: "GET",
      headers: { Accept: "application/json", Authorization: source.authorization },
      redirect: "manual",
      signal,
    });
  } catch {
    throw new SyncError(`${operation} request failed`);
  }
  if (!response.ok) throw new SyncError(`${operation} returned HTTP ${response.status}`);
  try {
    return await response.json();
  } catch {
    throw new SyncError(`${operation} returned invalid JSON`);
  }
}

async function searchIssues(request, source, jql, fields, signal) {
  const issues = [];
  const seenIssues = new Set();
  const seenTokens = new Set();
  const params = new URLSearchParams({
    jql,
    fields,
    maxResults: String(pageSize),
    failFast: "true",
  });

  for (let page = 0; page < pageLimit; page++) {
    const result = await jiraRead(request, source, "/search/jql?" + params, signal, "Jira status search");
    if (!Array.isArray(result?.issues) || typeof result.isLast !== "boolean" || result.warningMessages?.length) {
      throw new SyncError("Jira returned an invalid search page");
    }

    for (const issue of result.issues) {
      const category = issue?.fields?.status?.statusCategory?.key;
      if (!Object.hasOwn(categoryFields, category) || typeof issue.id !== "string" || !/^[1-9]\d*$/.test(issue.id) ||
          seenIssues.has(issue.id)) {
        throw new SyncError("Jira returned an invalid or repeated search result");
      }
      seenIssues.add(issue.id);
      issues.push({ id: issue.id, status: categoryFields[category], fields: issue.fields });
    }

    if (result.isLast) return issues;
    const token = result.nextPageToken;
    if (typeof token !== "string" || token.length === 0 || seenTokens.has(token)) {
      throw new SyncError("Jira returned an invalid or repeated page token");
    }
    seenTokens.add(token);
    params.set("nextPageToken", token);
  }
  throw new SyncError("Jira search did not finish within the page budget");
}

async function fetchCounts(request, source) {
  const signal = AbortSignal.timeout(45_000);
  const issues = await searchIssues(request, source, source.jql, "status", signal);
  // Enhanced search can miss an unindexed or inaccessible cohort.
  const versionCount = await jiraRead(request, source, "/version/" + source.version + "/relatedIssueCounts", signal, "Jira version count");
  if (versionCount?.issuesFixedCount !== issues.length) {
    throw new SyncError("Jira version count disagrees with search");
  }
  const counts = { notStarted: 0, inProgress: 0, done: 0 };
  for (const { status } of issues) counts[status]++;
  return counts;
}

export async function refreshSnapshot(env, scheduledAt, request = (url, options) => globalThis.fetch(url, options)) {
  try {
    if (!Number.isSafeInteger(scheduledAt) || scheduledAt <= 0) {
      throw new SyncError("schedule time is invalid");
    }
    const counts = await fetchCounts(request, sourceSettings(env));
    const result = await env.ROADMAP_DB.prepare(saveSnapshot)
      .bind(counts.notStarted, counts.inProgress, counts.done, Date.now(), scheduledAt)
      .run();
    if (!result.success) throw new SyncError("snapshot storage rejected the write");
  } catch (error) {
    // Cloudflare records scheduled exceptions. Never attach upstream errors,
    // request options, response bodies, or D1 errors to the invocation log.
    const detail = error instanceof SyncError ? ` (${error.message})` : "";
    throw new Error(`Roadmap snapshot refresh failed${detail}.`);
  }
}

export async function serveSnapshot(request, env) {
  const url = new URL(request.url);
  if (![endpoint, dashboardEndpoint].includes(url.pathname) || url.search) return new Response(null, { status: 404 });
  if (request.method !== "GET" && request.method !== "HEAD") {
    return new Response(null, { status: 405, headers: { Allow: "GET, HEAD" } });
  }

  try {
    if (url.pathname === dashboardEndpoint) return serveDashboard(request, env);
    const row = await env.ROADMAP_DB.prepare(readSnapshot).first();
    if (row) {
      const remaining = row.not_started + row.in_progress;
      const snapshot = {
        notStarted: row.not_started,
        inProgress: row.in_progress,
        done: row.done,
        remaining,
        total: remaining + row.done,
        lastSyncedAt: new Date(row.synced_at).toISOString(),
      };
      return new Response(request.method === "HEAD" ? null : JSON.stringify(snapshot), {
        headers: {
          "Content-Type": "application/json; charset=utf-8",
          "Cache-Control": "public, max-age=60",
          "X-Content-Type-Options": "nosniff",
        },
      });
    }
  } catch {
    // Public reads return a generic unavailable response.
  }
  return new Response(null, { status: 503, headers: { "Cache-Control": "no-store" } });
}

export async function scheduled(controller, env) {
  const candidate = refreshSnapshot(env, controller.scheduledTime);
  if (!env.ROADMAP_EPIC_MAP) return candidate;

  const dashboard = refreshDashboard(env, controller.scheduledTime, (jql, fields) => {
    const source = sourceSettings(env);
    return searchIssues(
      globalThis.fetch,
      source,
      "project = " + source.project + " AND " + jql,
      fields,
      AbortSignal.timeout(45_000),
    );
  });
  const results = await Promise.allSettled([candidate, dashboard]);
  const failed = results.find((result) => result.status === "rejected");
  if (failed) throw failed.reason;
}

export default { fetch: serveSnapshot, scheduled };
