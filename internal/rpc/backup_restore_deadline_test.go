// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package rpc

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/athNdev/carbon-panel/internal/auth"
	"github.com/athNdev/carbon-panel/internal/config"
	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/rbac"
	"github.com/athNdev/carbon-panel/pkg/logger"
	"github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1/carbonpanelv1connect"
)

type deadlineRecorder struct {
	*httptest.ResponseRecorder
	deadlines []time.Time
}

func (d *deadlineRecorder) SetWriteDeadline(deadline time.Time) error {
	d.deadlines = append(d.deadlines, deadline)
	return nil
}

// TestMountedBackupAndRestoreSetTheirWriteDeadline calls a backup and a restore
// through the handlers that the panel mounts. This panel has no backup runner and
// the archive is missing, so both end early. A caller without permission must not
// get a request without a limit.
func TestMountedBackupAndRestoreSetTheirWriteDeadline(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	enforcer, err := rbac.NewEnforcer(store.DB())
	if err != nil {
		t.Fatal(err)
	}
	if err := enforcer.SeedDefaultPolicies(false); err != nil {
		t.Fatal(err)
	}
	if err := store.CreateServer(ctx, &storage.Server{ID: "srv-deadline", Name: "deadline", NodeID: "local", DataPath: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	if err := store.CreateBackupRecord(ctx, &storage.BackupRecord{ID: "b-deadline", ServerID: "srv-deadline", Path: "missing.zip", Status: "complete"}); err != nil {
		t.Fatal(err)
	}
	s := &Server{store: store, enforcer: enforcer, config: &config.Config{}, log: logger.New()}
	mux := http.NewServeMux()
	s.registerServices(mux, nil)
	callAs := func(role, procedure, body string) *deadlineRecorder {
		r := httptest.NewRequest(http.MethodPost, procedure, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r = r.WithContext(auth.WithUser(ctx, &auth.AuthenticatedUser{ID: "u", Username: "u", Roles: []string{role}}))
		w := &deadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
		securityHeaders(mux, false).ServeHTTP(w, r)
		return w
	}

	for _, tc := range []struct{ procedure, body, ends string }{
		{carbonpanelv1connect.BackupServiceCreateBackupProcedure, `{"serverId":"srv-deadline"}`, "backup runner is not configured"},
		{carbonpanelv1connect.BackupServiceRestoreBackupProcedure, `{"id":"b-deadline"}`, "backup archive not found"},
	} {
		w := callAs("admin", tc.procedure, tc.body)
		if !strings.Contains(w.Body.String(), tc.ends) {
			t.Fatalf("%s = %d %s; want %q", tc.procedure, w.Code, w.Body, tc.ends)
		}
		if len(w.deadlines) != 2 || !w.deadlines[0].IsZero() || w.deadlines[1].Before(time.Now()) {
			t.Fatalf("%s: write deadlines = %v; want none for the work, and then one for the answer", tc.procedure, w.deadlines)
		}
		w = callAs("nobody", tc.procedure, tc.body)
		if w.Code != http.StatusForbidden || len(w.deadlines) != 0 {
			t.Fatalf("%s without permission: %d, write deadlines %v; want 403 and none set", tc.procedure, w.Code, w.deadlines)
		}
	}
}
