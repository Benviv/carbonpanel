// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

// Static declaration-to-registration inventory.
//
// The coverage matrix records a disposition for every generated RPC. A
// `modeled` disposition is only honest when the demo build actually mounts a
// handler for that method; an `unavailable` disposition is only honest when it
// does not. This module reads the public-demo registration adapters (boot.ts
// and each package `register.ts`) and resolves the implementation expression
// far enough to list the handler property names it registers.
//
// The resolver intentionally understands a small, explicit subset of
// TypeScript: object literals, local assignments, creator functions returning
// an object or `new Class()`, class method lists, and member access such as
// `serverContent.files`. Anything outside that subset is reported as
// unresolved so the gate fails closed instead of silently assuming a method is
// registered. This is a drift check, not a TypeScript compiler.

import { existsSync, readFileSync, readdirSync, statSync } from 'node:fs';
import { dirname, join, relative, resolve, sep } from 'node:path';

const PUBLIC_DEMO_ROOT = ['web', 'carbon-panel', 'src', 'lib', 'public-demo'];

function skipString(source, index) {
  const quote = source[index];
  let i = index + 1;
  while (i < source.length) {
    if (source[i] === '\\') {
      i += 2;
      continue;
    }
    if (source[i] === quote) return i + 1;
    i++;
  }
  return i;
}

function skipComment(source, index) {
  if (source[index] !== '/') return index;
  if (source[index + 1] === '/') {
    const next = source.indexOf('\n', index + 2);
    return next < 0 ? source.length : next;
  }
  if (source[index + 1] === '*') {
    const next = source.indexOf('*/', index + 2);
    return next < 0 ? source.length : next + 2;
  }
  return index;
}

/** Index of the matching close bracket, skipping strings and comments. */
function scanBalanced(source, start) {
  const open = source[start];
  const close = open === '{' ? '}' : open === '(' ? ')' : open === '[' ? ']' : null;
  if (!close) return -1;
  let depth = 0;
  for (let i = start; i < source.length; i++) {
    const char = source[i];
    if (char === '"' || char === "'" || char === '`') {
      i = skipString(source, i) - 1;
      continue;
    }
    if (char === '/' && (source[i + 1] === '/' || source[i + 1] === '*')) {
      i = skipComment(source, i) - 1;
      continue;
    }
    if (char === open) depth++;
    else if (char === close) {
      depth--;
      if (depth === 0) return i;
    }
  }
  return -1;
}

/** Read an expression from `start` until a top-level argument/semicolon stop. */
function readExpression(source, start) {
  // Skip leading whitespace/comments so a multiline registration such as
  // `registerService(\n  ProxyService,\n  createDemoProxyService({...})\n)`
  // resolves the factory call instead of reading an empty expression at the
  // first newline.
  let cursor = start;
  while (cursor < source.length) {
    const char = source[cursor];
    if (char === '/' && (source[cursor + 1] === '/' || source[cursor + 1] === '*')) {
      cursor = skipComment(source, cursor);
      continue;
    }
    if (/\s/.test(char)) {
      cursor++;
      continue;
    }
    break;
  }
  let depth = 0;
  for (let i = cursor; i < source.length; i++) {
    const char = source[i];
    if (char === '"' || char === "'" || char === '`') {
      i = skipString(source, i) - 1;
      continue;
    }
    if (char === '/' && (source[i + 1] === '/' || source[i + 1] === '*')) {
      i = skipComment(source, i) - 1;
      continue;
    }
    if (char === '(' || char === '[' || char === '{') depth++;
    else if (char === ')' || char === ']' || char === '}') {
      if (depth === 0) return i;
      depth--;
    } else if (depth === 0 && (char === ',' || char === ';' || char === '\n')) return i;
  }
  return source.length;
}

function splitTopLevel(source, separator) {
  const parts = [];
  let start = 0;
  let depth = 0;
  for (let i = 0; i < source.length; i++) {
    const char = source[i];
    if (char === '"' || char === "'" || char === '`') {
      i = skipString(source, i) - 1;
      continue;
    }
    if (char === '/' && (source[i + 1] === '/' || source[i + 1] === '*')) {
      i = skipComment(source, i) - 1;
      continue;
    }
    if (char === '(' || char === '[' || char === '{') depth++;
    else if (char === ')' || char === ']' || char === '}') depth--;
    else if (depth === 0 && char === separator) {
      parts.push(source.slice(start, i));
      start = i + 1;
    }
  }
  parts.push(source.slice(start));
  return parts;
}

