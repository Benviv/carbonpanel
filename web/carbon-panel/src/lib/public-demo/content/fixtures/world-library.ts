// SPDX-License-Identifier: MPL-2.0

import { create } from '@bufbuild/protobuf';
import { timestampFromDate } from '@bufbuild/protobuf/wkt';
import { ModLoader } from '$lib/proto/carbonpanel/v1/common_pb';
import {
	type WorldBinding,
	WorldBindingSchema,
	type WorldEntry,
	WorldEntrySchema,
	type WorldImportJob,
	WorldImportJobSchema,
	type WorldRevision,
	WorldRevisionSchema
} from '$lib/proto/carbonpanel/v1/world_pb';
import { DEMO_NODE_LOCAL_ID, DEMO_SERVER_PAPER_ID, DEMO_SERVER_VANILLA_ID } from '../../ids';

const t = (iso: string) => timestampFromDate(new Date(iso));

export const DEMO_WORLD_ENTRIES: WorldEntry[] = [
	create(WorldEntrySchema, {
		id: 'wld-demo-atlas',
		name: 'Atlas Plains',
		edition: 'java',
		family: 'survival',
		currentRevisionId: 'rev-demo-atlas-2',
		revisionCount: 2,
		createdAt: t('2026-03-20T10:00:00Z'),
		updatedAt: t('2026-04-02T09:30:00Z')
	}),
	create(WorldEntrySchema, {
		id: 'wld-demo-creative',
		name: 'Creative Showcase',
		edition: 'java',
		family: 'creative',
		currentRevisionId: 'rev-demo-creative-1',
		revisionCount: 1,
		createdAt: t('2026-03-28T14:00:00Z'),
		updatedAt: t('2026-03-28T14:00:00Z')
	})
];

export const DEMO_WORLD_REVISIONS: Record<string, WorldRevision[]> = {
	'wld-demo-atlas': [
		create(WorldRevisionSchema, {
			id: 'rev-demo-atlas-2',
			worldEntryId: 'wld-demo-atlas',
			sha256: 'demo-sha256-atlas-v2',
			sizeBytes: BigInt(10485760),
			entryCount: 128,
			mcVersion: '1.21.1',
			dataVersion: '3955',
			modLoader: ModLoader.UNSPECIFIED,
			provenance: 'demo://imports/atlas-plains-v2.zip',
			licenseAttestation: 'synthetic-demo-content',
			createdBy: 'demo-operator',
			createdAt: t('2026-04-02T09:30:00Z'),
			bound: true
		}),
		create(WorldRevisionSchema, {
			id: 'rev-demo-atlas-1',
			worldEntryId: 'wld-demo-atlas',
			sha256: 'demo-sha256-atlas-v1',
			sizeBytes: BigInt(9437184),
			entryCount: 120,
			mcVersion: '1.21.1',
			dataVersion: '3955',
			modLoader: ModLoader.UNSPECIFIED,
			provenance: 'demo://imports/atlas-plains-v1.zip',
			licenseAttestation: 'synthetic-demo-content',
			createdBy: 'demo-operator',
			createdAt: t('2026-03-20T10:00:00Z'),
			bound: false
		})
	],
	'wld-demo-creative': [
		create(WorldRevisionSchema, {
			id: 'rev-demo-creative-1',
			worldEntryId: 'wld-demo-creative',
			sha256: 'demo-sha256-creative-v1',
			sizeBytes: BigInt(5242880),
			entryCount: 64,
			mcVersion: '1.21.1',
			dataVersion: '3955',
			modLoader: ModLoader.UNSPECIFIED,
			provenance: 'demo://imports/creative-showcase.zip',
			licenseAttestation: 'synthetic-demo-content',
			createdBy: 'demo-operator',
			createdAt: t('2026-03-28T14:00:00Z'),
			bound: true
		})
	]
};

export const DEMO_WORLD_BINDINGS: WorldBinding[] = [
	create(WorldBindingSchema, {
		id: 'bind-demo-atlas-vanilla',
		serverId: DEMO_SERVER_VANILLA_ID,
		levelName: 'world',
		revisionId: 'rev-demo-atlas-2',
		nodeId: DEMO_NODE_LOCAL_ID,
		generation: BigInt(3),
		consistency: 'verified stopped',
		boundAt: t('2026-04-02T09:35:00Z')
	}),
	create(WorldBindingSchema, {
		id: 'bind-demo-creative',
		serverId: DEMO_SERVER_PAPER_ID,
		levelName: 'world',
		revisionId: 'rev-demo-creative-1',
		nodeId: DEMO_NODE_LOCAL_ID,
		generation: BigInt(1),
		consistency: 'verified stopped',
		boundAt: t('2026-03-28T14:05:00Z')
	})
];

export const DEMO_WORLD_IMPORT_JOBS: WorldImportJob[] = [
	create(WorldImportJobSchema, {
		id: 'job-demo-atlas-import',
		worldEntryId: 'wld-demo-atlas',
		sourcePlatform: 'demo',
		sourceUrl: 'demo://imports/atlas-plains-v2.zip',
		operator: 'demo-operator',
		licenseAttestation: 'synthetic-demo-content',
		phase: 'complete',
		resultRevisionId: 'rev-demo-atlas-2',
		error: '',
		createdAt: t('2026-04-02T09:29:00Z'),
		updatedAt: t('2026-04-02T09:30:00Z')
	})
];
