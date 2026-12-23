// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package services

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"connectrpc.com/connect"
	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/routingpatch"
	"github.com/athNdev/carbon-panel/pkg/logger"
	v1 "github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// unpublishableHostnames are names the restart path refuses to publish.
var unpublishableHostnames = map[string]string{
	"underscore":      "new_name.example.com",
	"empty label":     "play..example.com",
	"trailing dot":    "play.example.com.",
	"leading hyphen":  "-play.example.com",
	"trailing hyphen": "play-.example.com",
	"port":            "play.example.com:25565",
	"path":            "play.example.com/a",
	"tab":             "play\texample.com",
	"non-ASCII":       "spiél.example.com",
	"long label":      strings.Repeat("a", 64) + ".example.com",
	"long name":       strings.Repeat("a.", 127) + "com",
}

// newHostnameRuleFixture stores one stopped server on the primary listener,
// with a second listener to move it to and an open next-restart batch.
func newHostnameRuleFixture(t *testing.T, hostname string) (*ProxyService, *storage.Store, *storage.ServerUpdateBatch) {
	t.Helper()
	store := newRoutingRPCFixture(t, "srv", hostname, "primary")
	createRoutingRPCListener(t, store, "primary", 25565)
	createRoutingRPCListener(t, store, "secondary", 25566)
	batch := openRoutingRPCBatch(t, store, "srv")
	return NewProxyService(store, nil, nil, nil, nil, nil, logger.New()), store, batch
}

func requireStoredRouting(t *testing.T, store *storage.Store, hostname, listenerID string) {
	t.Helper()
	live, err := store.GetServer(context.Background(), "srv")
	require.NoError(t, err)
	assert.Equal(t, hostname, live.ProxyHostname)
	assert.Equal(t, listenerID, live.ProxyListenerID)
}

// Scheduling must refuse whatever the restart path would refuse to publish;
// otherwise it reports success for a change that then blocks the restart.
func TestStageServerRoutingRefusesUnpublishableHostname(t *testing.T) {
	ctx := context.Background()
	for name, hostname := range unpublishableHostnames {
		t.Run(name, func(t *testing.T) {
			payload, err := json.Marshal(map[string]string{
				routingpatch.FieldHostname: hostname, routingpatch.FieldListenerID: "secondary",
			})
			require.NoError(t, err)
			_, err = routingpatch.FromMap(string(payload))
			require.Error(t, err, "the restart path accepts %q", hostname)

			svc, store, batch := newHostnameRuleFixture(t, "play.example.com")
			_, err = svc.StageServerRouting(ctx, connect.NewRequest(&v1.StageServerRoutingRequest{
				ServerId: "srv", ProxyHostname: hostname, ProxyListenerId: "secondary",
				ExpectedBatchId: batch.ID, ExpectedBatchRevision: batch.Revision,
			}))
			require.Error(t, err)
			assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))

			rows, err := store.ListBatchRouting(ctx, batch.ID)
			require.NoError(t, err)
			assert.Empty(t, rows)
			requireStoredRouting(t, store, "play.example.com", "primary")
		})
	}
}

// The live save applies the same rule to a hostname it is asked to set.
func TestUpdateServerRoutingRefusesUnpublishableHostname(t *testing.T) {
	ctx := context.Background()
	for name, hostname := range unpublishableHostnames {
		t.Run(name, func(t *testing.T) {
			svc, store, _ := newHostnameRuleFixture(t, "play.example.com")
			_, err := svc.UpdateServerRouting(ctx, connect.NewRequest(&v1.UpdateServerRoutingRequest{
				ServerId: "srv", ProxyHostname: hostname, ProxyListenerId: "primary",
			}))
			require.Error(t, err)
			assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
			requireStoredRouting(t, store, "play.example.com", "primary")
		})
	}
}

// A server may already store a hostname the rule refuses, and one with an
// underscore still routes. A live save that leaves the name alone, renames it
// or clears it still succeeds.
func TestUpdateServerRoutingKeepsStoredUnpublishableHostname(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name, stored, hostname, listenerID string
		wantHostname, wantListenerID       string
	}{
		{"move listener", "old_name.example.com", "old_name.example.com", "secondary", "old_name.example.com", "secondary"},
		{"move listener, stored in mixed case", "Old_Name.example.com", "Old_Name.example.com", "secondary", "old_name.example.com", "secondary"},
		{"rename", "old_name.example.com", "new-name.example.com", "primary", "new-name.example.com", "primary"},
		{"clear", "old_name.example.com", "", "", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, store, _ := newHostnameRuleFixture(t, tc.stored)
			_, err := svc.UpdateServerRouting(ctx, connect.NewRequest(&v1.UpdateServerRoutingRequest{
				ServerId: "srv", ProxyHostname: tc.hostname, ProxyListenerId: tc.listenerID,
			}))
			require.NoError(t, err)
			requireStoredRouting(t, store, tc.wantHostname, tc.wantListenerID)
		})
	}
}

// The restart path validates the hostname in a scheduled item even when only
// the listener moves, so keeping a stored name does not make it schedulable.
// Clearing it does not carry the name and stays schedulable.
func TestStageServerRoutingWithStoredUnpublishableHostname(t *testing.T) {
	ctx := context.Background()
	stage := func(svc *ProxyService, batchID, hostname, listenerID string) error {
		_, err := svc.StageServerRouting(ctx, connect.NewRequest(&v1.StageServerRoutingRequest{
			ServerId: "srv", ProxyHostname: hostname, ProxyListenerId: listenerID, ExpectedBatchId: batchID,
		}))
		return err
	}

	svc, store, batch := newHostnameRuleFixture(t, "old_name.example.com")
	err := stage(svc, batch.ID, "old_name.example.com", "secondary")
	require.Error(t, err)
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
	rows, err := store.ListBatchRouting(ctx, batch.ID)
	require.NoError(t, err)
	assert.Empty(t, rows)

	require.NoError(t, stage(svc, batch.ID, "", ""))
	rows, err = store.ListBatchRouting(ctx, batch.ID)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	_, err = routingpatch.FromMap(rows[0].Payload)
	assert.NoError(t, err, "the restart path must be able to publish what was staged")
}
