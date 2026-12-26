// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package services

import (
	"context"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/athNdev/carbon-panel/internal/config"
	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/proxy"
	"github.com/athNdev/carbon-panel/pkg/logger"
	v1 "github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newRoutingRPCFixture(t *testing.T, id, hostname, listenerID string) *storage.Store {
	t.Helper()
	store := setupTestStore(t)
	t.Cleanup(func() { _ = store.Close() })
	require.NoError(t, store.CreateServer(context.Background(), &storage.Server{
		ID: id, Name: id, NodeID: "node", ModLoader: storage.ModLoaderVanilla,
		MCVersion: "1.21.1", Status: storage.StatusStopped,
		Port: 25565, Memory: 1024, DataPath: t.TempDir(),
		ProxyHostname: hostname, ProxyListenerID: listenerID,
	}))
	return store
}

func openRoutingRPCBatch(t *testing.T, store *storage.Store, serverID string) *storage.ServerUpdateBatch {
	t.Helper()
	key := serverID
	batch := &storage.ServerUpdateBatch{
		ID:       uuid.NewString(),
		ServerID: serverID,
		OpenKey:  &key,
		Window:   string(storage.UpdateWindowNextRestart),
		Status:   storage.UpdateBatchOpen,
	}
	require.NoError(t, store.DB().Create(batch).Error)
	return batch
}

func createRoutingRPCListener(t *testing.T, store *storage.Store, id string, port int) {
	t.Helper()
	require.NoError(t, store.CreateProxyListener(context.Background(), &storage.ProxyListener{
		ID: id, Name: id, Port: port, Enabled: true,
	}))
}

// A listener change needs a replacement container, so it can only be held for
// the next restart. The RPC stages it into the existing batch and says plainly
// that the live route did not move.
func TestStageServerRoutingHoldsListenerChangeInExistingBatch(t *testing.T) {
	ctx := context.Background()
	store := newRoutingRPCFixture(t, "stage-ok", "play.example.com", "primary")
	createRoutingRPCListener(t, store, "primary", 25565)
	createRoutingRPCListener(t, store, "secondary", 25566)
	batch := openRoutingRPCBatch(t, store, "stage-ok")

	svc := NewProxyService(store, nil, nil, nil, nil, nil, logger.New())
	resp, err := svc.StageServerRouting(ctx, connect.NewRequest(&v1.StageServerRoutingRequest{
		ServerId:              "stage-ok",
		ProxyHostname:         "NEW.example.com",
		ProxyListenerId:       "secondary",
		ExpectedBatchId:       batch.ID,
		ExpectedBatchRevision: batch.Revision,
	}))
	require.NoError(t, err)
	assert.Equal(t, "new.example.com", resp.Msg.GetHostname())
	assert.Equal(t, "secondary", resp.Msg.GetProxyListenerId())
	assert.Equal(t, batch.ID, resp.Msg.GetBatchId())
	assert.NotEmpty(t, resp.Msg.GetItemId())
	assert.Contains(t, resp.Msg.GetStatus(), "live route is unchanged")

	live, err := store.GetServer(ctx, "stage-ok")
	require.NoError(t, err)
	assert.Equal(t, "play.example.com", live.ProxyHostname, "staging must not claim the live route")
	assert.Equal(t, "primary", live.ProxyListenerID)

	rows, err := store.ListBatchRouting(ctx, batch.ID)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.JSONEq(t, `{"proxy_hostname":"new.example.com","proxy_listener_id":"secondary"}`, rows[0].Payload)
}

