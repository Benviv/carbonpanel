// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

// A small browser journey runner for manual review.
//
// It drives a real Chromium against a running panel, performs a scripted set
// of steps, asserts what a person would assert by looking, and writes one
// screenshot per named step plus a Markdown report. The point is evidence: the
// report and images can be attached to a review without re-running anything.
//
//	  node scripts/review/journey.mjs --plan scripts/review/plans/console.json \
//	  --base http://127.0.0.1:8080 --out /tmp/review
//
// Credentials are read from the environment only (PANEL_REVIEW_USER /
// PANEL_REVIEW_PASSWORD) and are never written to the report.

import { launchReviewBrowser } from "./browser.mjs";
import { writeReviewReport } from "./report.mjs";
import { waitForEntryState, screenshotAllowed } from "./entry-state.mjs";
import {
  mkdirSync,
  readFileSync,
  writeFileSync,
} from "node:fs";
import { join, resolve } from "node:path";
import { fileURLToPath } from "node:url";
let activeBrowser;
let reportState;

function parseArgs(argv) {
  const args = {};
  for (let i = 2; i < argv.length; i += 2) {
    const key = argv[i];
    if (!key.startsWith("--")) throw new Error(`unexpected argument ${key}`);
    args[key.slice(2)] = argv[i + 1];
  }
  return args;
}

