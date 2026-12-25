// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

// Browser-level observation. Capture is attached before the first navigation
// so an early request cannot slip past. Service-worker requests appear in the
// same request stream and are flagged, not trusted. External destinations are
// aborted at the browser so a fixture cannot make a real outbound call while
// the gate still records the attempt; same-origin traffic reaches the
// disposable static origin.
//
// Two event classes are invisible to the request stream and are recorded
// explicitly:
// - a host CSP refuses a fetch/socket before the network stack sees it, so the
//   document's securitypolicyviolation event is still evidence of an attempt;
// - a native WebSocket attempt is recorded at construction time because a
//   refused handshake may never surface as a network request.

import { classifyRequest, classifyRequests } from './allowlist.mjs';

const BINDING = '__demoGateRecord';

export function attachCapture(context) {
  const state = {
    requests: [],
    sockets: [],
    policy: [],
    pageErrors: [],
    consoleErrors: [],
    pages: [],
    pending: new Set(),
    activity: 0,
  };
  context.on('request', (request) => {
    state.requests.push(request);
    state.pending.add(request);
    state.activity++;
  });
  const settled = (request) => {
    state.pending.delete(request);
    state.activity++;
  };
  // A response header is enough to prove the outbound handshake happened and
  // the request is no longer a new attempt. Some small fetches never emit
  // requestfinished when the page does not read the response body, so keep
  // `pending` about unresolved requests rather than body drain.
  context.on('response', (response) => settled(response.request()));
  context.on('requestfinished', settled);
  context.on('requestfailed', settled);
  context.on('websocket', (socket) => {
    state.sockets.push({ url: socket.url() });
    state.activity++;
  });
  context.on('page', (page) => {
    state.pages.push(page);
    page.on('pageerror', (error) => state.pageErrors.push(String(error)));
    page.on('console', (message) => {
      if (message.type() === 'error') state.consoleErrors.push(message.text());
    });
  });
  return state;
}

/**
 * Open a browser context whose only reachable origin is the demo origin.
 * External HTTP(S) is aborted; the attempt remains visible in the capture.
 */
export async function openObservedContext(browser, { origin, viewport, colorScheme } = {}) {
  const context = await browser.newContext({
    viewport: viewport ?? { width: 1440, height: 900 },
    colorScheme,
    ignoreHTTPSErrors: true,
  });
  const state = attachCapture(context);
  await context.exposeBinding(BINDING, (_source, event) => {
    if (!event || typeof event !== 'object') return;
    if (event.type === 'socket') {
      state.sockets.push({ url: String(event.url) });
      state.activity++;
    } else if (event.type === 'policy') {
      state.policy.push({ blockedURI: String(event.blockedURI ?? ''), directive: String(event.directive ?? '') });
      state.activity++;
    }
  });
  await context.addInitScript((binding) => {
    const record = (event) => {
      const send = window[binding];
      if (typeof send === 'function') send(event);
    };
    // Injected via CDP before any page script. CSP does not apply to it, and
    // the wrapper only observes construction; the demo's injected byte/socket
    // seam does not use the native constructor.
    const NativeWebSocket = window.WebSocket;
    window.WebSocket = class ObservedWebSocket extends NativeWebSocket {
      constructor(...args) {
        record({ type: 'socket', url: String(args[0]) });
        super(...args);
      }
    };
    document.addEventListener('securitypolicyviolation', (event) => {
      record({
        type: 'policy',
        blockedURI: event.blockedURI,
        directive: event.violatedDirective,
      });
    });
  }, BINDING);
  await context.route(
    (url) =>
      url.protocol !== 'data:' &&
      url.protocol !== 'blob:' &&
      url.origin !== origin,
    (route) => route.abort('blockedbyclient'),
  );
  const page = await context.newPage();
  return { context, page, state };
}

function dedupe(violations) {
  const seen = new Set();
  return violations.filter((item) => {
    const key = `${item.kind}\0${item.request.url}`;
    if (seen.has(key)) return false;
    seen.add(key);
    return true;
  });
}

/** A cursor for "traffic since this navigation" per-route assertions. */
export function captureCursor(state) {
  return {
    requests: state.requests.length,
    sockets: state.sockets.length,
    policy: state.policy.length,
    pageErrors: state.pageErrors.length,
  };
}