function propertyKey(segment) {
  let text = segment.trim();
  text = text.replace(/^(?:static\s+)?(?:async\s+)?(?:get\s+|set\s+)?/, '');
  text = text.replace(/^\*\s*/, '');
  const match = /^(?:'([^']+)'|"([^"]+)"|([A-Za-z_$][\w$]*))\s*/.exec(text);
  if (!match) return null;
  return { key: match[1] ?? match[2] ?? match[3], rest: text.slice(match[0].length) };
}

function objectShape(body, file, resolveSpread) {
  const result = { keys: new Set(), values: new Map(), resolved: true };
  for (const rawSegment of splitTopLevel(body, ',')) {
    const segment = rawSegment.trim();
    if (!segment) continue;
    if (segment.startsWith('...')) {
      // An object spread mounts the base object's handlers too. Skipping it
      // would leave the original method set invisible and make the mounted
      // registrations look like they had disappeared.
      const spread = resolveSpread?.(segment.slice(3).trim(), file);
      // A spread that cannot be resolved at all, or one whose own shape is
      // only partially known, must fail closed: the mounted method set is
      // incomplete even though the override keys beside it resolved.
      if (!spread || !spread.resolved) {
        result.unresolved = true;
        if (spread) merge(result, spread);
        continue;
      }
      merge(result, spread);
      result.unresolved ||= Boolean(spread.unresolved);
      continue;
    }
    const parsed = propertyKey(segment);
    if (!parsed) continue;
    result.keys.add(parsed.key);
    if (parsed.rest.startsWith(':')) {
      result.values.set(parsed.key, { expression: parsed.rest.slice(1).trim(), file });
    } else if (parsed.rest.startsWith('(')) {
      // Method shorthand: the property name is the handler, its body is not
      // another implementation expression.
      result.values.set(parsed.key, { expression: '{}', file });
    } else if (parsed.rest === '' || parsed.rest.startsWith(',') || parsed.rest.startsWith('}')) {
      result.values.set(parsed.key, { expression: parsed.key, file });
    }
  }
  return result;
}

function classShape(body, file) {
  const keys = new Set();
  const values = new Map();
  let depth = 0;
  for (let i = 0; i < body.length; i++) {
    const char = body[i];
    if (char === '"' || char === "'" || char === '`') {
      i = skipString(body, i) - 1;
      continue;
    }
    if (char === '/' && (body[i + 1] === '/' || body[i + 1] === '*')) {
      i = skipComment(body, i) - 1;
      continue;
    }
    if (char === '{' || char === '(' || char === '[') depth++;
    else if (char === '}' || char === ')' || char === ']') depth--;
    else if (depth === 0 && /[A-Za-z_$*]/.test(char)) {
      const match = /^(?:static\s+)?(?:async\s+)?(?:get\s+|set\s+)?\*?\s*([A-Za-z_$][\w$]*)/.exec(body.slice(i));
      if (!match) continue;
      const key = match[1];
      let after = i + match[0].length;
      while (after < body.length && /\s/.test(body[after])) after++;
      if (body[after] === '(') {
        keys.add(key);
        values.set(key, { expression: '{}', file });
        const close = scanBalanced(body, after);
        if (close < 0) break;
        i = close;
      } else {
        i += match[0].length - 1;
      }
    }
  }
  return { keys, values, resolved: true };
}

function merge(result, other) {
  if (!other) return;
  for (const key of other.keys) result.keys.add(key);
  for (const [key, value] of other.values) result.values.set(key, value);
  result.resolved ||= other.resolved;
  result.unresolved ||= other.unresolved;
}

function emptyResult() {
  return { keys: new Set(), values: new Map(), resolved: false, unresolved: false };
}

