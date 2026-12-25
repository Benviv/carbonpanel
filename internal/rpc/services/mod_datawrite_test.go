// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package services

import (
	"context"
	"os"
	"testing"

	"connectrpc.com/connect"
	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/module"
	"github.com/athNdev/carbon-panel/pkg/logger"
	v1 "github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1"
	"github.com/stretchr/testify/require"
)

func TestModWritesRefuseActiveArchiveOrPublicationAndKeepUploadRetryable(t *testing.T) {
	ctx := context.Background()

	for _, tc := range []struct {
		name string
		hold func(string) func()
	}{
		{
			name: "archive_export",
			hold: func(id string) func() {
				h, err := module.TryBeginServerModuleArchive(id)
				require.NoError(t, err)
				return h.Release
			},
		},
		{
			name: "staged_publication",
			hold: func(id string) func() {
				h, err := module.TryBeginServerStagedPublication(id)
				require.NoError(t, err)
				return h.Release
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, server, um := newContentStageFixture(t, "mod-gate-"+tc.name, storage.StatusRunning)
			server.ModLoader = storage.ModLoaderFabric
			require.NoError(t, store.UpdateServer(ctx, server))
			svc := NewModService(store, nil, um, logger.New())

			jar := zipArchiveBytes(t, map[string]string{"fabric.mod.json": `{"environment": "*"}`})
			session := uploadSession(t, um, "sodium.jar", jar)
			tempPath, _, err := um.GetTempPathFor(session, uploadOwnerID(ctx))
			require.NoError(t, err)

			release := tc.hold(server.ID)
			_, err = svc.ImportUploadedMod(ctx, connect.NewRequest(&v1.ImportUploadedModRequest{
				ServerId:        server.ID,
				UploadSessionId: session,
				Stage:           true,
			}))
			require.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
			require.Empty(t, stagedFiles(t, server.DataPath))
			_, statErr := os.Stat(tempPath)
			require.NoError(t, statErr, "refused staging must keep the completed upload temp file for retry")

			_, err = svc.UpdateMod(ctx, connect.NewRequest(&v1.UpdateModRequest{
				ServerId: server.ID,
				ModId:    "missing",
			}))
			require.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))

			_, err = svc.DeleteMod(ctx, connect.NewRequest(&v1.DeleteModRequest{
				ServerId: server.ID,
				ModId:    "missing",
			}))
			require.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))

			release()

			// Retrying the preserved upload session succeeds after the gate clears.
			resp, err := svc.ImportUploadedMod(ctx, connect.NewRequest(&v1.ImportUploadedModRequest{
				ServerId:        server.ID,
				UploadSessionId: session,
				Stage:           true,
			}))
			require.NoError(t, err)
			require.True(t, resp.Msg.GetStaged())
			require.Len(t, stagedFiles(t, server.DataPath), 1)
		})
	}
}
