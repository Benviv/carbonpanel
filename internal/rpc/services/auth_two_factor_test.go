// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package services

import (
	"context"
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base32"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/athNdev/carbon-panel/internal/activity"
	"github.com/athNdev/carbon-panel/internal/auth"
	"github.com/athNdev/carbon-panel/internal/config"
	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/rbac"
	"github.com/athNdev/carbon-panel/pkg/logger"
	v1 "github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1"
)

const twoFactorTestPassword = "CorrectHorseBatteryStaple9!"

// testTOTPCode is an independent RFC 6238 implementation (SHA-1, six digits,
// 30-second steps), so these tests check the server against the standard
// rather than against itself.
func testTOTPCode(t *testing.T, secret string, at time.Time) string {
	t.Helper()
	key, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(secret)
	if err != nil {
		t.Fatalf("decode secret: %v", err)
	}
	var counter [8]byte
	binary.BigEndian.PutUint64(counter[:], uint64(at.Unix()/30))
	mac := hmac.New(sha1.New, key)
	mac.Write(counter[:])
	sum := mac.Sum(nil)
	offset := sum[len(sum)-1] & 0x0f
	return fmt.Sprintf("%06d", (binary.BigEndian.Uint32(sum[offset:offset+4])&0x7fffffff)%1_000_000)
}

// wrongTestCode returns a six-digit code that secret does not produce in any
// step the server accepts around now, so a refused-code test cannot pass by
// luck.
func wrongTestCode(t *testing.T, secret string) string {
	t.Helper()
	now := time.Now()
	accepted := map[string]bool{}
	for _, d := range []time.Duration{-time.Minute, -30 * time.Second, 0, 30 * time.Second, time.Minute} {
		accepted[testTOTPCode(t, secret, now.Add(d))] = true
	}
	for i := 0; ; i++ {
		if code := fmt.Sprintf("%06d", i); !accepted[code] {
			return code
		}
	}
}

type twoFactorServiceFixture struct {
	store   *storage.Store
	manager *auth.Manager
	auth    *AuthService
	users   *UserService
	user    *storage.User
}

