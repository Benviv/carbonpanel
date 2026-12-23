// SPDX-License-Identifier: MPL-2.0
import { createHash } from 'node:crypto';

/** A short, deterministic cache key derived from an asset's built bytes. */
export function assetCacheKey(bytes) {
	return createHash('sha256').update(bytes).digest('hex').slice(0, 12);
}

/**
 * Point one exact local asset reference at its built bytes. Fail closed when the
 * page reference is missing, duplicated, or still carries a manual query —
 * including when a clean reference for the same asset also exists.
 */
export function withAssetCacheKey(html, assetPath, bytes) {
	const cleanReference = `"${assetPath}"`;
	let manualReferences = 0;
	for (
		let at = html.indexOf(assetPath);
		at !== -1;
		at = html.indexOf(assetPath, at + assetPath.length)
	) {
		// Any query after the exact path is a hand-maintained version, whether it
		// is `?v=`, `?version=`, or an unversioned query.
		if (html[at + assetPath.length] === '?') manualReferences += 1;
	}
	if (manualReferences !== 0) {
		throw new Error(
			`Expected no manual-version ${cleanReference} references, found ${manualReferences}`
		);
	}
	const cleanReferences = html.split(cleanReference).length - 1;
	if (cleanReferences !== 1) {
		throw new Error(`Expected one ${cleanReference} reference, found ${cleanReferences}`);
	}
	return html.replace(cleanReference, `"${assetPath}?v=${assetCacheKey(bytes)}"`);
}
