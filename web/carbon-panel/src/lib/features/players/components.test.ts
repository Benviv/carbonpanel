// SPDX-License-Identifier: MPL-2.0
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';

function source(name: string): string {
	return readFileSync(new URL(`./${name}`, import.meta.url), 'utf8');
}

test('PlayerProvenance renders source, confidence, timestamp and conflict as tagged text', () => {
	const s = source('PlayerProvenance.svelte');
	assert.match(s, /<CarbonTag/, 'must use the shared tag primitive');
	assert.match(s, /mono-label-accent|mono-label/, 'must use the shared mono-label utility');
	assert.match(s, /view\.source/, 'renders the observation source');
	assert.match(s, /view\.confidence/, 'renders the observation confidence');
	assert.match(s, /view\.observedAt/, 'renders the observation time');
	assert.match(s, /view\.conflictNote/, 'renders conflict notes');
	assert.match(s, /No provenance reported/, 'honest fallback when no observation exists');
	assert.doesNotMatch(
		s,
		/#[0-9a-fA-F]{6}(?:[0-9a-fA-F]{2})?\b/,
		'no page-local arbitrary hex colors'
	);
});

test('player detail keeps Character and Progress deep fields in separate state', () => {
	const s = readFileSync(
		new URL('../../../routes/players/[key]/+page.svelte', import.meta.url),
		'utf8'
	);
	assert.match(s, /deepFieldsByTab/, 'deep fields are keyed by tab');
	assert.match(s, /withTabFields\(deepFieldsByTab, tab/, 'each section writes its own tab key');
	assert.match(s, /tabFields\(deepFieldsByTab, activeTab\)/, 'render reads the active tab fields');
	assert.doesNotMatch(
		s,
		/\bdeepFields\s*=/,
		'no shared deepFields array that one tab can overwrite for another'
	);
});

test('player detail marks a failed deep section as attempted instead of retrying forever', () => {
	const s = readFileSync(
		new URL('../../../routes/players/[key]/+page.svelte', import.meta.url),
		'utf8'
	);
	// The attempted marker has to be written in the finally block. A section
	// that stayed un-attempted after a failure would be requested again on
	// every state change, which is what left the Character tab spinning.
	assert.match(
		s,
		/\}\s*finally\s*\{[\s\S]{0,500}loadedSections = \{ \.\.\.loadedSections, \[tab\]: true \}/,
		'a failed section is still marked as attempted'
	);
	assert.doesNotMatch(
		s,
		/if \(generation === sectionGenerations\[tab\]\)\s*\n\s*loadedSections = \{ \.\.\.loadedSections, \[tab\]: true \};\s*\n\s*\} catch/,
		'the attempted marker is not written only on the success path'
	);
});

