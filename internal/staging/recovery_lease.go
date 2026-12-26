// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package staging

import (
	"context"
	"sync"
	"time"

	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/module"
)

// recoveryLeaseTimeout bounds the durable phase read that decides whether a
// failed attempt still owes an APPLYING recovery.
const recoveryLeaseTimeout = 5 * time.Second

// retainedRecoveryLeases keeps the exclusive staged-publication claim of a
// server whose publication attempt ended with an APPLYING recovery snapshot.
// Direct panel writes and archive exports take the same internal/module gate,
// so keeping this claim refuses them until the retry resolves the snapshot.
var retainedRecoveryLeases = struct {
	sync.Mutex
	byServer map[string]*module.StagedPublication
}{byServer: make(map[string]*module.StagedPublication)}

// acquireRecoveryLease re-adopts a publication claim retained for a pending
// recovery, or takes a fresh non-waiting claim. adopted reports whether an
// existing claim was reused so callers re-retain it if batch lookup fails.
func acquireRecoveryLease(serverID string) (*module.StagedPublication, bool, error) {
	retainedRecoveryLeases.Lock()
	lease := retainedRecoveryLeases.byServer[serverID]
	delete(retainedRecoveryLeases.byServer, serverID)
	retainedRecoveryLeases.Unlock()
	if lease != nil {
		return lease, true, nil
	}
	lease, err := module.TryBeginServerStagedPublication(serverID)
	return lease, false, err
}

// BeginRestoreDataPath gives a backup restore the server's exclusive
// publication claim while it replaces the data. A claim kept for a pending
// recovery is adopted, and end keeps it again, so the writes it refuses stay
// refused after the restore as they were before it. Otherwise the claim is a
// fresh non-waiting one and end releases it. Only the first call of end acts.
func BeginRestoreDataPath(serverID string) (end func(), err error) {
	claim, adopted, err := acquireRecoveryLease(serverID)
	if err != nil {
		return nil, err
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			if adopted {
				retainRecoveryLease(serverID, claim)
				return
			}
			claim.Release()
		})
	}, nil
}

// retainRecoveryLease keeps an exclusive publication claim after a failed
// attempt so ordinary writes stay refused until the recorded recovery resolves.
func retainRecoveryLease(serverID string, lease *module.StagedPublication) {
	if lease == nil {
		return
	}
	retainedRecoveryLeases.Lock()
	previous := retainedRecoveryLeases.byServer[serverID]
	retainedRecoveryLeases.byServer[serverID] = lease
	retainedRecoveryLeases.Unlock()
	if previous != nil && previous != lease {
		previous.Release()
	}
}

// publicationRecoveryPending reports whether the durable record still proves
// live writes may have started. Only the APPLYING phase does. A failed read
// fails closed (returns true) so ordinary writes stay refused. Callers that
// re-adopted a retained lease must also re-retain it if batchID could not be
// determined because OpenUpdateBatch failed.
func publicationRecoveryPending(ctx context.Context, store *storage.Store, batchID string) bool {
	if store == nil || batchID == "" {
		return false
	}
	readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), recoveryLeaseTimeout)
	defer cancel()
	record, err := store.GetUpdatePublication(readCtx, batchID)
	if err != nil {
		return true
	}
	return record != nil && record.Phase == storage.PublicationApplying
}
