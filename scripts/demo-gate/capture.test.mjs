// SPDX-License-Identifier: MPL-2.0
import test from 'node:test';
import assert from 'node:assert/strict';
import {
  captureCursor,
  evaluateCapture,
  waitForQuiescence,
} from './capture.mjs';

function fakeRequest(url, { resourceType = 'fetch', navigation = false } = {}) {
  return {
    url: () => url,
    method: () => 'GET',
    resourceType: () => resourceType,
    isNavigationRequest: () => navigation,
    serviceWorker: () => false,
    allHeaders: async () => ({}),
    headers: () => ({}),
  };
}

function stateWith(requests) {
  return {
    requests,
    sockets: [],
    policy: [],
    pageErrors: [],
    consoleErrors: [],
    pending: new Set(),
    activity: requests.length,
  };
}

test('a quiescent window returns only after a full quiet period', async () => {
  let clock = 0;
  const samples = [
    { pending: 0, activity: 0 },
    { pending: 0, activity: 0 },
  ];
  let index = 0;
  const result = await waitForQuiescence(() => samples[Math.min(index++, samples.length - 1)], {
    quietMs: 500,
    timeout: 5000,
    now: () => clock,
    sleep: async (ms) => {
      clock += ms;
    },
  });
  assert.deepEqual(result, { pending: 0, activity: 0 });
  assert.equal(clock, 500);
});

test('activity inside the quiet window resets it instead of passing early', async () => {
  let clock = 0;
  const samples = [
    { pending: 0, activity: 0 },
    { pending: 0, activity: 1 }, // late external font attempt observed
    { pending: 0, activity: 1 },
  ];
  let index = 0;
  let returnedAt = null;
  await waitForQuiescence(() => samples[Math.min(index++, samples.length - 1)], {
    quietMs: 500,
    timeout: 5000,
    now: () => clock,
    sleep: async (ms) => {
      clock += ms;
    },
  });
  returnedAt = clock;
  assert.equal(returnedAt, 1000, 'the late sample must restart the quiet window');
});

test('a pending request prevents the window from passing', async () => {
  let clock = 0;
  const samples = [
    { pending: 1, activity: 0 },
    { pending: 1, activity: 0 },
    { pending: 0, activity: 1 },
    { pending: 0, activity: 1 },
  ];
  let index = 0;
  await waitForQuiescence(() => samples[Math.min(index++, samples.length - 1)], {
    quietMs: 500,
    timeout: 5000,
    now: () => clock,
    sleep: async (ms) => {
      clock += ms;
    },
  });
  assert.equal(clock, 1500);
});

test('a network that never becomes quiet fails closed', async () => {
  let clock = 0;
  await assert.rejects(
    waitForQuiescence(
      () => ({
        pending: 1,
        activity: clock,
      }),
      {
        quietMs: 500,
        timeout: 1500,
        now: () => clock,
        sleep: async (ms) => {
          clock += ms;
        },
      },
    ),
    /did not stay quiet/,
  );
});

test('a late external request is classified and route-scoped', async () => {
  const origin = 'http://demo.invalid';
  const before = fakeRequest(`${origin}/players`, { resourceType: 'document', navigation: true });
  const late = fakeRequest('https://late-demo-gate.invalid/font.woff2');
  const state = stateWith([before]);
  const cursor = captureCursor(state);
  state.requests.push(late);
  const capture = await evaluateCapture(state, origin, { since: cursor });
  assert.equal(capture.evaluated.length, 1);
  assert.equal(capture.counts.external, 1);
  assert.ok(capture.violations.some((item) => item.kind === 'external' && item.request.url === late.url()));
});
