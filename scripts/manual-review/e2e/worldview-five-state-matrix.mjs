// SPDX-License-Identifier: MPL-2.0
/**
 * OSS-441 World View five-state acceptance matrix.
 *
 * One run drives the map dialog on the server detail route through the five
 * product states the acceptance names:
 *
 *   populated  both product entry points open a READY renderer and its embed
 *   loading    the status RPC is held open; only the busy indicator may render
 *   empty      the world exists but no renderer is configured ("Set up a map")
 *   denied     the account has no world_view/read grant; no map RPC may fire
 *   unknown    the renderer state is unrecognized, and a RENDERER_STATE_ERROR
 *              target is checked in the same cell (acceptance: unknown/renderer)
 *
 * Each state runs at 1440 and 390 CSS-pixel widths in light and dark themes
 * (20 cells). Every cell asserts the actionable copy, the rendered heading /
 * world name, the page-error count, and horizontal fit; it writes a screenshot
 * and a PASS/FAIL/OBSERVED row into matrix.json. Populated cells also verify a
 * fresh, authorized session from each entry point and fixture refusal cases.
 *
 * The fixture contract (statusMode, worldViewRead, GetWorldViewStatus, session
 * and map-asset routes) mirrors worldview-scoped-denial-check.mjs. It is a
 * separate run because that harness already consumes its toggles in a fixed
 * 13-pass journey and ends with a page-error assertion; this file keeps the
 * 20-cell matrix reproducible on its own. Fixture-only evidence: no live
 * BlueMap, daemon or Minecraft server is used.
 */
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import fs from "node:fs/promises";
import path from "node:path";
import { createRequire } from "node:module";
import { fileURLToPath, pathToFileURL } from "node:url";
import { launchReviewBrowser } from "../../review/browser.mjs";

const here = path.dirname(fileURLToPath(import.meta.url));
const project = path.resolve(here, "../../../web/carbon-panel");
const repo = path.resolve(here, "../../..");
const require = createRequire(path.join(project, "package.json"));
process.chdir(project);
const { createServer } = await import(pathToFileURL(require.resolve("vite")).href);

const evidence = path.resolve(
  process.env.WORLDVIEW_MATRIX_EVIDENCE ||
    path.resolve(repo, "tmp/review-evidence/worldview-five-state"),
);
await fs.mkdir(evidence, { recursive: true });

// Same fixture toggles as worldview-scoped-denial-check.mjs.
let statusMode = "ready"; // ready | setup | unknown | renderer-error | error
let worldViewRead = true;
let statusGate = null;
let releaseStatusGate = null;
const calls = { fleet: 0, status: 0, session: 0, capabilities: 0, overlays: 0, writes: 0 };

const target = {
  serverId: "srv-1",
  worldRef: { kind: "KIND_SERVER_LOCAL", serverId: "srv-1", levelName: "survival" },
  name: "Fixture Overworld",
  dimension: "overworld",
  rendererType: "RENDERER_TYPE_BLUEMAP",
  rendererState: "RENDERER_STATE_READY",
  renderer: {
    type: "RENDERER_TYPE_BLUEMAP",
    version: "fixture",
    capabilities: ["map.2d", "dimensions", "markers", "players"],
    webBasePath: "/maps/fixture",
  },
  nodeId: "local",
};
const otherTarget = {
  ...target,
  serverId: "srv-2",
  worldRef: { kind: "KIND_SERVER_LOCAL", serverId: "srv-2", levelName: "creative" },
  name: "Fixture Creative",
  rendererType: "RENDERER_TYPE_UNSPECIFIED",
  rendererState: "RENDERER_STATE_ABSENT",
  renderer: undefined,
};

const copy = {
  deniedHeading: "No world-view access",
  deniedDescription:
    "This account needs world_view/read on this server, so no map is loaded. Ask an administrator for access.",
  setupHeading: "Set up a map",
  setupDescription: "Connect a renderer to see this world in Carbon Panel.",
  unknownHeading: "Map status unavailable",
  unknownCopy: "Carbon Panel received an unrecognized renderer state.",
  rendererErrorHeading: "Renderer error",
  rendererErrorCopy: "The renderer reported an error. Retry to check again.",
};
const emptyCopy = ["No world-view access", "Set up a map", "No worlds available", "Map status unavailable"];

