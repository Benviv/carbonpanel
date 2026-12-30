// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package operation

import (
	"context"
	"time"

	"github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/docker"
	"github.com/athNdev/carbon-panel/pkg/logger"
)

// BackupReviewStore is the journal subset that finishes interrupted backups
// while the panel is in use. *db.Store satisfies it.
type BackupReviewStore interface {
	ReviewStore
	CheckServerOperationBinding(ctx context.Context, id, phase string, binding db.ServerBinding) error
	NoteActiveServerOperation(ctx context.Context, id, detail string) error
}

// RetryInterruptedBackups finishes the backups that ResumeInterruptedBackups had
// to leave locked, by the same rules: save-on for a running container, then the
// release. It runs while the panel is in use, so it only ever looks at the given
// ids and does not send save-on while something else can have turned saves off.
// A server's tasks are refused while save-on is sent, so a console that hangs is
// left alone for ten times as long as the last pass took.
func RetryInterruptedBackups(ctx context.Context, store BackupReviewStore, observer Observer, saves SaveResumer, log *logger.Logger, ids []string, every time.Duration) {
	next := make(map[string]time.Time, len(ids))
	RetryEvery(ctx, ids, every, func(ctx context.Context, pending []string) []string {
		var still []string
		for _, id := range pending {
			started := time.Now()
			if started.Before(next[id]) {
				still = append(still, id)
				continue
			}
			if retryBackup(ctx, store, observer, saves, log, id) {
				still = append(still, id)
				next[id] = time.Now().Add(10 * time.Since(started))
			}
		}
		return still
	})
}

// retryBackup reports whether the backup has to be tried again. A pass that
// proved nothing writes no note: a note renews the row's age, and an operator is
// offered to resolve the operation only when it is old enough.
func retryBackup(ctx context.Context, store BackupReviewStore, observer Observer, saves SaveResumer, log *logger.Logger, id string) bool {
	op, err := store.GetServerOperation(ctx, id)
	if err != nil || op == nil {
		return true
	}
	if op.ActiveServer == nil {
		return false
	}
	verdict := bindingReview(ctx, store, *op)
	if verdict.changed {
		if verdict.unreadable {
			return true
		}
		detail := bindingHeldDetail(*op, verdict.reason)
		if err := store.NoteActiveServerOperation(ctx, op.ID, detail); err != nil {
			return true
		}
		if log != nil {
			log.Error("Interrupted backup %s for server %s stays locked: %s", op.ID, op.ServerID, detail)
		}
		return false
	}
	observed, err := observer.Observe(ctx, op.ServerID, op.ContainerID)
	if err != nil {
		return true
	}
	binding, err := acceptAnswer(ctx, *op, verdict.binding, observed)
	if err != nil || observed.Paused {
		// A frozen server keeps its saves off, so it is not a stopped one.
		return true
	}
	if observed.Running {
		// A backup holds the transition from before its save-off until its
		// save-on. With it held here, and the operation still active, none runs.
		transition, err := docker.TryBeginServerTransition(op.ServerID)
		if err != nil {
			return true
		}
		defer transition.Release()
		// A modpack task turns saves off for its snapshot without a transition,
		// and a script can do so itself. Neither runs until this is over, also
		// if an operator resolves the operation meanwhile.
		end, err := BeginDataReplacement(op.ServerID)
		if err != nil {
			return true
		}
		defer end()
		if err := store.CheckServerOperationBinding(ctx, op.ID, op.Phase, binding); err != nil {
			return true
		}
		if err := saves.ResumeWorldSaves(ctx, op.ServerID); err != nil {
			if log != nil {
				log.Warn("Interrupted backup %s for server %s stays locked: %v", op.ID, op.ServerID, err)
			}
			return true
		}
	}
	detail := recoveryDetail(op.Kind, observed)
	if err := store.RecoverServerOperation(ctx, op.ID, op.Phase, detail, binding); err != nil {
		if log != nil {
			log.Error("Interrupted backup %s for server %s still requires review: %v", op.ID, op.ServerID, err)
		}
		return true
	}
	if log != nil {
		log.Warn("Recovered interrupted backup %s for server %s: %s", op.ID, op.ServerID, detail)
	}
	return false
}
