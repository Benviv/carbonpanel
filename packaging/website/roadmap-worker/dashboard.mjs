// SPDX-License-Identifier: MPL-2.0

import catalog from "./epics.json" with { type: "json" };

export const dashboardEndpoint = "/api/roadmap/dashboard";
const firstMonth = Date.UTC(2026, 10);
const day = 86_400_000;
const daysRecent = 30;
const monthLimit = 6;
const statuses = new Set(["notStarted", "inProgress", "done"]);

const saveDashboard = `
  INSERT INTO roadmap_dashboard (id, epics, completion, synced_at, scheduled_at)
  VALUES (1, ?, ?, ?, ?)
  ON CONFLICT (id) DO UPDATE SET
    epics = excluded.epics, completion = excluded.completion,
    synced_at = excluded.synced_at, scheduled_at = excluded.scheduled_at
  WHERE excluded.scheduled_at > roadmap_dashboard.scheduled_at
`;

function monthKey(timestamp) {
  return new Date(timestamp).toISOString().slice(0, 7);
}

function recentMonths(now) {
  const date = new Date(now);
  const months = [];
  for (let offset = monthLimit - 1; offset >= 0; offset--) {
    const start = Date.UTC(date.getUTCFullYear(), date.getUTCMonth() - offset);
    if (start >= firstMonth) months.push(monthKey(start));
  }
  return months;
}

function privateEpicMap(setting) {
  const mapping = JSON.parse(setting);
  const entries = Object.entries(mapping);
  if (!entries.length || entries.length !== new Set(Object.values(mapping)).size ||
      !entries.every(([id, slug]) => /^[1-9]\d*$/.test(id) && typeof slug === "string" && Object.hasOwn(catalog, slug))) {
    throw new Error("Invalid epic mapping");
  }
  return new Map(entries);
}

export async function refreshDashboard(env, scheduledAt, readIssues) {
  try {
    const mapping = privateEpicMap(env.ROADMAP_EPIC_MAP);
    const months = recentMonths(scheduledAt);
    if (!months.length) throw new Error("Dashboard has no reporting months");
    const chart = new Map(months.map((month) => [month, 0]));
    const recent = scheduledAt - daysRecent * day;
    const epics = {};
    const issues = await readIssues("issuetype = Epic ORDER BY key ASC", "status,resolutiondate");
    const found = new Set();
    for (const { id, status, fields } of issues) {
      const slug = mapping.get(id);
      if (slug) found.add(id);
      if (status !== "done") {
        if (slug) epics[slug] = status;
        continue;
      }
      const completed = Date.parse(fields.resolutiondate);
      if (!Number.isFinite(completed)) throw new Error("Missing epic completion date");
      const month = monthKey(completed);
      if (chart.has(month) && completed <= scheduledAt) chart.set(month, chart.get(month) + 1);
      if (slug && completed >= recent && completed <= scheduledAt) epics[slug] = status;
    }
    if (found.size !== mapping.size) throw new Error("A mapped epic is missing");
    const result = await env.ROADMAP_DB.prepare(saveDashboard)
      .bind(JSON.stringify(epics), JSON.stringify([...chart]), Date.now(), scheduledAt)
      .run();
    if (!result.success) throw new Error("Dashboard storage rejected the write");
  } catch {
    // Failure details may contain private mapping configuration or Jira data.
    throw new Error("Roadmap dashboard refresh failed.");
  }
}

export async function serveDashboard(request, env) {
  try {
    const row = await env.ROADMAP_DB.prepare("SELECT epics, completion, synced_at, scheduled_at FROM roadmap_dashboard WHERE id = 1").first();
    if (row) {
      const stored = JSON.parse(row.epics);
      const completion = JSON.parse(row.completion);
      const epics = [];
      // Iterate reviewed copy, never the stored identifiers or text.
      for (const [slug, copy] of Object.entries(catalog)) {
        const status = stored[slug];
        if (status === undefined) continue;
        if (!statuses.has(status)) throw new Error("Invalid epic status");
        epics.push({ title: copy.title, description: copy.description, status });
      }
      const months = recentMonths(row.scheduled_at);
      if (!Array.isArray(completion) || !completion.length || completion.length > monthLimit ||
          !completion.every((entry, index) => Array.isArray(entry) && entry.length === 2 &&
            months.includes(entry[0]) && (index === 0 || entry[0] > completion[index - 1][0]) &&
            Number.isSafeInteger(entry[1]) && entry[1] >= 0)) {
        throw new Error("Invalid completion history");
      }
      const snapshot = {
        epics,
        completion: completion.map(([month, count]) => ({ month, count })),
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
    // Public reads disclose no internal errors or configuration.
  }
  return new Response(null, { status: 503, headers: { "Cache-Control": "no-store" } });
}
