// SPDX-License-Identifier: MIT AND MPL-2.0
// This file includes DiscoPanel material under the MIT License,
// Copyright (c) 2025 Nicholas W. Heyer. The MIT license text is in LICENSE
// and still applies to that inherited material.
// Maintainer changes are licensed under the Mozilla Public License, v. 2.0.
// If a copy of the MPL was not distributed with this file, You can obtain
// one at https://mozilla.org/MPL/2.0/.

package command

import (
	"context"
	"errors"
	"fmt"
	"strings"

	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/docker"
)

// ErrSaveGuardCheckFailed wraps a journal read failure inside the save-command
// guard. Callers map it to an internal error rather than a precondition: the
// command was neither dispatched nor refused on purpose.
var ErrSaveGuardCheckFailed = errors.New("could not verify whether a backup owns the server")

// SaveCommandGuard holds the per-server lifecycle transition after a
// saves-enabling console command passed the backup journal check. Callers hold
// it across dispatch so a backup cannot start between the check and delivery,
// and release it afterwards.
type SaveCommandGuard struct {
	release func()
}

// Release gives the transition back. It is safe on a nil guard and idempotent
// through the underlying transition lease.
func (g *SaveCommandGuard) Release() {
	if g != nil && g.release != nil {
		g.release()
	}
}

// HoldSaveCommandGuard is the one guard both console entry points use (the
// gRPC ServerService handler and the WebSocket hub). It is a no-op for commands
// that do not enable world saves, so ordinary console traffic pays nothing.
//
// For a saves-enabling command it claims the same lifecycle transition
// internal/scheduler/backup.go holds for a backup's whole run, then reads the
// operation journal. An active backup journal row is a refusal. Any other
// transition holder is a refusal too: the operator must retry.
//
// The scheduler's own resume path is deliberately not routed through here; it
// calls command.Sender directly, so the backup can still turn saves back on
// while it holds the transition.
func HoldSaveCommandGuard(ctx context.Context, store *storage.Store, server *storage.Server, consoleCommand string) (*SaveCommandGuard, error) {
	if !EnablesWorldSaves(consoleCommand) {
		return nil, nil
	}

	transition, claimErr := docker.TryBeginServerTransition(server.ID)
	if claimErr != nil {
		backup, journalErr := activeBackupOperation(ctx, store, server.ID)
		if journalErr == nil && backup != nil {
			return nil, backupOwnsServerError(server.Name, backup.ID)
		}
		return nil, fmt.Errorf("another lifecycle operation is in progress for server %q; retry when it finishes: %w", server.Name, claimErr)
	}

	backup, journalErr := activeBackupOperation(ctx, store, server.ID)
	if journalErr != nil {
		transition.Release()
		return nil, fmt.Errorf("%w %q: %w", ErrSaveGuardCheckFailed, server.Name, journalErr)
	}
	if backup != nil {
		transition.Release()
		return nil, backupOwnsServerError(server.Name, backup.ID)
	}

	return &SaveCommandGuard{release: transition.Release}, nil
}

// EnablesWorldSaves reports whether a console command turns world saving back
// on. The leading slash is accepted because the web console passes it through
// to rcon-cli; internal whitespace and case are normalized; a multi-line
// payload is guarded if any line enables saves, so a newline cannot smuggle one
// past a single-line match.
//
// A command that reaches save-on through `execute ... run` is treated as
// enabling saves too: the console source has permission level 4, so
// `execute run save-on` is a working invocation that an exact-match check would
// otherwise miss. A datapack `function` may still hide one; that cannot be
// resolved here and is documented as out of scope on the issue.
func EnablesWorldSaves(consoleCommand string) bool {
	for _, line := range strings.Split(consoleCommand, "\n") {
		normalized := normalizeConsoleCommand(line)
		if normalized == "save-on" || normalized == "save on" {
			return true
		}
		if target, ok := executedCommand(normalized); ok && EnablesWorldSaves(target) {
			return true
		}
	}
	return false
}

func normalizeConsoleCommand(line string) string {
	normalized := strings.ToLower(strings.Join(strings.Fields(line), " "))
	normalized = strings.TrimPrefix(normalized, "/")
	return strings.TrimSpace(normalized)
}

// executedCommand returns the command after `execute ... run`, if the line is
// an execute invocation that actually runs a nested command. Recursion in
// EnablesWorldSaves handles nested execute forms.
func executedCommand(normalized string) (string, bool) {
	rest, ok := strings.CutPrefix(normalized, "execute ")
	if !ok {
		return "", false
	}
	if target, ok := strings.CutPrefix(rest, "run "); ok {
		return target, true
	}
	const runSeparator = " run "
	idx := strings.Index(rest, runSeparator)
	if idx < 0 {
		return "", false
	}
	return rest[idx+len(runSeparator):], true
}

// activeBackupOperation returns the backup journal row that currently owns the
// server, if any. Reading the journal is the database half of the guard; the
// lifecycle transition is the in-process half.
func activeBackupOperation(ctx context.Context, store *storage.Store, serverID string) (*storage.ServerOperation, error) {
	ops, err := store.ListActiveServerOperations(ctx)
	if err != nil {
		return nil, err
	}
	for i := range ops {
		if ops[i].ServerID == serverID && ops[i].Kind == "backup" && ops[i].ActiveServer != nil {
			return &ops[i], nil
		}
	}
	return nil, nil
}

// backupOwnsServerError is the operator-facing refusal while a backup journal
// row owns the server. It names the backup and states the save state. Both
// console entry points render this exact text.
func backupOwnsServerError(serverName, backupID string) error {
	return fmt.Errorf("backup %s owns server %q; world saves stay off until the backup finishes", backupID, serverName)
}
