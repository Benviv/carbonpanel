// SPDX-License-Identifier: MPL-2.0

const interval = 15 * 60 * 1000;
const staleAfter = 3 * interval;
const counts = document.querySelectorAll("[data-count]");
const syncTime = document.querySelector("#last-sync");
const syncStatus = document.querySelector("#sync-status");
const formatter = new Intl.DateTimeFormat(undefined, {
  day: "numeric",
  month: "short",
  year: "numeric",
  hour: "numeric",
  minute: "2-digit",
  timeZoneName: "short",
});
let lastSnapshot;

function validSnapshot(snapshot) {
  const fields = ["notStarted", "inProgress", "done", "remaining", "total"];
  return snapshot && fields.every((field) => Number.isSafeInteger(snapshot[field]) && snapshot[field] >= 0) &&
    snapshot.remaining === snapshot.notStarted + snapshot.inProgress &&
    snapshot.total === snapshot.remaining + snapshot.done &&
    typeof snapshot.lastSyncedAt === "string" && Number.isFinite(Date.parse(snapshot.lastSyncedAt));
}

async function refresh() {
  let requestFailed = false;
  try {
    const response = await fetch("/api/roadmap/next-stable", {
      credentials: "omit",
      signal: AbortSignal.timeout(8000),
    });
    if (!response.ok) throw new Error("Progress unavailable");
    const snapshot = await response.json();
    if (!validSnapshot(snapshot)) throw new Error("Invalid progress");
    lastSnapshot = snapshot;
    for (const count of counts) {
      count.textContent = String(snapshot[count.dataset.count]);
    }
    syncTime.dateTime = snapshot.lastSyncedAt;
    syncTime.textContent = formatter.format(new Date(snapshot.lastSyncedAt));
  } catch {
    requestFailed = true;
  }

  const message = !lastSnapshot
    ? "Progress data is temporarily unavailable."
    : Date.now() - Date.parse(lastSnapshot.lastSyncedAt) >= staleAfter
      ? "Progress data is stale. Showing the last successful sync."
      : requestFailed
        ? "Could not refresh progress. Showing the last successful sync."
        : "";
  syncStatus.textContent = message;
  syncStatus.hidden = !message;
}

refresh();
setInterval(refresh, interval);
