// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

// Per-runtime in-memory Studio state. Every mutation is read back from this
// store, reset rebuilds the deterministic seed, and two runtimes never share a
// map (the guard keeps one runtime per visitor tab).
import { DEMO_STUDIO_SEED_TIME, demoStudioSeedPacks, type DemoStudioPack } from './fixtures';

export interface DemoStudioPackSummary {
	id: string;
	name: string;
	author: string;
	version: string;
	mc_version: string;
	mod_loader: string;
	loader_version: string;
	mod_count: number;
	updated_at: string;
}

export interface DemoStudioCreateInput {
	name: string;
	author?: string;
	version?: string;
	mc_version?: string;
	mod_loader?: string;
	loader_version?: string;
	options?: Record<string, unknown>;
}

export interface DemoStudioFile {
	path: string;
	size: number;
	mod_time: string;
	category: string;
}

interface StoredFile extends DemoStudioFile {
	content: string;
}

const SEED_MS = Date.parse(DEMO_STUDIO_SEED_TIME);

function clone<T>(value: T): T {
	return JSON.parse(JSON.stringify(value)) as T;
}

function slugify(name: string): string {
	const slug = name
		.toLowerCase()
		.replace(/[^a-z0-9]+/g, '-')
		.replace(/^-+|-+$/g, '')
		.slice(0, 48)
		.replace(/-+$/g, '');
	return slug || 'demo-pack';
}

function summary(pack: DemoStudioPack): DemoStudioPackSummary {
	return {
		id: pack.id,
		name: pack.name,
		author: pack.author,
		version: pack.version,
		mc_version: pack.mc_version,
		mod_loader: pack.mod_loader,
		loader_version: pack.loader_version,
		mod_count: pack.mods.length,
		updated_at: pack.updated_at
	};
}

function fileCategory(path: string): string {
	const [first = ''] = path.split('/');
	if (first === 'config' || first === 'mods' || first === 'defaultconfigs') return first;
	return 'other';
}

export class DemoStudioStore {
	private packs = new Map<string, DemoStudioPack>();
	private overrides = new Map<string, Map<string, StoredFile>>();
	private clock = 0;

	constructor() {
		this.reset();
	}

	reset(): void {
		this.packs = new Map(demoStudioSeedPacks().map((pack) => [pack.id, clone(pack)] as const));
		this.overrides = new Map();
		this.clock = 0;
	}

	list(): DemoStudioPackSummary[] {
		return [...this.packs.values()].map(summary);
	}

	get(id: string): DemoStudioPack | undefined {
		const pack = this.packs.get(id);
		return pack ? clone(pack) : undefined;
	}

	has(id: string): boolean {
		return this.packs.has(id);
	}

	create(input: DemoStudioCreateInput): DemoStudioPack {
		const name = input.name.trim() || 'Untitled Demo Pack';
		const pack: DemoStudioPack = {
			id: this.nextId(name),
			name,
			author: input.author?.trim() || 'Demo Operator',
			version: input.version?.trim() || '1.0.0',
			mc_version: input.mc_version?.trim() || '1.21.1',
			mod_loader: input.mod_loader?.trim() || 'fabric',
			loader_version: input.loader_version?.trim() || 'latest',
			updated_at: this.nextTimestamp(),
			mods: [],
			datapacks: [],
			resourcepacks: [],
			shaderpacks: [],
			datapack_folder: 'world/datapacks',
			...(input.options ? { options: clone(input.options) } : {})
		};
		this.packs.set(pack.id, pack);
		return clone(pack);
	}

	importPack(name: string, fileName: string): DemoStudioPack {
		const fallback = fileName.replace(/\.(?:mrpack|zip)$/i, '').trim();
		const pack = this.create({
			name: name.trim() || fallback || 'Imported Demo Pack',
			author: 'Demo Operator',
			version: '1.0.0',
			mc_version: '1.21.1',
			mod_loader: 'fabric',
			loader_version: 'latest'
		});
		return pack;
	}

	clonePack(id: string, name?: string): DemoStudioPack | undefined {
		const source = this.packs.get(id);
		if (!source) return undefined;
		const next = clone(source);
		next.id = this.nextId(name?.trim() || `Copy of ${source.name}`);
		next.name = name?.trim() || `Copy of ${source.name}`;
		next.updated_at = this.nextTimestamp();
		this.packs.set(next.id, next);
		return clone(next);
	}

	update(id: string, patch: Partial<DemoStudioPack>): DemoStudioPack | undefined {
		const existing = this.packs.get(id);
		if (!existing) return undefined;
		const clearOptions =
			Object.prototype.hasOwnProperty.call(patch, 'options') && patch.options === undefined;
		const next: DemoStudioPack = {
			...existing,
			...clone(patch),
			id,
			updated_at: this.nextTimestamp()
		};
		if (clearOptions) delete next.options;
		next.mods = Array.isArray(next.mods) ? next.mods : [];
		next.datapacks = Array.isArray(next.datapacks) ? next.datapacks : [];
		next.resourcepacks = Array.isArray(next.resourcepacks) ? next.resourcepacks : [];
		next.shaderpacks = Array.isArray(next.shaderpacks) ? next.shaderpacks : [];
		this.packs.set(id, next);
		return clone(next);
	}

	remove(id: string): boolean {
		const removed = this.packs.delete(id);
		if (removed) this.overrides.delete(id);
		return removed;
	}

	files(id: string): DemoStudioFile[] {
		const stored = this.overrides.get(id);
		if (!stored) return [];
		return [...stored.values()].map(({ content: _content, ...file }) => file);
	}

	saveFile(id: string, path: string, content: string): DemoStudioFile | undefined {
		if (!this.packs.has(id)) return undefined;
		let stored = this.overrides.get(id);
		if (!stored) {
			stored = new Map();
			this.overrides.set(id, stored);
		}
		const file: StoredFile = {
			path,
			size: new TextEncoder().encode(content).length,
			mod_time: this.nextTimestamp(),
			category: fileCategory(path),
			content
		};
		stored.set(path, file);
		const { content: _content, ...summaryFile } = file;
		return summaryFile;
	}

	deleteFile(id: string, path: string): boolean {
		return this.overrides.get(id)?.delete(path) ?? false;
	}

	rawToml(id: string): string | undefined {
		const pack = this.packs.get(id);
		if (!pack) return undefined;
		const escape = (value: string) => value.replace(/\\/g, '\\\\').replace(/"/g, '\\"');
		return [
			`name = "${escape(pack.name)}"`,
			`author = "${escape(pack.author)}"`,
			`version = "${escape(pack.version)}"`,
			'pack-format = "packwiz:1.1.0"',
			'',
			'[versions]',
			`${pack.mod_loader} = "${escape(pack.loader_version)}"`,
			`minecraft = "${escape(pack.mc_version)}"`,
			''
		].join('\n');
	}

	private nextId(name: string): string {
		const base = slugify(name);
		if (!this.packs.has(base)) return base;
		for (let suffix = 2; ; suffix++) {
			const candidate = `${base}-${suffix}`;
			if (!this.packs.has(candidate)) return candidate;
		}
	}

	private nextTimestamp(): string {
		this.clock++;
		return new Date(SEED_MS + this.clock * 60_000).toISOString();
	}
}
