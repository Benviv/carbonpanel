// SPDX-License-Identifier: MPL-2.0
// Compile-time selector for stream download URLs. The ordinary Panel build
// returns the same-origin download route unchanged; the public-demo build
// aliases this module to a local Blob URL so the real `/api` prefix is never
// requested by an anchor.
export function resolveStreamDownloadUrl(url: string): string {
	return url;
}
