// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package rpc

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"connectrpc.com/connect"

	"github.com/athNdev/carbon-panel/internal/rbac"
	v1 "github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1"
)

func registerSendCommandGuardHandler(mux *http.ServeMux, srv *Server) {
	handler := connect.NewUnaryHandler(
		"/carbonpanel.v1.ServerService/SendCommand",
		func(_ context.Context, _ *connect.Request[v1.SendCommandRequest]) (*connect.Response[v1.SendCommandResponse], error) {
			// Stand-in for the backup guard in services.ServerService.SendCommand:
			// reaching this point means RBAC admitted the caller.
			return nil, connect.NewError(connect.CodeFailedPrecondition,
				errors.New(`backup backup-1 owns server "Command audit"; world saves stay off until the backup finishes`))
		},
		connect.WithInterceptors(srv.authInterceptor()),
	)
	mux.Handle("/carbonpanel.v1.ServerService/SendCommand", handler)
}

func callSendCommandGuard(t *testing.T, ts *httptest.Server, bearer, serverID string) *connect.Error {
	t.Helper()
	client := connect.NewClient[v1.SendCommandRequest, v1.SendCommandResponse](
		http.DefaultClient,
		ts.URL+"/carbonpanel.v1.ServerService/SendCommand",
	)
	req := connect.NewRequest(&v1.SendCommandRequest{Id: serverID, Command: "save-on"})
	if bearer != "" {
		req.Header().Set("Authorization", "Bearer "+bearer)
	}
	if _, err := client.CallUnary(context.Background(), req); err != nil {
		connErr, ok := err.(*connect.Error)
		if !ok {
			t.Fatalf("expected a *connect.Error, got %T: %v", err, err)
		}
		return connErr
	}
	return nil
}

// TestSendCommandBackupGuardKeepsAuthorization pins the OSS-358 boundary: the
// backup refusal is a precondition for a permitted operator, and an operator
// without servers:command on that server still gets the existing auth error
// instead of learning why the command was refused.
func TestSendCommandBackupGuardKeepsAuthorization(t *testing.T) {
	srv, ts := buildHarness(t, false /* anonymousAccess */, false, nil, false)
	mux := ts.Config.Handler.(*http.ServeMux)
	registerSendCommandGuardHandler(mux, srv)

	bearer := seedScopedToken(t, srv.store, srv.enforcer, "scoped-command-operator", []rbac.Permission{
		{Resource: rbac.ResourceServers, Action: rbac.ActionCommand, ObjectID: "srv-command"},
	})

	t.Run("permitted operator reaches the backup precondition", func(t *testing.T) {
		err := callSendCommandGuard(t, ts, bearer, "srv-command")
		if err == nil {
			t.Fatal("expected the backup precondition")
		}
		if err.Code() != connect.CodeFailedPrecondition {
			t.Fatalf("expected failed_precondition, got %v (%v)", err.Code(), err)
		}
	})

	t.Run("unpermitted operator still gets the auth error", func(t *testing.T) {
		err := callSendCommandGuard(t, ts, bearer, "srv-theirs")
		if err == nil {
			t.Fatal("cross-server SendCommand was allowed")
		}
		if err.Code() != connect.CodePermissionDenied {
			t.Fatalf("expected permission_denied, got %v (%v)", err.Code(), err)
		}
	})
}
