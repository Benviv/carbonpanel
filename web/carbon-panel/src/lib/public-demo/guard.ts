// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

// Deny-by-default non-RPC seams for the public demo. RPC itself is already
// local (see transport.ts); this module makes sure REST, fetch, XHR, beacons,
// EventSource, native WebSocket/WebTransport, navigation and resource elements
// cannot fall through to a real origin. Only the demo build imports it.
import type { PublicDemoRuntime } from './runtime';

// Aligned with the host gate's allowlist (scripts/demo-gate/allowlist.mjs) so a
// path the browser accepts cannot be a prefix the host treats as backend. The
// host also refuses these before SPA fallback; this list is the client-side
// companion to that host-level rule.
const RESERVED_PREFIXES = [
	'/api',
	'/ws',
	'/rpc',
	'/connect',
	'/grpc',
	'/healthz',
	'/readyz',
	'/metrics',
	'/openapi',
	'/carbonpanel.',
	'/api.v1.'
];

const STATIC_ROOTS = ['/_app/', '/assets/', '/fonts/', '/icons/', '/images/', '/static/'];
const STATIC_EXTENSION =
	/\.(?:js|mjs|css|map|json|wasm|woff2?|ttf|otf|png|jpe?g|gif|svg|webp|avif|ico|txt|xml)$/i;

function demoJson(status: number, kind: string, message: string): Response {
	return new Response(
		JSON.stringify({
			error: {
				code: 'public_demo_unavailable',
				kind,
				message
			}
		}),
		{
			status,
			headers: {
				'content-type': 'application/json; charset=utf-8',
				'x-carbon-public-demo': 'local'
			}
		}
	);
}

function demoBaseUrl(): string {
	const href = typeof window !== 'undefined' ? window.location.href : '';
	return /^https?:\/\//i.test(href) ? href : 'http://localhost/';
}

function demoOrigin(): string {
	return new URL(demoBaseUrl()).origin;
}

function parseUrl(input: RequestInfo | URL): URL | null {
	try {
		const raw = input instanceof Request ? input.url : String(input);
		return new URL(raw, demoBaseUrl());
	} catch {
		return null;
	}
}

/**
 * Decode a pathname until it stops changing. `/%61pi/v1/x.json` and the
 * double-encoded `/%2561pi/...` must be classified as the reserved `/api`
 * prefix rather than falling through as a static `.json` resource.
 *
 * A backslash is a path separator to WHATWG URL parsing in browsers, so a
 * decoded `\` would turn `/%5Capi` into `//api` and be re-read as another host
 * with path `/`. Such a path is ambiguous; refuse it instead of guessing.
 */
function decodePathname(pathname: string): string | null {
	let current = pathname;
	for (let round = 0; round < 4; round++) {
		let next: string;
		try {
			next = decodeURIComponent(current);
		} catch {
			return null;
		}
		if (next.includes('\\') || next.includes('\0')) return null;
		if (next === current) return current;
		current = next;
	}
	// A path that still changes after four rounds is ambiguous. Fail closed.
	return null;
}

/** Collapse leading slashes and dot segments so `//api`/`/x/../api` cannot bypass `/api`. */
function normalizedPathname(pathname: string): string | null {
	const decoded = decodePathname(pathname);
	if (decoded === null) return null;
	const collapsed = `/${decoded}`.replace(/^\/+/, '/');
	try {
		// Parse with a fixed origin + path: `new URL('//api', base)` would treat
		// `api` as the host and lose the prefix.
		return new URL(`http://demo.invalid${collapsed}`).pathname;
	} catch {
		return null;
	}
}

function reservedPrefix(pathname: string): string | null {
	const candidate = pathname.toLowerCase();
	return (
		RESERVED_PREFIXES.find(
			(prefix) =>
				candidate === prefix ||
				candidate.startsWith(`${prefix}/`) ||
				candidate.startsWith(`${prefix}.`) ||
				(prefix.endsWith('.') && candidate.startsWith(prefix))
		) ?? null
	);
}

function isStaticAssetPath(pathname: string): boolean {
	return STATIC_ROOTS.some((root) => pathname.startsWith(root)) || STATIC_EXTENSION.test(pathname);
}

function isLocalScheme(url: URL): boolean {
	return url.protocol === 'data:' || url.protocol === 'blob:';
}

export interface PublicDemoRequestDecision {
	allowed: boolean;
	kind: 'rest' | 'rpc' | 'socket' | 'external' | 'xhr' | 'navigation' | 'resource';
	reason: string;
}

