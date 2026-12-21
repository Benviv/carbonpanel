// SPDX-License-Identifier: MPL-2.0

const visibleEpics = 4;
const interval = 15 * 60 * 1000;
const staleAfter = 3 * interval;
const states = ["notStarted", "inProgress", "done"];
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

function validDashboard(snapshot) {
  return Array.isArray(snapshot.epics) && snapshot.epics.every(
    (epic) => typeof epic?.title === "string" && typeof epic.description === "string" && states.includes(epic.status),
  ) && Array.isArray(snapshot.completion) && snapshot.completion.every(
    (entry) => /^\d{4}-(0[1-9]|1[0-2])$/.test(entry?.month) && isCount(entry.count),
  );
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

function renderCompletionChart(rows) {
  const target = document.querySelector("#epic-completion-chart");
  const scale = Math.max(1, ...rows.map(({ count }) => count));
  target.replaceChildren(...rows.map(({ label, count }) => {
    const row = document.createElement("li");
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

function renderStatusPie(counts) {
  const legend = document.querySelector("#epic-status-legend");
  const pie = document.querySelector("#epic-status-chart");
  const total = counts.notStarted + counts.inProgress + counts.done;
  for (const state of states) {
    legend.querySelector(`[data-state="${state}"] dd`).textContent = String(counts[state]);
  }
  if (total > 0) {
    pie.style.setProperty("--planned-share", (100 * counts.notStarted / total) + "%");
    pie.style.setProperty("--active-end", (100 * (counts.notStarted + counts.inProgress) / total) + "%");
  }
  pie.hidden = total === 0;
  legend.hidden = false;
}

function renderDashboard(snapshot) {
  const counts = {};
  for (const status of states) {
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
    counts[status] = epics.length;
  }
  renderStatusPie(counts);
  renderCompletionChart(snapshot.completion.map(({ month, count }) => ({
    label: monthFormatter.format(new Date(month + "-01T00:00:00Z")),
    count,
  })));
}

function loadDashboard() {
  const syncTime = document.querySelector("#dashboard-sync");
  const syncStatus = document.querySelector("#dashboard-status");
  let lastSync;

  async function refresh() {
    let requestFailed = false;
    try {
      const response = await fetch("/api/roadmap/dashboard", { credentials: "omit", signal: AbortSignal.timeout(8000) });
      if (!response.ok) throw new Error("Data unavailable");
      const snapshot = await response.json();
      if (!snapshot || typeof snapshot.lastSyncedAt !== "string" ||
          !Number.isFinite(Date.parse(snapshot.lastSyncedAt)) || !validDashboard(snapshot)) {
        throw new Error("Invalid snapshot");
      }
      renderDashboard(snapshot);
      lastSync = snapshot.lastSyncedAt;
      syncTime.dateTime = lastSync;
      syncTime.textContent = timeFormatter.format(new Date(lastSync));
    } catch {
      requestFailed = true;
    }

    const message = !lastSync
      ? "Epics and charts are temporarily unavailable."
      : Date.now() - Date.parse(lastSync) >= staleAfter
        ? "Epics and charts are stale. Showing the last successful sync."
        : requestFailed
          ? "Could not refresh. Showing the last successful sync."
          : "";
    syncStatus.textContent = message;
    syncStatus.hidden = !message;
  }

  refresh();
  setInterval(refresh, interval);
}

loadDashboard();
