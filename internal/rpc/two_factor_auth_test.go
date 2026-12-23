// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package rpc

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"connectrpc.com/connect"
	"github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1/carbonpanelv1connect"
)

var twoFactorSelfServiceProcedures = []string{
	carbonpanelv1connect.AuthServiceGetTwoFactorStatusProcedure,
	carbonpanelv1connect.AuthServiceBeginTwoFactorEnrollmentProcedure,
	carbonpanelv1connect.AuthServiceConfirmTwoFactorEnrollmentProcedure,
	carbonpanelv1connect.AuthServiceDisableTwoFactorProcedure,
	carbonpanelv1connect.AuthServiceRegenerateRecoveryCodesProcedure,
}

// twoFactorHarness mounts the two-factor procedures behind the real
// interceptor, on the same store and enforcer as buildHarness.
func twoFactorHarness(t *testing.T, anonymousAccess bool) *httptest.Server {
	t.Helper()
	srv, _ := buildHarness(t, anonymousAccess, false, nil, false)
	mux := http.NewServeMux()
	registerEcho(mux, srv, carbonpanelv1connect.AuthServiceVerifySecondFactorProcedure)
	registerEcho(mux, srv, carbonpanelv1connect.UserServiceResetUserTwoFactorProcedure)
	for _, procedure := range twoFactorSelfServiceProcedures {
		registerEcho(mux, srv, procedure)
	}
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	return ts
}

func TestAuthInterceptor_VerifySecondFactorIsPublic(t *testing.T) {
	ts := twoFactorHarness(t, false)

	// The caller has no session yet: the challenge in the body is the proof.
	if connErr := callEcho(t, ts, carbonpanelv1connect.AuthServiceVerifySecondFactorProcedure, ""); connErr != nil {
		t.Fatalf("VerifySecondFactor must be reachable without a session, got %v", connErr)
	}
}

func TestAuthInterceptor_TwoFactorSelfServiceNeedsAuthentication(t *testing.T) {
	ts := twoFactorHarness(t, false)

	for _, procedure := range twoFactorSelfServiceProcedures {
		connErr := callEcho(t, ts, procedure, "")
		if connErr == nil {
			t.Fatalf("%s succeeded without authentication", procedure)
		}
		if connErr.Code() != connect.CodeUnauthenticated {
			t.Errorf("%s: expected CodeUnauthenticated, got %v (%v)", procedure, connErr.Code(), connErr)
		}
	}
}

func TestAuthInterceptor_ResetUserTwoFactorNeedsUsersUpdate(t *testing.T) {
	// The seeded anonymous role can read servers but cannot update users.
	ts := twoFactorHarness(t, true)

	connErr := callEcho(t, ts, carbonpanelv1connect.UserServiceResetUserTwoFactorProcedure, "")
	if connErr == nil {
		t.Fatal("ResetUserTwoFactor succeeded for a role without users:update")
	}
	if connErr.Code() != connect.CodePermissionDenied {
		t.Errorf("expected CodePermissionDenied, got %v (%v)", connErr.Code(), connErr)
	}
}
