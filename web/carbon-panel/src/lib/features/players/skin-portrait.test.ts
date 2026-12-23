// SPDX-License-Identifier: MPL-2.0
import test from 'node:test';
import assert from 'node:assert/strict';
import {
	buildSkinLayout,
	detectSlimFromTexture,
	isSupportedSkinTexture,
	legacyHatUsesAlpha,
	renderSkinPortrait,
	skinFaceRects,
	type SkinFaces,
	type SkinRect
} from './skin-portrait';

function rect(r: SkinRect): string {
	return `${r.x},${r.y},${r.w},${r.h}`;
}

function assertRectWithin(name: string, r: SkinRect, width: number, height: number): void {
	assert.ok(r.w > 0 && r.h > 0, `${name} is not empty`);
	assert.ok(r.x >= 0 && r.y >= 0, `${name} starts inside the atlas`);
	assert.ok(r.x + r.w <= width, `${name} does not exceed the atlas width`);
	assert.ok(r.y + r.h <= height, `${name} does not exceed the atlas height`);
}

function forEachFace(
	faces: SkinFaces | undefined,
	visit: (name: string, face: SkinRect) => void
): void {
	if (!faces) return;
	for (const face of ['right', 'front', 'left', 'back', 'top', 'bottom'] as const) {
		visit(face, faces[face]);
	}
}

function emptyTexture(width = 64, height = 64): Uint8ClampedArray {
	return new Uint8ClampedArray(width * height * 4);
}

test('classic skin mapping uses the standard head, body and limb cross', () => {
	const layout = buildSkinLayout({ width: 64, height: 64, slim: false });
	assert.equal(layout.model, 'classic');
	assert.equal(layout.legacy, false);

	const head = skinFaceRects(0, 0, 8, 8, 8);
	assert.equal(rect(head.top), '8,0,8,8');
	assert.equal(rect(head.bottom), '16,0,8,8');
	assert.equal(rect(head.right), '0,8,8,8');
	assert.equal(rect(head.front), '8,8,8,8');
	assert.equal(rect(head.left), '16,8,8,8');
	assert.equal(rect(head.back), '24,8,8,8');

	assert.equal(rect(layout.parts.body.base.front), '20,20,8,12');
	assert.equal(rect(layout.parts.body.base.top), '20,16,8,4');
	assert.equal(rect(layout.parts.rightArm.base.front), '44,20,4,12');
	assert.equal(rect(layout.parts.rightArm.base.left), '48,20,4,12');
	assert.equal(rect(layout.parts.leftArm.base.front), '36,52,4,12');
	assert.equal(rect(layout.parts.rightLeg.base.front), '4,20,4,12');
	assert.equal(rect(layout.parts.leftLeg.base.front), '20,52,4,12');
});

test('slim arms are three texels wide and leave x54-55 unused', () => {
	const layout = buildSkinLayout({ width: 64, height: 64, slim: true });
	assert.equal(layout.model, 'slim');
	assert.equal(rect(layout.parts.rightArm.base.front), '44,20,3,12');
	assert.equal(rect(layout.parts.rightArm.base.right), '40,20,4,12');
	assert.equal(rect(layout.parts.rightArm.base.left), '47,20,4,12');
	assert.equal(rect(layout.parts.rightArm.base.back), '51,20,3,12');
	assert.equal(rect(layout.parts.rightArm.base.top), '44,16,3,4');
	assert.equal(rect(layout.parts.leftArm.base.front), '36,52,3,12');
	assert.equal(rect(layout.parts.leftArm.base.left), '39,52,4,12');
	assert.equal(rect(layout.parts.leftArm.base.back), '43,52,3,12');
	assert.equal(rect(layout.parts.leftArm.outer!.front), '52,52,3,12');
});

