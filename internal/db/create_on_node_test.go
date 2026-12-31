// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package db

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCreateOnNode(t *testing.T) {
	ctx := context.Background()
	failed := errors.New("create failed")
	for name, tc := range map[string]struct {
		node      string
		createErr error
		want      error
	}{
		"a node":                      {node: "node-1"},
		"no node":                     {node: "node-2", want: ErrNodeNotFound},
		"a local alias without a row": {node: "local"},
		"a create that fails":         {node: "node-1", createErr: failed, want: failed},
	} {
		t.Run(name, func(t *testing.T) {
			store := newTestStore(t)
			t.Cleanup(func() { _ = store.Close() })
			require.NoError(t, store.CreateNode(ctx, &Node{ID: "node-1", Name: "One", Host: "tcp://node-1:2375"}))
			err := store.CreateOnNode(ctx, tc.node, func(tx *Store) error {
				require.NoError(t, tx.CreateServer(ctx, &Server{ID: "server-1", Name: "One", NodeID: tc.node, ModLoader: ModLoaderVanilla, MCVersion: "1.21.1", Status: StatusStopped, DataPath: "/data"}))
				return tc.createErr
			})
			_, serverErr := store.GetServer(ctx, "server-1")
			_, configErr := store.GetServerConfig(ctx, "server-1")
			if tc.want != nil {
				require.ErrorIs(t, err, tc.want)
				require.ErrorIs(t, serverErr, ErrServerNotFound)
				require.ErrorIs(t, configErr, ErrServerConfigNotFound)
				return
			}
			require.NoError(t, errors.Join(err, serverErr, configErr))
		})
	}
}

func TestCreateOnNodeReportsAFailedWrite(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	t.Cleanup(func() { _ = store.Close() })
	require.NoError(t, store.CreateNode(ctx, &Node{ID: "node-1", Name: "One", Host: "tcp://node-1:2375"}))
	require.NoError(t, store.DB().Exec(`CREATE TRIGGER fail_hold BEFORE UPDATE ON nodes
		BEGIN SELECT RAISE(ABORT, 'injected failure'); END`).Error)
	err := store.CreateOnNode(ctx, "node-1", func(*Store) error { t.Error("create was run"); return nil })
	require.ErrorContains(t, err, "injected failure")
}
