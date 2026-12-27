// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package db

import (
	"context"
	"errors"
	"testing"
	"time"
)

func beginTestDisposition(t *testing.T, store *Store, serverID, mode string, port int) *ServerDisposition {
	t.Helper()
	row, err := store.BeginServerDisposition(context.Background(), &ServerDisposition{
		ServerID: serverID, Name: serverID, NodeID: "node", DataPath: "/data/" + serverID,
		Port: port, Mode: mode,
	})
	if err != nil {
		t.Fatal(err)
	}
	return row
}

// A pending row has done nothing to the world yet, so it takes any mode, also
// one that keeps less.
func TestBeginServerDispositionPendingRowTakesAChangedMode(t *testing.T) {
	for _, tc := range []struct{ first, retried string }{
		{DispositionDelete, DispositionKeepData},
		{DispositionDetach, DispositionDelete},
	} {
		t.Run(tc.first+" then "+tc.retried, func(t *testing.T) {
			store := newTestStore(t)
			defer func() { _ = store.Close() }()
			first := beginTestDisposition(t, store, "pending", tc.first, 25565)
			if first.Phase != DispositionPending || first.WorldRemoved {
				t.Fatalf("new row = phase %s world removed %v, want pending and false", first.Phase, first.WorldRemoved)
			}

			retry := beginTestDisposition(t, store, "pending", tc.retried, 25566)
			if retry.ID != first.ID {
				t.Fatalf("retry began row %s, want the unfinished row %s", retry.ID, first.ID)
			}
			if retry.Mode != tc.retried || retry.Phase != DispositionPending || retry.Port != 25566 {
				t.Fatalf("retry = mode %s phase %s port %d, want %s pending 25566", retry.Mode, retry.Phase, retry.Port, tc.retried)
			}
			stored, err := store.LatestServerDisposition(context.Background(), "pending")
			if err != nil || stored == nil || stored.Mode != tc.retried {
				t.Fatalf("stored row = %+v %v, want mode %s", stored, err, tc.retried)
			}
		})
	}
}

// Once the world outcome is recorded, a retry can make the row keep more and
// never less.
func TestBeginServerDispositionRetryCanOnlyKeepMoreOnceTheWorldOutcomeIsRecorded(t *testing.T) {
	for _, tc := range []struct {
		recorded, retried, want string
		worldRemoved            bool
	}{
		{DispositionKeepData, DispositionDelete, DispositionKeepData, false},
		{DispositionDetach, DispositionDelete, DispositionDetach, false},
		{DispositionDetach, DispositionKeepData, DispositionDetach, false},
		{DispositionDelete, DispositionDelete, DispositionDelete, true},
		{DispositionDelete, DispositionKeepData, DispositionKeepData, true},
		{DispositionDelete, DispositionDetach, DispositionDetach, true},
		{DispositionKeepData, DispositionDetach, DispositionDetach, false},
	} {
		t.Run(tc.recorded+" then "+tc.retried, func(t *testing.T) {
			store := newTestStore(t)
			defer func() { _ = store.Close() }()
			ctx := context.Background()
			first := beginTestDisposition(t, store, "recorded", tc.recorded, 25565)
			if err := store.RecordServerDispositionData(ctx, first.ID, tc.worldRemoved); err != nil {
				t.Fatal(err)
			}

			retry := beginTestDisposition(t, store, "recorded", tc.retried, 25566)
			if retry.ID != first.ID {
				t.Fatalf("retry began row %s, want the unfinished row %s", retry.ID, first.ID)
			}
			if retry.Mode != tc.want || retry.Phase != DispositionDataSettled || retry.WorldRemoved != tc.worldRemoved {
				t.Fatalf("retry = mode %s phase %s world removed %v, want %s data_settled %v",
					retry.Mode, retry.Phase, retry.WorldRemoved, tc.want, tc.worldRemoved)
			}
			// The rest of the row still follows the server as it is now.
			if retry.Port != 25566 {
				t.Fatalf("retry port = %d, want 25566", retry.Port)
			}
			stored, err := store.LatestServerDisposition(ctx, "recorded")
			if err != nil || stored == nil || stored.Mode != tc.want || stored.WorldRemoved != tc.worldRemoved {
				t.Fatalf("stored row = %+v %v, want mode %s world removed %v", stored, err, tc.want, tc.worldRemoved)
			}
		})
	}
}

func TestRecordServerDispositionDataRefusesAnUnknownRow(t *testing.T) {
	store := newTestStore(t)
	defer func() { _ = store.Close() }()
	if err := store.RecordServerDispositionData(context.Background(), "no-such-row", true); err == nil {
		t.Fatal("recorded the world outcome of a row that does not exist")
	}
}

func TestRecordServerDispositionDataReportsAFailedWrite(t *testing.T) {
	store := newTestStore(t)
	defer func() { _ = store.Close() }()
	row := beginTestDisposition(t, store, "failed-write", DispositionDelete, 25565)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := store.RecordServerDispositionData(ctx, row.ID, true); !errors.Is(err, context.Canceled) {
		t.Fatalf("write on an ended context = %v, want the context's error", err)
	}
}

func TestRecordServerDispositionDataStampsTheRow(t *testing.T) {
	store := newTestStore(t)
	defer func() { _ = store.Close() }()
	ctx := context.Background()
	row := beginTestDisposition(t, store, "stamped", DispositionDelete, 25565)
	old := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := store.DB().Model(&ServerDisposition{}).Where("id = ?", row.ID).Update("updated_at", old).Error; err != nil {
		t.Fatal(err)
	}
	if err := store.RecordServerDispositionData(ctx, row.ID, true); err != nil {
		t.Fatal(err)
	}
	stored, err := store.LatestServerDisposition(ctx, "stamped")
	if err != nil || stored == nil || !stored.UpdatedAt.After(old) {
		t.Fatalf("stored row = %+v %v, want it stamped at this write", stored, err)
	}
}

// A schema upgrade adds the column to rows that were written without it.
func TestServerDispositionWithoutTheWorldOutcomeReadsAsNotRemoved(t *testing.T) {
	store := newTestStore(t)
	defer func() { _ = store.Close() }()
	ctx := context.Background()
	first := beginTestDisposition(t, store, "old-row", DispositionDelete, 25565)
	if err := store.SetServerDispositionPhase(ctx, first.ID, DispositionDataSettled); err != nil {
		t.Fatal(err)
	}
	if err := store.DB().Exec(`UPDATE server_dispositions SET world_removed = NULL WHERE id = ?`, first.ID).Error; err != nil {
		t.Fatal(err)
	}

	rows, err := store.ListUnsettledDispositions(ctx)
	if err != nil || len(rows) != 1 || rows[0].WorldRemoved {
		t.Fatalf("unsettled rows = %+v %v, want one that does not record the world removed", rows, err)
	}
	retry := beginTestDisposition(t, store, "old-row", DispositionDelete, 25565)
	if retry.ID != first.ID || retry.WorldRemoved {
		t.Fatalf("retry = row %s world removed %v, want row %s and false", retry.ID, retry.WorldRemoved, first.ID)
	}
}