/** Current network activity used by the quiescent-window assertion. */
export function networkSnapshot(state) {
  return {
    pending: state.pending.size,
    activity: state.activity,
    pendingUrls: [...state.pending].map((request) => request.url()),
  };
}

/**
 * Require a quiet window, not a bigger timeout. The loop samples until no
 * request/socket/policy activity has occurred and no request is pending for the
 * whole `quietMs` window. A late request inside the window resets it, so it is
 * observed and classified rather than silently missed.
 *
 * `now`/`sleep` are injectable so the unit test can prove a late sample resets
 * the window without a browser or a real clock.
 */
export async function waitForQuiescence(
  snapshot,
  { quietMs = 500, timeout = 10000, now = Date.now, sleep = (ms) => new Promise((done) => setTimeout(done, ms)) } = {},
) {
  const start = now();
  let previous = snapshot();
  let quietSince = previous.pending === 0 ? start : null;
  while (now() - start < timeout) {
    await sleep(quietMs);
    const current = snapshot();
    if (current.pending > 0 || current.activity !== previous.activity) {
      previous = current;
      quietSince = current.pending === 0 ? now() : null;
      continue;
    }
    if (quietSince !== null && now() - quietSince >= quietMs) return current;
  }
  throw new Error(
    `network did not stay quiet for ${quietMs}ms within ${timeout}ms (activity ${previous.activity}, pending ${previous.pending}${
      previous.pendingUrls?.length ? `: ${previous.pendingUrls.join(', ')}` : ''
    })`,
  );
}

/** Wait for navigation to settle, fonts to resolve, then a quiescent window. */
export async function settleNetwork(
  page,
  state,
  { quietMs = 500, timeout = 10000 } = {},
) {
  await page.waitForLoadState('networkidle', { timeout }).catch(() => {});
  await page
    .evaluate(() =>
      Promise.race([
        document.fonts?.ready ?? Promise.resolve(),
        new Promise((done) => setTimeout(done, 2000)),
      ]),
    )
    .catch(() => {});
  await page.waitForLoadState('networkidle', { timeout }).catch(() => {});
  return waitForQuiescence(() => networkSnapshot(state), { quietMs, timeout });
}

/** Materialise the capture and classify every request and socket attempt. */
export async function evaluateCapture(state, origin, { since = null } = {}) {
  const requestSource = since ? state.requests.slice(since.requests) : state.requests;
  const requests = [];
  for (const request of requestSource) {
    const headers = await request.allHeaders().catch(() => request.headers());
    requests.push({
      url: request.url(),
      method: request.method(),
      resourceType: request.resourceType(),
      isNavigation: request.isNavigationRequest(),
      serviceWorker: Boolean(request.serviceWorker()),
      headers,
    });
  }

  const socketSource = since ? state.sockets.slice(since.sockets) : state.sockets;
  const sockets = [...socketSource];
  const base = classifyRequests(requests, origin, sockets);

  const policySource = since ? state.policy.slice(since.policy) : state.policy;
  const blocked = policySource
    .filter((item) => /^(https?|wss?):/i.test(item.blockedURI))
    .map((item) =>
      classifyRequest(
        {
          url: item.blockedURI,
          method: 'GET',
          resourceType: item.blockedURI.startsWith('ws') ? 'websocket' : 'fetch',
          isNavigation: false,
          headers: {},
        },
        origin,
      ),
    )
    .filter((item) => !item.allowed);

  const violations = dedupe([...base.violations, ...blocked]);
  const counts = { ...base.counts };
  for (const item of blocked) {
    if (!base.violations.some((existing) => existing.kind === item.kind && existing.request.url === item.request.url)) {
      counts[item.kind] = (counts[item.kind] ?? 0) + 1;
    }
  }
  return {
    ...base,
    allowed: violations.length === 0,
    violations,
    counts,
    cspBlocked: blocked.length,
    pageErrors: [...state.pageErrors],
    consoleErrors: [...state.consoleErrors],
    serviceWorkerRequests: requests.filter((request) => request.serviceWorker).length,
  };
}