/** Collect the expression bodies of `return` statements at function depth 0. */
function topLevelReturns(body) {
  const returns = [];
  let depth = 0;
  for (let i = 0; i < body.length; i++) {
    const char = body[i];
    if (char === '"' || char === "'" || char === '`') {
      i = skipString(body, i) - 1;
      continue;
    }
    if (char === '/' && (body[i + 1] === '/' || body[i + 1] === '*')) {
      i = skipComment(body, i) - 1;
      continue;
    }
    if (char === '{' || char === '(' || char === '[') depth++;
    else if (char === '}' || char === ')' || char === ']') depth--;
    else if (depth === 0 && body.startsWith('return', i) && !/[\w$]/.test(body[i - 1] ?? '')) {
      const next = body[i + 6];
      if (next && !/[\s;}]/.test(next)) continue;
      let start = i + 6;
      while (start < body.length && /\s/.test(body[start])) start++;
      const end = readExpression(body, start);
      const expression = body.slice(start, end).trim();
      if (expression) returns.push(expression);
      i = end;
    }
  }
  return returns;
}

function findFunctionBody(source, name) {
  const escaped = name.replace(/[.*+?^${}()|[\]\\]/g, '\\$&');
  const declaration = new RegExp(
    `(?:export\\s+)?(?:async\\s+)?function\\s+${escaped}\\s*\\(`,
  ).exec(source);
  if (declaration) {
    const open = declaration.index + declaration[0].length - 1;
    const close = scanBalanced(source, open);
    if (close < 0) return null;
    const bodyOpen = source.indexOf('{', close);
    if (bodyOpen < 0) return null;
    const bodyClose = scanBalanced(source, bodyOpen);
    if (bodyClose < 0) return null;
    return source.slice(bodyOpen + 1, bodyClose);
  }
  const arrow = new RegExp(
    `(?:export\\s+)?(?:const|let|var)\\s+${escaped}\\s*(?::[^=;\\n]+)?=\\s*(?:async\\s*)?(?:\\([^)]*\\)|[A-Za-z_$][\\w$]*)\\s*=>\\s*\\{`,
  ).exec(source);
  if (arrow) {
    const open = arrow.index + arrow[0].length - 1;
    const close = scanBalanced(source, open);
    if (close < 0) return null;
    return source.slice(open + 1, close);
  }
  return null;
}

function findClassBody(source, name) {
  const escaped = name.replace(/[.*+?^${}()|[\]\\]/g, '\\$&');
  const declaration = new RegExp(`(?:export\\s+)?class\\s+${escaped}\\b[^\\{]*\\{`).exec(source);
  if (!declaration) return null;
  const open = declaration.index + declaration[0].length - 1;
  const close = scanBalanced(source, open);
  if (close < 0) return null;
  return source.slice(open + 1, close);
}

function assignmentExpressions(source, name) {
  const escaped = name.replace(/[.*+?^${}()|[\]\\]/g, '\\$&');
  const pattern = new RegExp(
    `\\b(?:const|let|var)\\s+${escaped}\\b|(?:^|[;{}\\n])\\s*${escaped}\\s*(?==)`,
    'g',
  );
  const starts = new Set();
  let match;
  while ((match = pattern.exec(source)) !== null) {
    starts.add(match.index + match[0].length);
  }
  const expressions = [];
  for (const base of [...starts].sort((a, b) => a - b)) {
    // Find the assignment `=` at depth 0, skipping a type annotation.
    let depth = 0;
    let equals = -1;
    for (let i = base; i < source.length; i++) {
      const char = source[i];
      if (char === '"' || char === "'" || char === '`') {
        i = skipString(source, i) - 1;
        continue;
      }
      if (char === '/' && (source[i + 1] === '/' || source[i + 1] === '*')) {
        i = skipComment(source, i) - 1;
        continue;
      }
      if (char === '(' || char === '[' || char === '{') depth++;
      else if (char === ')' || char === ']' || char === '}') depth--;
      else if (depth === 0 && char === '=' && source[i + 1] !== '>') {
        equals = i;
        break;
      } else if (depth === 0 && (char === ';' || char === '\n')) break;
    }
    if (equals < 0) continue;
    const end = readExpression(source, equals + 1);
    const expression = source.slice(equals + 1, end).trim();
    if (expression) expressions.push(expression);
  }
  return expressions;
}

