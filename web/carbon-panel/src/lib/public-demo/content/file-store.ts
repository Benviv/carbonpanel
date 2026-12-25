// SPDX-License-Identifier: MPL-2.0

import { create } from '@bufbuild/protobuf';
import { FileInfoSchema, type FileInfo } from '$lib/proto/carbonpanel/v1/file_pb';

export interface DemoFileStoreOptions {
	/** Maximum total bytes stored across all file payloads. */
	maxBytes?: number;
	/** Maximum number of file/dir entries. */
	maxEntries?: number;
	/** Maximum single write size. */
	maxFileBytes?: number;
	/** Deterministic source of file modification timestamps (Unix seconds). */
	clock?: () => number;
}

export interface DemoFileRecord {
	info: FileInfo;
	text?: string;
	bytes?: Uint8Array;
}

const DEFAULT_OPTIONS: Required<DemoFileStoreOptions> = {
	maxBytes: 512 * 1024,
	maxEntries: 128,
	maxFileBytes: 128 * 1024,
	clock: () => Math.floor(Date.now() / 1000)
};

function normalizePath(input: string): string {
	const raw = input.replace(/\\/g, '/').trim();
	const parts = raw.split('/').filter((p) => p && p !== '.');
	const stack: string[] = [];
	for (const part of parts) {
		if (part === '..') {
			if (stack.length === 0) throw new Error('Invalid path');
			stack.pop();
			continue;
		}
		stack.push(part);
	}
	return '/' + stack.join('/');
}

function parentPath(path: string): string {
	if (path === '/') return '/';
	const idx = path.lastIndexOf('/');
	return idx <= 0 ? '/' : path.slice(0, idx);
}

function baseName(path: string): string {
	if (path === '/') return '/';
	const idx = path.lastIndexOf('/');
	return idx < 0 ? path : path.slice(idx + 1);
}

function isTextPath(path: string): boolean {
	return /\.(txt|md|json|properties|yml|yaml|toml|log|cfg|conf)$/i.test(path);
}

export class MemoryDemoFileStore {
	private readonly opts: Required<DemoFileStoreOptions>;
	private records = new Map<string, DemoFileRecord>();

	constructor(options: DemoFileStoreOptions = {}) {
		this.opts = { ...DEFAULT_OPTIONS, ...options };
		this.reset();
	}

	reset(): void {
		this.records.clear();
		this.mkdir('/');
	}

	private nowSec(): bigint {
		return BigInt(this.opts.clock());
	}

	usedBytes(): number {
		let total = 0;
		for (const r of this.records.values()) {
			if (r.bytes) total += r.bytes.byteLength;
			else if (r.text) total += new TextEncoder().encode(r.text).byteLength;
		}
		return total;
	}

	private ensureParent(path: string): void {
		const parent = parentPath(path);
		if (parent === path) return;
		if (!this.records.has(parent)) {
			this.mkdir(parent);
		}
	}

	private assertLimits(additionalBytes: number, addingEntry: boolean): void {
		if (addingEntry && this.records.size >= this.opts.maxEntries) {
			throw new Error('Demo file store entry limit reached');
		}
		if (additionalBytes > this.opts.maxFileBytes) {
			throw new Error('Demo file exceeds size limit');
		}
		if (this.usedBytes() + additionalBytes > this.opts.maxBytes) {
			throw new Error('Demo file store memory limit reached');
		}
	}

	mkdir(path: string): FileInfo {
		const norm = normalizePath(path);
		const existing = this.records.get(norm);
		if (existing) {
			if (!existing.info.isDir) throw new Error('Path exists and is not a directory');
			return existing.info;
		}
		if (norm !== '/') this.ensureParent(norm);
		this.assertLimits(0, true);
		const info = create(FileInfoSchema, {
			name: baseName(norm),
			path: norm,
			isDir: true,
			size: BigInt(0),
			modified: this.nowSec(),
			isEditable: false,
			children: []
		});
		this.records.set(norm, { info });
		return info;
	}

	list(path: string): FileInfo[] {
		const norm = normalizePath(path);
		const dir = this.records.get(norm);
		if (!dir) throw new Error('Path not found');
		if (!dir.info.isDir) throw new Error('Not a directory');
		const prefix = norm === '/' ? '/' : norm + '/';
		const children: FileInfo[] = [];
		for (const [p, record] of this.records.entries()) {
			if (p === norm) continue;
			if (!p.startsWith(prefix)) continue;
			const rest = p.slice(prefix.length);
			if (rest.includes('/')) continue;
			children.push(record.info);
		}
		children.sort((a, b) => {
			if (a.isDir !== b.isDir) return a.isDir ? -1 : 1;
			return a.name.localeCompare(b.name);
		});
		return children;
	}

	stat(path: string): FileInfo | undefined {
		return this.records.get(normalizePath(path))?.info;
	}

	readBytes(path: string): Uint8Array {
		const norm = normalizePath(path);
		const record = this.records.get(norm);
		if (!record || record.info.isDir) throw new Error('File not found');
		if (record.bytes) return record.bytes.slice();
		if (record.text != null) return new TextEncoder().encode(record.text);
		return new Uint8Array();
	}

	readText(path: string): string {
		const norm = normalizePath(path);
		const record = this.records.get(norm);
		if (!record || record.info.isDir) throw new Error('File not found');
		if (record.text != null) return record.text;
		if (record.bytes) return new TextDecoder().decode(record.bytes);
		return '';
	}

	writeText(path: string, content: string): FileInfo {
		const bytes = new TextEncoder().encode(content);
		return this.writeBytes(path, bytes, 'text/plain', content);
	}

	writeBytes(path: string, bytes: Uint8Array, _mime?: string, text?: string): FileInfo {
		const norm = normalizePath(path);
		if (norm === '/') throw new Error('Cannot write root');
		const existing = this.records.get(norm);
		if (existing?.info.isDir) throw new Error('Cannot write directory');
		const previousSize =
			existing?.bytes?.byteLength ??
			(existing?.text ? new TextEncoder().encode(existing.text).byteLength : 0);
		const delta = bytes.byteLength - previousSize;
		this.assertLimits(delta > 0 ? delta : 0, !existing);
		this.ensureParent(norm);
		const info = create(FileInfoSchema, {
			name: baseName(norm),
			path: norm,
			isDir: false,
			size: BigInt(bytes.byteLength),
			modified: this.nowSec(),
			isEditable: isTextPath(norm) || text != null,
			children: []
		});
		this.records.set(norm, {
			info,
			bytes,
			text: text ?? (isTextPath(norm) ? new TextDecoder().decode(bytes) : undefined)
		});
		return info;
	}

	delete(path: string): void {
		const norm = normalizePath(path);
		if (norm === '/') throw new Error('Cannot delete root');
		const record = this.records.get(norm);
		if (!record) throw new Error('Path not found');
		if (record.info.isDir) {
			const prefix = norm + '/';
			for (const p of this.records.keys()) {
				if (p.startsWith(prefix)) this.records.delete(p);
			}
		}
		this.records.delete(norm);
	}
}