test('modern outer layers keep their own offset cells', () => {
	const layout = buildSkinLayout({ width: 64, height: 64, slim: false });
	assert.equal(rect(layout.parts.head.outer!.front), '40,8,8,8');
	assert.equal(rect(layout.parts.body.outer!.front), '20,36,8,12');
	assert.equal(rect(layout.parts.rightArm.outer!.front), '44,36,4,12');
	assert.equal(rect(layout.parts.leftArm.outer!.front), '52,52,4,12');
	assert.equal(rect(layout.parts.rightLeg.outer!.front), '4,36,4,12');
	assert.equal(rect(layout.parts.leftLeg.outer!.front), '4,52,4,12');
});

test('legacy 64x32 layout mirrors the right limbs and omits body overlays', () => {
	const layout = buildSkinLayout({ width: 64, height: 32, slim: false });
	assert.equal(layout.legacy, true);
	assert.equal(layout.model, 'classic');
	assert.equal(layout.parts.leftArm.mirrored, true);
	assert.equal(layout.parts.leftLeg.mirrored, true);
	assert.equal(rect(layout.parts.leftArm.base.front), rect(layout.parts.rightArm.base.front));
	assert.equal(rect(layout.parts.leftLeg.base.front), rect(layout.parts.rightLeg.base.front));
	assert.equal(layout.parts.leftArm.outer, undefined);
	assert.equal(layout.parts.leftLeg.outer, undefined);
	assert.equal(layout.parts.body.outer, undefined);
	assert.equal(layout.parts.rightArm.outer, undefined);
	assert.equal(rect(layout.parts.head.outer!.front), '40,8,8,8');
});

test('bare slim textures are detected from the unused arm columns', () => {
	const slim = emptyTexture();
	assert.equal(detectSlimFromTexture(slim, 64, 64), true);

	const classic = emptyTexture();
	for (let y = 20; y < 32; y += 1) {
		for (let x = 54; x < 56; x += 1) {
			const offset = (y * 64 + x) * 4 + 3;
			classic[offset] = 255;
		}
	}
	assert.equal(detectSlimFromTexture(classic, 64, 64), false);

	const almostClassic = emptyTexture();
	for (let i = 0; i < 5; i += 1) {
		const offset = ((20 + i) * 64 + 54) * 4 + 3;
		almostClassic[offset] = 255;
	}
	assert.equal(detectSlimFromTexture(almostClassic, 64, 64), true);
});

test('legacy hat is only drawn when its overlay has transparency', () => {
	const opaque = emptyTexture(64, 32);
	for (let y = 0; y < 16; y += 1) {
		for (let x = 32; x < 64; x += 1) {
			opaque[(y * 64 + x) * 4 + 3] = 255;
		}
	}
	assert.equal(legacyHatUsesAlpha(opaque, 64, 32), false);

	const transparent = emptyTexture(64, 32);
	transparent[(0 * 64 + 32) * 4 + 3] = 64;
	assert.equal(legacyHatUsesAlpha(transparent, 64, 32), true);
});

test('only supported skin atlas dimensions are accepted', () => {
	for (const [width, height] of [
		[64, 64],
		[64, 32],
		[128, 128],
		[128, 64],
		[256, 256],
		[256, 128],
		[512, 512]
	]) {
		assert.equal(isSupportedSkinTexture(width, height), true, `${width}x${height} is a skin atlas`);
	}
	for (const [width, height] of [
		[96, 96],
		[96, 48],
		[64, 96],
		[32, 32],
		[128, 32],
		[64, 64.5]
	]) {
		assert.equal(
			isSupportedSkinTexture(width, height),
			false,
			`${width}x${height} is not a supported skin atlas`
		);
	}

	const canvas = {
		width: 0,
		height: 0,
		getContext: () => null
	} as unknown as HTMLCanvasElement;
	assert.throws(
		() =>
			renderSkinPortrait(canvas, { width: 96, height: 96 } as unknown as CanvasImageSource, {
				width: 96,
				height: 96
			}),
		/Unsupported skin texture: 96x96/
	);
	assert.equal(canvas.width, 0, 'a rejected texture is never sized or drawn');
});