export function classifyPublicDemoRequest(url: URL, method = 'GET'): PublicDemoRequestDecision {
	if (isLocalScheme(url)) return { allowed: true, kind: 'resource', reason: 'local scheme' };
	const pathname = normalizedPathname(url.pathname);
	if (pathname === null) {
		return { allowed: false, kind: 'external', reason: 'ambiguous or malformed encoded path' };
	}
	if (url.origin === demoOrigin()) {
		const reserved = reservedPrefix(pathname);
		if (reserved) {
			if (reserved === '/ws') {
				return { allowed: false, kind: 'socket', reason: 'native WebSocket is disabled' };
			}
			if (reserved === '/api') {
				return { allowed: false, kind: 'rest', reason: 'unregistered REST path' };
			}
			return { allowed: false, kind: 'rpc', reason: 'RPC path is local-only' };
		}
		if ((method === 'GET' || method === 'HEAD') && isStaticAssetPath(pathname)) {
			return { allowed: true, kind: 'resource', reason: 'static asset' };
		}
		return {
			allowed: false,
			kind: 'external',
			reason: 'only same-origin static assets may load'
		};
	}
	return { allowed: false, kind: 'external', reason: 'cross-origin request' };
}

/**
 * Document navigation is intentionally less strict than fetch/resources: a
 * same-origin UI route such as `/servers` must reach SvelteKit's router. Only
 * reserved backend prefixes, cross-origin targets and ambiguous encodings are
 * refused. Blob URLs are the demo's local download transport.
 */
export function classifyPublicDemoNavigation(url: URL): PublicDemoRequestDecision {
	if (url.protocol === 'blob:') {
		return { allowed: true, kind: 'navigation', reason: 'local blob download' };
	}
	if (url.origin !== demoOrigin()) {
		return { allowed: false, kind: 'external', reason: 'cross-origin navigation' };
	}
	const pathname = normalizedPathname(url.pathname);
	if (pathname === null) {
		return { allowed: false, kind: 'navigation', reason: 'ambiguous or malformed encoded path' };
	}
	const reserved = reservedPrefix(pathname);
	if (reserved) {
		if (reserved === '/ws') {
			return { allowed: false, kind: 'socket', reason: 'native WebSocket is disabled' };
		}
		if (reserved === '/api') {
			return { allowed: false, kind: 'rest', reason: 'reserved REST path' };
		}
		return { allowed: false, kind: 'rpc', reason: 'reserved RPC path' };
	}
	return { allowed: true, kind: 'navigation', reason: 'same-origin UI route' };
}

function navigationDenied(
	event: Event,
	url: URL,
	reason: string,
	runtime: PublicDemoRuntime
): void {
	event.preventDefault();
	event.stopImmediatePropagation();
	runtime.recordDenied('navigation', 'GET', url.toString(), reason);
}

type GuardWindow = Window &
	typeof globalThis & {
		__carbonPublicDemoGuard?: boolean;
	};

