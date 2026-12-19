// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

/**
 * Static three-quarter Minecraft skin portrait.
 *
 * The renderer only maps the same-origin skin bytes the avatar already
 * fetches. It intentionally keeps one fixed front-left-above projection: no
 * animation, no external renderer and no network access. The mapping helpers
 * are exported so the classic/slim/legacy texture layout can be regression
 * tested without a canvas.
 */

export type SkinModel = 'classic' | 'slim';

export interface SkinRect {
	x: number;
	y: number;
	w: number;
	h: number;
}

export interface SkinFaces {
	/** Face at the character's right (-x). */
	right: SkinRect;
	front: SkinRect;
	/** Face at the character's left (+x). The three-quarter view shows this. */
	left: SkinRect;
	back: SkinRect;
	top: SkinRect;
	bottom: SkinRect;
}

export type SkinPartId = 'head' | 'body' | 'rightArm' | 'leftArm' | 'rightLeg' | 'leftLeg';

export interface SkinPartLayout {
	id: SkinPartId;
	base: SkinFaces;
	outer?: SkinFaces;
	mirrored: boolean;
}

export interface SkinLayout {
	width: number;
	height: number;
	model: SkinModel;
	legacy: boolean;
	parts: Record<SkinPartId, SkinPartLayout>;
}

/**
 * True only for the atlas shapes the renderer can map. Modern skins are
 * 64x64, legacy skins are 64x32, and HD skins are integral multiples of
 * either. A generated 96x96 face/silhouette is not an atlas and must never be
 * sampled as one.
 */
export function isSupportedSkinTexture(width: number, height: number): boolean {
	if (!Number.isInteger(width) || !Number.isInteger(height)) return false;
	if (width < 64 || height < 32) return false;
	if (width % 64 !== 0) return false;
	const scale = width / 64;
	return height === 64 * scale || height === 32 * scale;
}

interface PartSpec {
	u: number;
	v: number;
	w: number;
	h: number;
	d: number;
	outer?: { u: number; v: number; w: number; h: number; d: number };
}

const PARTS: Record<SkinPartId, PartSpec> = {
	head: {
		u: 0,
		v: 0,
		w: 8,
		h: 8,
		d: 8,
		outer: { u: 32, v: 0, w: 8, h: 8, d: 8 }
	},
	body: {
		u: 16,
		v: 16,
		w: 8,
		h: 12,
		d: 4,
		outer: { u: 16, v: 32, w: 8, h: 12, d: 4 }
	},
	rightArm: {
		u: 40,
		v: 16,
		w: 4,
		h: 12,
		d: 4,
		outer: { u: 40, v: 32, w: 4, h: 12, d: 4 }
	},
	leftArm: {
		u: 32,
		v: 48,
		w: 4,
		h: 12,
		d: 4,
		outer: { u: 48, v: 48, w: 4, h: 12, d: 4 }
	},
	rightLeg: {
		u: 0,
		v: 16,
		w: 4,
		h: 12,
		d: 4,
		outer: { u: 0, v: 32, w: 4, h: 12, d: 4 }
	},
	leftLeg: {
		u: 16,
		v: 48,
		w: 4,
		h: 12,
		d: 4,
		outer: { u: 0, v: 48, w: 4, h: 12, d: 4 }
	}
};

/**
 * Unpack one box into the standard skin cross. The side and back faces sit to
 * the right of the front face; the top and bottom faces sit above it.
 */
export function skinFaceRects(u: number, v: number, w: number, h: number, d: number): SkinFaces {
	return {
		right: { x: u, y: v + d, w: d, h },
		front: { x: u + d, y: v + d, w, h },
		left: { x: u + w + d, y: v + d, w: d, h },
		back: { x: u + w + d * 2, y: v + d, w, h },
		top: { x: u + d, y: v, w, h: d },
		bottom: { x: u + w + d, y: v, w, h: d }
	};
}

function scaleRect(rect: SkinRect, unit: number): SkinRect {
	return { x: rect.x * unit, y: rect.y * unit, w: rect.w * unit, h: rect.h * unit };
}

function scaleFaces(faces: SkinFaces, unit: number): SkinFaces {
	return {
		right: scaleRect(faces.right, unit),
		front: scaleRect(faces.front, unit),
		left: scaleRect(faces.left, unit),
		back: scaleRect(faces.back, unit),
		top: scaleRect(faces.top, unit),
		bottom: scaleRect(faces.bottom, unit)
	};
}