func newTwoFactorServiceFixture(t *testing.T) *twoFactorServiceFixture {
	t.Helper()
	store := setupTestStore(t)
	t.Cleanup(func() { _ = store.Close() })
	enforcer, err := rbac.NewEnforcer(store.DB())
	if err != nil {
		t.Fatalf("NewEnforcer: %v", err)
	}
	if err := enforcer.SeedDefaultPolicies(false); err != nil {
		t.Fatalf("SeedDefaultPolicies: %v", err)
	}
	manager, err := auth.NewManager(store, enforcer, &config.AuthConfig{
		SessionTimeout: 3600,
		Local:          config.LocalConfig{Enabled: true},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	user, err := manager.CreateLocalUser(context.Background(), "otto", "", twoFactorTestPassword)
	if err != nil {
		t.Fatalf("CreateLocalUser: %v", err)
	}
	return &twoFactorServiceFixture{
		store:   store,
		manager: manager,
		auth:    NewAuthService(store, manager, enforcer, nil, logger.New()),
		users:   NewUserService(store, manager, logger.New()),
		user:    user,
	}
}

func (f *twoFactorServiceFixture) login(t *testing.T) *v1.LoginResponse {
	t.Helper()
	resp, err := f.auth.Login(context.Background(), connect.NewRequest(&v1.LoginRequest{Username: "otto", Password: twoFactorTestPassword}))
	if err != nil {
		t.Fatalf("Login: %v", err)
	}
	return resp.Msg
}

// sessionContext signs otto in with the password alone and returns the
// request context that session produces.
func (f *twoFactorServiceFixture) sessionContext(t *testing.T) context.Context {
	t.Helper()
	msg := f.login(t)
	if msg.Token == "" {
		t.Fatalf("Login returned no token: %+v", msg)
	}
	caller, err := f.manager.ValidateSession(context.Background(), msg.Token)
	if err != nil {
		t.Fatalf("ValidateSession: %v", err)
	}
	return auth.WithUser(context.Background(), caller)
}

// enable turns two-factor on for otto and returns the secret, recovery codes
// and the surviving session's context.
func (f *twoFactorServiceFixture) enable(t *testing.T) (string, []string, context.Context) {
	t.Helper()
	ctx := f.sessionContext(t)
	begin, err := f.auth.BeginTwoFactorEnrollment(ctx, connect.NewRequest(&v1.BeginTwoFactorEnrollmentRequest{Password: twoFactorTestPassword}))
	if err != nil {
		t.Fatalf("BeginTwoFactorEnrollment: %v", err)
	}
	confirm, err := f.auth.ConfirmTwoFactorEnrollment(ctx, connect.NewRequest(&v1.ConfirmTwoFactorEnrollmentRequest{
		TotpCode: testTOTPCode(t, begin.Msg.Secret, time.Now()),
	}))
	if err != nil {
		t.Fatalf("ConfirmTwoFactorEnrollment: %v", err)
	}
	return begin.Msg.Secret, confirm.Msg.RecoveryCodes, ctx
}

// nextCode returns a code for the following 30-second step: inside the drift
// window, and newer than the step the enrollment code spent.
func nextCode(t *testing.T, secret string) string {
	t.Helper()
	return testTOTPCode(t, secret, time.Now().Add(30*time.Second))
}

func requireCode(t *testing.T, err error, want connect.Code) {
	t.Helper()
	var cerr *connect.Error
	if !errors.As(err, &cerr) || cerr.Code() != want {
		t.Fatalf("error = %v, want code %v", err, want)
	}
}

// requireSecondFactorLoginRow asserts exactly one auth.login row records a
// two-factor sign-in with factor. The fixture's earlier password-only sign-in
// writes its own row without a factor.
func requireSecondFactorLoginRow(t *testing.T, f *twoFactorServiceFixture, factor string) {
	t.Helper()
	var matched []storage.ActivityLog
	for _, row := range adminAuditRows(t, f.store, activity.EventAuthLogin) {
		if _, ok := decodeAdminAuditProperties(t, row)["factor"]; ok {
			matched = append(matched, row)
		}
	}
	if len(matched) != 1 {
		t.Fatalf("two-factor auth.login rows = %d, want exactly one", len(matched))
	}
	row := matched[0]
	if row.ActorID != f.user.ID || row.ActorName != "otto" || row.SubjectID != f.user.ID {
		t.Fatalf("login row = %+v, want otto as actor and subject", row)
	}
	if got := decodeAdminAuditProperties(t, row)["factor"]; got != factor {
		t.Fatalf("login row factor = %v, want %s", got, factor)
	}
}

func TestTwoFactorSignInThroughAuthService(t *testing.T) {
	f := newTwoFactorServiceFixture(t)
	secret, _, _ := f.enable(t)

	login := f.login(t)
	if !login.SecondFactorRequired || login.SecondFactorChallenge == "" || login.SecondFactorExpiresAt == nil {
		t.Fatalf("Login = %+v, want a second-factor challenge", login)
	}
	if login.Token != "" || login.User != nil || login.ExpiresAt != nil {
		t.Fatalf("Login returned session fields alongside a challenge: %+v", login)
	}

	_, err := f.auth.VerifySecondFactor(context.Background(), connect.NewRequest(&v1.VerifySecondFactorRequest{
		Challenge: login.SecondFactorChallenge, TotpCode: "12345",
	}))
	requireCode(t, err, connect.CodeUnauthenticated)
	failed := adminAuditRows(t, f.store, activity.EventAuthLoginFailed)
	if len(failed) != 1 || failed[0].ActorName != "otto" || decodeAdminAuditProperties(t, failed[0])["factor"] != "totp" {
		t.Fatalf("failed second-factor audit rows = %+v, want one for otto with factor totp", failed)
	}

	resp, err := f.auth.VerifySecondFactor(context.Background(), connect.NewRequest(&v1.VerifySecondFactorRequest{
		Challenge: login.SecondFactorChallenge, TotpCode: nextCode(t, secret),
	}))
	if err != nil {
		t.Fatalf("VerifySecondFactor: %v", err)
	}
	if resp.Msg.Token == "" || resp.Msg.User.GetUsername() != "otto" || !resp.Msg.User.GetTwoFactorEnabled() {
		t.Fatalf("VerifySecondFactor = %+v, want otto's session", resp.Msg)
	}
	if resp.Msg.RecoveryCodeUsed || resp.Msg.RecoveryCodesRemaining == nil || *resp.Msg.RecoveryCodesRemaining != 10 {
		t.Fatalf("recovery fields = (%v, %v), want (false, 10)", resp.Msg.RecoveryCodeUsed, resp.Msg.RecoveryCodesRemaining)
	}
	if _, err := f.manager.ValidateSession(context.Background(), resp.Msg.Token); err != nil {
		t.Fatalf("issued session does not validate: %v", err)
	}
	requireSecondFactorLoginRow(t, f, "totp")
}

// TestVerifySecondFactorLeavesAnUnreadableCountUnset checks that a recovery
// code count that cannot be read after the session exists neither fails the
// sign-in nor reports zero codes.
func TestVerifySecondFactorLeavesAnUnreadableCountUnset(t *testing.T) {
	f := newTwoFactorServiceFixture(t)
	secret, _, _ := f.enable(t)
	challenge := f.login(t).SecondFactorChallenge
	if err := f.store.DB().Migrator().DropTable(&storage.UserRecoveryCode{}); err != nil {
		t.Fatal(err)
	}

	resp, err := f.auth.VerifySecondFactor(context.Background(), connect.NewRequest(&v1.VerifySecondFactorRequest{
		Challenge: challenge, TotpCode: nextCode(t, secret),
	}))
	if err != nil {
		t.Fatalf("VerifySecondFactor with an unreadable count: %v", err)
	}
	if resp.Msg.Token == "" {
		t.Fatal("no session issued")
	}
	if resp.Msg.RecoveryCodesRemaining != nil {
		t.Fatalf("recovery_codes_remaining = %d, want unset", *resp.Msg.RecoveryCodesRemaining)
	}
}

func TestVerifySecondFactorRecoveryCode(t *testing.T) {
	f := newTwoFactorServiceFixture(t)
	_, codes, _ := f.enable(t)

	resp, err := f.auth.VerifySecondFactor(context.Background(), connect.NewRequest(&v1.VerifySecondFactorRequest{
		Challenge: f.login(t).SecondFactorChallenge, RecoveryCode: strings.ToLower(codes[0]),
	}))
	if err != nil {
		t.Fatalf("VerifySecondFactor with a recovery code: %v", err)
	}
	if !resp.Msg.RecoveryCodeUsed || resp.Msg.RecoveryCodesRemaining == nil || *resp.Msg.RecoveryCodesRemaining != 9 {
		t.Fatalf("recovery fields = (%v, %v), want (true, 9)", resp.Msg.RecoveryCodeUsed, resp.Msg.RecoveryCodesRemaining)
	}
	requireSecondFactorLoginRow(t, f, "recovery_code")
}

func TestVerifySecondFactorValidatesRequestShape(t *testing.T) {
	f := newTwoFactorServiceFixture(t)
	for name, req := range map[string]*v1.VerifySecondFactorRequest{
		"no challenge": {TotpCode: "123456"},
		"no code":      {Challenge: "c"},
		"both codes":   {Challenge: "c", TotpCode: "123456", RecoveryCode: "AAAA-AAAA-AAAA-AAAA"},
	} {
		_, err := f.auth.VerifySecondFactor(context.Background(), connect.NewRequest(req))
		var cerr *connect.Error
		if !errors.As(err, &cerr) || cerr.Code() != connect.CodeInvalidArgument {
			t.Errorf("%s: error = %v, want InvalidArgument", name, err)
		}
	}
	_, err := f.auth.VerifySecondFactor(context.Background(), connect.NewRequest(&v1.VerifySecondFactorRequest{
		Challenge: "not-a-challenge", TotpCode: "123456",
	}))
	requireCode(t, err, connect.CodeFailedPrecondition)
}

// TestSecondFactorFailuresShareTheLoginThrottle proves wrong codes lock the
// account's password step, and that a correct password does not clear
// failures before the second factor is passed.
func TestSecondFactorFailuresShareTheLoginThrottle(t *testing.T) {
	f := newTwoFactorServiceFixture(t)
	secret, _, _ := f.enable(t)
	wrongCode := wrongTestCode(t, secret)

	wrongPassword := connect.NewRequest(&v1.LoginRequest{Username: "otto", Password: "wrong-password-1!"})
	for i := 0; i < 4; i++ {
		_, err := f.auth.Login(context.Background(), wrongPassword)
		requireCode(t, err, connect.CodeUnauthenticated)
	}
	// The correct password returns a challenge without resetting the four
	// failures above.
	challenge := f.login(t).SecondFactorChallenge
	_, err := f.auth.VerifySecondFactor(context.Background(), connect.NewRequest(&v1.VerifySecondFactorRequest{
		Challenge: challenge, TotpCode: wrongCode,
	}))
	if err == nil {
		t.Fatal("wrong code accepted")
	}
	_, err = f.auth.Login(context.Background(), connect.NewRequest(&v1.LoginRequest{Username: "otto", Password: twoFactorTestPassword}))
	requireCode(t, err, connect.CodeResourceExhausted)
	_, err = f.auth.VerifySecondFactor(context.Background(), connect.NewRequest(&v1.VerifySecondFactorRequest{
		Challenge: challenge, TotpCode: wrongCode,
	}))
	requireCode(t, err, connect.CodeResourceExhausted)
}

func TestTwoFactorManagementNeedsALocalPasswordSession(t *testing.T) {
	f := newTwoFactorServiceFixture(t)
	session := auth.GetUserFromContext(f.sessionContext(t))

	callers := map[string]context.Context{
		"api token": auth.WithUser(context.Background(), &auth.AuthenticatedUser{
			ID: f.user.ID, Username: "otto", Provider: "local",
		}),
		"oidc session": auth.WithUser(context.Background(), &auth.AuthenticatedUser{
			ID: f.user.ID, Username: "otto", Provider: "local", SessionID: session.SessionID, SessionProvider: "oidc",
		}),
	}
	for name, ctx := range callers {
		_, err := f.auth.BeginTwoFactorEnrollment(ctx, connect.NewRequest(&v1.BeginTwoFactorEnrollmentRequest{Password: twoFactorTestPassword}))
		var cerr *connect.Error
		if !errors.As(err, &cerr) || cerr.Code() != connect.CodePermissionDenied {
			t.Errorf("%s: BeginTwoFactorEnrollment = %v, want PermissionDenied", name, err)
		}
		status, err := f.auth.GetTwoFactorStatus(ctx, connect.NewRequest(&v1.GetTwoFactorStatusRequest{}))
		if err != nil || status.Msg.CanManage {
			t.Errorf("%s: GetTwoFactorStatus = (%+v, %v), want can_manage false", name, status, err)
		}
	}
	_, err := f.auth.BeginTwoFactorEnrollment(context.Background(), connect.NewRequest(&v1.BeginTwoFactorEnrollmentRequest{Password: twoFactorTestPassword}))
	requireCode(t, err, connect.CodeUnauthenticated)

	status, err := f.auth.GetTwoFactorStatus(auth.WithUser(context.Background(), session), connect.NewRequest(&v1.GetTwoFactorStatusRequest{}))
	if err != nil || !status.Msg.CanManage || status.Msg.Enabled {
		t.Fatalf("local session status = (%+v, %v), want can_manage true and not enabled", status, err)
	}
}

func TestTwoFactorManagementWritesAuditRowsWithoutSecrets(t *testing.T) {
	f := newTwoFactorServiceFixture(t)
	secret, codes, ctx := f.enable(t)

	enableRow := requireAuditRowForActor(t, f.store, activity.EventTwoFactorEnable, "user", f.user.ID, f.user.ID, "otto")
	if props := decodeAdminAuditProperties(t, enableRow); props["recovery_codes_issued"] != float64(10) {
		t.Fatalf("enable properties = %v, want recovery_codes_issued 10", props)
	}

	_, err := f.auth.RegenerateRecoveryCodes(ctx, connect.NewRequest(&v1.RegenerateRecoveryCodesRequest{
		Password: twoFactorTestPassword, TotpCode: nextCode(t, secret),
	}))
	if err != nil {
		t.Fatalf("RegenerateRecoveryCodes: %v", err)
	}
	requireAuditRowForActor(t, f.store, activity.EventTwoFactorRecoveryCodesRegenerate, "user", f.user.ID, f.user.ID, "otto")

	_, err = f.auth.DisableTwoFactor(ctx, connect.NewRequest(&v1.DisableTwoFactorRequest{
		Password: twoFactorTestPassword, RecoveryCode: codes[0],
	}))
	requireCode(t, err, connect.CodePermissionDenied) // replaced by the regeneration
	_, err = f.auth.DisableTwoFactor(ctx, connect.NewRequest(&v1.DisableTwoFactorRequest{
		Password: "wrong-password-1!", TotpCode: "000000",
	}))
	requireCode(t, err, connect.CodePermissionDenied)

	var rows []storage.ActivityLog
	if err := f.store.DB().Where("subject_id = ?", f.user.ID).Find(&rows).Error; err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		for _, secretText := range append([]string{secret}, codes...) {
			if strings.Contains(row.Properties, secretText) {
				t.Fatalf("audit row %s leaked secret material: %s", row.Event, row.Properties)
			}
		}
	}
	if got := adminAuditRows(t, f.store, activity.EventTwoFactorDisable); len(got) != 0 {
		t.Fatalf("refused disables wrote %d audit rows", len(got))
	}
}

func TestTwoFactorStateIsVisibleToUserAndAdministrators(t *testing.T) {
	f := newTwoFactorServiceFixture(t)
	_, _, ctx := f.enable(t)

	current, err := f.auth.GetCurrentUser(ctx, connect.NewRequest(&v1.GetCurrentUserRequest{}))
	if err != nil || !current.Msg.User.GetTwoFactorEnabled() {
		t.Fatalf("GetCurrentUser = (%+v, %v), want two_factor_enabled", current, err)
	}
	listed, err := f.users.ListUsers(adminAuditActor(), connect.NewRequest(&v1.ListUsersRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	for _, u := range listed.Msg.Users {
		if u.Id == f.user.ID && !u.TwoFactorEnabled {
			t.Fatal("ListUsers does not report otto's two-factor state")
		}
	}
}

func TestResetUserTwoFactorWritesAuditRow(t *testing.T) {
	f := newTwoFactorServiceFixture(t)

	_, err := f.users.ResetUserTwoFactor(adminAuditActor(), connect.NewRequest(&v1.ResetUserTwoFactorRequest{Id: f.user.ID}))
	requireCode(t, err, connect.CodeFailedPrecondition) // nothing to reset yet
	_, err = f.users.ResetUserTwoFactor(adminAuditActor(), connect.NewRequest(&v1.ResetUserTwoFactorRequest{Id: "missing"}))
	requireCode(t, err, connect.CodeNotFound)

	_, _, ottoCtx := f.enable(t)
	_, err = f.users.ResetUserTwoFactor(ottoCtx, connect.NewRequest(&v1.ResetUserTwoFactorRequest{Id: f.user.ID}))
	requireCode(t, err, connect.CodeFailedPrecondition) // own account goes through DisableTwoFactor
	if got := adminAuditRows(t, f.store, activity.EventUserTwoFactorReset); len(got) != 0 {
		t.Fatalf("refused resets wrote %d audit rows", len(got))
	}

	if _, err := f.users.ResetUserTwoFactor(adminAuditActor(), connect.NewRequest(&v1.ResetUserTwoFactorRequest{Id: f.user.ID})); err != nil {
		t.Fatalf("ResetUserTwoFactor: %v", err)
	}
	row := requireOneAdminAuditRow(t, f.store, activity.EventUserTwoFactorReset, "user", f.user.ID)
	// Exactly the username: no secret, code or session detail is recorded.
	if row.Properties != `{"username":"otto"}` {
		t.Fatalf("reset properties = %s, want only the username", row.Properties)
	}
	var sessions int64
	f.store.DB().Model(&storage.Session{}).Where("user_id = ?", f.user.ID).Count(&sessions)
	if sessions != 0 {
		t.Fatalf("%d sessions survived the reset", sessions)
	}
	if msg := f.login(t); msg.SecondFactorRequired || msg.Token == "" {
		t.Fatalf("Login after reset = %+v, want a session from the password alone", msg)
	}
}
