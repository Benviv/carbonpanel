// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package db

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

// The server and its config are saved together or not at all.
func TestCommitServerSettingsReportsAFailedWrite(t *testing.T) {
	ctx := context.Background()
	for name, trigger := range map[string]string{
		"server": "BEFORE UPDATE OF name ON servers",
		"config": "BEFORE UPDATE OF motd ON server_configs WHEN NEW.motd IS NOT OLD.motd",
	} {
		t.Run(name, func(t *testing.T) {
			store, server := newSyncStore(t)
			config, err := store.GetServerConfig(ctx, server.ID)
			require.NoError(t, err)
			require.NoError(t, store.DB().Exec("CREATE TRIGGER fail_save "+trigger+" BEGIN SELECT RAISE(ABORT, 'injected failure'); END").Error)
			renamed, changed, motd := *server, *config, "Saved"
			renamed.Name, changed.MOTD = "Renamed", &motd
			_, err = store.CommitServerSettings(ctx, ServerSettingsCommit{
				ServerID: server.ID, Base: server, Proposed: &renamed, BaseConfig: config, ProposedConfig: &changed, SaveConfig: true,
			})
			require.ErrorContains(t, err, "injected failure")
			gotServer, err := store.GetServer(ctx, server.ID)
			require.NoError(t, err)
			require.Equal(t, "One", gotServer.Name)
			gotConfig, err := store.GetServerConfig(ctx, server.ID)
			require.NoError(t, err)
			require.Nil(t, gotConfig.MOTD)
		})
	}
}
