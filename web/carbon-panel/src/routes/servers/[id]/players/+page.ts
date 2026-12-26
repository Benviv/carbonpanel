// SPDX-License-Identifier: MPL-2.0
// OSS-547: the literal /servers/:id/players deep link used to fall through to
// the app's 404 screen even though /servers/:id?tab=players is the canonical
// Players tab. Redirect at load time so both URLs land on the same view.
import { redirect } from '@sveltejs/kit';
import type { PageLoad } from './$types';

export const load: PageLoad = ({ params, url }) => {
	const search = new URLSearchParams(url.searchParams);
	search.set('tab', 'players');

	// encodeURIComponent keeps a hostile id inside the path segment; the id is
	// never concatenated raw, so it cannot add a query, fragment, or authority.
	redirect(307, `/servers/${encodeURIComponent(params.id)}?${search}`);
};