/** Install once per tab. Returns false when already installed. */
export function installPublicDemoNetworkGuard(runtime: PublicDemoRuntime): boolean {
	const guardedWindow = window as GuardWindow;
	if (guardedWindow.__carbonPublicDemoGuard) return false;
	guardedWindow.__carbonPublicDemoGuard = true;
	runtime.markGuardInstalled();

	const originalFetch = globalThis.fetch.bind(globalThis);

	globalThis.fetch = async (input: RequestInfo | URL, init?: RequestInit): Promise<Response> => {
		const url = parseUrl(input);
		const method = (
			init?.method ?? (input instanceof Request ? input.method : 'GET')
		).toUpperCase();
		if (!url) {
			runtime.recordDenied('external', method, String(input), 'invalid URL');
			return demoJson(400, 'external', 'The public demo only accepts local requests.');
		}
		if (isLocalScheme(url)) return originalFetch(input as RequestInfo, init);

		const pathname = normalizedPathname(url.pathname);
		const reserved =
			pathname !== null && url.origin === demoOrigin() ? reservedPrefix(pathname) : null;
		if (reserved === '/api' && pathname !== null) {
			const request =
				input instanceof Request ? input : new Request(url.toString(), { ...(init ?? {}), method });
			const handled = await runtime.dispatchRest(method, pathname, request);
			if (handled) return handled;
			runtime.recordDenied('rest', method, url.toString(), 'no demo REST handler');
			return demoJson(501, 'rest', 'This API is not available in the public demo.');
		}

		const decision = classifyPublicDemoRequest(url, method);
		if (!decision.allowed) {
			runtime.recordDenied(decision.kind, method, url.toString(), decision.reason);
			const status = decision.kind === 'external' ? 403 : 501;
			return demoJson(status, decision.kind, decision.reason);
		}
		return originalFetch(input as RequestInfo, init);
	};

	// XMLHttpRequest is not used by the local Connect transport. Replacing it
	// with a local responder means a direct caller cannot reach a real origin.
	class DemoUnavailableXHR {
		readyState = 0;
		status = 0;
		statusText = '';
		responseText = '';
		response: unknown = '';
		responseType: XMLHttpRequestResponseType = '';
		responseURL = '';
		timeout = 0;
		withCredentials = false;
		upload = new EventTarget();
		onreadystatechange: ((event: Event) => void) | null = null;
		onload: ((event: Event) => void) | null = null;
		onerror: ((event: Event) => void) | null = null;
		onabort: ((event: Event) => void) | null = null;
		ontimeout: ((event: Event) => void) | null = null;
		onloadend: ((event: Event) => void) | null = null;
		private method = 'GET';
		private target = '';
		private readonly listeners = new Map<string, Set<EventListener>>();

		addEventListener(type: string, listener: EventListener): void {
			let set = this.listeners.get(type);
			if (!set) {
				set = new Set();
				this.listeners.set(type, set);
			}
			set.add(listener);
		}

		removeEventListener(type: string, listener: EventListener): void {
			this.listeners.get(type)?.delete(listener);
		}

		private emit(type: string, event: Event): void {
			const handler =
				this[
					`on${type}` as
						'onreadystatechange' | 'onload' | 'onerror' | 'onabort' | 'ontimeout' | 'onloadend'
				];
			handler?.call(this as unknown as XMLHttpRequest, event);
			for (const listener of this.listeners.get(type) ?? []) {
				listener.call(this as unknown as XMLHttpRequest, event);
			}
		}

		open(method: string, url: string | URL): void {
			this.method = method.toUpperCase();
			this.target = String(url);
			this.readyState = 1;
			this.emit('readystatechange', new Event('readystatechange'));
		}

		setRequestHeader(): void {
			// No network request is made.
		}

		send(): void {
			const url = (() => {
				try {
					return new URL(this.target, demoBaseUrl()).toString();
				} catch {
					return this.target;
				}
			})();
			runtime.recordDenied('xhr', this.method, url, 'XMLHttpRequest is disabled');
			this.readyState = 4;
			this.status = 501;
			this.statusText = 'Not Implemented';
			this.responseText = JSON.stringify({
				error: {
					code: 'public_demo_unavailable',
					kind: 'xhr',
					message: 'XMLHttpRequest is not available in the public demo.'
				}
			});
			this.response = this.responseText;
			this.responseURL = url;
			queueMicrotask(() => {
				this.emit('readystatechange', new Event('readystatechange'));
				this.emit('load', new ProgressEvent('load'));
				this.emit('loadend', new ProgressEvent('loadend'));
			});
		}

		abort(): void {
			this.readyState = 0;
			this.status = 0;
			this.emit('abort', new ProgressEvent('abort'));
		}

		getAllResponseHeaders(): string {
			return 'content-type: application/json; charset=utf-8\r\nx-carbon-public-demo: local\r\n';
		}

		getResponseHeader(name: string): string | null {
			return name.toLowerCase() === 'content-type'
				? 'application/json; charset=utf-8'
				: name.toLowerCase() === 'x-carbon-public-demo'
					? 'local'
					: null;
		}

		overrideMimeType(): void {
			// No network request is made.
		}
	}
	window.XMLHttpRequest = DemoUnavailableXHR as unknown as typeof XMLHttpRequest;

	// Any direct native socket construction fails closed. The real console uses
	// the build-selected WebSocketDependencies factory instead.
	class DemoNativeSocketBlocked {
		constructor() {
			throw new Error('Native WebSocket is disabled in the public demo.');
		}
	}

	window.WebSocket = DemoNativeSocketBlocked as unknown as typeof WebSocket;
	if ('EventSource' in window) {
		window.EventSource = DemoNativeSocketBlocked as unknown as typeof EventSource;
	}
	if ('WebTransport' in window) {
		(window as unknown as Record<string, unknown>).WebTransport = DemoNativeSocketBlocked;
	}
	if (navigator.sendBeacon) {
		navigator.sendBeacon = (url: string | URL) => {
			const parsed = parseUrl(url);
			runtime.recordDenied(
				'external',
				'POST',
				parsed ? parsed.toString() : String(url),
				'navigator.sendBeacon is disabled in the public demo'
			);
			return false;
		};
	}
	if (navigator.serviceWorker?.register) {
		navigator.serviceWorker.register = () =>
			Promise.reject(new Error('Service workers are not used by the public demo.'));
	}

	const originalOpen = window.open.bind(window);
	window.open = (url?: string | URL, target?: string, features?: string): Window | null => {
		if (!url) return null;
		const parsed = parseUrl(url);
		if (!parsed) {
			runtime.recordDenied('navigation', 'OPEN', String(url), 'invalid URL');
			return null;
		}
		const decision = classifyPublicDemoNavigation(parsed);
		if (!decision.allowed) {
			runtime.recordDenied('navigation', 'OPEN', parsed.toString(), decision.reason);
			return null;
		}
		return originalOpen(url, target, features);
	};

	const onClick = (event: Event): void => {
		const anchor = (event.target as Element | null)?.closest?.('a[href]');
		if (!anchor) return;
		const href = anchor.getAttribute('href');
		if (!href || href.startsWith('#') || href.startsWith('mailto:') || href.startsWith('tel:')) {
			return;
		}
		const parsed = parseUrl(href);
		if (!parsed) return;
		const decision = classifyPublicDemoNavigation(parsed);
		if (!decision.allowed) {
			navigationDenied(event, parsed, decision.reason, runtime);
		}
	};
	document.addEventListener('click', onClick, true);

	// A detached anchor (the stream-download pattern) never reaches the
	// document listener, so the click entry point itself must consult the
	// navigation policy. Allowed blob/UI targets keep the native behaviour.
	const originalAnchorClick = HTMLAnchorElement.prototype.click;
	HTMLAnchorElement.prototype.click = function (this: HTMLAnchorElement) {
		const href = this.getAttribute('href');
		if (href) {
			const parsed = parseUrl(href);
			if (!parsed || !classifyPublicDemoNavigation(parsed).allowed) {
				runtime.recordDenied(
					'navigation',
					'GET',
					parsed ? parsed.toString() : href,
					parsed ? classifyPublicDemoNavigation(parsed).reason : 'invalid anchor URL'
				);
				return;
			}
		}
		return originalAnchorClick.call(this);
	};

	const onSubmit = (event: Event): void => {
		const form = event.target as HTMLFormElement | null;
		// A submitter's formaction/formmethod overrides the form's attributes.
		// Reading only the form would let a demo page post to a reserved path.
		const submitter = (event as SubmitEvent).submitter;
		const submitterAction = submitter?.getAttribute('formaction') ?? null;
		const submitterMethod = submitter?.getAttribute('formmethod') ?? null;
		const action = submitterAction ?? form?.getAttribute('action') ?? null;
		const method = (submitterMethod || form?.getAttribute('method') || 'get').toLowerCase();
		// A form without an action submits to the current document. There is no
		// demo backend for that write, so classify it as a refusal instead of
		// silently letting the browser reload the SPA.
		if (action === null || action.trim() === '') {
			const target = parseUrl(window.location.href);
			// Block the browser's native submit/reload but let Svelte's local
			// onsubmit handler continue running for demo interactions.
			event.preventDefault();
			runtime.recordDenied(
				'navigation',
				'POST',
				target ? target.toString() : String(action),
				'form submission without an action'
			);
			return;
		}
		const parsed = parseUrl(action);
		if (!parsed) {
			event.preventDefault();
			event.stopImmediatePropagation();
			runtime.recordDenied('navigation', method.toUpperCase(), action, 'invalid form action');
			return;
		}
		const decision = classifyPublicDemoNavigation(parsed);
		if (!decision.allowed || method !== 'get') {
			navigationDenied(
				event,
				parsed,
				decision.allowed ? 'native form writes are disabled' : decision.reason,
				runtime
			);
		}
	};
	document.addEventListener('submit', onSubmit, true);

	// Chromium exposes `window.location.assign` as an unforgeable own property,
	// so the authoritative interception point is the Navigation API. It makes
	// a direct `assign`/`replace` to a reserved path cancelable before the
	// document leaves. The prototype patch is a fallback for DOMs without the
	// Navigation API (and for tests); it only applies when writable.
	const navigationApi = (
		window as Window & {
			navigation?: {
				addEventListener: (type: string, listener: (event: Event) => void) => void;
				removeEventListener: (type: string, listener: (event: Event) => void) => void;
			};
		}
	).navigation;
	const onNavigate = (event: Event): void => {
		const destination = (event as Event & { destination?: { url?: string }; cancelable?: boolean })
			.destination;
		if (!destination?.url) return;
		let parsed: URL;
		try {
			parsed = new URL(destination.url);
		} catch {
			return;
		}
		const decision = classifyPublicDemoNavigation(parsed);
		if (decision.allowed) return;
		if (event.cancelable) event.preventDefault();
		runtime.recordDenied('navigation', 'GET', parsed.toString(), decision.reason);
	};
	navigationApi?.addEventListener('navigate', onNavigate);

	const locationPrototype = Object.getPrototypeOf(window.location) as {
		assign?: (url: string | URL) => void;
		replace?: (url: string | URL) => void;
	};
	const assignDescriptor = Object.getOwnPropertyDescriptor(locationPrototype, 'assign');
	const replaceDescriptor = Object.getOwnPropertyDescriptor(locationPrototype, 'replace');
	const canPatch = (descriptor?: PropertyDescriptor) =>
		Boolean(descriptor?.writable && descriptor?.configurable);
	const originalAssign = locationPrototype.assign;
	const originalReplace = locationPrototype.replace;
	const guardLocation = (original?: (url: string | URL) => void) => {
		if (!original) return undefined;
		return function (this: Location, url: string | URL) {
			const parsed = parseUrl(url);
			if (!parsed) {
				throw new DOMException('The public demo refused an invalid URL.', 'NotAllowedError');
			}
			const decision = classifyPublicDemoNavigation(parsed);
			if (!decision.allowed) {
				runtime.recordDenied('navigation', 'GET', parsed.toString(), decision.reason);
				throw new DOMException(
					`The public demo refused navigation to ${parsed.pathname}.`,
					'NotAllowedError'
				);
			}
			return original.call(this, url);
		};
	};
	if (canPatch(assignDescriptor) && originalAssign) {
		locationPrototype.assign = guardLocation(originalAssign);
	}
	if (canPatch(replaceDescriptor) && originalReplace) {
		locationPrototype.replace = guardLocation(originalReplace);
	}

	// Host-level CSP is the authoritative resource boundary. This observer also
	// removes an explicitly external/reserved src before a later mutation can
	// reuse it, and records the attempt for the browser gate.
	const scanResource = (element: Element): void => {
		const tag = element.tagName.toLowerCase();
		if (
			!['iframe', 'img', 'script', 'link', 'source', 'video', 'audio', 'object', 'embed'].includes(
				tag
			)
		) {
			return;
		}
		for (const attribute of ['src', 'href', 'data']) {
			const value = element.getAttribute(attribute);
			if (!value) continue;
			const parsed = parseUrl(value);
			if (!parsed) continue;
			const decision = classifyPublicDemoRequest(parsed, 'GET');
			if (decision.allowed) continue;
			element.removeAttribute(attribute);
			element.setAttribute('data-carbon-demo-blocked', attribute);
			runtime.recordDenied('resource', 'GET', parsed.toString(), decision.reason);
		}
	};

	const observer = new MutationObserver((mutations) => {
		for (const mutation of mutations) {
			if (mutation.type === 'attributes' && mutation.target instanceof Element) {
				scanResource(mutation.target);
			}
			for (const node of mutation.addedNodes) {
				if (!(node instanceof Element)) continue;
				scanResource(node);
				for (const child of node.querySelectorAll('*')) scanResource(child);
			}
		}
	});
	observer.observe(document.documentElement, {
		childList: true,
		subtree: true,
		attributes: true,
		attributeFilter: ['src', 'href', 'data']
	});
	runtime.registerTeardown(() => {
		observer.disconnect();
		document.removeEventListener('click', onClick, true);
		document.removeEventListener('submit', onSubmit, true);
		navigationApi?.removeEventListener('navigate', onNavigate);
		HTMLAnchorElement.prototype.click = originalAnchorClick;
		if (assignDescriptor && originalAssign) locationPrototype.assign = originalAssign;
		if (replaceDescriptor && originalReplace) locationPrototype.replace = originalReplace;
	});

	return true;
}
