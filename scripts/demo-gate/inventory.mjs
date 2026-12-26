// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

// The public demo coverage matrix is generated from the same two sources the
// product compiles: the SvelteKit route tree and the generated service
// contracts under proto/. A successful regeneration is the drift check: adding
// or renaming a route or RPC without updating this matrix fails the gate.
//
// Hand-maintained fields (artifact hooks and per-method dispositions) live in
// the committed matrix.json and are preserved across regeneration.

import { existsSync, readFileSync, readdirSync, statSync } from 'node:fs';
import { basename, join, relative, sep } from 'node:path';
import { fileURLToPath } from 'node:url';

import {
  ARTIFACT_METADATA_FILES,
  DEMO_MANIFEST_FILE,
  validateManifestFiles,
} from './artifact.mjs';
import {
  declarationRegistrationIssues,
  handlerName,
  scanRegistrations,
} from './registrations.mjs';

export const DESIGN_BASELINE = '40bc3a0e09675299195bda5a9083c84289c3cfac';
export const MATRIX_PATH = fileURLToPath(new URL('./matrix.json', import.meta.url));
export const MATRIX_DOC_PATH = fileURLToPath(new URL('./matrix.md', import.meta.url));

// The surfaces a demo handler serves. These are documentation, not routing:
// the gate drives real routes and records which generated service belongs to
// the screen a visitor is inspecting.
export const SERVICE_SURFACES = Object.freeze({
  ActivityService: ['/'],
  AuthService: ['/login', '/profile'],
  BackupService: ['/servers/:id'],
  BlueprintService: ['/library'],
  ConfigService: ['/servers/:id', '/settings'],
  DatapackService: ['/servers/:id', '/worlds'],
  FileService: ['/servers/:id', '/library'],
  MinecraftService: ['/servers/new', '/servers/:id'],
  ModService: ['/servers/:id'],
  ModBrowseService: ['/servers/:id'],
  ModpackService: ['/modpacks', '/modpacks/studio', '/modpacks/studio/:id'],
  ModuleService: ['/modules'],
  NodeControlService: ['/settings'],
  NodeService: ['/', '/settings'],
  OperationService: ['/'],
  PackwizService: ['/modpacks/studio', '/modpacks/studio/:id'],
  PlayerService: ['/players', '/players/:key', '/servers/:id'],
  ProxyService: ['/servers/:id'],
  RoleService: ['/profile', '/settings'],
  ServerService: ['/', '/servers', '/servers/new', '/servers/:id'],
  StagedConfigService: ['/servers/:id'],
  SubuserService: ['/servers/:id'],
  SupportService: ['/', '/docs/api'],
  TaskService: ['/servers/:id'],
  UploadService: ['/servers/:id', '/library'],
  UserService: ['/settings', '/profile'],
  WorldService: ['/worlds', '/worlds/:server/:world', '/library'],
  WorldViewService: ['/worlds/:server/:world', '/servers/:id', '/library/:id'],
});

// Stable content hooks a visitor can point at. Every route must name one: a
// probe makes the deep-link check say "this specific view rendered", not "some
// shell appeared". Selectors and attribute values are stable contracts; do not
// use copy text here. The Studio
// probe deliberately requires the pack heading, which only exists once a seeded
// pack has loaded, not merely the workspace shell that also wraps an app error.
const ROUTE_PROBES = Object.freeze({
  '/': '[data-testid="showcase-dashboard-content"]',
  '/changelog': '[data-testid="changelog-page"]',
  '/docs/api': '[data-testid="public-demo-api-notice"]',
  '/library': '[data-testid="showcase-library-content"]',
  '/library/:id': '[data-testid="showcase-library-detail-content"]',
  '/library/import': '[data-testid="library-import-page"]',
  '/library/new': '[data-testid="library-new-page"]',
  '/login': '[data-testid="showcase-dashboard-content"]',
  '/modpacks': '[data-testid="showcase-modpacks-content"]',
  '/modpacks/studio': '[data-testid="showcase-studio-content"]',
  '/modpacks/studio/:id': '[data-testid="showcase-studio-workspace"] h1',
  '/modules': '[data-testid="showcase-modules-content"]',
  '/players': '[data-testid="showcase-players-content"]',
  '/players/:key': '[data-testid="showcase-player-detail-content"]',
  '/profile': '[data-testid="showcase-profile-content"]',
  '/servers': '[data-testid="showcase-servers-content"]',
  '/servers/:id': '[data-testid="showcase-server-detail"]',
  // The players deep link renders the detail page's Players tab after its
  // client-side redirect, so the probe names the destination panel.
  '/servers/:id/players':
    '[data-testid="showcase-server-detail"] #server-detail-tabs-panel-players',
  '/servers/new': '[data-testid="server-new-page"]',
  '/settings': '[data-testid="showcase-settings-content"]',
  '/worlds': '[data-testid="showcase-worlds-content"]',
  '/worlds/:server/:world':
    '[data-testid="showcase-world-map-content"][data-demo-world-state="ready"]',
});

