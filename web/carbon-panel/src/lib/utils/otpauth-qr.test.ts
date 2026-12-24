// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

import test from 'node:test';
import assert from 'node:assert/strict';

import { otpauthQrDataUrl } from './otpauth-qr';

const URI =
	'otpauth://totp/Carbon%20Panel:alice?algorithm=SHA1&digits=6&issuer=Carbon+Panel&period=30&secret=JBSWY3DPEHPK3PXPJBSWY3DPEHPK3PXP';

function svgOf(dataUrl: string): string {
	const prefix = 'data:image/svg+xml;charset=utf-8,';
	assert.ok(dataUrl.startsWith(prefix), 'an inline SVG image');
	return decodeURIComponent(dataUrl.slice(prefix.length));
}

test('no link gives no image', () => {
	assert.equal(otpauthQrDataUrl(''), '');
});

test('the code is black on white with a four-module quiet zone', () => {
	const svg = svgOf(otpauthQrDataUrl(URI));
	assert.match(svg, /^<svg /);
	assert.match(svg, /<rect width="100%" height="100%" fill="white"/, 'white background');
	assert.match(svg, /<path d="M4,4l1,0/, 'the first dark module sits after the quiet zone');
	const viewBox = svg.match(/viewBox="0 0 (\d+) (\d+)"/);
	assert.ok(viewBox, 'scalable');
	const size = Number(viewBox[1]);
	// Versions 1-40 have 21-177 modules, four more each step, plus 4 a side.
	assert.equal((size - 8 - 21) % 4, 0, `${size} is a QR size with its quiet zone`);
});

test('a different secret gives a different code', () => {
	assert.notEqual(
		otpauthQrDataUrl(URI),
		otpauthQrDataUrl(URI.replace('JBSWY3DPEHPK3PXP', 'KRSXG5CTMVRXEZLU'))
	);
});

test('a long percent-encoded account name still fits', () => {
	const long = URI.replace('alice', encodeURIComponent('ünïcødé-'.repeat(12)));
	assert.ok(svgOf(otpauthQrDataUrl(long)).length > 0);
});
