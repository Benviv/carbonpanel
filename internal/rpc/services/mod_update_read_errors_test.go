// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package services

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/athNdev/carbon-panel/internal/activity"
	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/module"
	"github.com/athNdev/carbon-panel/pkg/logger"
	v1 "github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1"
)

// atServerRead runs then once, just before the n-th query on the servers
// table, and counts every query on it. The reads before that one see the
// database as it is, so the handler gets as far as the read under test.
func atServerRead(t *testing.T, store *storage.Store, n int32, then func(tx *gorm.DB)) *atomic.Int32 {
	t.Helper()
	var reads atomic.Int32
	require.NoError(t, store.DB().Callback().Query().Before("gorm:query").Register("test:at-server-read", func(tx *gorm.DB) {
		if tx.Statement.Table == "servers" && reads.Add(1) == n {
			then(tx)
		}
	}))
	return &reads
}

// newReviewedUpdateFixture stores a stopped server with one installed mod that
// has an update, and returns the service that stages it.
func newReviewedUpdateFixture(t *testing.T, id string) (*ModService, *storage.Store, *storage.Server, *logger.Logger) {
	t.Helper()
	store, server, um := newContentStageFixture(t, id, storage.StatusStopped)
	mods := filepath.Join(server.DataPath, "mods")
	require.NoError(t, os.MkdirAll(mods, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(mods, "mod.jar"), []byte("installed"), 0o600))
	log := logger.New()
	svc := NewModService(store, nil, um, log)
	svc.SetModUpdateLookup(newPreviewFixture())
	svc.SetModCandidateFetcher(&modUpdateFetchFixture{data: []byte("next")})
	return svc, store, server, log
}

func failedReadLogLines(log *logger.Logger) []string {
	var lines []string
	for _, line := range log.GetRecentLogs() {
		if strings.Contains(line, "Failed to get ") {
			lines = append(lines, line)
		}
	}
	return lines
}

// reviewedUpdateAuditErrors returns what the audit lines of refused reviewed
// updates recorded as the error.
func reviewedUpdateAuditErrors(t *testing.T, store *storage.Store, serverID string) []string {
	t.Helper()
	var rows []storage.ActivityLog
	require.NoError(t, store.DB().Where("event = ? AND subject_id = ?", activity.EventModUpdate, serverID).Find(&rows).Error)
	var recorded []string
	for _, row := range rows {
		var props map[string]any
		require.NoError(t, json.Unmarshal([]byte(row.Properties), &props))
		if text, ok := props["error"].(string); ok {
			recorded = append(recorded, text)
		}
	}
	return recorded
}

// stagingJournalErrors returns what the journal recorded for the staging
// operations of a server that failed.
func stagingJournalErrors(t *testing.T, store *storage.Store, serverID string) []string {
	t.Helper()
	operations, err := store.ListRecentServerOperations(context.Background(), serverID, 10)
	require.NoError(t, err)
	var recorded []string
	for _, op := range operations {
		if op.Kind == "stage-mod-updates" && op.Phase == storage.ServerOperationFailed {
			recorded = append(recorded, op.LastError)
		}
	}
	return recorded
}

// stagingReads are the two reads that staging makes of the server row with
// the store's GetServer. In a reviewed update they follow the read of
// UpdateMod, and in a scheduled run the read of the policy: staging reads the
// row when it begins, and once more when it holds the journal, just before it
// writes. The store reads the row again when it admits each staged file, and
// reports a failure there as the outcome of that file: no case here gets that
// far.
var stagingReads = []struct {
	name string
	n    int32
}{
	{name: "the read of staging", n: 2},
	{name: "the read under the journal", n: 3},
}

const stagingReadUnderJournal int32 = 3