// Routes whose page entry is load-only (`+page.ts`/`+page.js`) have no DOM of
// their own. Their contract is declared here because the generated route rows
// are rebuilt wholesale; redirect metadata stored only in matrix.json would be
// dropped by the next regeneration.
export const REDIRECT_ROUTES = Object.freeze({
  '/login': Object.freeze({ kind: 'client', to: '/' }),
  '/servers/:id/players': Object.freeze({
    status: 307,
    to: '/servers/:id?tab=players',
  }),
});

const REDIRECT_STATUSES = new Set([301, 302, 303, 307, 308]);
const PAGE_FILES = new Set(['+page.svelte', '+page.ts', '+page.js']);

export const METHOD_STATUSES = Object.freeze(['pending', 'modeled', 'unavailable']);

// A non-pending method names the concrete handler or fail-closed guard it relies
// on. The evidence starts with a repo-relative path so drift (a moved or deleted
// handler) fails validation instead of surviving as prose.
const EVIDENCE_PATH = /^([A-Za-z0-9_.-]+(?:\/[A-Za-z0-9_.-]+)+)/;

export function declarationEvidencePath(evidence) {
  if (typeof evidence !== 'string') return null;
  const match = EVIDENCE_PATH.exec(evidence.trim());
  return match ? match[1] : null;
}

/**
 * The handler token in evidence such as `path#handler` or
 * `path#factory.handler`. A modeled declaration must name the exact generated
 * method's handler, so a stale anchor cannot stand in for registration.
 */
export function declarationHandlerToken(evidence) {
  if (typeof evidence !== 'string') return null;
  const match = /#([A-Za-z0-9_$.[\]]+)/.exec(evidence);
  return match ? match[1] : null;
}

function walkRoutes(directory) {
  const files = [];
  for (const entry of readdirSync(directory).sort()) {
    const absolute = join(directory, entry);
    if (statSync(absolute).isDirectory()) files.push(...walkRoutes(absolute));
    else if (PAGE_FILES.has(entry)) files.push(absolute);
  }
  return files;
}

function routePath(file, routesDir) {
  const segments = relative(routesDir, file)
    .split(sep)
    .slice(0, -1)
    .filter((segment) => segment.length > 0 && !/^\(.+\)$/.test(segment))
    .map((segment) => {
      const rest = /^\[\.\.\.(.+)\]$/.exec(segment);
      if (rest) return `*${rest[1]}`;
      const optional = /^\[\[(.+)\]\]$/.exec(segment);
      if (optional) return `:${optional[1]}?`;
      const dynamic = /^\[(.+)\]$/.exec(segment);
      if (dynamic) return `:${dynamic[1]}`;
      return segment;
    });
  return segments.length === 0 ? '/' : `/${segments.join('/')}`;
}

function routeRow(path, redirect = null) {
  const segments = path.split('/').filter(Boolean);
  const firstDynamic = segments.findIndex(
    (segment) => segment.startsWith(':') || segment.startsWith('*'),
  );
  const dynamic = firstDynamic >= 0;
  const staticPrefix =
    firstDynamic < 0 ? null : `/${segments.slice(0, firstDynamic).join('/')}/`;
  return {
    path,
    dynamic,
    linkPrefix: dynamic ? staticPrefix : null,
    stage: 'artifact',
    probe: ROUTE_PROBES[path] ?? null,
    evidence: redirect ? 'artifact.deep-link.redirect' : 'artifact.deep-link',
    ...(redirect ? { redirect } : {}),
  };
}

