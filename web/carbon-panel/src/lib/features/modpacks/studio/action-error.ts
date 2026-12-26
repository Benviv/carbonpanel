// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

/**
 * Display copy for a failed Studio action. The feature helpers already reduce a
 * REST refusal to the server's sentence; this keeps that sentence, strips any
 * transport code prefix, and applies a caller-supplied fallback when a failure
 * carries no message. The route and the content panel use this same seam so a
 * demo refusal is not replaced with generic copy.
 */
import { inlineRpcMessage } from '$lib/api/rpc-error';

export function actionErrorMessage(error: unknown, fallback: string): string {
	return inlineRpcMessage(error, fallback);
}