test('renderer draws the mapped head, body, limb and outer regions', () => {
	const drawn: string[] = [];
	const transforms: number[][] = [];
	const context = {
		imageSmoothingEnabled: false,
		globalCompositeOperation: 'source-over',
		fillStyle: '',
		save() {},
		restore() {},
		clearRect() {},
		beginPath() {},
		moveTo() {},
		lineTo() {},
		closePath() {},
		fill() {},
		setTransform(a: number, b: number, c: number, d: number, e: number, f: number) {
			transforms.push([a, b, c, d, e, f]);
		},
		drawImage(
			_source: unknown,
			sx: number,
			sy: number,
			sw: number,
			sh: number,
			_dx: number,
			_dy: number,
			_dw: number,
			_dh: number
		) {
			drawn.push(`${sx},${sy},${sw},${sh}`);
		}
	};
	const canvas = {
		width: 0,
		height: 0,
		getContext: () => context
	} as unknown as HTMLCanvasElement;

	const layout = renderSkinPortrait(
		canvas,
		{ width: 64, height: 64 } as unknown as CanvasImageSource,
		{ width: 64, height: 64, slim: false }
	);

	assert.equal(layout.model, 'classic');
	assert.ok(drawn.includes('8,8,8,8'), 'head front is drawn');
	assert.ok(drawn.includes('20,20,8,12'), 'body front is drawn');
	assert.ok(drawn.includes('44,20,4,12'), 'right arm front is drawn');
	assert.ok(drawn.includes('36,52,4,12'), 'left arm front is drawn');
	assert.ok(drawn.includes('4,20,4,12'), 'right leg front is drawn');
	assert.ok(drawn.includes('20,52,4,12'), 'left leg front is drawn');
	assert.ok(drawn.includes('40,8,8,8'), 'hat overlay is drawn');
	assert.ok(drawn.includes('20,36,8,12'), 'jacket overlay is drawn');
	assert.ok(drawn.includes('44,36,4,12'), 'right sleeve is drawn');
	assert.ok(drawn.includes('52,52,4,12'), 'left sleeve is drawn');
	assert.ok(drawn.includes('4,36,4,12'), 'right trouser overlay is drawn');
	assert.ok(drawn.includes('4,52,4,12'), 'left trouser overlay is drawn');
	assert.ok(
		transforms.every(([a]) => a >= 0),
		'a modern skin has no mirrored limb faces'
	);
});

test('legacy renderer mirrors the left limbs and draws no body overlays', () => {
	const drawn: string[] = [];
	const transforms: number[][] = [];
	const context = {
		imageSmoothingEnabled: false,
		globalCompositeOperation: 'source-over',
		fillStyle: '',
		save() {},
		restore() {},
		clearRect() {},
		beginPath() {},
		moveTo() {},
		lineTo() {},
		closePath() {},
		fill() {},
		setTransform(a: number, b: number, c: number, d: number, e: number, f: number) {
			transforms.push([a, b, c, d, e, f]);
		},
		drawImage(_source: unknown, sx: number, sy: number, sw: number, sh: number) {
			drawn.push(`${sx},${sy},${sw},${sh}`);
		}
	};
	const canvas = {
		width: 0,
		height: 0,
		getContext: () => context
	} as unknown as HTMLCanvasElement;

	renderSkinPortrait(canvas, { width: 64, height: 32 } as unknown as CanvasImageSource, {
		width: 64,
		height: 32,
		slim: false
	});

	assert.ok(drawn.includes('44,20,4,12'), 'the right arm supplies the mirrored left arm');
	assert.ok(drawn.includes('4,20,4,12'), 'the right leg supplies the mirrored left leg');
	assert.ok(
		drawn.includes('40,20,4,12'),
		'the mirrored left arm shows the right arm outer side, not the inner side'
	);
	assert.ok(
		drawn.includes('0,20,4,12'),
		'the mirrored left leg shows the right leg outer side, not the inner side'
	);
	assert.ok(!drawn.includes('20,36,8,12'), 'legacy skins have no jacket overlay');
	assert.ok(!drawn.includes('44,36,4,12'), 'legacy skins have no sleeve overlay');
	assert.ok(
		transforms.some(([a]) => a < 0),
		'the legacy left limbs are mirrored'
	);
});

