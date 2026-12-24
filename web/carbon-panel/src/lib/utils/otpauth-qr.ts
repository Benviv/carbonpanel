// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

import qrcode from 'qrcode-generator';

/**
 * Error correction level M recovers about 15% of a damaged code, the usual
 * choice for codes shown on a screen.
 */
const ERROR_CORRECTION = 'M';
/** The quiet zone the QR specification asks for, in modules. */
const QUIET_ZONE_MODULES = 4;

/**
 * Renders an otpauth:// enrollment link as a QR code image, entirely in the
 * browser, so the secret it carries never leaves the page. The server
 * percent-encodes the link, so it is plain ASCII and byte mode encodes it
 * exactly. The image is black on white with its own quiet zone, so it scans
 * in either theme. Returns an empty string when there is no link.
 */
export function otpauthQrDataUrl(uri: string): string {
	if (!uri) return '';
	const qr = qrcode(0, ERROR_CORRECTION);
	qr.addData(uri, 'Byte');
	qr.make();
	const svg = qr.createSvgTag({ cellSize: 1, margin: QUIET_ZONE_MODULES, scalable: true });
	return `data:image/svg+xml;charset=utf-8,${encodeURIComponent(svg)}`;
}