function moduleTarget(file, specifier) {
  const normalized = String(specifier ?? '').trim();
  if (!normalized) return null;
  let base;
  if (normalized.startsWith('.')) base = resolve(dirname(file), normalized);
  else if (normalized.startsWith('$lib/')) {
    const marker = join('web', 'carbon-panel', 'src', 'lib');
    const index = file.split('\\').join('/').indexOf(marker.split('\\').join('/'));
    if (index < 0) return null;
    base = resolve(file.slice(0, index), marker, normalized.slice('$lib/'.length));
  } else return null;
  for (const candidate of [base, `${base}.ts`, `${base}.mjs`, join(base, 'index.ts')]) {
    if (existsSync(candidate) && statSync(candidate).isFile()) return candidate;
  }
  return null;
}

function importTargets(source, file) {
  const targets = new Map();
  const pattern =
    /(?:import|export)\s+(?:type\s+)?\{([^}]*)\}\s+from\s+['"]([^'"]+)['"]/g;
  let match;
  while ((match = pattern.exec(source)) !== null) {
    const target = moduleTarget(file, match[2]);
    if (!target) continue;
    for (const raw of match[1].split(',')) {
      const part = raw.trim();
      if (!part) continue;
      const alias = /^([A-Za-z_$][\w$]*)(?:\s+as\s+([A-Za-z_$][\w$]*))?$/.exec(part);
      if (alias) targets.set(alias[2] ?? alias[1], target);
    }
  }
  return targets;
}