async function main() {
  const args = parseArgs(process.argv);
  if (!args.plan || !args.base) {
    throw new Error("--plan and --base are required");
  }

  const plan = JSON.parse(readFileSync(resolve(args.plan), "utf8"));
  // Feature gates: a step tagged with `feature` only runs when that feature
  // was explicitly selected. Core steps (no tag) always run. The same list is
  // passed to the asset gate so a skipped feature cannot leave a hole in the
  // published set.
  const features = new Set(
    (args.features ?? "").split(",").map((item) => item.trim()).filter(Boolean),
  );
  const planSteps = (plan.steps ?? []).filter(
    (step) => !step.feature || features.has(step.feature),
  );
  const out = resolve(args.out ?? fileURLToPath(new URL(`../../tmp/review-output/single/${new Date().toISOString().replace(/[:.]/g, '-')}/`, import.meta.url)));
  mkdirSync(out, { recursive: true });
  const results = [];
  // A failed readiness/data assertion blocks every later screenshot for that
  // feature. A filename on disk is not proof the prerequisite passed.
  const blockedFeatures = new Set();
  reportState = { out, profile: 'single-seeded', base: args.base, checks: results };

  const { browser, metadata: browserMetadata } = await launchReviewBrowser();
  activeBrowser = browser;
  reportState.driver = browserMetadata;
  writeFileSync(join(out, "browser.json"), JSON.stringify(browserMetadata, null, 2) + "\n");
  const context = await browser.newContext({
    viewport: plan.viewport ?? { width: 1440, height: 900 },
    colorScheme: plan.colorScheme,
    ignoreHTTPSErrors: true,
    deviceScaleFactor: plan.deviceScaleFactor ?? 1,
  });
  const page = await context.newPage();

  let critical = true;
  const consoleErrors = [];
  page.on("console", (msg) => {
    if (msg.type() === "error") consoleErrors.push(msg.text());
  });
  page.on("pageerror", (err) => consoleErrors.push(String(err)));

  // A failed request is a finding even when the page looks fine, and the
  // browser console only says "400" without saying which call.
  const failedResponses = [];
  const rendererTileResponses = new WeakMap();
  const isRendererTile = (response) =>
    response.ok() &&
    /^\/api\/v1\/worldview\/map\/[^/]+\/maps\/[^/]+\/tiles\/.+\.(?:prbm|png)$/.test(
      new URL(response.url()).pathname,
    );
  page.on("response", (response) => {
    if (response.status() >= 400) {
      failedResponses.push(
        `${response.status()} ${response.request().method()} ${response.url()}`,
      );
    }
    if (isRendererTile(response) && !response.request().serviceWorker()) {
      rendererTileResponses.set(response.request().frame(), response);
    }
  });

  const base = args.base.replace(/\/$/, "");
  // A tagged feature is best-effort: it can be skipped by --features, and a
  // failure there is evidence in the report but must not fail the capture for
  // the mandatory core screenshots. Untagged (core/setup) failures still fail.
  const record = (name, ok, detail, feature) =>
    results.push({ name, ok, detail, ...(feature ? { feature } : {}) });

  async function step(kind, spec) {
    const label =
      spec.name ??
      `${kind}:${Object.values(spec).find((v) => typeof v === "string") ?? ""}`;
    if (kind === "screenshot" && !screenshotAllowed(spec.feature, blockedFeatures)) {
      record(label, false, `prerequisite failed for feature ${spec.feature}; screenshot blocked`, spec.feature);
      return;
    }
    const captureScheme = spec.screenshot ? spec.colorScheme ?? plan.colorScheme : undefined;
    try {
      switch (kind) {
        case "goto":
          // Not networkidle: a page that fetches an unreachable index keeps
          // a request pending forever, and the navigation then times out on a
          // page that rendered fine. Use explicit waitFor steps instead.
          await page.goto(base + spec.goto, {
            waitUntil: "domcontentloaded",
            timeout: 30000,
          });
          break;
        case "setViewport": {
          // Inline images are legible when the app lays out at roughly their
          // display width; DPR only controls output sharpness, not text size.
          await page.setViewportSize(spec.setViewport);
          break;
        }
        case "gotoEnv": {
          // Navigate to a real route whose dynamic segment was produced by the
          // disposable fixture (for example an opaque player identity key).
          const value = process.env[spec.gotoEnv];
          if (!value) throw new Error(`${spec.gotoEnv} is not set`);
          await page.goto(base + spec.route.replace("{value}", encodeURIComponent(value)), {
            waitUntil: "domcontentloaded",
            timeout: 30000,
          });
          break;
        }
        case "gotoIdentityFromTitle": {
          // Read the opaque identity key the real roster renders in its row
          // title, then open the canonical profile route. A scoped profile
          // can use the server ID produced by the disposable fixture.
          const identityKey = await page
            .locator(spec.gotoIdentityFromTitle)
            .first()
            .getAttribute("title", { timeout: 15000 });
          if (!identityKey || !identityKey.startsWith("pl_")) {
            throw new Error(`no opaque player identity in ${spec.gotoIdentityFromTitle}`);
          }
          let scope = "";
          if (spec.serverEnv) {
            const serverId = process.env[spec.serverEnv];
            if (!serverId) throw new Error(`${spec.serverEnv} is not set`);
            scope = `?server=${encodeURIComponent(serverId)}`;
          }
          await page.goto(base + `/players/${encodeURIComponent(identityKey)}${scope}`, {
            waitUntil: "domcontentloaded",
            timeout: 30000,
          });
          break;
        }
        case "select":
          await page
            .locator(spec.select)
            .first()
            .selectOption(spec.value, { timeout: 15000 });
          break;
        case "click":
          await page.locator(spec.click).first().click({ timeout: 15000 });
          break;
        case "fill":
          await page
            .locator(spec.fill)
            .first()
            .fill(spec.valueEnv ? (process.env[spec.valueEnv] ?? "") : (spec.value ?? ""), {
              timeout: 15000,
            });
          break;
        case "press":
          await page.keyboard.press(spec.press);
          break;
        case "waitFor":
          await page
            .locator(spec.waitFor)
            .first()
            .waitFor({ timeout: spec.timeout ?? 20000 });
          break;
        case "wait":
          await page.waitForTimeout(spec.wait);
          break;
        case "assertNoFailedTileResponses": {
          const failedTiles = failedResponses.filter((line) =>
            /\/api\/v1\/worldview\/map\//.test(line),
          );
          if (failedTiles.length) {
            throw new Error(
              `rendered map asset requests failed: ${failedTiles.slice(0, 5).join("; ")}`,
            );
          }
          break;
        }
        case "assertNoMapConsoleErrors": {
          // A visible canvas and clean HTTP responses are not enough: the
          // pristine BlueMap webapp calls new Function() for locale strings,
          // which the unchanged panel CSP blocks and which aborts map loading
          // after the first tile (ADR 0048). Fail closed on that exact class of
          // renderer error instead of publishing a near-black map.
          const rendererErrors = consoleErrors.filter((line) =>
            /unsafe-eval|new Function|compileToFunction|Failed to load map/i.test(line),
          );
          if (rendererErrors.length) {
            throw new Error(
              `renderer webapp failed to load: ${rendererErrors.slice(0, 3).join("; ").slice(0, 600)}`,
            );
          }
          break;
        }
        case "assertImageLoaded": {
          // A semantic readiness check for a real rendered preview: the image
          // must be visible AND decoded with non-zero intrinsic size. No fixed
          // sleep and no reliance on "loading" text going away.
          const image = page.locator(spec.assertImageLoaded).first();
          await image.waitFor({ state: "visible", timeout: spec.timeout ?? 30000 });
          const width = await image.evaluate(
            (element) => (element.complete ? element.naturalWidth : 0),
          );
          if (!width || width < 1) {
            throw new Error(`skin preview did not decode: naturalWidth=${width}`);
          }
          break;
        }
        case "assertMapPreviewLoaded": {
          const preview = page.locator(spec.assertMapPreviewLoaded).first();
          const source = preview.locator("img, iframe").first();
          const timeout = spec.timeout ?? 30000;
          await source.waitFor({ state: "visible", timeout });
          const handle = await source.elementHandle({ timeout });
          if (await handle.evaluate((element) => element.tagName === "IMG")) {
            await page.waitForFunction(
              (element) => element.complete && element.naturalWidth > 0,
              handle,
              { timeout },
            );
          } else {
            const frame = await handle.contentFrame();
            if (!frame) throw new Error("map preview iframe has no content");
            await frame.locator("canvas").first().waitFor({ state: "visible", timeout });
            const tile = rendererTileResponses.get(frame) ?? await page.waitForEvent("response", {
              predicate: (response) =>
                isRendererTile(response) &&
                !response.request().serviceWorker() &&
                response.request().frame() === frame,
              timeout,
            });
            let timer;
            try {
              const transferError = await Promise.race([
                tile.finished(),
                new Promise((_, reject) => {
                  timer = setTimeout(() => reject(new Error("map preview tile transfer timed out")), timeout);
                }),
              ]);
              const failure = tile.request().failure();
              if (failure || transferError) {
                throw new Error(`map preview tile transfer failed: ${failure?.errorText ?? transferError.message}`);
              }
            } finally {
              clearTimeout(timer);
            }
          }
          break;
        }
        case "assertFrameVisible": {
          // The map is a sandboxed same-origin iframe. Require real renderer
          // DOM inside it (canvas/tiles) before calling the capture qualified.
          await page
            .frameLocator(spec.frame)
            .locator(spec.assertFrameVisible)
            .first()
            .waitFor({ state: "visible", timeout: spec.timeout ?? 60000 });
          break;
        }
        case "assertVisible":
          await page
            .locator(spec.assertVisible)
            .first()
            .waitFor({
              state: "visible",
              timeout: spec.timeout ?? 15000,
            });
          break;
        case "assertHidden":
          await page
            .locator(spec.assertHidden)
            .first()
            .waitFor({
              state: "hidden",
              timeout: spec.timeout ?? 15000,
            });
          break;
        case "assertText": {
          const text = await page
            .locator(spec.assertText)
            .first()
            .innerText({ timeout: 15000 });
          if (!text.includes(spec.contains ?? "")) {
            throw new Error(
              `text ${JSON.stringify(text)} does not contain ${JSON.stringify(spec.contains)}`,
            );
          }
          break;
        }
        case "assertNoScrollbar": {
          // A tab strip or toolbar must never grow a scrollbar: it is the
          // symptom that makes the console feel jittery as bars appear
          // and disappear under the pointer.
          const box = await page
            .locator(spec.assertNoScrollbar)
            .first()
            .evaluate((el) => ({
              overflowY: getComputedStyle(el).overflowY,
              scrollHeight: el.scrollHeight,
              clientHeight: el.clientHeight,
            }));
          const vertical =
            box.overflowY === "auto" || box.overflowY === "scroll";
          if (vertical && box.scrollHeight > box.clientHeight + 1) {
            throw new Error(
              `${spec.assertNoScrollbar} scrolls vertically (${box.scrollHeight} > ${box.clientHeight})`,
            );
          }
          break;
        }
        case "screenshot":
          break;
        default:
          throw new Error(`unknown step ${kind}`);
      }

      if (spec.screenshot) {
        if (spec.colorScheme) await page.emulateMedia({ colorScheme: spec.colorScheme });
        if (captureScheme) {
          await page.locator(`html[data-carbon-theme="${captureScheme}"]`).waitFor();
        }
        // Settle first. A screenshot taken while the tab indicator or a
        // stagger animation is still moving shows a state no person ever
        // sees, and the review then argues about a phantom bug.
        await page
          .evaluate(() =>
            Promise.race([
              Promise.all(
                document.getAnimations().map((a) => a.finished.catch(() => {})),
              ),
              new Promise((resolve) => setTimeout(resolve, 1500)),
            ]),
          )
          .catch(() => {});
        await page.waitForTimeout(120);
        const file = join(out, `${spec.screenshot}.png`);
        if (spec.element) {
          // Cropped capture: scroll the element into view, measure its box,
          // then clip a viewport screenshot to it. A viewport-clipped shot
          // renders through the same path as a full page (locator-level
          // element shots have rendered CSS-var-themed content wrong).
          const target = page.locator(spec.element).first();
          // Full-height page crops start at the top of the scroll container and
          // must not be scrolled: scrollIntoViewIfNeeded aligns a too-tall
          // element under the fixed 48px app header, so the capture shows a
          // strip of chrome and a half-hidden page header. Plans set
          // scroll:false for those and capture from the current (top) scroll.
          if (spec.scroll !== false) {
            await target.scrollIntoViewIfNeeded({ timeout: 15000 });
          }
          const box = await target.boundingBox({ timeout: 15000 });
          if (!box) throw new Error(`no bounding box for ${spec.element}`);
          const vp = page.viewportSize() ?? { width: 1440, height: 900 };
          const padding = spec.padding ?? 0;
          const x = Math.max(0, Math.floor(box.x - padding));
          const y = Math.max(0, Math.floor(box.y - padding));
          const right = Math.min(vp.width, Math.ceil(box.x + box.width + padding));
          const bottom = Math.min(vp.height, Math.ceil(box.y + box.height + padding));
          const clip = { x, y, width: right - x, height: Math.min(bottom - y, spec.maxHeight ?? Infinity) };
          if (clip.width < 2 || clip.height < 2)
            throw new Error(`empty clip for ${spec.element}`);
          await page.screenshot({ path: file, clip });
        } else {
          await page.screenshot({
            path: file,
            fullPage: spec.fullPage ?? false,
          });
        }
        record(label, true, `screenshot ${file}${captureScheme ? ` (${captureScheme} mode)` : ""}`, spec.feature);
      } else {
        record(label, true, "", spec.feature);
      }
    } catch (error) {
      if (spec.feature && kind !== "screenshot") blockedFeatures.add(spec.feature);
      record(
        label,
        false,
        error instanceof Error ? error.message : String(error),
        spec.feature,
      );
      if (spec.screenshot) {
        const file = join(out, `FAILED-${spec.screenshot}.png`);
        await page.screenshot({ path: file, fullPage: true }).catch(() => {});
      }
      if (critical) throw error;
    } finally {
      if (spec.screenshot && spec.colorScheme) {
        await page.emulateMedia({ colorScheme: plan.colorScheme ?? null });
      }
    }
  }

  // A brand-new review stack shows first-user setup; a seeded one shows a
  // login form. Both hydrate after DOMContentLoaded, so detect the semantic
  // state rather than counting nodes before the app has mounted.
  const bootstrap = plan.bootstrap;
  let alreadyAuthenticated = false;
  if (bootstrap) {
    // Same credentials as the login step: one account, one place to set it.
    const setupUser = process.env[bootstrap.usernameEnv ?? "PANEL_REVIEW_USER"];
    const setupPass =
      process.env[bootstrap.passwordEnv ?? "PANEL_REVIEW_PASSWORD"];
    if (!setupUser || !setupPass) {
      throw new Error(
        "PANEL_REVIEW_USER / PANEL_REVIEW_PASSWORD must be set to bootstrap the review panel",
      );
    }
    await step("goto", {
      goto: bootstrap.path ?? "/login",
      name: "open setup",
    });
    // The login route hydrates after DOMContentLoaded. An immediate count sees
    // an empty DOM and cannot tell a seeded login page from first-user setup.
    // Wait for ONE mutually exclusive semantic state instead, so the same plan
    // works on a fresh and a seeded stack without a fixed sleep.
    const entrySelectors = {
      login: bootstrap.detectSelector,
      bootstrap: bootstrap.usernameSelector,
      authenticated: bootstrap.authenticatedSelector ?? plan.login?.successSelector,
      fatal: bootstrap.fatalSelector,
    };
    for (const [state, selector] of Object.entries(entrySelectors)) {
      if (selector === undefined) delete entrySelectors[state];
    }
    const entry = await waitForEntryState(
      page,
      entrySelectors,
      bootstrap.entryTimeout ?? 30000,
    );
    record("entry state", true, entry.state);
    if (entry.state === "fatal") {
      throw new Error("panel reported a fatal state on the login route");
    }
    if (entry.state === "login" || entry.state === "authenticated") {
      record("bootstrap", true, `${entry.state} state; skipped`);
      alreadyAuthenticated = entry.state === "authenticated";
    } else {
      await step("fill", {
        fill: bootstrap.usernameSelector,
        value: setupUser,
        name: "choose admin username",
      });
      await step("fill", {
        fill: bootstrap.passwordSelector,
        value: setupPass,
        name: "choose admin password",
      });
      await step("fill", {
        fill: bootstrap.confirmSelector,
        value: setupPass,
        name: "confirm admin password",
      });
      await step("click", {
        click: bootstrap.submitSelector,
        name: "submit setup",
      });
      await step("waitFor", {
        waitFor: bootstrap.successSelector,
        name: "admin account created",
      });
    }
  }

  const login = plan.login;
  if (login && !alreadyAuthenticated) {
    const username = process.env[login.usernameEnv ?? "PANEL_REVIEW_USER"];
    const password = process.env[login.passwordEnv ?? "PANEL_REVIEW_PASSWORD"];
    if (!username || !password) {
      throw new Error(
        `${login.usernameEnv ?? "PANEL_REVIEW_USER"} / ${login.passwordEnv ?? "PANEL_REVIEW_PASSWORD"} must be set`,
      );
    }
    await step("goto", { goto: login.path ?? "/login", name: "open login" });
    await step("fill", {
      fill: login.usernameSelector,
      value: username,
      name: "fill username",
    });
    await step("fill", {
      fill: login.passwordSelector,
      value: password,
      name: "fill password",
    });
    await step("click", { click: login.submitSelector, name: "submit login" });
    await step("waitFor", {
      waitFor: login.successSelector,
      name: "logged in",
      timeout: login.timeout ?? 20000,
    });
  }
  critical = false;

  for (const spec of planSteps) {
    if (spec.screenshot && Object.keys(spec).length === 1) {
      await step("screenshot", spec);
      continue;
    }
    const kind = Object.keys(spec).find((key) =>
      [
        "goto",
        "setViewport",
        "gotoEnv",
        "gotoIdentityFromTitle",
        "click",
        "fill",
        "select",
        "press",
        "waitFor",
        "wait",
        "assertVisible",
        "assertFrameVisible",
        "assertImageLoaded",
        "assertMapPreviewLoaded",
        "assertNoFailedTileResponses",
        "assertNoMapConsoleErrors",
        "assertHidden",
        "assertText",
        "assertNoScrollbar",
        "screenshot",
      ].includes(key),
    );
    if (!kind) throw new Error(`step has no action: ${JSON.stringify(spec)}`);
    await step(kind, spec);
  }

  await browser.close();
  activeBrowser = undefined;

  const failed = results.filter((r) => !r.ok);
  const blockingFailed = failed.filter((r) => !r.feature);
  const lines = [
    `# Manual review: ${plan.title ?? plan.name ?? "journey"}`,
    "",
    `Base: \`${base}\``,
    `Result: ${results.length === 0 ? "INCOMPLETE" : blockingFailed.length === 0 ? (failed.length === 0 ? "PASS" : "PASS (optional feature findings)") : `FAIL (${blockingFailed.length} required)`}`,
    "",
    "| Step | Result | Detail |",
    "| --- | --- | --- |",
    ...results.map(
      (r) =>
        `| ${r.name} | ${r.ok ? "pass" : "**fail**"} | ${r.detail.replace(/\\/g, "\\\\").replace(/\|/g, "\\|")} |`,
    ),
  ];
  if (failedResponses.length > 0) {
    lines.push(
      "",
      "## Failed requests",
      "",
      "```",
      ...failedResponses.slice(0, 40),
      "```",
    );
  }
  if (consoleErrors.length > 0) {
    lines.push(
      "",
      "## Console errors",
      "",
      "```",
      ...consoleErrors.slice(0, 40),
      "```",
    );
  }
  const report = join(out, "report.md");
  writeFileSync(report, lines.join("\n") + "\n", "utf8");
  writeReviewReport({ out, profile: 'single-seeded', base, driver: browserMetadata, checks: results.map(item => ({ name: item.name, status: item.ok ? 'passed' : 'failed', detail: item.detail })) });

  process.stdout.write(lines.join("\n") + "\n");
  process.exit(results.length === 0 ? 2 : blockingFailed.length === 0 ? 0 : 1);
}

main().catch(async (error) => {
  if (activeBrowser) await activeBrowser.close().catch(() => {});
  if (reportState) {
    const checks = reportState.checks.map(item => ({ name: item.name, status: item.ok ? 'passed' : 'failed', detail: item.detail }));
    checks.push({ name: 'runner', status: 'failed', detail: 'Review stopped before completion; see runner error.' });
    writeReviewReport({ ...reportState, checks });
  }
  console.error(error instanceof Error ? error.message : error);
  process.exit(2);
});