function buildPart(
	id: SkinPartId,
	spec: PartSpec,
	unit: number,
	options: { mirrored?: boolean; outer?: boolean } = {}
): SkinPartLayout {
	const base = scaleFaces(skinFaceRects(spec.u, spec.v, spec.w, spec.h, spec.d), unit);
	const outerSpec = options.outer === false ? undefined : spec.outer;
	return {
		id,
		base,
		outer: outerSpec
			? scaleFaces(
					skinFaceRects(outerSpec.u, outerSpec.v, outerSpec.w, outerSpec.h, outerSpec.d),
					unit
				)
			: undefined,
		mirrored: options.mirrored ?? false
	};
}

/**
 * Build the texture layout for the supported atlases.
 *
 * Modern 64x64 skins have independent left limbs and four outer layers.
 * Legacy 64x32 skins mirror the right limbs for the left side and only carry
 * the head's hat overlay.
 */
export function buildSkinLayout(input: {
	width: number;
	height: number;
	slim: boolean;
}): SkinLayout {
	// Atlas shape, not the absolute pixel height, decides legacy layout: a
	// 128x64 HD atlas is still the 64x32 legacy cross at unit 2, while only a
	// square atlas carries the modern left-limb cells and outer layers.
	const legacy = input.height < input.width;
	const model: SkinModel = legacy || !input.slim ? 'classic' : 'slim';
	const unit = input.width / 64;
	const armWidth = model === 'slim' ? 3 : 4;

	const parts: SkinLayout['parts'] = {
		head: buildPart('head', PARTS.head, unit),
		body: buildPart('body', PARTS.body, unit, { outer: !legacy }),
		rightArm: buildPart(
			'rightArm',
			{
				...PARTS.rightArm,
				w: armWidth,
				outer: PARTS.rightArm.outer && { ...PARTS.rightArm.outer, w: armWidth }
			},
			unit,
			{
				outer: !legacy
			}
		),
		leftArm: legacy
			? buildPart('leftArm', { ...PARTS.rightArm, w: armWidth }, unit, {
					mirrored: true,
					outer: false
				})
			: buildPart(
					'leftArm',
					{
						...PARTS.leftArm,
						w: armWidth,
						outer: PARTS.leftArm.outer && { ...PARTS.leftArm.outer, w: armWidth }
					},
					unit
				),
		rightLeg: buildPart('rightLeg', PARTS.rightLeg, unit, { outer: !legacy }),
		leftLeg: legacy
			? buildPart('leftLeg', PARTS.rightLeg, unit, { mirrored: true, outer: false })
			: buildPart('leftLeg', PARTS.leftLeg, unit)
	};

	return { width: input.width, height: input.height, model, legacy, parts };
}

// A slim arm leaves the last two columns of its 2x12 arm strip empty. The
// threshold mirrors the community-standard inference used for bare PNGs.
const SLIM_ALPHA_X = 54;
const SLIM_ALPHA_Y = 20;
const SLIM_ALPHA_W = 2;
const SLIM_ALPHA_H = 12;
const SLIM_ALPHA_THRESHOLD = 6;

export function detectSlimFromTexture(
	data: ArrayLike<number>,
	width: number,
	height: number
): boolean {
	if (width < 64 || height < 64 || width % 64 !== 0) return false;
	// HD atlases keep the same 64x64 logical layout scaled by an integer unit.
	const unit = width / 64;
	let opaque = 0;
	for (let y = SLIM_ALPHA_Y * unit; y < (SLIM_ALPHA_Y + SLIM_ALPHA_H) * unit; y += 1) {
		for (let x = SLIM_ALPHA_X * unit; x < (SLIM_ALPHA_X + SLIM_ALPHA_W) * unit; x += 1) {
			if (data[(y * width + x) * 4 + 3] > 0) opaque += 1;
		}
	}
	return opaque < SLIM_ALPHA_THRESHOLD * unit * unit;
}

/** Old skins only used the hat overlay when that region contained alpha. */
export function legacyHatUsesAlpha(
	data: ArrayLike<number>,
	width: number,
	height: number
): boolean {
	if (width < 64 || height < 32 || width % 64 !== 0) return false;
	const unit = width / 64;
	for (let y = 0; y < 16 * unit; y += 1) {
		for (let x = 32 * unit; x < 64 * unit; x += 1) {
			if (data[(y * width + x) * 4 + 3] < 0x80) return true;
		}
	}
	return false;
}

const PROJECT_X = 0.42;
const PROJECT_Y = 0.3;
const PIXEL_SCALE = 8;
const MARGIN = 1.2;

