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

// TestMountedRestoreSetsItsWriteDeadline calls a restore through the handlers
// that the panel mounts. The archive is missing, so it ends early. A caller
// without permission must not get a request without a limit.
func TestMountedRestoreSetsItsWriteDeadline(t *testing.T) {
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
	restoreAs := func(role string) *deadlineRecorder {
		r := httptest.NewRequest(http.MethodPost, carbonpanelv1connect.BackupServiceRestoreBackupProcedure, strings.NewReader(`{"id":"b-deadline"}`))
		r.Header.Set("Content-Type", "application/json")
		r = r.WithContext(auth.WithUser(ctx, &auth.AuthenticatedUser{ID: "u", Username: "u", Roles: []string{role}}))
		w := &deadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
		securityHeaders(mux, false).ServeHTTP(w, r)
		return w
	}

	w := restoreAs("admin")
	if !strings.Contains(w.Body.String(), "backup archive not found") {
		t.Fatalf("response = %d %s; want the missing archive", w.Code, w.Body)
	}
	if len(w.deadlines) != 2 || !w.deadlines[0].IsZero() || w.deadlines[1].Before(time.Now()) {
		t.Fatalf("write deadlines = %v; want none for the work, and then one for the answer", w.deadlines)
	}

	w = restoreAs("nobody")
	if w.Code != http.StatusForbidden || len(w.deadlines) != 0 {
		t.Fatalf("without permission: %d, write deadlines %v; want 403 and none set", w.Code, w.deadlines)
	}
}