// TestReviewedModUpdateReportsAFailedServerReadOfStaging covers the two reads
// in stagingReads, after UpdateMod has read the server. Either can fail when
// the first did not. Only a row that is gone is "not found", a
// finished request keeps its code, and a database failure is logged with its
// cause and answered without it. None of these is an invalid argument: the
// caller sent nothing wrong.
func TestReviewedModUpdateReportsAFailedServerReadOfStaging(t *testing.T) {
	const cause = "database is locked"
	cases := []struct {
		name string
		// fail breaks one read. It gets the context's cancel and the server.
		fail     func(t *testing.T, tx *gorm.DB, store *storage.Store, serverID string, cancel context.CancelFunc)
		code     connect.Code
		text     string
		audit    string
		journal  string
		wantLogs bool
	}{
		{
			name: "server deleted before the read",
			fail: func(t *testing.T, _ *gorm.DB, store *storage.Store, serverID string, _ context.CancelFunc) {
				require.NoError(t, store.DB().Session(&gorm.Session{NewDB: true}).Exec("DELETE FROM servers WHERE id = ?", serverID).Error)
			},
			code: connect.CodeNotFound, text: "server not found", audit: "not_found: server not found",
			journal: "reload server before staging: server not found",
		},
		{
			name: "database error",
			fail: func(_ *testing.T, tx *gorm.DB, _ *storage.Store, _ string, _ context.CancelFunc) {
				_ = tx.AddError(errors.New(cause))
			},
			code: connect.CodeInternal, text: "failed to get server", audit: "internal: failed to get server",
			journal: "reload server before staging: " + cause, wantLogs: true,
		},
		{
			name: "cancelled",
			fail: func(_ *testing.T, tx *gorm.DB, _ *storage.Store, _ string, _ context.CancelFunc) {
				_ = tx.AddError(context.Canceled)
			},
			code: connect.CodeCanceled, text: "context canceled", audit: "canceled: context canceled",
			journal: "reload server before staging: context canceled",
		},
		{
			name: "deadline exceeded",
			fail: func(_ *testing.T, tx *gorm.DB, _ *storage.Store, _ string, _ context.CancelFunc) {
				_ = tx.AddError(context.DeadlineExceeded)
			},
			code: connect.CodeDeadlineExceeded, text: "context deadline exceeded", audit: "deadline_exceeded: context deadline exceeded",
			journal: "reload server before staging: context deadline exceeded",
		},
		{
			// The database driver ends a query that its context cut short
			// with an error of its own.
			name: "cancelled while the read runs",
			fail: func(_ *testing.T, tx *gorm.DB, _ *storage.Store, _ string, cancel context.CancelFunc) {
				cancel()
				_ = tx.AddError(errors.New("interrupted (9)"))
			},
			code: connect.CodeCanceled, text: "context canceled", audit: "canceled: context canceled",
			journal: "reload server before staging: interrupted (9)",
		},
	}
	for _, read := range stagingReads {
		for _, tc := range cases {
			t.Run(read.name+"/"+tc.name, func(t *testing.T) {
				svc, store, server, log := newReviewedUpdateFixture(t, "reviewed-read")
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				count := atServerRead(t, store, read.n, func(tx *gorm.DB) { tc.fail(t, tx, store, server.ID, cancel) })

				_, err := svc.UpdateMod(ctx, connect.NewRequest(modUpdateRequest(server.ID, installedModDigest("installed"))))

				require.Error(t, err)
				require.Equal(t, read.n, count.Load(), "staging stops at the read that failed")
				require.Equal(t, tc.code, connect.CodeOf(err), "got: %v", err)
				var answered *connect.Error
				require.ErrorAs(t, err, &answered)
				require.Equal(t, tc.text, answered.Message())
				require.NotContains(t, err.Error(), cause, "the cause of a database failure is not sent to the caller")
				require.Equal(t, []string{tc.audit}, reviewedUpdateAuditErrors(t, store, server.ID),
					"the audit line records the answer the caller got")
				if read.n == stagingReadUnderJournal {
					require.Equal(t, []string{tc.journal}, stagingJournalErrors(t, store, server.ID),
						"the journal keeps the cause of the failed operation")
				} else {
					require.Empty(t, stagingJournalErrors(t, store, server.ID), "nothing was journaled yet")
				}
				lines := failedReadLogLines(log)
				if !tc.wantLogs {
					require.Empty(t, lines, "only a failure of the store is logged as one")
					return
				}
				require.Len(t, lines, 1)
				require.True(t, strings.HasSuffix(lines[0], "ERROR: Failed to get server: "+cause), "log line: %s", lines[0])
			})
		}
	}
}