const fixtureSession = "fixture-worldview-session";
const fixtureServerName = "Fixture Survival Server";
const fixtureWorldName = target.name;
const fixtureMapPrefix = "/api/v1/worldview/map/";
const fixtureMapText = `Fixture renderer for ${fixtureWorldName}`;
const packed = [2, "srv-1", "survival", "", ""];
const key = "w1." + Buffer.from(JSON.stringify(packed)).toString("base64url");
const routePath = `/servers/srv-1?map=${key}&dimension=overworld`;

const states = ["populated", "loading", "empty", "denied", "unknown"];
const viewports = [
  { width: 1440, height: 1000 },
  { width: 390, height: 844 },
];
const themes = ["light", "dark"];

function armStatusGate() {
  statusGate = new Promise((resolve) => {
    releaseStatusGate = resolve;
  });
}
function releaseGate() {
  if (releaseStatusGate) releaseStatusGate();
  statusGate = null;
  releaseStatusGate = null;
}

function matchesWorld(ref, expected) {
  return ref?.kind === expected.kind &&
    ref.serverId === expected.serverId &&
    ref.levelName === expected.levelName &&
    !ref.bindingId &&
    !ref.snapshotId;
}

async function installFixture(page) {
  const sessions = [];
  const mapResponses = new Map();
  page.on("response", (response) => {
    const pathname = new URL(response.url()).pathname;
    if (pathname.startsWith(fixtureMapPrefix)) mapResponses.set(pathname, response.status());
  });
  await page.route(/\/carbonpanel\.v1\.[^/]+\/[^/?]+/, async (route) => {
    const url = new URL(route.request().url());
    const method = url.pathname.split("/").at(-1);
    const payload = route.request().postDataJSON() ?? {};
    const reply = (body, status = 200) =>
      route.fulfill({ status, contentType: "application/json", body: JSON.stringify(body) });
    const denied = () =>
      reply({ code: "permission_denied", message: "insufficient fixture scope" }, 403);
    const missingWorld = () =>
      reply({ code: "not_found", message: "unknown fixture world" }, 404);

    if (method === "GetAuthStatus")
      return reply({ localAuthEnabled: true, oidcEnabled: false, anonymousAccessEnabled: false });
    if (method === "GetCurrentUser")
      return reply({
        user: { id: "fixture", username: "Fixture" },
        permissions: worldViewRead
          ? [{ resource: "*", action: "*", objectId: "*" }]
          : [
              { resource: "servers", action: "read", objectId: "*" },
              { resource: "worlds", action: "read", objectId: "*" },
            ],
      });
    if (method === "ListServers")
      return reply({
        servers: [
          { id: "srv-1", name: fixtureServerName },
          { id: "srv-2", name: "Fixture Creative Server" },
        ],
      });
    if (method === "GetServer")
      return reply({
        server: {
          id: payload.id === "srv-2" ? "srv-2" : "srv-1",
          name: payload.id === "srv-2" ? "Fixture Creative Server" : fixtureServerName,
          status: "SERVER_STATUS_RUNNING",
        },
      });
    if (method === "ListBindings")
      return reply({ configuredLevelName: "survival", bindings: [] });
    if (method === "ListWorldViewTargets") {
      calls.fleet += 1;
      return worldViewRead ? reply({ targets: [target, otherTarget] }) : denied();
    }
    if (method === "GetWorldViewStatus") {
      calls.status += 1;
      // The loading cell holds the real status request open until the busy
      // indicator and the absence of empty-state copy have been asserted.
      if (statusGate) await statusGate;
      if (!worldViewRead) return denied();
      const requestedTarget = [target, otherTarget].find((item) => item.serverId === payload.serverId);
      if (!requestedTarget || (payload.worldRef && !matchesWorld(payload.worldRef, requestedTarget.worldRef)))
        return missingWorld();
      if (requestedTarget === otherTarget) return reply({ target: otherTarget });
      if (statusMode === "unknown")
        return reply({ target: { ...target, rendererState: "RENDERER_STATE_UNSPECIFIED" } });
      if (statusMode === "renderer-error")
        return reply({ target: { ...target, rendererState: "RENDERER_STATE_ERROR" } });
      if (statusMode === "error")
        return reply({ code: "unavailable", message: "Fixture status temporarily unavailable" }, 503);
      if (statusMode === "setup")
        return reply({
          target: {
            ...target,
            rendererType: "RENDERER_TYPE_UNSPECIFIED",
            rendererState: "RENDERER_STATE_ABSENT",
            renderer: undefined,
          },
        });
      return reply({ target });
    }
    if (method === "ListNodes") return reply({ nodes: [{ id: "local", isLocal: true }] });
    if (method === "ListModules") return reply({ modules: [] });
    if (method === "ListCapabilities") {
      calls.capabilities += 1;
      if (payload.serverId !== target.serverId) return missingWorld();
      return reply({
        rendererType: "RENDERER_TYPE_BLUEMAP",
        capabilities: target.renderer.capabilities.map((name) => ({
          name,
          supported: true,
          detail: "",
        })),
      });
    }
    if (method === "ListMapOverlays") {
      calls.overlays += 1;
      if (payload.serverId !== target.serverId || !matchesWorld(payload.worldRef, target.worldRef))
        return missingWorld();
      return reply({ overlays: [] });
    }
    if (["SetMapOverlay", "SetPlayerVisibility", "SendCommand"].includes(method)) {
      calls.writes += 1;
      return reply({});
    }
    if (method === "GetWorldViewSession") {
      calls.session += 1;
      if (!worldViewRead) return denied();
      if (payload.serverId !== target.serverId || !matchesWorld(payload.worldRef, target.worldRef))
        return missingWorld();
      const proxyPath = `${fixtureMapPrefix}fixture-session-${sessions.length + 1}/`;
      sessions.push(proxyPath);
      return reply({ state: "RENDERER_STATE_READY", proxyPath });
    }
    return reply({});
  });
  // The embed requires both a path issued for the fixture world and the restored cookie.
  await page.route("**/api/v1/worldview/map/**", async (route) => {
    const cookie = (await route.request().headerValue("cookie")) ?? "";
    if (!cookie.split(/;\s*/).includes(`cp_session=${fixtureSession}`))
      return route.fulfill({ status: 401, contentType: "text/plain", body: "Fixture map access denied" });
    if (!sessions.includes(new URL(route.request().url()).pathname))
      return route.fulfill({ status: 404, contentType: "text/plain", body: "Unknown fixture map session" });
    return route.fulfill({
      status: 200,
      contentType: "text/html",
      body: `<!doctype html><html><body>${fixtureMapText}</body></html>`,
    });
  });
  return { sessions, mapResponses };
}