// The extents include the largest outer layer and the deepest head face.
const MODEL_X_MIN = -8.25;
const MODEL_X_MAX = 8.25 + 4.5 * PROJECT_X;
const MODEL_Y_MIN = -8.5 - 9 * PROJECT_Y;
const MODEL_Y_MAX = 24;
const OFFSET_X = MARGIN - MODEL_X_MIN;
const OFFSET_Y = MARGIN - MODEL_Y_MIN;

export const PORTRAIT_WIDTH = Math.ceil((MODEL_X_MAX - MODEL_X_MIN + MARGIN * 2) * PIXEL_SCALE);
export const PORTRAIT_HEIGHT = Math.ceil((MODEL_Y_MAX - MODEL_Y_MIN + MARGIN * 2) * PIXEL_SCALE);

interface Point {
	x: number;
	y: number;
}

interface Geometry {
	x: number;
	y: number;
	w: number;
	h: number;
	d: number;
	inflate: number;
	side: boolean;
	top: boolean;
}

const PART_GEOMETRY: Record<SkinPartId, Geometry> = {
	head: { x: -4, y: -8, w: 8, h: 8, d: 8, inflate: 0.5, side: true, top: true },
	body: { x: -4, y: 0, w: 8, h: 12, d: 4, inflate: 0.25, side: true, top: false },
	rightArm: { x: -8, y: 0, w: 4, h: 12, d: 4, inflate: 0.25, side: false, top: true },
	leftArm: { x: 4, y: 0, w: 4, h: 12, d: 4, inflate: 0.25, side: true, top: true },
	rightLeg: { x: -4, y: 12, w: 4, h: 12, d: 4, inflate: 0.25, side: false, top: false },
	leftLeg: { x: 0, y: 12, w: 4, h: 12, d: 4, inflate: 0.25, side: true, top: false }
};

// Draw back-to-front for the fixed front-left-above view: the left leg's side
// belongs behind the torso, and the left arm/head sit in front of it.
const DRAW_ORDER: SkinPartId[] = ['rightLeg', 'rightArm', 'leftLeg', 'body', 'leftArm', 'head'];

function project(x: number, y: number, z: number): Point {
	return {
		x: (OFFSET_X + x + z * PROJECT_X) * PIXEL_SCALE,
		y: (OFFSET_Y + y - z * PROJECT_Y) * PIXEL_SCALE
	};
}

function faceQuad(geometry: Geometry, face: 'front' | 'side' | 'top'): Point[] {
	const { x, y, w, h, d } = geometry;
	if (face === 'front') {
		return [project(x, y, 0), project(x + w, y, 0), project(x, y + h, 0), project(x + w, y + h, 0)];
	}
	if (face === 'side') {
		return [
			project(x + w, y, 0),
			project(x + w, y, d),
			project(x + w, y + h, 0),
			project(x + w, y + h, d)
		];
	}
	// Source top-left is the back edge. The face's bottom edge meets the front.
	return [project(x, y, d), project(x + w, y, d), project(x, y, 0), project(x + w, y, 0)];
}

function drawFace(
	context: CanvasRenderingContext2D,
	source: CanvasImageSource,
	rect: SkinRect,
	quad: Point[],
	mirror: boolean
): void {
	const [spatialTopLeft, spatialTopRight, spatialBottomLeft, spatialBottomRight] = quad;
	const origin = mirror ? spatialTopRight : spatialTopLeft;
	const uEnd = mirror ? spatialTopLeft : spatialTopRight;
	const vEnd = mirror ? spatialBottomRight : spatialBottomLeft;
	const a = (uEnd.x - origin.x) / rect.w;
	const b = (uEnd.y - origin.y) / rect.w;
	const c = (vEnd.x - origin.x) / rect.h;
	const d = (vEnd.y - origin.y) / rect.h;

	context.save();
	context.imageSmoothingEnabled = false;
	context.setTransform(a, b, c, d, origin.x, origin.y);
	context.drawImage(source, rect.x, rect.y, rect.w, rect.h, 0, 0, rect.w, rect.h);
	context.restore();
}

function shadeQuad(context: CanvasRenderingContext2D, quad: Point[], fill: string): void {
	context.save();
	context.globalCompositeOperation = 'source-atop';
	context.beginPath();
	context.moveTo(quad[0].x, quad[0].y);
	context.lineTo(quad[1].x, quad[1].y);
	context.lineTo(quad[3].x, quad[3].y);
	context.lineTo(quad[2].x, quad[2].y);
	context.closePath();
	context.fillStyle = fill;
	context.fill();
	context.restore();
}

