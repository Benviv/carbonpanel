import adapter from '@sveltejs/adapter-static';
import { vitePreprocess } from '@sveltejs/vite-plugin-svelte';

// SvelteKit 3 removed `svelte.config.js`; the same Config object is passed to
// `sveltekit(...)` from vite.config.ts and reused by the lint/e2e harnesses.
// The build profile is the only compile-time demo selector. The retired
// public-demo opt-in is never consulted here: scripts/web-build.sh unsets it
// and scripts/web-demo-build.sh sets the profile instead. Ordinary builds have
// no profile, so they cannot compile demo aliases or write demo output.
const demoProfile = process.env.CARBONPANEL_BUILD_PROFILE === 'demo';
// Only the build profile writes demo-build; the artifact lane packages that
// directory. Keeping the outputs distinct means embed.go never sees demo bytes.
const demoOutput = demoProfile;

// Build-time replacement, not a runtime flag. The ordinary build resolves these
// imports to the real production modules; the demo build rewrites only these
// exact specifiers, so demo code cannot be included in an ordinary bundle.
const publicDemoAliases = {
	'$lib/api/panel-transport': 'src/lib/public-demo/transport.ts',
	'$lib/api/panel-session': 'src/lib/public-demo/session.ts',
	'$lib/api/panel-demo-banner.svelte': 'src/lib/public-demo/DemoBanner.svelte',
	'$lib/api/session-persistence': 'src/lib/public-demo/session-persistence.ts',
	'$lib/api/download-url': 'src/lib/public-demo/download-url.ts',
	'$lib/stores/websocket-dependencies': 'src/lib/public-demo/websocket.ts'
};

/** @type {import('@sveltejs/kit/vite').Config} */
const config = {
	// Kit 3 removed the built-in `$lib`; keep the existing app-wide imports
	// working without rewriting every module. See docs/adr/0042.
	// Specific demo specifiers must precede the `$lib` prefix.
	alias: {
		...(demoProfile ? publicDemoAliases : {}),
		$lib: 'src/lib'
	},
	preprocess: [vitePreprocess()],
	onwarn: (warning, handler) => {
		if (warning.code.startsWith('a11y-')) {
			return;
		}
		handler(warning);
	},
	adapter: adapter(
		demoOutput
			? { fallback: 'index.html', pages: 'demo-build', assets: 'demo-build', strict: true }
			: { fallback: 'index.html' }
	),
	compilerOptions: {
		// THE FACT THAT THIS TOOK SO FUCKING LONG TO FIND... I VOW TO NEVER MAKE ACCESSIBLE APPS AGAIN
		// THIS IS WHAT YOU DID SVELTE TEAM. THIS ONE IS ENTIRELY ON YOU, STUPID IDIOTS
		warningFilter: (warning) =>
			!warning.code.startsWith('a11y') && warning.code !== 'state_referenced_locally'
	}
};

export default config;