function createResolver(fileCache) {
  const memo = new Map();

  function source(file) {
    if (!fileCache.has(file)) fileCache.set(file, readFileSync(file, 'utf8'));
    return fileCache.get(file);
  }

  function resolveExpression(expression, file, seen = new Set()) {
    let text = String(expression ?? '').trim();
    while (text.startsWith('(') && scanBalanced(text, 0) === text.length - 1) {
      text = text.slice(1, -1).trim();
    }
    if (!text) return emptyResult();
    if (text.startsWith('{')) {
      const close = scanBalanced(text, 0);
      if (close < 0) return { ...emptyResult(), unresolved: true };
      return objectShape(text.slice(1, close), file, (spread, spreadFile) =>
        resolveExpression(spread, spreadFile, seen)
      );
    }
    if (text.startsWith('new ')) {
      const match = /^new\s+([A-Za-z_$][\w$]*)\s*\(/.exec(text);
      if (!match) return { ...emptyResult(), unresolved: true };
      let classFile = file;
      let body = findClassBody(source(classFile), match[1]);
      if (!body) {
        const imported = importTargets(source(file), file).get(match[1]);
        if (imported) {
          classFile = imported;
          body = findClassBody(source(classFile), match[1]);
        }
      }
      return body ? classShape(body, classFile) : { ...emptyResult(), unresolved: true };
    }
    const member = /^([A-Za-z_$][\w$]*)\s*\.\s*([A-Za-z_$][\w$]*)$/.exec(text);
    if (member) {
      const base = resolveIdentifier(member[1], file, seen);
      const value = base.values.get(member[2]);
      if (value) return resolveExpression(value.expression, value.file, seen);
      if (base.resolved) return { ...emptyResult(), unresolved: true };
      return base;
    }
    const call = /^([A-Za-z_$][\w$]*)\s*\(/.exec(text);
    if (call) return resolveFunctionResult(call[1], file, seen);
    if (/^[A-Za-z_$][\w$]*$/.test(text)) return resolveIdentifier(text, file, seen);
    if (text.startsWith('await ')) return resolveExpression(text.slice(6), file, seen);
    return { ...emptyResult(), unresolved: true };
  }

  function resolveIdentifier(name, file, seen) {
    const key = `${file}#${name}`;
    if (seen.has(key)) return emptyResult();
    const nextSeen = new Set(seen).add(key);
    const expressions = assignmentExpressions(source(file), name);
    if (expressions.length === 0) {
      const imported = importTargets(source(file), file).get(name);
      if (imported) return resolveIdentifier(name, imported, nextSeen);
      return { ...emptyResult(), unresolved: true };
    }
    const result = emptyResult();
    for (const expression of expressions) {
      merge(result, resolveExpression(expression, file, nextSeen));
    }
    return result;
  }

  function locateFunction(name, file, visited = new Set()) {
    if (visited.has(file)) return null;
    visited.add(file);
    const body = findFunctionBody(source(file), name);
    if (body) return { body, file };
    const imported = importTargets(source(file), file).get(name);
    return imported ? locateFunction(name, imported, visited) : null;
  }

  function resolveFunctionResult(name, file, seen) {
    const key = `${file}#fn#${name}`;
    if (seen.has(key)) return emptyResult();
    const nextSeen = new Set(seen).add(key);
    const located = locateFunction(name, file);
    if (!located) {
      // A call to a locally-assigned arrow function still resolves through
      // the identifier path; otherwise it is an unresolved dependency.
      return { ...emptyResult(), unresolved: true };
    }
    const result = emptyResult();
    for (const expression of topLevelReturns(located.body)) {
      merge(result, resolveExpression(expression, located.file, nextSeen));
    }
    if (!result.resolved) result.unresolved = true;
    return result;
  }

  return resolveExpression;
}

function registrationFiles(root) {
  const base = join(root, ...PUBLIC_DEMO_ROOT);
  const files = [];
  const walk = (directory) => {
    for (const entry of readdirSync(directory).sort()) {
      const absolute = join(directory, entry);
      if (statSync(absolute).isDirectory()) walk(absolute);
      else if (entry === 'boot.ts' || entry === 'register.ts') files.push(absolute);
    }
  };
  walk(base);
  return files;
}

function registerCallSites(source) {
  const sites = [];
  const pattern = /\bregisterService\s*\(\s*([A-Za-z_$][\w$]*)\s*,/g;
  let match;
  while ((match = pattern.exec(source)) !== null) {
    const start = match.index + match[0].length;
    const end = readExpression(source, start);
    sites.push({ service: match[1], expression: source.slice(start, end).trim() });
  }
  return sites;
}

/** Resolve one implementation expression. Exported for the scanner tests. */
export function resolveImplementation(file, expression) {
  return createResolver(new Map())(expression, file);
}

/** Inspect one creator function. Exported for the scanner tests. */
export function functionReturnsForTest(file, name) {
  const source = readFileSync(file, 'utf8');
  const body = findFunctionBody(source, name);
  return { found: body !== null, returns: body === null ? [] : topLevelReturns(body) };
}

/** Lower-case the first letter of a proto method name to its handler key. */
export function handlerName(method) {
  return method ? method[0].toLowerCase() + method.slice(1) : '';
}

/**
 * Scan the public-demo registration adapters.
 *
 * Returns `services: Map<serviceName, { methods:Set<string>, sites:string[] }>`
 * and `issues` for any known service whose registration expression could not
 * be resolved statically.
 */
export function scanRegistrations(root, { knownServices = null } = {}) {
  const fileCache = new Map();
  const resolve = createResolver(fileCache);
  const services = new Map();
  const issues = [];
  for (const absolute of registrationFiles(root)) {
    const relativePath = relative(root, absolute).split(sep).join('/');
    const source = readFileSync(absolute, 'utf8');
    for (const site of registerCallSites(source)) {
      if (knownServices && !knownServices.has(site.service)) continue;
      const result = resolve(site.expression, absolute);
      if (!result.resolved || result.unresolved) {
        issues.push(
          `${relativePath}: cannot resolve the implementation registered for ${site.service} (${site.expression.slice(0, 80)})`,
        );
        continue;
      }
      const entry = services.get(site.service) ?? { methods: new Set(), sites: [] };
      for (const method of result.keys) entry.methods.add(method);
      entry.sites.push(relativePath);
      services.set(site.service, entry);
    }
  }
  return { services, issues };
}

/**
 * Compare every generated method disposition with the resolved registration
 * inventory. This is the permanent stale-declaration drift check: a `modeled`
 * method must be mounted; an `unavailable` method must not be.
 */
export function declarationRegistrationIssues(matrix, services) {
  const issues = [];
  for (const method of matrix?.methods ?? []) {
    const handler = handlerName(method.method);
    const registration = services.get(method.service);
    const mounted = Boolean(registration?.methods.has(handler));
    if (method.status === 'modeled' && !mounted) {
      issues.push(
        `method ${method.key} is modeled but ${method.service} has no registered handler ${handler}` +
          (registration ? ` (${[...registration.methods].join(', ') || 'empty registration'})` : ' (service is not registered)'),
      );
    }
    if (method.status === 'unavailable' && mounted) {
      issues.push(
        `method ${method.key} is unavailable but ${method.service} registers handler ${handler} in ${registration.sites.join(', ')}`,
      );
    }
  }
  return issues;
}