// A hostname-only rename can take effect live. Scheduling it would claim a
// restart it does not need, so the RPC refuses and points at the live save.
func TestStageServerRoutingRefusesLiveCapableChange(t *testing.T) {
	ctx := context.Background()
	store := newRoutingRPCFixture(t, "stage-live", "old.example.com", "primary")
	createRoutingRPCListener(t, store, "primary", 25565)
	batch := openRoutingRPCBatch(t, store, "stage-live")

	svc := NewProxyService(store, nil, nil, nil, nil, nil, logger.New())
	_, err := svc.StageServerRouting(ctx, connect.NewRequest(&v1.StageServerRoutingRequest{
		ServerId:        "stage-live",
		ProxyHostname:   "new.example.com",
		ProxyListenerId: "primary",
		ExpectedBatchId: batch.ID,
	}))
	require.Error(t, err)
	assert.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
	assert.Contains(t, err.Error(), "can take effect live")

	rows, err := store.ListBatchRouting(ctx, batch.ID)
	require.NoError(t, err)
	assert.Empty(t, rows)
}

// Scheduling requires an existing next-restart batch; it must not create one
// implicitly and surprise the user with a restart they did not review.
func TestStageServerRoutingRequiresExistingBatch(t *testing.T) {
	ctx := context.Background()
	store := newRoutingRPCFixture(t, "stage-nobatch", "play.example.com", "primary")
	createRoutingRPCListener(t, store, "primary", 25565)
	createRoutingRPCListener(t, store, "secondary", 25566)

	svc := NewProxyService(store, nil, nil, nil, nil, nil, logger.New())
	_, err := svc.StageServerRouting(ctx, connect.NewRequest(&v1.StageServerRoutingRequest{
		ServerId:        "stage-nobatch",
		ProxyHostname:   "new.example.com",
		ProxyListenerId: "secondary",
	}))
	require.Error(t, err)
	assert.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
	assert.Contains(t, err.Error(), "no scheduled next-restart batch is open")

	open, err := store.OpenUpdateBatch(ctx, "stage-nobatch")
	require.NoError(t, err)
	assert.Nil(t, open, "a refused schedule must not create a batch")
}

// The conflicting hostname is refused at the shared pre-check, before staging.
func TestStageServerRoutingRefusesHostnameConflict(t *testing.T) {
	ctx := context.Background()
	store := newRoutingRPCFixture(t, "stage-owner", "play.example.com", "primary")
	createRoutingRPCListener(t, store, "primary", 25565)
	createRoutingRPCListener(t, store, "secondary", 25566)
	require.NoError(t, store.CreateServer(ctx, &storage.Server{
		ID: "stage-other", Name: "stage-other", NodeID: "node", ModLoader: storage.ModLoaderVanilla,
		MCVersion: "1.21.1", Status: storage.StatusStopped,
		Port: 25566, Memory: 1024, DataPath: t.TempDir(),
		ProxyHostname: "other.example.com", ProxyListenerID: "primary",
	}))
	batch := openRoutingRPCBatch(t, store, "stage-other")

	svc := NewProxyService(store, nil, nil, nil, nil, nil, logger.New())
	_, err := svc.StageServerRouting(ctx, connect.NewRequest(&v1.StageServerRoutingRequest{
		ServerId:        "stage-other",
		ProxyHostname:   "play.example.com",
		ProxyListenerId: "primary",
		ExpectedBatchId: batch.ID,
	}))
	require.Error(t, err)
	assert.Equal(t, connect.CodeAlreadyExists, connect.CodeOf(err))

	rows, err := store.ListBatchRouting(ctx, batch.ID)
	require.NoError(t, err)
	assert.Empty(t, rows)
}

// A live save whose listener never reports the new route must fail honestly
// and restore the reviewed hostname. The response must not say the routing took
// effect when no proxy instance accepted it.
func TestUpdateServerRoutingReportsListenerFailure(t *testing.T) {
	ctx := context.Background()
	store := newRoutingRPCFixture(t, "live-fail", "old.example.com", "primary")
	cfg := &config.Config{}
	cfg.Proxy.Enabled = true
	manager := proxy.NewManager(store, cfg, logger.New())

	svc := NewProxyService(store, nil, nil, manager, cfg, nil, logger.New())
	resp, err := svc.UpdateServerRouting(ctx, connect.NewRequest(&v1.UpdateServerRoutingRequest{
		ServerId:        "live-fail",
		ProxyHostname:   "new.example.com",
		ProxyListenerId: "primary",
	}))
	require.Error(t, err)
	require.Nil(t, resp)
	assert.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
	assert.Contains(t, err.Error(), "did not report a route")

	live, err := store.GetServer(ctx, "live-fail")
	require.NoError(t, err)
	assert.Equal(t, "old.example.com", live.ProxyHostname,
		"a listener that did not apply the route must not leave the new claim stored")
	assert.Equal(t, "primary", live.ProxyListenerID)
}

