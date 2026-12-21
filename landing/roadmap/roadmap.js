// SPDX-License-Identifier: MPL-2.0

const visibleEpics = 4;
const interval = 15 * 60 * 1000;
const staleAfter = 3 * interval;
const counts = document.querySelectorAll("[data-count]");
const laneNames = { notStarted: "Not started", inProgress: "In progress", done: "Done" };
const monthFormatter = new Intl.DateTimeFormat(undefined, { month: "short", year: "numeric", timeZone: "UTC" });
const timeFormatter = new Intl.DateTimeFormat(undefined, {
  day: "numeric",
  month: "short",
  year: "numeric",
  hour: "numeric",
  minute: "2-digit",
  timeZoneName: "short",
});

function isCount(value) {
  return Number.isSafeInteger(value) && value >= 0;
}

function validRelease(snapshot) {
  const fields = ["notStarted", "inProgress", "done", "remaining", "total"];
  return fields.every((field) => isCount(snapshot[field])) &&
    snapshot.remaining === snapshot.notStarted + snapshot.inProgress &&
    snapshot.total === snapshot.remaining + snapshot.done;
}

function validDashboard(snapshot) {
  return Array.isArray(snapshot.epics) && snapshot.epics.every(
    (epic) => typeof epic?.title === "string" && typeof epic.description === "string" && Object.hasOwn(laneNames, epic.status),
  ) && Array.isArray(snapshot.completion) && snapshot.completion.every(
    (entry) => /^\d{4}-(0[1-9]|1[0-2])$/.test(entry?.month) && isCount(entry.count),
  );
}

function renderRelease(snapshot) {
  for (const count of counts) count.textContent = String(snapshot[count.dataset.count]);
}

function renderEpic(epic) {
  const item = document.createElement("li");
  const title = document.createElement("h4");
  title.textContent = epic.title;
  const description = document.createElement("p");
  description.textContent = epic.description;
  item.append(title, description);
  return item;
}

function renderChart(target, rows) {
  const scale = Math.max(1, ...rows.map(({ count }) => count));
  target.replaceChildren(...rows.map(({ label, count, style }) => {
    const row = document.createElement("li");
    row.className = style;
    const name = document.createElement("span");
    name.textContent = label;
    const bar = document.createElement("meter");
    bar.setAttribute("aria-hidden", "true");
    bar.max = scale;
    bar.value = count;
    const value = document.createElement("span");
    value.className = "roadmap-chart-count";
    value.textContent = String(count);
    row.append(name, bar, value);
    return row;
  }));
}

function renderDashboard(snapshot) {
  const rows = [];
  for (const [status, label] of Object.entries(laneNames)) {
    const epics = snapshot.epics.filter((epic) => epic.status === status);
    const lane = document.querySelector(`[data-lane="${status}"]`);
    lane.querySelector("[data-epic-count]").textContent = String(epics.length);
    lane.querySelector(":scope > .roadmap-epics").replaceChildren(...epics.slice(0, visibleEpics).map(renderEpic));
    const more = lane.querySelector(".roadmap-more");
    const remaining = epics.slice(visibleEpics);
    more.querySelector("summary").textContent = `Show ${remaining.length} more epics`;
    more.querySelector("ul").replaceChildren(...remaining.map(renderEpic));
    more.hidden = remaining.length === 0;
    lane.querySelector(".roadmap-empty").hidden = epics.length > 0;
    rows.push({ label, count: epics.length, style: "status-" + status });
  }
  renderChart(document.querySelector("#epic-status-chart"), rows);
  renderChart(document.querySelector("#epic-completion-chart"), snapshot.completion.map(({ month, count }) => ({
    label: monthFormatter.format(new Date(month + "-01T00:00:00Z")),
    count,
    style: "completion-bar",
  })));
}

function livePanel(path, timeSelector, statusSelector, name, validate, render) {
  const syncTime = document.querySelector(timeSelector);
  const syncStatus = document.querySelector(statusSelector);
  let lastSync;

  async function refresh() {
    let requestFailed = false;
    try {
      const response = await fetch(path, { credentials: "omit", signal: AbortSignal.timeout(8000) });
      if (!response.ok) throw new Error("Data unavailable");
      const snapshot = await response.json();
      if (!snapshot || typeof snapshot.lastSyncedAt !== "string" ||
          !Number.isFinite(Date.parse(snapshot.lastSyncedAt)) || !validate(snapshot)) {
        throw new Error("Invalid snapshot");
      }
      render(snapshot);
      lastSync = snapshot.lastSyncedAt;
      syncTime.dateTime = lastSync;
      syncTime.textContent = timeFormatter.format(new Date(lastSync));
    } catch {
      requestFailed = true;
    }

    const message = !lastSync
      ? `${name} temporarily unavailable.`
      : Date.now() - Date.parse(lastSync) >= staleAfter
        ? `${name} stale. Showing the last successful sync.`
        : requestFailed
          ? "Could not refresh. Showing the last successful sync."
          : "";
    syncStatus.textContent = message;
    syncStatus.hidden = !message;
  }

  refresh();
  setInterval(refresh, interval);
}

livePanel("/api/roadmap/next-stable", "#last-sync", "#sync-status", "Release data is", validRelease, renderRelease);
livePanel("/api/roadmap/dashboard", "#dashboard-sync", "#dashboard-status", "Epics and charts are", validDashboard, renderDashboard);