test('slim renderer uses three-texel arm faces', () => {
	const drawn: string[] = [];
	const context = {
		imageSmoothingEnabled: false,
		globalCompositeOperation: 'source-over',
		fillStyle: '',
		save() {},
		restore() {},
		clearRect() {},
		beginPath() {},
		moveTo() {},
		lineTo() {},
		closePath() {},
		fill() {},
		setTransform() {},
		drawImage(_source: unknown, sx: number, sy: number, sw: number, sh: number) {
			drawn.push(`${sx},${sy},${sw},${sh}`);
		}
	};
	const canvas = {
		width: 0,
		height: 0,
		getContext: () => context
	} as unknown as HTMLCanvasElement;

	renderSkinPortrait(canvas, { width: 64, height: 64 } as unknown as CanvasImageSource, {
		width: 64,
		height: 64,
		slim: true
	});

	assert.ok(drawn.includes('44,20,3,12'), 'slim right arm front is drawn');
	assert.ok(drawn.includes('36,52,3,12'), 'slim left arm front is drawn');
	assert.ok(!drawn.includes('44,20,4,12'), 'classic right arm front is not drawn');
	assert.ok(!drawn.includes('54,20,2,12'), 'unused slim arm columns are never sampled');
});

test('HD legacy 128x64 mirrors both left limbs and samples only inside the atlas', () => {
	const width = 128;
	const height = 64;
	const layout = buildSkinLayout({ width, height, slim: false });
	assert.equal(layout.legacy, true);
	assert.equal(layout.model, 'classic');
	assert.equal(layout.parts.leftArm.mirrored, true);
	assert.equal(layout.parts.leftLeg.mirrored, true);
	assert.equal(rect(layout.parts.rightArm.base.front), '88,40,8,24');
	assert.equal(rect(layout.parts.leftArm.base.front), rect(layout.parts.rightArm.base.front));
	assert.equal(rect(layout.parts.leftLeg.base.front), rect(layout.parts.rightLeg.base.front));
	assert.equal(layout.parts.leftArm.outer, undefined);
	assert.equal(layout.parts.leftLeg.outer, undefined);
	assert.equal(layout.parts.body.outer, undefined);
	assert.equal(layout.parts.rightArm.outer, undefined);
	assert.equal(rect(layout.parts.head.outer!.front), '80,16,16,16');

	for (const part of Object.values(layout.parts)) {
		forEachFace(part.base, (face, r) =>
			assertRectWithin(`${part.id} base ${face}`, r, width, height)
		);
		forEachFace(part.outer, (face, r) =>
			assertRectWithin(`${part.id} outer ${face}`, r, width, height)
		);
	}

	const drawn: string[] = [];
	const transforms: number[][] = [];
	const context = {
		imageSmoothingEnabled: false,
		globalCompositeOperation: 'source-over',
		fillStyle: '',
		save() {},
		restore() {},
		clearRect() {},
		beginPath() {},
		moveTo() {},
		lineTo() {},
		closePath() {},
		fill() {},
		setTransform(a: number, b: number, c: number, d: number, e: number, f: number) {
			transforms.push([a, b, c, d, e, f]);
		},
		drawImage(_source: unknown, sx: number, sy: number, sw: number, sh: number) {
			drawn.push(`${sx},${sy},${sw},${sh}`);
		}
	};
	const canvas = {
		width: 0,
		height: 0,
		getContext: () => context
	} as unknown as HTMLCanvasElement;

	renderSkinPortrait(canvas, { width, height } as unknown as CanvasImageSource, {
		width,
		height,
		slim: false
	});

	assert.ok(drawn.includes('88,40,8,24'), 'the right arm supplies the scaled mirrored left arm');
	assert.ok(drawn.includes('8,40,8,24'), 'the right leg supplies the scaled mirrored left leg');
	for (const entry of drawn) {
		const [x, y, w, h] = entry.split(',').map(Number);
		assertRectWithin(entry, { x, y, w, h }, width, height);
	}
	assert.ok(
		transforms.some(([a]) => a < 0),
		'the HD legacy left limbs are still mirrored'
	);
});