// A refused stage tells the caller which of several things is in the way: the
// batch is not the one that was reviewed, or a publish, a discard or a backup
// restore owns the server, or the batch waits on another window. Staged config
// already reports each with the store's own reason as a failed precondition.
// Staged routing reports the same reason with the same code and text, and does
// not tell a caller to reload a batch that reloading cannot change.
func TestStageServerRoutingReportsWhyTheBatchRefused(t *testing.T) {
	activeOperation := func(kind string) func(*testing.T, *storage.Store, *storage.ServerUpdateBatch) (string, int64) {
		return func(t *testing.T, store *storage.Store, batch *storage.ServerUpdateBatch) (string, int64) {
			owner := batch.ServerID
			require.NoError(t, store.DB().Create(&storage.ServerOperation{
				ID: "op-" + kind, ServerID: batch.ServerID, RequestKey: "request-" + kind,
				Kind: kind, Phase: storage.ServerOperationExecuting, ActiveServer: &owner,
			}).Error)
			return batch.ID, batch.Revision
		}
	}
	stamp := func(column string) func(*testing.T, *storage.Store, *storage.ServerUpdateBatch) (string, int64) {
		return func(t *testing.T, store *storage.Store, batch *storage.ServerUpdateBatch) (string, int64) {
			require.NoError(t, store.DB().Model(&storage.ServerUpdateBatch{}).
				Where("id = ?", batch.ID).Update(column, time.Now().UTC()).Error)
			return batch.ID, batch.Revision
		}
	}
	cases := []struct {
		name string
		// arrange puts the refusal in place and returns the batch id and
		// revision the caller sends as the ones it reviewed.
		arrange func(*testing.T, *storage.Store, *storage.ServerUpdateBatch) (string, int64)
		// want is the whole refusal, with {batch} for the open batch's id.
		want string
		// stagedConfig is false where the store words the refusal for the
		// kind of change, so staged config has no identical text to compare.
		stagedConfig bool
	}{
		{name: "a backup restore owns the server", arrange: activeOperation("restore"),
			want: "staged update batch conflict: server operation op-restore (restore) is active; retry after it finishes or is resolved", stagedConfig: true},
		{name: "a publish owns the server", arrange: activeOperation("apply-batch"),
			want: "staged update batch conflict: server operation op-apply-batch (apply-batch) is active; retry after it finishes or is resolved", stagedConfig: true},
		{name: "a discard owns the server", arrange: activeOperation("discard-update-batch"),
			want: "staged update batch conflict: server operation op-discard-update-batch (discard-update-batch) is active; retry after it finishes or is resolved", stagedConfig: true},
		{name: "the batch is published and awaits cleanup", arrange: stamp("published_at"),
			want: "staged update batch conflict: open batch {batch} is already published and awaiting cleanup; retry after cleanup finishes", stagedConfig: true},
		{name: "the batch is sealed for a publication", arrange: stamp("sealed_at"),
			want: "staged update batch conflict: open batch {batch} is sealed for an active or incomplete publication; retry after it resolves", stagedConfig: true},
		{name: "another batch was reviewed", arrange: func(_ *testing.T, _ *storage.Store, batch *storage.ServerUpdateBatch) (string, int64) {
			return "reviewed-earlier", batch.Revision
		}, want: "staged update batch conflict: batch {batch} is not the reviewed batch reviewed-earlier", stagedConfig: true},
		{name: "the batch changed since it was reviewed", arrange: func(_ *testing.T, _ *storage.Store, batch *storage.ServerUpdateBatch) (string, int64) {
			return batch.ID, batch.Revision + 1
		}, want: "staged update batch conflict: batch {batch} changed since it was reviewed", stagedConfig: true},
		{name: "the batch waits on another window", arrange: func(t *testing.T, store *storage.Store, batch *storage.ServerUpdateBatch) (string, int64) {
			require.NoError(t, store.DB().Model(&storage.ServerUpdateBatch{}).
				Where("id = ?", batch.ID).Updates(map[string]any{"window": string(storage.UpdateWindowIdle), "idle_minutes": 10}).Error)
			return batch.ID, batch.Revision
		}, want: `staged update batch conflict: open batch {batch} has window "idle" (at <nil>, idle 10) with reviewed changes; refusing conflicting window "next_restart" (at <nil>, idle 0)`},
		{name: "the batch holds a config row with its own schedule", arrange: func(t *testing.T, store *storage.Store, batch *storage.ServerUpdateBatch) (string, int64) {
			require.NoError(t, store.DB().Create(&storage.StagedConfigChange{
				ID: "cron-row", ServerID: batch.ServerID, BatchID: batch.ID, Payload: `{"motd":"later"}`,
				ApplyMode: storage.StagedApplyScheduled, CronExpr: "0 4 * * *", Status: storage.StagedStatusStaged,
			}).Error)
			return batch.ID, batch.Revision
		}, want: "staged update batch conflict: open batch {batch} has an independently scheduled config row; apply or discard that config before staging routing changes"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			const serverID = "stage-refused"
			store := newRoutingRPCFixture(t, serverID, "play.example.com", "primary")
			createRoutingRPCListener(t, store, "primary", 25565)
			createRoutingRPCListener(t, store, "secondary", 25566)
			require.NoError(t, store.DB().Create(&storage.ServerConfig{ID: serverID, ServerID: serverID}).Error)
			batch := openRoutingRPCBatch(t, store, serverID)
			reviewedID, reviewedRevision := tc.arrange(t, store, batch)

			_, err := NewProxyService(store, nil, nil, nil, nil, nil, logger.New()).StageServerRouting(ctx, connect.NewRequest(&v1.StageServerRoutingRequest{
				ServerId:              serverID,
				ProxyHostname:         "play.example.com",
				ProxyListenerId:       "secondary",
				ExpectedBatchId:       reviewedID,
				ExpectedBatchRevision: reviewedRevision,
			}))
			var refusal *connect.Error
			require.ErrorAs(t, err, &refusal)
			assert.Equal(t, connect.CodeFailedPrecondition, refusal.Code())
			assert.ErrorIs(t, err, storage.ErrUpdateBatchConflict)
			assert.Equal(t, strings.ReplaceAll(tc.want, "{batch}", batch.ID), refusal.Message())

			if tc.stagedConfig {
				_, err = NewConfigService(store, &config.Config{}, nil, nil, logger.New()).UpdateServerConfig(ctx, connect.NewRequest(&v1.UpdateServerConfigRequest{
					ServerId:              serverID,
					Updates:               map[string]string{"motd": "later"},
					Stage:                 true,
					Window:                v1.ConfigApplyWindow_CONFIG_APPLY_WINDOW_NEXT_RESTART,
					ExpectedBatchId:       reviewedID,
					ExpectedBatchRevision: reviewedRevision,
				}))
				var sibling *connect.Error
				require.ErrorAs(t, err, &sibling)
				assert.Equal(t, sibling.Code(), refusal.Code(), "staged config reports this refusal as %s", sibling.Code())
				assert.Equal(t, sibling.Message(), refusal.Message())
			}

			rows, err := store.ListBatchRouting(ctx, batch.ID)
			require.NoError(t, err)
			assert.Empty(t, rows, "a refused stage records nothing")
		})
	}
}
