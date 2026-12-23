// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

import test from 'node:test';
import assert from 'node:assert/strict';
import { enablesWorldSaves } from './console-command';

test('enablesWorldSaves matches the backend command forms', () => {
	const accepted = [
		'save-on',
		'save on',
		'/save-on',
		'  /SAVE ON  ',
		'/ save-on',
		'say hi\nsave on',
		'execute run save-on',
		'/execute as @a run save-on',
		'execute positioned 0 0 0 run SAVE ON',
		'execute if block 0 0 0 minecraft:stone run save-on',
		'execute run execute run save-on'
	];
	for (const command of accepted) {
		assert.equal(enablesWorldSaves(command), true, command);
	}

	const refused = [
		'save-off',
		'say save on',
		'//save-on',
		'tell @a save-on',
		'execute run say save-on',
		'execute run save-off',
		'function demo:resume_saves',
		''
	];
	for (const command of refused) {
		assert.equal(enablesWorldSaves(command), false, command);
	}
});