async function assertFixtureRenderer(page, fixture, previousSessionCount) {
  const frame = page.getByRole("region", { name: /World map/ }).locator("iframe");
  await frame.contentFrame().getByText(fixtureMapText, { exact: true }).waitFor({ timeout: 20000 });
  const url = new URL(await frame.getAttribute("src"), page.url());
  assert.equal(url.origin, new URL(page.url()).origin, "fixture frame must be same-origin");
  assert.ok(
    fixture.sessions.slice(previousSessionCount).includes(url.pathname),
    "frame must use a fresh session issued for the fixture world",
  );
  const status = fixture.mapResponses.get(url.pathname);
  assert.equal(status, 200, "fixture frame must respond with HTTP 200");
  return { path: url.pathname, status };
}

async function assertFixtureRefusals(page, issuedPath) {
  const sessionRPC = "/carbonpanel.v1.WorldViewService/GetWorldViewSession";
  const wrongIdentities = [
    ["different server", { serverId: otherTarget.serverId, worldRef: target.worldRef }],
    ["different reference server", {
      serverId: target.serverId,
      worldRef: { ...target.worldRef, serverId: otherTarget.serverId },
    }],
    ["different level", {
      serverId: target.serverId,
      worldRef: { ...target.worldRef, levelName: "other-level" },
    }],
    ["missing world reference", { serverId: target.serverId }],
  ];
  const statuses = {};
  for (const [name, identity] of wrongIdentities) {
    const refusal = await page.evaluate(async ({ endpoint, payload }) => {
      const response = await fetch(endpoint, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(payload),
      });
      return { status: response.status, body: await response.json() };
    }, { endpoint: sessionRPC, payload: identity });
    assert.deepEqual(refusal, {
      status: 404,
      body: { code: "not_found", message: "unknown fixture world" },
    }, name);
    statuses[name] = refusal.status;
  }
  const refusals = await page.evaluate(async ({ issuedPath, missingPath }) => {
    const denied = await fetch(issuedPath, { credentials: "omit" });
    const missing = await fetch(missingPath);
    return [
      { status: denied.status, body: await denied.text() },
      { status: missing.status, body: await missing.text() },
    ];
  }, { issuedPath, missingPath: `${fixtureMapPrefix}unissued/` });
  assert.deepEqual(refusals, [
    { status: 401, body: "Fixture map access denied" },
    { status: 404, body: "Unknown fixture map session" },
  ]);
  return { session: statuses, missingCookie: refusals[0].status, unissuedMapPath: refusals[1].status };
}