test('HD legacy hat sampling scales with the atlas unit', () => {
	const width = 128;
	const height = 64;
	const opaque = emptyTexture(width, height);
	for (let y = 0; y < 32; y += 1) {
		for (let x = 64; x < 128; x += 1) {
			opaque[(y * width + x) * 4 + 3] = 255;
		}
	}
	assert.equal(
		legacyHatUsesAlpha(opaque, width, height),
		false,
		'the scaled hat region is fully opaque'
	);

	opaque[(31 * width + 127) * 4 + 3] = 64;
	assert.equal(
		legacyHatUsesAlpha(opaque, width, height),
		true,
		'the scaled hat region is inspected instead of the 64x32 cells'
	);
});

test('HD 128x128 slim detection and arm geometry scale with the atlas unit', () => {
	const width = 128;
	const height = 128;
	const slim = emptyTexture(width, height);
	assert.equal(detectSlimFromTexture(slim, width, height), true);

	const classic = emptyTexture(width, height);
	for (let y = 40; y < 64; y += 1) {
		for (let x = 108; x < 112; x += 1) {
			classic[(y * width + x) * 4 + 3] = 255;
		}
	}
	assert.equal(
		detectSlimFromTexture(classic, width, height),
		false,
		'the scaled unused arm columns mark a classic HD skin'
	);

	const layout = buildSkinLayout({ width, height, slim: true });
	assert.equal(layout.legacy, false);
	assert.equal(layout.model, 'slim');
	assert.equal(rect(layout.parts.rightArm.base.front), '88,40,6,24');
	assert.equal(rect(layout.parts.leftArm.base.front), '72,104,6,24');
	assert.equal(rect(layout.parts.rightArm.outer!.front), '88,72,6,24');

	for (const part of Object.values(layout.parts)) {
		forEachFace(part.base, (face, r) =>
			assertRectWithin(`${part.id} base ${face}`, r, width, height)
		);
		forEachFace(part.outer, (face, r) =>
			assertRectWithin(`${part.id} outer ${face}`, r, width, height)
		);
	}

	const drawn: string[] = [];
	const context = {
		imageSmoothingEnabled: false,
		globalCompositeOperation: 'source-over',
		fillStyle: '',
		save() {},
		restore() {},
		clearRect() {},
		beginPath() {},
		moveTo() {},
		lineTo() {},
		closePath() {},
		fill() {},
		setTransform() {},
		drawImage(_source: unknown, sx: number, sy: number, sw: number, sh: number) {
			drawn.push(`${sx},${sy},${sw},${sh}`);
		}
	};
	const canvas = {
		width: 0,
		height: 0,
		getContext: () => context
	} as unknown as HTMLCanvasElement;

	renderSkinPortrait(canvas, { width, height } as unknown as CanvasImageSource, {
		width,
		height,
		slim: true
	});

	assert.ok(drawn.includes('88,40,6,24'), 'the scaled slim right arm front is drawn');
	assert.ok(drawn.includes('72,104,6,24'), 'the scaled slim left arm front is drawn');
	assert.ok(!drawn.includes('88,40,8,24'), 'the classic arm width is not used for an HD slim skin');
	for (const entry of drawn) {
		const [x, y, w, h] = entry.split(',').map(Number);
		assertRectWithin(entry, { x, y, w, h }, width, height);
	}
});