/** Every navigable route in the compiled SvelteKit tree. */
export function scanRoutes(root) {
  const routesDir = join(root, 'web', 'carbon-panel', 'src', 'routes');
  // A route directory can hold both a component and its load function. The
  // component owns the rendered DOM, so it wins and the route is emitted once.
  const rows = new Map();
  for (const file of walkRoutes(routesDir)) {
    const path = routePath(file, routesDir);
    const component = basename(file) === '+page.svelte';
    const existing = rows.get(path);
    if (existing && !(component && !existing.component)) continue;
    rows.set(path, { component, route: routeRow(path) });
  }
  // Merge declared redirect contracts, including onto a discovered row so a
  // component-less route can never be dropped or duplicated.
  for (const [path, redirect] of Object.entries(REDIRECT_ROUTES)) {
    const existing = rows.get(path);
    if (existing) {
      existing.route = {
        ...existing.route,
        evidence: 'artifact.deep-link.redirect',
        redirect,
      };
    } else {
      rows.set(path, { component: false, route: routeRow(path, redirect) });
    }
  }
  return [...rows.values()]
    .map((entry) => entry.route)
    .sort((a, b) => (a.path < b.path ? -1 : a.path > b.path ? 1 : 0));
}

function serviceBlocks(source) {
  const blocks = [];
  const marker = /\bservice\s+(\w+)\s*\{/g;
  let match;
  while ((match = marker.exec(source)) !== null) {
    let depth = 1;
    let index = marker.lastIndex;
    while (index < source.length && depth > 0) {
      if (source[index] === '{') depth++;
      else if (source[index] === '}') depth--;
      index++;
    }
    blocks.push({ name: match[1], body: source.slice(marker.lastIndex, index - 1) });
    marker.lastIndex = index;
  }
  return blocks;
}

function streamKind(request, response) {
  if (request && response) return 'bidi';
  if (request) return 'client';
  if (response) return 'server';
  return 'unary';
}

/** Every generated service method declared by the compiled protobuf contracts. */
export function scanProto(root) {
  const protoDir = join(root, 'proto', 'carbonpanel', 'v1');
  const services = [];
  const methods = [];
  for (const file of readdirSync(protoDir).filter((name) => name.endsWith('.proto')).sort()) {
    const source = readFileSync(join(protoDir, file), 'utf8');
    for (const block of serviceBlocks(source)) {
      services.push({ name: block.name, proto: file });
      const rpc = /\brpc\s+(\w+)\s*\(\s*(stream\s+)?[\w.]+\s*\)\s*returns\s*\(\s*(stream\s+)?[\w.]+\s*\)/g;
      let match;
      while ((match = rpc.exec(block.body)) !== null) {
        methods.push({
          key: `${block.name}.${match[1]}`,
          service: block.name,
          method: match[1],
          proto: file,
          stream: streamKind(Boolean(match[2]), Boolean(match[3])),
        });
      }
    }
  }
  services.sort((a, b) => (a.name < b.name ? -1 : a.name > b.name ? 1 : 0));
  methods.sort((a, b) => (a.key < b.key ? -1 : a.key > b.key ? 1 : 0));
  return { services, methods };
}

export function defaultArtifactConfig() {
  return {
    buildProfiles: ['demo', 'public-demo', 'nightly-demo'],
    manifestFile: DEMO_MANIFEST_FILE,
    // Identity files excluded from the artifact digest. A raw demo build has
    // only the first; a packaged root has both. Any other file stays hashed.
    manifestFiles: [...ARTIFACT_METADATA_FILES],
    badge: { selector: '[data-demo-badge]', text: ['Demo'] },
    reset: { selector: '[data-demo-reset]' },
    // The redirect route has no parent link that reaches it, so bootstrap
    // regeneration still needs an explicit destination sample to gate on.
    routeSamples: { '/servers/:id/players': '/servers/demo-server-vanilla/players' },
    mutation: {
      name: 'start a seeded stopped server',
      path: '/servers',
      click: 'button[title="Start"]',
      startSelector: 'button[title="Start"]',
      stopSelector: 'button[title="Stop"]',
      settleMs: 30000,
    },
    viewports: [
      { name: 'desktop', width: 1440, height: 900 },
      { name: 'narrow', width: 390, height: 844 },
    ],
    themes: ['light', 'dark'],
  };
}

export function readMatrix(path = MATRIX_PATH) {
  return JSON.parse(readFileSync(path, 'utf8'));
}

/**
 * Build the matrix from source. Generated fields are replaced; the
 * hand-maintained `artifact` and `declarations` blocks are preserved.
 */
export function buildMatrix({ root, existing }) {
  const routes = scanRoutes(root);
  const { services, methods } = scanProto(root);
  const declarations = existing?.declarations ?? {};
  const decorated = methods.map((method) => {
    const declaration = declarations[method.key];
    return {
      ...method,
      status: declaration?.status ?? 'pending',
      evidence: declaration?.evidence ?? '',
    };
  });
  return {
    schemaVersion: 1,
    designBaseline: DESIGN_BASELINE,
    routes,
    services: services.map((service) => ({
      ...service,
      surfaces: SERVICE_SURFACES[service.name] ?? [],
    })),
    methods: decorated,
    declarations,
    artifact: existing?.artifact ?? defaultArtifactConfig(),
  };
}

function templateSegments(value) {
  // Ignore one optional trailing slash so `/servers/x/players/` still counts as
  // four segments rather than five.
  const trimmed = value.length > 1 ? value.replace(/\/$/, '') : value;
  return trimmed.split('/');
}

// Samples and redirect targets are navigated by the gate, so they must stay on
// the demo origin. Resolving against a fixed base exposes the same normalization
// (a backslash becomes a path separator) the browser would apply.
const DEMO_ORIGIN = 'http://demo.invalid';

/**
 * A route sample must be a root-relative path on the demo origin. `new URL`
 * alone would accept `https://evil.example/...` or `//evil.example/...` and let
 * the gate navigate off-origin, so reject those shapes before template matching.
 */
function routeSamplePathIssue(sample) {
  if (!sample.startsWith('/')) return 'must start with /';
  if (sample.startsWith('//')) return 'must not be protocol-relative';
  if (sample.includes('\\')) return 'must not contain a backslash';
  const url = new URL(sample, DEMO_ORIGIN);
  if (url.origin !== DEMO_ORIGIN) return 'must resolve same-origin';
  return null;
}

/**
 * A redirect target must also be a root-relative same-origin path. WHATWG
 * parsing treats `\` as a path separator, so `/\evil.example/servers/:id`
 * resolves to a foreign origin even though it starts with a single `/`.
 */
function redirectTargetPathIssue(target) {
  if (!target.startsWith('/')) return 'must start with /';
  if (target.startsWith('//')) return 'must not be protocol-relative';
  if (target.includes('\\')) return 'must not contain a backslash';
  const url = new URL(target, DEMO_ORIGIN);
  if (url.origin !== DEMO_ORIGIN) return 'must resolve same-origin';
  if (url.pathname.length === 0) return 'must resolve to a non-empty pathname';
  return null;
}

/**
 * A redirect sample must point at the redirect route itself, not at the
 * destination it redirects to. Otherwise the deep-link check visits an ordinary
 * page, passes, and never exercises the redirect.
 */
function routeSampleMatchesTemplate(sample, template) {
  const { pathname } = new URL(sample, 'http://demo.invalid');
  const actual = templateSegments(pathname);
  const expected = templateSegments(template);
  if (actual.length !== expected.length) return false;
  return expected.every((segment, index) => {
    if (segment.startsWith(':') || segment.startsWith('*')) {
      return actual[index].length > 0;
    }
    return actual[index] === segment;
  });
}

function nonEmptyString(value) {
  return typeof value === 'string' && value.trim() !== '';
}

/**
 * Validate every artifact input the gate actually consumes. Structural drift
 * here would otherwise let a matrix omit a viewport, theme or badge and still
 * produce an ELIGIBLE report from a smaller run than the gate promises.
 */
function artifactConfigIssues(artifact, routePaths) {
  if (!artifact || typeof artifact !== 'object' || Array.isArray(artifact)) {
    return ['artifact must be an object'];
  }
  const issues = [];

  if (!Array.isArray(artifact.buildProfiles) || artifact.buildProfiles.length === 0) {
    issues.push('artifact.buildProfiles must be a non-empty array of non-empty strings');
  } else {
    artifact.buildProfiles.forEach((profile, index) => {
      if (!nonEmptyString(profile)) {
        issues.push(`artifact.buildProfiles[${index}] must be a non-empty string`);
      }
    });
  }

  if (!nonEmptyString(artifact.manifestFile)) {
    issues.push('artifact.manifestFile must be a non-empty string');
  } else if (
    Array.isArray(artifact.manifestFiles) &&
    !artifact.manifestFiles.includes(artifact.manifestFile)
  ) {
    issues.push('artifact.manifestFile must be one of artifact.manifestFiles');
  }
  issues.push(...validateManifestFiles(artifact.manifestFiles));

  if (!artifact.badge || typeof artifact.badge !== 'object' || Array.isArray(artifact.badge)) {
    issues.push('artifact.badge must be an object');
  } else {
    if (!nonEmptyString(artifact.badge.selector)) {
      issues.push('artifact.badge.selector must be a non-empty string');
    }
    if (!Array.isArray(artifact.badge.text) || artifact.badge.text.length === 0) {
      issues.push('artifact.badge.text must be a non-empty array of non-empty strings');
    } else {
      artifact.badge.text.forEach((value, index) => {
        if (!nonEmptyString(value)) {
          issues.push(`artifact.badge.text[${index}] must be a non-empty string`);
        }
      });
    }
  }

  if (!artifact.reset || typeof artifact.reset !== 'object' || Array.isArray(artifact.reset)) {
    issues.push('artifact.reset must be an object');
  } else if (!nonEmptyString(artifact.reset.selector)) {
    issues.push('artifact.reset.selector must be a non-empty string');
  }

  if (
    !artifact.mutation ||
    typeof artifact.mutation !== 'object' ||
    Array.isArray(artifact.mutation)
  ) {
    issues.push('artifact.mutation must be an object');
  } else {
    const mutation = artifact.mutation;
    for (const field of ['name', 'path', 'click', 'startSelector', 'stopSelector']) {
      if (!nonEmptyString(mutation[field])) {
        issues.push(`artifact.mutation.${field} must be a non-empty string`);
      }
    }
    if (!Number.isInteger(mutation.settleMs) || mutation.settleMs <= 0) {
      issues.push('artifact.mutation.settleMs must be a positive integer');
    }
    if (nonEmptyString(mutation.path)) {
      const pathIssue = routeSamplePathIssue(mutation.path);
      if (pathIssue) {
        issues.push(`artifact.mutation.path ${JSON.stringify(mutation.path)} ${pathIssue}`);
      } else if (
        ![...routePaths].some((template) => routeSampleMatchesTemplate(mutation.path, template))
      ) {
        issues.push(
          `artifact.mutation.path ${JSON.stringify(mutation.path)} does not match a declared route template`,
        );
      }
    }
  }

  if (!Array.isArray(artifact.viewports) || artifact.viewports.length === 0) {
    issues.push('artifact.viewports must be a non-empty array of viewport objects');
  } else {
    const names = new Set();
    artifact.viewports.forEach((viewport, index) => {
      const label = `artifact.viewports[${index}]`;
      if (!viewport || typeof viewport !== 'object' || Array.isArray(viewport)) {
        issues.push(`${label} must be an object`);
        return;
      }
      if (!nonEmptyString(viewport.name)) {
        issues.push(`${label}.name must be a non-empty string`);
      } else if (names.has(viewport.name.trim())) {
        issues.push(`${label}.name duplicates viewport name ${JSON.stringify(viewport.name)}`);
      } else {
        names.add(viewport.name.trim());
      }
      for (const dimension of ['width', 'height']) {
        const value = viewport[dimension];
        if (!Number.isInteger(value) || value <= 0) {
          issues.push(`${label}.${dimension} must be a positive integer`);
        }
      }
    });
  }

  if (!Array.isArray(artifact.themes) || artifact.themes.length === 0) {
    issues.push('artifact.themes must be a non-empty array of unique non-empty strings');
  } else {
    const themes = new Set();
    artifact.themes.forEach((theme, index) => {
      if (!nonEmptyString(theme)) {
        issues.push(`artifact.themes[${index}] must be a non-empty string`);
      } else if (themes.has(theme)) {
        issues.push(`artifact.themes[${index}] duplicates theme ${JSON.stringify(theme)}`);
      } else {
        themes.add(theme);
      }
    });
  }

  if (artifact.routeSamples !== undefined) {
    if (
      !artifact.routeSamples ||
      typeof artifact.routeSamples !== 'object' ||
      Array.isArray(artifact.routeSamples)
    ) {
      issues.push('artifact.routeSamples must be an object');
    } else {
      for (const [key, value] of Object.entries(artifact.routeSamples)) {
        if (!routePaths.has(key)) {
          issues.push(`artifact.routeSamples.${key} does not name a declared route`);
        }
        if (!nonEmptyString(value)) {
          issues.push(`artifact.routeSamples.${key} must be a non-empty string`);
        }
      }
    }
  }

  return issues;
}

/**
 * Structural problems with a matrix. Empty means it is safe to gate on.
 * Pass `root` to also require each non-pending evidence path to exist.
 */
export function validateMatrix(matrix, { root = null } = {}) {
  const issues = [];
  if (matrix?.schemaVersion !== 1) issues.push('matrix schemaVersion must be 1');
  if (matrix?.designBaseline !== DESIGN_BASELINE) {
    issues.push(`designBaseline must be ${DESIGN_BASELINE}`);
  }
  const routes = matrix?.routes ?? [];
  const routePaths = new Set();
  for (const route of routes) {
    if (routePaths.has(route.path)) issues.push(`duplicate route ${route.path}`);
    routePaths.add(route.path);
    if (!route.path.startsWith('/')) issues.push(`route does not start with /: ${route.path}`);
    if (route.stage !== 'artifact') issues.push(`route ${route.path} has unknown stage ${route.stage}`);
    if (typeof route.probe !== 'string' || route.probe.trim() === '') {
      issues.push(`route ${route.path} has no probe`);
    }
    if (route.redirect !== undefined) {
      const redirect = route.redirect;
      if (!redirect || typeof redirect !== 'object' || Array.isArray(redirect)) {
        issues.push(`route ${route.path} has an invalid redirect declaration`);
      } else {
        if (typeof redirect.to !== 'string' || !redirect.to.startsWith('/')) {
          issues.push(`route ${route.path} redirect target must start with /: ${redirect.to}`);
        } else {
          const targetIssue = redirectTargetPathIssue(redirect.to);
          if (targetIssue === 'must not be protocol-relative') {
            issues.push(
              `route ${route.path} redirect target must not be protocol-relative: ${redirect.to}`,
            );
          } else if (targetIssue) {
            issues.push(
              `route ${route.path} redirect target ${targetIssue}: ${redirect.to}`,
            );
          }
        }
        if (!(redirect.kind === 'client' && redirect.status === undefined) && !REDIRECT_STATUSES.has(redirect.status)) {
          issues.push(`route ${route.path} has unsupported redirect status ${redirect.status}`);
        }
        // Without an explicit sample the deep-link check discovers the parent
        // link and passes without ever visiting the redirect route.
        const sample = matrix?.artifact?.routeSamples?.[route.path];
        const samplePathIssue =
          typeof sample === 'string' && sample.trim() !== ''
            ? routeSamplePathIssue(sample)
            : null;
        if (typeof sample !== 'string' || sample.trim() === '') {
          issues.push(
            `route ${route.path} needs a non-empty artifact.routeSamples.${route.path}`,
          );
        } else if (samplePathIssue) {
          issues.push(
            `route ${route.path} artifact.routeSamples.${route.path} ${JSON.stringify(sample)} ${samplePathIssue}`,
          );
        } else if (!routeSampleMatchesTemplate(sample, route.path)) {
          issues.push(
            `route ${route.path} artifact.routeSamples.${route.path} ${JSON.stringify(sample)} must match the route path template, not its redirect destination`,
          );
        }
      }
    }
  }
  issues.push(...artifactConfigIssues(matrix?.artifact, routePaths));
  const methods = matrix?.methods ?? [];
  const declarations = matrix?.declarations ?? {};
  const methodKeys = new Set();
  for (const method of methods) {
    if (methodKeys.has(method.key)) issues.push(`duplicate method ${method.key}`);
    methodKeys.add(method.key);
    if (!METHOD_STATUSES.includes(method.status)) {
      issues.push(`method ${method.key} has unknown status ${method.status}`);
    }
    const declaration = declarations[method.key];
    if (!declaration) {
      // A newly generated method starts pending until a disposition is added.
      if (method.status !== 'pending') {
        issues.push(`method ${method.key} is ${method.status} but has no declaration`);
      }
    } else {
      if (declaration.status !== method.status) {
        issues.push(
          `method ${method.key} status ${method.status} does not match declaration status ${declaration.status}`,
        );
      }
      if ((declaration.evidence ?? '') !== (method.evidence ?? '')) {
        issues.push(`method ${method.key} evidence does not match its declaration`);
      }
    }
    if (method.status !== 'pending') {
      if (!method.evidence) {
        issues.push(`method ${method.key} is ${method.status} without evidence`);
      } else {
        const evidencePath = declarationEvidencePath(method.evidence);
        if (!evidencePath) {
          issues.push(`method ${method.key} evidence does not name a repo path: ${method.evidence}`);
        } else if (root && !existsSync(join(root, evidencePath))) {
          issues.push(`method ${method.key} evidence path does not exist: ${evidencePath}`);
        }
      }
      if (method.status === 'modeled') {
        const token = declarationHandlerToken(method.evidence);
        if (!token) {
          issues.push(`modeled method ${method.key} evidence has no handler token`);
        } else if (token.split('.').at(-1) !== handlerName(method.method)) {
          issues.push(
            `modeled method ${method.key} evidence token ${token} does not name handler ${handlerName(method.method)}`,
          );
        }
      }
    }
  }
  for (const key of Object.keys(declarations)) {
    if (!methodKeys.has(key)) issues.push(`declaration ${key} does not match a generated method`);
  }
  for (const argument of ['artifact', 'declarations']) {
    if (!matrix?.[argument]) issues.push(`matrix is missing ${argument}`);
  }
  if (root) {
    const knownServices = new Set([
      ...(matrix?.services ?? []).map((service) => service.name),
      ...methods.map((method) => method.service),
    ]);
    const registration = scanRegistrations(root, { knownServices });
    issues.push(...registration.issues);
    issues.push(...declarationRegistrationIssues(matrix, registration.services));
  }
  return issues;
}

/** Methods that still need an explicit modeled/unavailable decision. */
export function pendingMethods(matrix) {
  return (matrix?.methods ?? []).filter((method) => method.status === 'pending');
}

export function renderMatrixMarkdown(matrix) {
  const counts = { modeled: 0, unavailable: 0, pending: 0 };
  for (const method of matrix.methods) counts[method.status]++;
  const lines = [
    '# Public demo coverage matrix',
    '',
    'Generated from `proto/carbonpanel/v1` and `web/carbon-panel/src/routes` by',
    '`node scripts/demo-gate/run.mjs --update-matrix`. Do not edit by hand.',
    '',
    `Design baseline: \`${matrix.designBaseline}\``,
    '',
    `- Routes: ${matrix.routes.length}`,
    `- Services: ${matrix.services.length}`,
    `- Generated methods: ${matrix.methods.length} (${counts.modeled} modeled, ${counts.unavailable} unavailable, ${counts.pending} pending)`,
    '',
    '## Stages',
    '',
    '| Stage | Meaning |',
    '| --- | --- |',
    '| baseline | Disposable static origin, request allowlist, violation fixtures and matrix drift run without a demo build. |',
    '| artifact | The real production demo build loads anonymously, badges itself, serves deep links, isolates two contexts, resets and survives desktop/narrow and both themes. |',
    '| public | The artifact checks pass, every generated method has a modeled or explicitly unavailable disposition, and the manifest source commit matches the head under promotion. |',
    '',
    '## Navigable routes',
    '',
    '| Route | Kind | Stage | Check | Content probe |',
    '| --- | --- | --- | --- | --- |',
    ...matrix.routes.map(
      (route) =>
        `| \`${route.path}\` | ${route.dynamic ? 'dynamic' : 'static'} | ${route.stage} | ${route.evidence} | ${route.probe ?? ''} |`,
    ),
    '',
    '## Services',
    '',
    '| Service | Proto | Surfaces |',
    '| --- | --- | --- |',
    ...matrix.services.map(
      (service) => `| ${service.name} | ${service.proto} | ${service.surfaces.join(', ')} |`,
    ),
    '',
    '## Generated methods',
    '',
    '| Method | Stream | Status | Evidence |',
    '| --- | --- | --- | --- |',
    ...matrix.methods.map(
      (method) =>
        `| \`${method.key}\` | ${method.stream} | ${method.status} | ${method.evidence} |`,
    ),
    '',
  ];
  return `${lines.join('\n')}\n`;
}