function drawLayer(
	context: CanvasRenderingContext2D,
	source: CanvasImageSource,
	faces: SkinFaces,
	geometry: Geometry,
	mirror: boolean,
	shade: boolean
): void {
	if (geometry.side) {
		const quad = faceQuad(geometry, 'side');
		// Mirroring a right limb onto the left swaps its outer face: the
		// character's right side texture becomes the new left side.
		drawFace(context, source, mirror ? faces.right : faces.left, quad, mirror);
		if (shade) shadeQuad(context, quad, 'rgba(0, 0, 0, 0.14)');
	}
	if (geometry.top) {
		const quad = faceQuad(geometry, 'top');
		drawFace(context, source, faces.top, quad, mirror);
		if (shade) shadeQuad(context, quad, 'rgba(255, 255, 255, 0.08)');
	}
	drawFace(context, source, faces.front, faceQuad(geometry, 'front'), mirror);
}

function insetGeometry(geometry: Geometry): Geometry {
	const { inflate } = geometry;
	return {
		x: geometry.x - inflate,
		y: geometry.y - inflate,
		w: geometry.w + inflate * 2,
		h: geometry.h + inflate * 2,
		d: geometry.d + inflate * 2,
		inflate,
		side: geometry.side,
		top: geometry.top
	};
}

function sourceSize(source: CanvasImageSource): { width: number; height: number } {
	const candidate = source as {
		naturalWidth?: number;
		naturalHeight?: number;
		videoWidth?: number;
		videoHeight?: number;
		width?: number | SVGAnimatedLength;
		height?: number | SVGAnimatedLength;
	};
	const width =
		candidate.naturalWidth ??
		candidate.videoWidth ??
		(typeof candidate.width === 'number' ? candidate.width : 0);
	const height =
		candidate.naturalHeight ??
		candidate.videoHeight ??
		(typeof candidate.height === 'number' ? candidate.height : 0);
	return { width, height };
}

function texturePixels(
	source: CanvasImageSource,
	width: number,
	height: number
): Uint8ClampedArray | null {
	if (typeof document === 'undefined') return null;
	try {
		const canvas = document.createElement('canvas');
		canvas.width = width;
		canvas.height = height;
		const context = canvas.getContext('2d', { willReadFrequently: true });
		if (!context) return null;
		context.imageSmoothingEnabled = false;
		context.drawImage(source, 0, 0, width, height);
		return context.getImageData(0, 0, width, height).data;
	} catch {
		return null;
	}
}

export interface RenderSkinPortraitOptions {
	width?: number;
	height?: number;
	slim?: boolean;
}

/**
 * Draw the portrait into the supplied canvas. The returned layout describes
 * exactly which atlas regions were used. A legacy atlas only draws the hat
 * overlay when its hat region actually contains transparency.
 */
export function renderSkinPortrait(
	canvas: HTMLCanvasElement,
	source: CanvasImageSource,
	options: RenderSkinPortraitOptions = {}
): SkinLayout {
	const measured = sourceSize(source);
	const width = options.width ?? measured.width;
	const height = options.height ?? measured.height;
	if (!isSupportedSkinTexture(width, height)) {
		throw new Error(`Unsupported skin texture: ${width}x${height}`);
	}
	const pixels = texturePixels(source, width, height);
	const legacyAtlas = height < width;
	const slim = legacyAtlas
		? false
		: (options.slim ?? (pixels ? detectSlimFromTexture(pixels, width, height) : false));
	const layout = buildSkinLayout({ width, height, slim });
	const drawHat = !layout.legacy || (pixels ? legacyHatUsesAlpha(pixels, width, height) : false);

	canvas.width = PORTRAIT_WIDTH;
	canvas.height = PORTRAIT_HEIGHT;
	const context = canvas.getContext('2d');
	if (!context) return layout;

	context.save();
	context.setTransform(1, 0, 0, 1, 0, 0);
	context.clearRect(0, 0, canvas.width, canvas.height);
	context.imageSmoothingEnabled = false;

	for (const id of DRAW_ORDER) {
		const part = layout.parts[id];
		const base = PART_GEOMETRY[id];
		const geometry =
			layout.model === 'slim' && (id === 'rightArm' || id === 'leftArm')
				? {
						...base,
						x: id === 'rightArm' ? -7 : 4,
						w: 3
					}
				: base;

		drawLayer(context, source, part.base, geometry, part.mirrored, true);

		if (part.outer && (id !== 'head' || drawHat)) {
			drawLayer(context, source, part.outer, insetGeometry(geometry), part.mirrored, false);
		}
	}

	context.restore();
	return layout;
}
