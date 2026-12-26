// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package staging

import (
	"context"
	"testing"

	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/module"
	"github.com/athNdev/carbon-panel/internal/operation"
	"github.com/stretchr/testify/require"
)

type panicObserver struct{}

func (panicObserver) Observe(context.Context, string, string) (operation.Observed, error) {
	panic("observer must not be called while the server module gate is held")
}

func TestRecoverInterruptedPublicationsRespectsModuleGate(t *testing.T) {
	ctx := context.Background()
	store, data := newStageStore(t)
	server := &storage.Server{
		ID:          "pub-gate-held",
		Name:        "pub-gate-held",
		NodeID:      "local",
		ContainerID: "cid-before",
		DataPath:    data,
		Status:      storage.StatusStopped,
	}
	require.NoError(t, store.CreateServer(ctx, server))

	op, _, err := store.BeginServerOperation(ctx, server.ID, server.NodeID, server.ContainerID, "req-gate", "apply-batch", "payload-gate")
	require.NoError(t, err)

	writer, err := module.TryBeginServerDataWrite(server.ID)
	require.NoError(t, err)
	defer writer.Release()

	summary, err := RecoverInterruptedPublications(ctx, store, panicObserver{}, nil)
	require.NoError(t, err)
	require.Equal(t, 1, summary.Scanned)
	require.Zero(t, summary.Completed)
	require.Zero(t, summary.Retried)
	require.Equal(t, 1, summary.NeedsReview)

	stillActive, err := store.GetServerOperation(ctx, op.ID)
	require.NoError(t, err)
	require.NotNil(t, stillActive.ActiveServer)
	require.Contains(t, stillActive.LastError, module.ErrServerDataWrite.Error())
}