async function snapshot(page) {
  const body = await page.locator("body").innerText().catch(() => "");
  return {
    url: page.url(),
    theme: await page.locator("html").getAttribute("data-carbon-theme").catch(() => null),
    headings: (await page.locator("h1, h2, h3").allInnerTexts().catch(() => []))
      .map((value) => value.trim())
      .filter(Boolean),
    bodyExcerpt: body.replace(/\s+/g, " ").slice(0, 600),
    mapRegions: await page.getByRole("region", { name: /World map/ }).count().catch(() => -1),
    iframes: await page.locator("iframe").count().catch(() => -1),
    busyLabels: await page
      .locator('[role="status"]')
      .filter({ hasText: /Checking (map access|the map renderer)/ })
      .allInnerTexts()
      .catch(() => []),
  };
}

async function observe(page) {
  const observed = await snapshot(page);
  observed.horizontalOverflow = await page
    .locator("html")
    .evaluate((element) => element.scrollWidth > element.clientWidth)
    .catch(() => null);
  observed.contentOverflow = await page
    .getByTestId("showcase-world-map-content")
    .evaluate((element) => element.scrollWidth > element.clientWidth)
    .catch(() => null);
  observed.calls = { ...calls };
  return observed;
}

async function expect(checks, name, fn) {
  try {
    await fn();
    checks.push({ name, verdict: "PASS" });
    return true;
  } catch (error) {
    checks.push({ name, verdict: "FAIL", detail: String(error?.message ?? error).split("\n")[0] });
    throw error;
  }
}

function observedCheck(checks, name, value) {
  checks.push({ name, verdict: "OBSERVED", observed: value });
}

const cells = [];
const failures = [];
let base;
let viteServer;
let browser;
let head = "";
try {
  head = execFileSync("git", ["rev-parse", "HEAD"], { cwd: repo, encoding: "utf8" }).trim();
} catch {
  // The report records the head separately if git is unavailable.
}

