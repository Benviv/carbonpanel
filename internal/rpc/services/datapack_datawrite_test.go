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

func TestDatapackWritesRefuseActiveArchiveOrPublicationAndKeepUploadRetryable(t *testing.T) {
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
			store, server, um := newContentStageFixture(t, "dp-gate-"+tc.name, storage.StatusRunning)
			svc := NewDatapackService(store, nil, um, logger.New())
			pack := zipArchiveBytes(t, map[string]string{
				"pack.mcmeta": `{"pack":{"pack_format":48,"description":"test"}}`,
			})
			session := uploadSession(t, um, "pack.zip", pack)
			tempPath, _, err := um.GetTempPathFor(session, uploadOwnerID(ctx))
			require.NoError(t, err)

			release := tc.hold(server.ID)
			_, err = svc.UploadDatapack(ctx, connect.NewRequest(&v1.UploadDatapackRequest{
				ServerId:        server.ID,
				UploadSessionId: session,
				Stage:           true,
			}))
			require.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
			require.Empty(t, stagedFiles(t, server.DataPath))
			_, statErr := os.Stat(tempPath)
			require.NoError(t, statErr, "refused datapack staging must preserve the upload session")

			_, err = svc.UploadDatapack(ctx, connect.NewRequest(&v1.UploadDatapackRequest{
				ServerId:        server.ID,
				UploadSessionId: session,
				Stage:           false,
			}))
			require.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
			_, statErr = os.Stat(tempPath)
			require.NoError(t, statErr, "refused direct datapack upload must preserve the upload session")

			_, err = svc.DeleteDatapack(ctx, connect.NewRequest(&v1.DeleteDatapackRequest{
				ServerId: server.ID,
				FileName: "pack.zip",
			}))
			require.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))

			release()

			resp, err := svc.UploadDatapack(ctx, connect.NewRequest(&v1.UploadDatapackRequest{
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
