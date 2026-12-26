// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package staging

import (
	"context"
	"testing"

	"github.com/athNdev/carbon-panel/internal/module"
	"github.com/stretchr/testify/require"
)

// TestPublicationRecoveryPendingFailsClosedOnReadError is the regression for
// the recovery lease failing open. A failed durable phase read cannot prove the
// phase is not APPLYING; releasing the exclusive lease then would let an
// ordinary save land under a snapshot a retry may still restore.
func TestPublicationRecoveryPendingFailsClosedOnReadError(t *testing.T) {
	ctx := context.Background()
	store, _ := newStageStore(t)

	applying, err := store.BeginUpdatePublication(ctx, "lease-applying", "server-applying", "baseline")
	require.NoError(t, err)
	require.NoError(t, store.RecordUpdatePublicationSnapshot(ctx, applying.BatchID, applying.Attempt, "[]"))
	require.NoError(t, store.RecordUpdatePublicationApplying(ctx, applying.BatchID, applying.Attempt))
	require.True(t, publicationRecoveryPending(ctx, store, applying.BatchID), "APPLYING still owes a restore")

	prepared, err := store.BeginUpdatePublication(ctx, "lease-prepared", "server-prepared", "baseline")
	require.NoError(t, err)
	require.NoError(t, store.RecordUpdatePublicationSnapshot(ctx, prepared.BatchID, prepared.Attempt, "[]"))
	require.False(t, publicationRecoveryPending(ctx, store, prepared.BatchID),
		"prepared proves no live write began, so the lease may be released")

	require.NoError(t, store.DB().Exec(`ALTER TABLE server_update_publications RENAME TO server_update_publications_offline`).Error)
	t.Cleanup(func() {
		_ = store.DB().Exec(`ALTER TABLE server_update_publications_offline RENAME TO server_update_publications`).Error
	})
	require.True(t, publicationRecoveryPending(ctx, store, applying.BatchID),
		"an unreadable phase record must retain the lease instead of failing open")
}

// TestRetainedRecoveryLeaseKeepsOrdinaryWritesOut proves the retained lease is
// the actual write exclusion the fail-closed decision protects.
func TestRetainedRecoveryLeaseKeepsOrdinaryWritesOut(t *testing.T) {
	const serverID = "lease-retained"
	release := func() {
		if adopted, _, err := acquireRecoveryLease(serverID); err == nil && adopted != nil {
			adopted.Release()
		}
	}
	lease, err := module.TryBeginServerStagedPublication(serverID)
	require.NoError(t, err)
	retainRecoveryLease(serverID, lease)
	t.Cleanup(release)

	shared, err := module.TryBeginServerDataWrite(serverID)
	require.Error(t, err, "a retained recovery lease must refuse ordinary writes")
	require.Nil(t, shared)

	release()
	shared, err = module.TryBeginServerDataWrite(serverID)
	require.NoError(t, err, "resolving the recovery must release the exclusion")
	require.NotNil(t, shared)
	shared.Release()
}

// TestRestoreDataPathAdoptsAKeptClaimAndKeepsItAgain covers a backup restore on
// a server whose publication claim is kept for a recovery. The restore is not
// refused by the kept claim, and when it ends the claim is kept as it was. A
// second call of end changes nothing, also after the recovery has been resolved.
func TestRestoreDataPathAdoptsAKeptClaimAndKeepsItAgain(t *testing.T) {
	const serverID = "lease-restore-adopts"
	t.Cleanup(func() { clearRetainedRecoveryLease(serverID) })
	refused := func() error {
		write, err := module.TryBeginServerDataWrite(serverID)
		if err == nil {
			write.Release()
		}
		return err
	}
	lease, err := module.TryBeginServerStagedPublication(serverID)
	require.NoError(t, err)
	retainRecoveryLease(serverID, lease)

	end, err := BeginRestoreDataPath(serverID)
	require.NoError(t, err, "a kept claim must not refuse the restore")
	require.ErrorIs(t, refused(), module.ErrStagedPublication, "while the restore replaces the data")
	end()
	require.ErrorIs(t, refused(), module.ErrStagedPublication, "the claim must be kept again after the restore")

	resolved, adopted, err := acquireRecoveryLease(serverID)
	require.NoError(t, err)
	require.True(t, adopted, "the recovery must find the claim the restore put back")
	resolved.Release()
	end()
	require.NoError(t, refused(), "a second end must not keep a claim the recovery released")
	fresh, adopted, err := acquireRecoveryLease(serverID)
	require.NoError(t, err)
	require.False(t, adopted, "a second end must not put the released claim back")
	fresh.Release()
}

// TestRestoreDataPathTakesAndReleasesAFreshClaim covers a server with no kept
// claim: a write in flight refuses the restore, the restore refuses a write
// while it holds the path, and its end lets writes back in.
func TestRestoreDataPathTakesAndReleasesAFreshClaim(t *testing.T) {
	const serverID = "lease-restore-fresh"
	t.Cleanup(func() { clearRetainedRecoveryLease(serverID) })
	write, err := module.TryBeginServerDataWrite(serverID)
	require.NoError(t, err)
	_, err = BeginRestoreDataPath(serverID)
	require.ErrorIs(t, err, module.ErrServerDataWrite)
	write.Release()

	end, err := BeginRestoreDataPath(serverID)
	require.NoError(t, err)
	_, err = module.TryBeginServerDataWrite(serverID)
	require.ErrorIs(t, err, module.ErrStagedPublication)
	end()
	write, err = module.TryBeginServerDataWrite(serverID)
	require.NoError(t, err, "the end of the restore must release a claim it took itself")
	write.Release()
	unkept, adopted, err := acquireRecoveryLease(serverID)
	require.NoError(t, err)
	require.False(t, adopted, "a claim the restore took itself must not be kept")
	unkept.Release()
}