try {
  base = process.env.WORLDVIEW_MATRIX_APP_URL;
  if (!base) {
    viteServer = await createServer({
      root: project,
      server: { host: "127.0.0.1", port: 19010, strictPort: false },
    });
    await viteServer.listen();
    base = "http://127.0.0.1:" + viteServer.httpServer.address().port;
  }
  base = base.replace(/\/$/, "");
  const origin = new URL(base).origin;
  ({ browser } = await launchReviewBrowser());

  // Warm Vite's dependency optimizer once so a mid-cell reload cannot race the
  // held status request. The warm page never asserts and is discarded.
  const warmContext = await browser.newContext({
    viewport: { width: 1440, height: 1000 },
    reducedMotion: "reduce",
    storageState: {
      cookies: [],
      origins: [{ origin, localStorage: [{ name: "auth_token", value: fixtureSession }] }],
    },
  });
  const warmPage = await warmContext.newPage();
  await installFixture(warmPage);
  await warmPage.goto(base);
  await warmPage.waitForLoadState("networkidle");
  await warmContext.close();

  for (const state of states) {
    for (const { width, height } of viewports) {
      for (const theme of themes) {
        const label = `${state}-${width}-${theme}`;
        const checks = [];
        let page;
        let context;
        let observed = {};
        let pageErrors = [];
        let screenshot = path.join(evidence, `${label}.png`);
        statusMode = "ready";
        worldViewRead = true;
        releaseGate();
        // Counters are per cell: a populated cell must prove its own RPCs fired,
        // not inherit the counts of an earlier cell.
        for (const name of Object.keys(calls)) calls[name] = 0;
        try {
          context = await browser.newContext({
            viewport: { width, height },
            reducedMotion: "reduce",
            storageState: {
              cookies: [],
              origins: [
                {
                  origin,
                  localStorage: [
                    { name: "auth_token", value: fixtureSession },
                    { name: "carbon-theme", value: theme },
                  ],
                },
              ],
            },
          });
          page = await context.newPage();
          page.on("pageerror", (error) => pageErrors.push(error.message));
          const fixture = await installFixture(page);

          if (state === "loading") {
            armStatusGate();
            const statusStarted = page.waitForRequest(
              (request) => request.url().endsWith("/GetWorldViewStatus"),
              { timeout: 60000 },
            );
            await page.goto(base + routePath);
            await page.getByTestId("showcase-world-map-content").waitFor({ timeout: 60000 });
            await statusStarted;
            await expect(checks, "busy indicator is present", () =>
              page.waitForFunction(
                () =>
                  [...document.querySelectorAll('[role="status"]')].some((element) =>
                    /Checking (map access|the map renderer)/.test(element.textContent ?? ""),
                  ),
                { timeout: 30000 },
              ),
            );
            for (const text of emptyCopy)
              await expect(checks, `no empty-state copy: ${text}`, () =>
                page.getByText(text, { exact: true }).waitFor({ state: "hidden", timeout: 500 }),
              );
            await expect(checks, "no map iframe while the status is pending", () =>
              page.locator("iframe").waitFor({ state: "hidden", timeout: 500 }),
            );
            await expect(checks, "theme applied to the document", () =>
              page.waitForFunction(
                (expected) => document.documentElement.dataset.carbonTheme === expected,
                theme,
              ),
            );
            observed = await observe(page);
            observedCheck(checks, "busy label text", observed.busyLabels);
            await page.screenshot({ path: screenshot, animations: "disabled" });
            releaseGate();
            await expect(checks, "released status transitions to the populated map", () =>
              page.getByRole("region", { name: /World map/ }).waitFor({ timeout: 30000 }),
            );
          } else if (state === "populated") {
            await page.goto(base + "/servers/srv-1");
            const serverHeading = page.getByRole("heading", { name: fixtureServerName, exact: true });
            await expect(checks, "server detail shows the configured server name", () =>
              serverHeading.waitFor({ timeout: 60000 }),
            );
            await expect(checks, "World tab opens from server detail", async () => {
              const worldTab = page.getByRole("tab", { name: "World", exact: true });
              await worldTab.click();
              assert.equal(await worldTab.getAttribute("aria-selected"), "true");
            });
            const serverEntryScreenshot = path.join(evidence, `${label}-server-world-tab.png`);
            const sessionsBeforeServerOpen = fixture.sessions.length;
            await expect(checks, "Open map from the World tab launches the map", async () => {
              const openMap = page.getByRole("button", { name: "Open map", exact: true });
              await openMap.waitFor({ timeout: 60000 });
              await page.screenshot({ path: serverEntryScreenshot, animations: "disabled", fullPage: true });
              await openMap.click();
              await page.waitForURL((url) =>
                url.pathname === "/servers/srv-1" &&
                url.searchParams.get("tab") === "world" &&
                url.searchParams.get("map") === key,
              );
              await page.getByTestId("showcase-world-map-content").waitFor({ timeout: 60000 });
            });
            await expect(checks, "dialog titled World map", () =>
              page.getByRole("dialog", { name: "World map" }).waitFor({ timeout: 30000 }),
            );
            await expect(checks, "world name heading renders", () =>
              page.getByRole("heading", { name: fixtureWorldName, exact: true }).waitFor(),
            );
            await expect(checks, "map region renders", () =>
              page.getByRole("region", { name: /World map/ }).waitFor({ timeout: 30000 }),
            );
            await expect(checks, "MAP READY tag renders", () =>
              page.getByText("MAP READY", { exact: true }).waitFor(),
            );
            let serverRenderer;
            await expect(checks, "server dialog embeds the authorized fixture world with HTTP 200", async () => {
              serverRenderer = await assertFixtureRenderer(page, fixture, sessionsBeforeServerOpen);
            });
            await expect(checks, "no denied copy", () =>
              page.getByText(copy.deniedHeading, { exact: true }).waitFor({ state: "hidden", timeout: 500 }),
            );
            await expect(checks, "status RPC fired", async () =>
              assert.ok(calls.status > 0, "expected GetWorldViewStatus"));
            await expect(checks, "session RPC fired", async () =>
              assert.ok(calls.session > 0, "expected GetWorldViewSession"));
            await expect(checks, "capability RPC fired", async () =>
              assert.ok(calls.capabilities > 0, "expected ListCapabilities"));
            await expect(checks, "theme applied to the document", () =>
              page.waitForFunction(
                (expected) => document.documentElement.dataset.carbonTheme === expected,
                theme,
              ),
            );
            observed = await observe(page);
            await page.screenshot({ path: screenshot, animations: "disabled" });

            await page.goto(base + "/worlds");
            const inventory = page.getByTestId("showcase-worlds-content");
            const mapLink = inventory.getByRole("link", {
              name: `Open map for ${fixtureWorldName} on ${fixtureServerName}`,
              exact: true,
            });
            const inventoryScreenshot = path.join(evidence, `${label}-world-view-inventory.png`);
            const inventoryMapScreenshot = path.join(evidence, `${label}-world-view-map.png`);
            await expect(checks, "World View card shows the world and configured server name", async () => {
              await mapLink.getByText(fixtureWorldName, { exact: true }).waitFor({ timeout: 60000 });
              await mapLink.getByText(`${fixtureServerName} · overworld`, { exact: true }).waitFor();
              assert.equal(await page.locator("html").getAttribute("data-carbon-theme"), theme);
              assert.equal(
                await page.locator("html").evaluate((element) => element.scrollWidth > element.clientWidth),
                false,
                "World View inventory fits the viewport",
              );
              await page.screenshot({ path: inventoryScreenshot, animations: "disabled" });
            });
            const sessionsBeforeInventoryOpen = fixture.sessions.length;
            let inventoryRenderer;
            await expect(checks, "World View card opens the matching world and renderer", async () => {
              await mapLink.click();
              await page.waitForURL((url) =>
                url.pathname === `/worlds/srv-1/${key}` &&
                url.searchParams.get("dimension") === "overworld",
              );
              await page.getByRole("heading", { name: fixtureWorldName, exact: true }).waitFor();
              inventoryRenderer = await assertFixtureRenderer(page, fixture, sessionsBeforeInventoryOpen);
              assert.equal(await page.locator("html").getAttribute("data-carbon-theme"), theme);
              assert.equal(
                await page.locator("html").evaluate((element) => element.scrollWidth > element.clientWidth),
                false,
                "World View map fits the viewport",
              );
              await page.screenshot({ path: inventoryMapScreenshot, animations: "disabled" });
            });
            await expect(checks, "fixture refuses mismatched worlds and unauthorized map assets", async () => {
              observed.fixtureRefusals = await assertFixtureRefusals(page, inventoryRenderer.path);
            });
            observed.entrypoints = {
              serverWorldTab: {
                serverName: fixtureServerName,
                renderer: serverRenderer,
                screenshot: path.relative(evidence, serverEntryScreenshot),
                mapScreenshot: path.relative(evidence, screenshot),
              },
              worldViewInventory: {
                serverName: fixtureServerName,
                renderer: inventoryRenderer,
                screenshot: path.relative(evidence, inventoryScreenshot),
                mapUrl: page.url(),
                mapScreenshot: path.relative(evidence, inventoryMapScreenshot),
              },
            };
          } else if (state === "empty") {
            statusMode = "setup";
            await page.goto(base + routePath);
            await page.getByTestId("showcase-world-map-content").waitFor({ timeout: 60000 });
            await expect(checks, "Set up a map heading renders", () =>
              page.getByRole("heading", { name: copy.setupHeading, exact: true }).waitFor({ timeout: 30000 }),
            );
            await expect(checks, "empty-state explanation renders", () =>
              page.getByText(copy.setupDescription, { exact: true }).waitFor(),
            );
            await expect(checks, "world name heading still renders", () =>
              page.getByRole("heading", { name: fixtureWorldName, exact: true }).waitFor(),
            );
            await expect(checks, "actionable install control renders", () =>
              page.getByRole("button", { name: "Install BlueMap", exact: true }).waitFor(),
            );
            await expect(checks, "no map region in the empty state", () =>
              page.getByRole("region", { name: /World map/ }).waitFor({ state: "hidden", timeout: 500 }),
            );
            await expect(checks, "no map iframe in the empty state", () =>
              page.locator("iframe").waitFor({ state: "hidden", timeout: 500 }),
            );
            for (const text of ["No world-view access", "Map status unavailable"])
              await expect(checks, `no unrelated state copy: ${text}`, () =>
                page.getByText(text, { exact: true }).waitFor({ state: "hidden", timeout: 500 }),
              );
            await expect(checks, "theme applied to the document", () =>
              page.waitForFunction(
                (expected) => document.documentElement.dataset.carbonTheme === expected,
                theme,
              ),
            );
            observed = await observe(page);
            await page.screenshot({ path: screenshot, animations: "disabled" });
          } else if (state === "denied") {
            worldViewRead = false;
            const baseline = { ...calls };
            await page.goto(base + routePath);
            await page.getByTestId("showcase-world-map-content").waitFor({ timeout: 60000 });
            await expect(checks, "no-access heading renders", () =>
              page.getByRole("heading", { name: copy.deniedHeading, exact: true }).waitFor({ timeout: 30000 }),
            );
            await expect(checks, "permission explanation renders", () =>
              page.getByText(copy.deniedDescription, { exact: true }).waitFor(),
            );
            await expect(checks, "no map region is offered", () =>
              page.getByRole("region", { name: /World map/ }).waitFor({ state: "hidden", timeout: 500 }),
            );
            await expect(checks, "no map iframe is offered", () =>
              page.locator("iframe").waitFor({ state: "hidden", timeout: 500 }),
            );
            await expect(checks, "no status RPC fires", async () =>
              assert.equal(calls.status, baseline.status, "GetWorldViewStatus fired while denied"));
            await expect(checks, "no session RPC fires", async () =>
              assert.equal(calls.session, baseline.session, "GetWorldViewSession fired while denied"));
            await expect(checks, "no capability RPC fires", async () =>
              assert.equal(calls.capabilities, baseline.capabilities, "ListCapabilities fired while denied"));
            await expect(checks, "no overlay RPC fires", async () =>
              assert.equal(calls.overlays, baseline.overlays, "ListMapOverlays fired while denied"));
            await expect(checks, "theme applied to the document", () =>
              page.waitForFunction(
                (expected) => document.documentElement.dataset.carbonTheme === expected,
                theme,
              ),
            );
            observed = await observe(page);
            await page.screenshot({ path: screenshot, animations: "disabled" });
          } else if (state === "unknown") {
            statusMode = "unknown";
            await page.goto(base + routePath);
            await page.getByTestId("showcase-world-map-content").waitFor({ timeout: 60000 });
            await expect(checks, "map status unavailable heading renders", () =>
              page
                .getByRole("heading", { name: copy.unknownHeading, exact: true })
                .waitFor({ timeout: 30000 }),
            );
            await expect(checks, "renderer-unknown copy renders", () =>
              page.getByText(copy.unknownCopy, { exact: true }).waitFor(),
            );
            await expect(checks, "retry action renders", () =>
              page.getByRole("button", { name: "Retry", exact: true }).waitFor(),
            );
            await expect(checks, "no map region for an unknown renderer", () =>
              page.getByRole("region", { name: /World map/ }).waitFor({ state: "hidden", timeout: 500 }),
            );
            await expect(checks, "no map iframe for an unknown renderer", () =>
              page.locator("iframe").waitFor({ state: "hidden", timeout: 500 }),
            );
            await expect(checks, "theme applied to the document", () =>
              page.waitForFunction(
                (expected) => document.documentElement.dataset.carbonTheme === expected,
                theme,
              ),
            );
            observed = await observe(page);
            await page.screenshot({ path: screenshot, animations: "disabled" });

            // The acceptance pairs unknown with renderer-error: a reported
            // RENDERER_STATE_ERROR must surface its own copy, not a blank map.
            statusMode = "renderer-error";
            await page.reload();
            await page.getByTestId("showcase-world-map-content").waitFor({ timeout: 60000 });
            await expect(checks, "renderer-error heading renders", () =>
              page
                .getByRole("heading", { name: copy.rendererErrorHeading, exact: true })
                .waitFor({ timeout: 30000 }),
            );
            await expect(checks, "renderer-error copy renders", () =>
              page.getByText(copy.rendererErrorCopy, { exact: true }).waitFor(),
            );
            await expect(checks, "renderer-error retry renders", () =>
              page.getByRole("button", { name: "Retry", exact: true }).waitFor(),
            );
            await expect(checks, "no map iframe for a renderer error", () =>
              page.locator("iframe").waitFor({ state: "hidden", timeout: 500 }),
            );
            await page.screenshot({
              path: path.join(evidence, `${label}-renderer-error.png`),
              animations: "disabled",
            });
            observed.rendererError = {
              heading: copy.rendererErrorHeading,
              copy: copy.rendererErrorCopy,
            };
          }

          assert.equal(observed.horizontalOverflow, false, `viewport overflow at ${label}`);
          checks.push({ name: "no viewport-level horizontal overflow", verdict: "PASS" });
          observedCheck(checks, "content-level overflow", observed.contentOverflow);
          assert.deepEqual(pageErrors, [], `page errors: ${pageErrors.join("; ")}`);
          checks.push({ name: "no uncaught page errors", verdict: "PASS" });
        } catch (error) {
          failures.push({ label, error: String(error?.stack ?? error) });
          if (!observed.url && page) observed = await observe(page).catch(() => ({}));
          checks.push({ name: "cell completed", verdict: "FAIL", detail: String(error?.message ?? error).split("\n")[0] });
          const body = page ? await page.locator("body").innerText().catch(() => "(no body)") : "(no page)";
          await fs.writeFile(path.join(evidence, `FAIL-${label}.txt`), `${error}\n\n${body}`);
        } finally {
          releaseGate();
          statusMode = "ready";
          worldViewRead = true;
          if (context) await context.close().catch(() => {});
          cells.push({
            state,
            width,
            theme,
            status: checks.some((check) => check.verdict === "FAIL") ? "FAIL" : "PASS",
            checks,
            observed,
            pageErrors,
            screenshot: path.relative(repo, screenshot).replaceAll("\\", "/"),
          });
        }
      }
    }
  }

  const summary = {
    head,
    generatedAt: new Date().toISOString(),
    appUrl: base,
    fixtureOnly: true,
    states,
    viewports: viewports.map(({ width }) => width),
    themes,
    cells,
    totals: {
      cells: cells.length,
      pass: cells.filter((cell) => cell.status === "PASS").length,
      fail: cells.filter((cell) => cell.status === "FAIL").length,
    },
    failures,
  };
  await fs.writeFile(path.join(evidence, "matrix.json"), JSON.stringify(summary, null, 2));

  const table = cells
    .map((cell) => `${cell.state.padEnd(9)} ${String(cell.width).padEnd(4)} ${cell.theme.padEnd(5)} ${cell.status}`)
    .join("\n");
  console.log(table);
  console.log(`\n${summary.totals.pass}/${summary.totals.cells} cells PASS; evidence in ${evidence}`);
  if (failures.length > 0) {
    for (const failure of failures) console.error(`\nFAIL ${failure.label}\n${failure.error}`);
    process.exitCode = 1;
  }
} finally {
  releaseGate();
  if (browser) await browser.close().catch(() => {});
  if (viteServer) await viteServer.close().catch(() => {});
}