// A refused data write is the other answer that staging gives by itself. It
// reaches the caller as it is.
func TestReviewedModUpdateKeepsTheAnswerOfARefusedDataWrite(t *testing.T) {
	svc, _, server, _ := newReviewedUpdateFixture(t, "reviewed-refused-write")
	claim, err := module.TryBeginServerStagedPublication(server.ID)
	require.NoError(t, err)
	t.Cleanup(claim.Release)

	_, err = svc.UpdateMod(context.Background(), connect.NewRequest(modUpdateRequest(server.ID, installedModDigest("installed"))))

	require.Equal(t, connect.CodeAborted, connect.CodeOf(err), "got: %v", err)
	require.ErrorIs(t, err, module.ErrStagedPublication)
}

// Staging answers an unknown server as the handlers do, and a request without
// selections keeps its answer.
func TestReviewedModUpdateKeepsItsOtherRefusals(t *testing.T) {
	svc, _, server, _ := newReviewedUpdateFixture(t, "reviewed-refusals")
	selection := modUpdateRequest(server.ID, installedModDigest("installed")).GetUpdateSelections()

	_, _, _, err := svc.stageReviewedModUpdates(context.Background(), "missing-server", selection,
		v1.ConfigApplyWindow_CONFIG_APPLY_WINDOW_NEXT_RESTART, 0, 0)
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(err), "got: %v", err)

	_, _, _, err = svc.stageReviewedModUpdates(context.Background(), server.ID, nil,
		v1.ConfigApplyWindow_CONFIG_APPLY_WINDOW_NEXT_RESTART, 0, 0)
	require.EqualError(t, err, "no mod updates selected")
}

// The scheduled policy reads the server itself and then stages through the
// same code. A failed read at any of the three is still an error of the run,
// which is what the scheduler retries, and none reports it as a server that
// does not exist. What the report counts beside the error is not changed and
// not asserted, apart from nothing being staged.
func TestScheduledModUpdateReportsAFailedServerRead(t *testing.T) {
	const cause = "database is locked"
	for _, read := range append([]struct {
		name string
		n    int32
	}{{name: "the read of the policy", n: 1}}, stagingReads...) {
		t.Run(read.name, func(t *testing.T) {
			svc, store, server, log := newReviewedUpdateFixture(t, "scheduled-read")
			count := atServerRead(t, store, read.n, func(tx *gorm.DB) { _ = tx.AddError(errors.New(cause)) })

			report, err := svc.StageAvailableUpdates(context.Background(), server.ID, storage.ModUpdateTaskConfig{Enabled: true})

			require.Error(t, err, "the run fails, so the scheduler may retry it")
			require.Equal(t, read.n, count.Load(), "the policy's read, then the reads of staging")
			require.Zero(t, report.Staged)
			require.Empty(t, report.BatchID)
			require.Equal(t, connect.CodeInternal, connect.CodeOf(err), "got: %v", err)
			require.Equal(t, "internal: failed to get server", err.Error())
			lines := failedReadLogLines(log)
			require.Len(t, lines, 1)
			require.True(t, strings.HasSuffix(lines[0], "ERROR: Failed to get server: "+cause), "log line: %s", lines[0])
		})
	}
}

// The policy's own read tells a server that is gone and a run that was
// stopped while it read from a read that failed, and logs neither.
func TestScheduledModUpdateReportsAMissingServerAndAStoppedRun(t *testing.T) {
	svc, store, server, log := newReviewedUpdateFixture(t, "scheduled-policy-read")
	cfg := storage.ModUpdateTaskConfig{Enabled: true}

	_, err := svc.StageAvailableUpdates(context.Background(), "absent", cfg)
	require.EqualError(t, err, "not_found: server not found")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	count := atServerRead(t, store, 1, func(tx *gorm.DB) {
		cancel()
		_ = tx.AddError(errors.New("interrupted (9)"))
	})
	_, err = svc.StageAvailableUpdates(ctx, server.ID, cfg)
	require.EqualError(t, err, "canceled: context canceled")
	require.Equal(t, int32(1), count.Load(), "the run stops at the read that failed")
	require.Empty(t, failedReadLogLines(log))
}
