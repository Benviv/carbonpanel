// SPDX-License-Identifier: MPL-2.0
export function formatBinaryBytes(size: bigint | number | undefined): string {
	const value = typeof size === 'bigint' ? Number(size) : (size ?? 0);
	if (!Number.isFinite(value) || value <= 0) return '—';
	const units = ['B', 'KiB', 'MiB', 'GiB', 'TiB'];
	let amount = value;
	let index = 0;
	while (amount >= 1024 && index < units.length - 1) {
		amount /= 1024;
		index++;
	}
	const text = Number.isInteger(amount) ? String(amount) : amount.toFixed(1);
	return `${text} ${units[index]}`;
}
