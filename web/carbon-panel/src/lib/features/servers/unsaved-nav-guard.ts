// SPDX-License-Identifier: MPL-2.0

/**
 * Pure decision helpers for OSS-448 Slice 8's unsaved-edit navigation guard on
 * the server detail page. Keeping them separate makes the same-route tab-switch
 * exemption, reload (`willUnload`), and prompt text directly unit-testable.
 */

export function unsavedLeaveMessage(labels: readonly string[]): string {
	if (labels.length === 1) {
		return `You have unsaved changes in ${labels[0]}. Leave this page and discard them?`;
	}
	return `You have unsaved changes in: ${labels.join(', ')}. Leave this page and discard them?`;
}

export function shouldGuardNavigation(
	labels: readonly string[],
	fromPathname: string,
	toPathname: string | null | undefined,
	navigationType: string,
	willUnload = false
): boolean {
	if (labels.length === 0) return false;
	// Reloads (`willUnload`) and browser unloads (`leave`) always discard
	// mounted drafts, even when the destination pathname matches the current one.
	if (navigationType === 'leave' || willUnload) return true;
	// Tab switches and query/hash updates stay on the same server detail page,
	// where editable sections remain mounted with their drafts intact (OSS-464).
	if (toPathname === fromPathname) return false;
	return true;
}