test('player detail skips the deep snapshot request without a server scope', () => {
	const s = readFileSync(
		new URL('../../../routes/players/[key]/+page.svelte', import.meta.url),
		'utf8'
	);
	assert.match(
		s,
		/if \(!primaryServerId\) \{[\s\S]{0,400}break;/,
		'no server scope means no deep data request'
	);
});

test('PlayerRoster derives server options without an effect write loop', () => {
	const s = source('PlayerRoster.svelte');
	assert.match(
		s,
		/const options = \$derived\(projectServerOptions\(/,
		'server options are derived purely from scoped roster rows, inventory and scope'
	);
	assert.doesNotMatch(
		s,
		/knownServers/,
		'no effect-owned server map that is read and rewritten in the same cycle'
	);
	// Any remaining effect must not assign to a map keyed by server id.
	assert.doesNotMatch(
		s,
		/\$effect\([\s\S]{0,400}(knownServers|serverNames)\s*=/,
		'no effect writes a server-name map'
	);
});

test('PlayerRoster expands into a full-width structured detail row', () => {
	const s = source('PlayerRoster.svelte');
	assert.match(s, /<td colspan="7" class="p-0">/, 'details span the whole roster row');
	assert.match(
		s,
		/id="player-row-detail-\{index\}"/,
		'the expansion row has a stable relationship id'
	);
	assert.match(
		s,
		/aria-controls="player-row-detail-\{index\}"/,
		'the disclosure names its detail row'
	);
	assert.match(
		s,
		/<span class="mono-label shrink-0">ID<\/span>/,
		'the opaque identity is labelled apart from the name'
	);
	assert.match(
		s,
		/<h3 class="mono-label-strong">Presence observation<\/h3>/,
		'presence has its own named section'
	);
	assert.match(
		s,
		/<h3 class="mono-label-strong">Observed aliases<\/h3>/,
		'aliases have their own named section'
	);
	assert.match(s, /<h3 class="mono-label-strong">Access<\/h3>/, 'access has its own named section');
	assert.match(
		s,
		/<h3 class="mono-label-strong">Handle player<\/h3>/,
		'actions are grouped under one heading'
	);
	assert.match(
		s,
		/showPermissionNote=\{false\}/,
		'the row explains denied actions once instead of four times'
	);
	assert.match(s, /permissionNoteFor\(player\)/, 'the row derives a single permission explanation');
	assert.doesNotMatch(
		s,
		/max-w-md space-y-2 border-l/,
		'no cramped detail block inside the name column'
	);
});

test('PlayerRoster keeps the presence distinction and per-row action semantics', () => {
	const s = source('PlayerRoster.svelte');
	assert.match(s, /Non-authoritative/, 'the glanceable row still marks non-authoritative presence');
	assert.match(s, /Never observed/, 'a missing last-seen is not rendered as a timestamp');
	assert.match(
		s,
		/Select a server for this player first/,
		'a missing server explains why actions are unavailable'
	);
	assert.match(s, /permissionActionFor\(action\)/, 'permission checks use the RPC RBAC action');
	assert.doesNotMatch(
		s,
		/accessRank\(player\)/,
		'the opaque numeric access rank is not shown as a user-facing fact'
	);
});

test('PlayerRoster keeps presence, access and management glanceable at narrow widths', () => {
	const s = source('PlayerRoster.svelte');
	assert.match(
		s,
		/max-\[1199px\]:hidden/,
		'wide table columns collapse instead of forcing page overflow'
	);
	assert.match(
		s,
		/<div class="mt-2 min-\[1200px\]:hidden">/,
		'narrow rows keep an inline manage control'
	);
	assert.match(
		s,
		/<span class="mono-label shrink-0">ID<\/span>/,
		'the narrow row still labels the opaque id'
	);
	assert.match(s, /<CarbonSelect\s+label="Sort by"/, 'narrow layouts keep a sort control');
	assert.match(
		s,
		/Sort \{filter\.sortDescending \? 'descending ↓' : 'ascending ↑'\}/,
		'sort direction stays reversible'
	);
	assert.match(s, /Never observed/, 'the narrow metadata line preserves the never-observed state');
});

test('PlayerRoster has accessible sortable headers, keyboard map and scoped states', () => {
	const s = source('PlayerRoster.svelte');
	assert.match(s, /aria-sort=/, 'sortable headers expose aria-sort');
	assert.match(s, /Select all visible players/, 'bulk selection has a group label');
	assert.match(s, /event\.key === '\/'/, '/ focuses the search field');
	assert.match(s, /event\.key === 'j'/, 'j moves focus down');
	assert.match(s, /event\.key === 'k'/, 'k moves focus up');
	assert.match(s, /event\.key === 'x'/, 'x toggles selection');
	assert.match(s, /event\.key === 'Enter'/, 'Enter opens the detail view');
	assert.match(s, /aria-live="polite"/, 'updates are announced politely');
	assert.match(s, /CarbonErrorState/, 'failed loads surface an error state');
	assert.match(s, /CarbonEmptyState/, 'empty results surface an empty state');
	assert.match(s, /CarbonInlineLoading/, 'initial loading is announced');
	assert.match(s, /Stale results/, 'a failed refresh marks rows stale');
	assert.match(s, /resolve\('\/players\/\[key\]'/, 'navigation uses typed resolve()');
	assert.doesNotMatch(
		s,
		/#[0-9a-fA-F]{6}(?:[0-9a-fA-F]{2})?\b/,
		'no page-local arbitrary hex colors'
	);
});

test('PlayerActions confirms with reason, targets and side effects, and gates by permission', () => {
	const s = source('PlayerActions.svelte');
	assert.match(s, /<CarbonConfirm/, 'destructive actions use the shared confirm primitive');
	assert.match(s, /confirming=\{busy\}/, 'confirm button reflects in-flight state');
	assert.match(s, /Reason \(optional\)/, 'confirmation captures a reason');
	assert.match(s, /previewTargets\(targets\)/, 'confirmation lists the affected targets');
	assert.match(s, /actionSideEffectNote\(action\)/, 'confirmation explains side effects');
	assert.match(
		s,
		/authStore\.hasPermission\('players', permissionActionFor\(action\), serverId\)/,
		'UI gating maps the UI action to the RBAC action that authorizes the RPC'
	);
	assert.match(s, /newRequestId\(\)/, 'every action carries a request id');
	assert.match(s, /bulkPlayerAction/, 'bulk actions use the typed RPC');
	assert.match(s, /undoPlayerAction/, 'undo uses the typed RPC');
	assert.doesNotMatch(s, /sendCommand|SendCommandRequestSchema/, 'no legacy command fallback');
	assert.doesNotMatch(
		s,
		/#[0-9a-fA-F]{6}(?:[0-9a-fA-F]{2})?\b/,
		'no page-local arbitrary hex colors'
	);
});

test('undo is disabled unless the result supports it and shows a reason otherwise', () => {
	const s = source('PlayerActions.svelte');
	assert.match(
		s,
		/canUndoResult\(result\)/,
		'undo eligibility comes from the result flag and token'
	);
	assert.match(s, /Automatic undo isn't available here\./, 'a disabled undo is explained in text');
	assert.match(s, /undoUnavailableReason\(action\)/, 'the reason names the action');
	assert.match(
		s,
		/if \(busy \|\| undoable\.length === 0\) return;/,
		'undo handler also refuses ineligible undo'
	);
});

test('skin reads are scoped to the player server for server-scoped moderators', () => {
	const avatar = readFileSync(new URL('./player-avatar.svelte', import.meta.url), 'utf8');
	assert.match(avatar, /getPlayerSkin/, 'skins come from the same-origin RPC');
	assert.match(avatar, /serverId: scope/, 'the skin read carries the known server scope');
	assert.match(avatar, /kind: 'face'/, 'the face asset is requested');
	assert.match(avatar, /kind: 'skin'/, 'the full texture is requested from the same RPC');

	const roster = source('PlayerRoster.svelte');
	assert.match(
		roster,
		/serverId=\{player\.serverId\}/,
		'each row passes its own server id, not the (possibly empty) roster scope'
	);
	assert.doesNotMatch(roster, /skinRef=\{player\.skinRef\}\s*\n\s*\{serverId\}/);
});

test('player detail can load a public skin before a scoped roster row exists', () => {
	const detail = readFileSync(
		new URL('../../../routes/players/[key]/+page.svelte', import.meta.url),
		'utf8'
	);
	assert.match(detail, /const ref = detail\?\.ref;/);
	assert.match(
		detail,
		/if \(ref\?\.identityKey && ref\.uuid && !ref\.offlineUuid\) \{\s*skinRef = ref\.identityKey;\s*skinAvailable = true;/
	);
	assert.match(detail, /else if \(detail\) \{\s*(?:\/\/[^\n]*\n\s*)?void loadSkinRef\(mine\);/);
	assert.match(detail, /serverId=\{primaryServerId\}/);
});

test('player detail renders a static full-body canvas while list rows stay face-only', () => {
	const avatar = readFileSync(new URL('./player-avatar.svelte', import.meta.url), 'utf8');
	assert.match(
		avatar,
		/renderSkinPortrait\(/,
		'the full texture goes through the local portrait renderer'
	);
	assert.match(avatar, /<canvas/, 'the full preview is a canvas, not the raw texture image');
	assert.match(avatar, /data-skin-preview="full"/, 'the preview has a stable regression hook');
	assert.match(avatar, /data-skin-stage=/, 'the reserved portrait footprint has a hook');
	assert.match(avatar, /role="img"/, 'the canvas exposes an image role');
	assert.match(avatar, /aria-label="\{name\} full-body skin preview"/, 'the canvas is named');
	assert.match(
		avatar,
		/aria-hidden=\{!fullRendered\}/,
		'a canvas that has not drawn is withheld from assistive technology'
	);
	assert.match(
		avatar,
		/image\.onerror = \(\) => \{/,
		'a corrupt texture takes the decode-error path instead of staying blank'
	);
	assert.match(
		avatar,
		/max-w-none/,
		'the portrait keeps its intrinsic ratio instead of the global canvas width cap'
	);
	assert.doesNotMatch(
		avatar,
		/fullSizeClass|h-36 w-36/,
		'the old bordered side-by-side full texture size is gone'
	);
	assert.doesNotMatch(
		avatar,
		/<img[\s\S]{0,200}src=\{fullUrl\}/,
		'the raw full-skin texture is no longer rendered as an img'
	);

	const detail = readFileSync(
		new URL('../../../routes/players/[key]/+page.svelte', import.meta.url),
		'utf8'
	);
	assert.match(detail, /showFullSkin/, 'the player detail route opts into the full preview');

	const roster = source('PlayerRoster.svelte');
	assert.doesNotMatch(roster, /showFullSkin/, 'normal list avatars stay face-only');
});

test('PlayerLookup discloses every unresolved state and never invents an identity', () => {
	const s = source('PlayerLookup.svelte');
	assert.match(s, /lookupPlayer\(/, 'uses the exact-identity lookup RPC');
	assert.match(s, /LookupPlayerRequestSchema/, 'builds the typed request');
	assert.match(s, /PlayerLookupStatus\.FOUND/, 'handles found');
	assert.match(s, /PlayerLookupStatus\.NOT_FOUND/, 'handles not found');
	assert.match(s, /PlayerLookupStatus\.AMBIGUOUS/, 'handles ambiguous');
	assert.match(s, /PlayerLookupStatus\.UNAVAILABLE/, 'handles unavailable');
	assert.match(s, /includeSkin: true/, 'opts into the profile portrait');
	assert.match(s, /does not add it to your roster/, 'discloses the read-only contract');
	assert.match(s, /Lookup temporarily unavailable/, 'outage is distinct from not found');
	assert.match(s, /data:image\/png;base64,/, 'uses the bounded same-origin response bytes');
	assert.match(s, /Skin unavailable/, 'profile remains readable without a portrait');
	assert.match(s, /response.observedIdentityKey/, 'links only an observed identity');
	assert.match(s, /mine !== generation/, 'stale provider replies are discarded');
	assert.match(s, /hasPermission\('players', 'read', '\*'\)/, 'gated by the global read grant');
	assert.match(s, /aria-live="polite"/, 'status changes are announced');
	assert.match(s, /onsubmit=/, 'Enter submits the form for keyboard users');
	assert.doesNotMatch(
		s,
		/#[0-9a-fA-F]{6}(?:[0-9a-fA-F]{2})?\b/,
		'no page-local arbitrary hex colors'
	);
});

test('player lookup evaluates global presence independently of the listed inventory', () => {
	const s = source('PlayerLookup.svelte');
	const globalGrant = s.indexOf("hasPermission('players', 'presence', '*')");
	const emptyGuard = s.indexOf('permitted.size === 0');
	assert.ok(globalGrant !== -1, 'checks the global presence grant');
	assert.ok(
		globalGrant < emptyGuard,
		'global presence is evaluated before the empty-inventory early return'
	);
	assert.match(
		s,
		/permitted\.size === 0 && !globalPresence/,
		'an empty server inventory cannot hide a global presence grant'
	);
	assert.match(
		s,
		/!globalPresence && !permitted\.has\(session\.serverId\)/,
		'global observations survive when the server is absent from the inventory'
	);
	assert.match(
		s,
		/serverNames\.get\(session\.serverId\)/,
		'an unlisted server is labelled only from the available inventory'
	);
	assert.doesNotMatch(
		s,
		/serverNames\.get\(session\.serverId\) \?\? session\.serverId/,
		'an unlisted server never discloses its raw identifier'
	);
});

test('player lookup keeps its compact flat portrait contract', () => {
	// Lookup returns a server-rendered 16x32 portrait (`kind: portrait`), not the
	// raw 64x64 skin atlas. Reusing the full-body renderer would require widening
	// that RPC response, which is deliberately out of scope for this view.
	const lookup = source('PlayerLookup.svelte');
	assert.match(
		lookup,
		/portraitUrl\(response\?\.skin\)/,
		'lookup keeps the bounded portrait bytes'
	);
	assert.doesNotMatch(
		lookup,
		/showFullSkin|renderSkinPortrait/,
		'lookup does not gain the full-body preview'
	);
});

test('AddAllowlistEntry uses the server-scoped typed path with journal and undo', () => {
	const s = source('AddAllowlistEntry.svelte');
	assert.match(s, /playerQuery: value/, 'sends the exact name/UUID typed by the operator');
	assert.match(s, /serverId/, 'scopes the add to this server');
	assert.match(
		s,
		/SetWhitelistEntryRequestSchema/,
		'reuses the moderation RPC, not a command path'
	);
	assert.match(s, /undoPlayerAction/, 'offers undo through the existing journal');
	assert.match(
		s,
		/hasPermission\('players', 'access:write', serverId\)/,
		'gated by server-scoped access:write'
	);
	assert.match(
		s.replace(/\s+/g, ' '),
		/Bedrock XUID allowlists are not supported yet/,
		'edition boundary is disclosed'
	);
	assert.match(s, /aria-live="polite"/, 'outcomes are announced');
	assert.doesNotMatch(s, /sendCommand|SendCommandRequestSchema/, 'no legacy command fallback');
});

test('permissionActionFor maps UI actions to real RBAC actions', async () => {
	const { permissionActionFor } = await import('./presentation');
	assert.equal(permissionActionFor('whitelist_add'), 'access:write');
	assert.equal(permissionActionFor('whitelist_remove'), 'access:write');
	assert.equal(permissionActionFor('op'), 'moderate:op');
	assert.equal(permissionActionFor('kick'), 'moderate');
});

test('capability diagnostics show actionable text instead of fake controls', () => {
	const s = source('../../../routes/players/[key]/+page.svelte');
	assert.match(s, /capabilityDetail\(/, 'renders the actionable capability explanation');
	assert.match(s, /supportStateLabel\(capability\.state\)/, 'renders readable support state');
	assert.match(
		s,
		/Actions are shown only when your permissions allow them/,
		'action visibility is explained in plain language'
	);
	assert.doesNotMatch(
		s,
		/#[0-9a-fA-F]{6}(?:[0-9a-fA-F]{2})?\b/,
		'no page-local arbitrary hex colors'
	);
});

test('player overview leads with presence, separates the timeline facts and aligns aliases', () => {
	const s = readFileSync(
		new URL('../../../routes/players/[key]/+page.svelte', import.meta.url),
		'utf8'
	);
	assert.match(
		s,
		/presenceExplanation\(detail\.presence, \{ lastSeen: detail\.lastSeen \}\)/,
		'the actual presence state and its observation context are primary'
	);
	assert.match(s, /<dt class="mono-label">First recorded<\/dt>/, 'first recorded is its own fact');
	assert.match(s, /<dt class="mono-label">Last observed<\/dt>/, 'last observed is its own fact');
	assert.match(s, /Never observed/, 'a missing last observation stays visible');
	assert.match(
		s,
		/<caption class="sr-only">Aliases observed for this identity<\/caption>/,
		'alias rows have an accessible table name'
	);
	assert.match(
		s,
		/<th scope="col" class="mono-label py-2 pr-4 text-left">Name<\/th>/,
		'aliases align name, date and source under column headings'
	);
	assert.match(
		s,
		/dataSourceLabel\(alias\.source\)/,
		'alias source is readable, not an enum number'
	);
	assert.doesNotMatch(
		s,
		/text-warning-text[^>]*>\s*\{nameHistoryNote/,
		'historical scope is quiet explanatory text, not a warning'
	);

	const presenceAt = s.search(/>\s*Presence\s*<\/h2>/);
	const timelineAt = s.search(/>\s*Timeline\s*<\/h2>/);
	const identityAt = s.search(/>\s*Identity\s*<\/h2>/);
	const aliasesAt = s.search(/>\s*Observed aliases\s*<\/h2>/);
	assert.ok(
		presenceAt >= 0 && presenceAt < timelineAt && timelineAt < identityAt && identityAt < aliasesAt,
		'presence precedes timeline, identity and alias history in the reading order'
	);
});

test('player detail presence tags share the prose observation', () => {
	const s = readFileSync(
		new URL('../../../routes/players/[key]/+page.svelte', import.meta.url),
		'utf8'
	);
	assert.match(
		s,
		/import PresenceTag from '\$lib\/features\/players\/PresenceTag\.svelte'/,
		'the page uses the shared presence tag component'
	);
	const tags =
		s.match(/<PresenceTag presence=\{detail\.presence\} lastSeen=\{detail\.lastSeen\}/g) ?? [];
	assert.ok(tags.length >= 2, 'the header and overview tags receive the last-seen context');
	assert.doesNotMatch(
		s,
		/\{presenceLabel\(detail\.presence\)\}/,
		'no tag falls back to the protocol label without observation context'
	);
});

test('Presence tab integrates evidence with the session hierarchy', () => {
	const s = readFileSync(
		new URL('../../../routes/players/[key]/+page.svelte', import.meta.url),
		'utf8'
	);
	assert.match(s, /id="player-presence-heading"/, 'presence has a readable section heading');
	assert.match(s, /Supporting evidence/, 'the evidence block is part of the same section');
	assert.match(s, /Observed sessions/, 'sessions sit under the same presence hierarchy');
	assert.match(
		s,
		/<PlayerProvenance observation=\{detail\.presenceObservation\} \/>/,
		'provenance is rendered in its full fact layout, not a run-on'
	);
	assert.match(s, /session\.estimate \? 'Estimated' : 'Not estimated'/, 'estimates stay explicit');
	assert.doesNotMatch(
		s,
		/<CarbonStructuredList>\s*\{#snippet header\(\)\}\s*<p class="mono-label-strong">Presence provenance/,
		'provenance is not a separate nested card below the sessions table'
	);
});
