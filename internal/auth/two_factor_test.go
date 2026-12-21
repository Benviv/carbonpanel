// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package auth

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/athNdev/carbon-panel/internal/db"
)

// twoFactorFixture is a manager on a fake clock with one local user.
type twoFactorFixture struct {
	m      *Manager
	store  *db.Store
	userID string
	now    time.Time
}

func newTwoFactorFixture(t *testing.T) *twoFactorFixture {
	t.Helper()
	m, store := newTestManager(t, testAuthConfig())
	f := &twoFactorFixture{m: m, store: store, now: time.Unix(1_800_000_000, 0)}
	m.now = func() time.Time { return f.now }
	f.userID = mustLocalUser(t, m, "tess")
	return f
}

// advance moves the fake clock forward.
func (f *twoFactorFixture) advance(d time.Duration) { f.now = f.now.Add(d) }

// code returns the authenticator code for secret at the fake clock's time.
func (f *twoFactorFixture) code(t *testing.T, secret string) string {
	t.Helper()
	key, err := totpEncoding.DecodeString(secret)
	if err != nil {
		t.Fatalf("decode secret: %v", err)
	}
	return totpCodeAt(key, totpStep(f.now))
}

// wrongCode returns a six-digit code that no step accepted at the fake clock's
// time produces for secret, so a test of a refused code cannot pass by luck.
func (f *twoFactorFixture) wrongCode(t *testing.T, secret string) string {
	t.Helper()
	for i := 0; i < 1000; i++ {
		code := fmt.Sprintf("%06d", i)
		if _, ok := matchTOTP(secret, code, f.now); !ok {
			return code
		}
	}
	t.Fatal("no wrong code found")
	return ""
}

// session signs tess in with only a password (two-factor off) and returns
// the caller identity a request with that session carries.
func (f *twoFactorFixture) session(t *testing.T) (*AuthenticatedUser, string) {
	t.Helper()
	token := mustLogin(t, f.m, "tess", testPassword)
	caller, err := f.m.ValidateSession(context.Background(), token)
	if err != nil {
		t.Fatalf("ValidateSession: %v", err)
	}
	return caller, token
}

// enable turns on two-factor for tess and returns the secret, recovery codes
// and the caller whose session survived enrollment.
func (f *twoFactorFixture) enable(t *testing.T) (string, []string, *AuthenticatedUser) {
	t.Helper()
	caller, _ := f.session(t)
	enrollment, err := f.m.BeginTwoFactorEnrollment(context.Background(), caller, testPassword)
	if err != nil {
		t.Fatalf("BeginTwoFactorEnrollment: %v", err)
	}
	codes, err := f.m.ConfirmTwoFactorEnrollment(context.Background(), caller, f.code(t, enrollment.Secret))
	if err != nil {
		t.Fatalf("ConfirmTwoFactorEnrollment: %v", err)
	}
	// The enrollment code's step is now spent; later sign-ins use a new one.
	f.advance(totpPeriodSecs * time.Second)
	return enrollment.Secret, codes, caller
}

// challenge signs tess in with the password and returns the challenge.
func (f *twoFactorFixture) challenge(t *testing.T) string {
	t.Helper()
	user, _, token, _, err := f.m.Login(context.Background(), "tess", testPassword)
	var required *SecondFactorRequiredError
	if !errors.As(err, &required) {
		t.Fatalf("Login error = %v, want SecondFactorRequiredError", err)
	}
	if user != nil || token != "" {
		t.Fatalf("Login returned user %v / token %q alongside a challenge", user, token)
	}
	if required.Challenge == "" || !required.ExpiresAt.Equal(f.now.Add(secondFactorChallengeTTL)) {
		t.Fatalf("challenge %+v, want a value expiring %v", required, f.now.Add(secondFactorChallengeTTL))
	}
	return required.Challenge
}

func (f *twoFactorFixture) sessionCount(t *testing.T) int64 {
	t.Helper()
	var n int64
	if err := f.store.DB().Model(&db.Session{}).Where("user_id = ?", f.userID).Count(&n).Error; err != nil {
		t.Fatal(err)
	}
	return n
}

func TestTwoFactorLoginIssuesNoSessionUntilVerified(t *testing.T) {
	f := newTwoFactorFixture(t)
	secret, _, _ := f.enable(t)
	before := f.sessionCount(t)

	challenge := f.challenge(t)
	if got := f.sessionCount(t); got != before {
		t.Fatalf("sessions after password step = %d, want %d: a challenge must not create a session", got, before)
	}

	signIn, err := f.m.VerifySecondFactor(context.Background(), challenge, f.code(t, secret), "")
	if err != nil {
		t.Fatalf("VerifySecondFactor: %v", err)
	}
	if signIn.RecoveryCodeUsed || signIn.User.ID != f.userID {
		t.Fatalf("sign-in = %+v, want tess by authenticator code", signIn)
	}
	caller, err := f.m.ValidateSession(context.Background(), signIn.Token)
	if err != nil || caller.SessionProvider != "local" {
		t.Fatalf("issued session validates as (%+v, %v), want a local session", caller, err)
	}

	if _, err := f.m.VerifySecondFactor(context.Background(), challenge, f.code(t, secret), ""); !errors.Is(err, ErrSecondFactorChallengeInvalid) {
		t.Fatalf("reusing a completed challenge = %v, want ErrSecondFactorChallengeInvalid", err)
	}
}

func TestTwoFactorWrongPasswordStillLooksLikeWrongPassword(t *testing.T) {
	f := newTwoFactorFixture(t)
	f.enable(t)
	if _, _, _, _, err := f.m.Login(context.Background(), "tess", testPassword2); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("wrong password with two-factor on = %v, want ErrInvalidCredentials and no challenge", err)
	}
}

func TestTwoFactorCodeCannotBeReplayed(t *testing.T) {
	f := newTwoFactorFixture(t)
	secret, _, _ := f.enable(t)
	code := f.code(t, secret)

	if _, err := f.m.VerifySecondFactor(context.Background(), f.challenge(t), code, ""); err != nil {
		t.Fatalf("first use: %v", err)
	}
	// Same code, same 30-second step, fresh challenge: refused.
	if _, err := f.m.VerifySecondFactor(context.Background(), f.challenge(t), code, ""); !errors.Is(err, ErrSecondFactorInvalid) {
		t.Fatalf("replayed code = %v, want ErrSecondFactorInvalid", err)
	}
	// A code from the step before the one already used is also refused,
	// even though it is inside the drift window.
	key, _ := totpEncoding.DecodeString(secret)
	older := totpCodeAt(key, totpStep(f.now)-1)
	if _, err := f.m.VerifySecondFactor(context.Background(), f.challenge(t), older, ""); !errors.Is(err, ErrSecondFactorInvalid) {
		t.Fatalf("older step after a newer one = %v, want ErrSecondFactorInvalid", err)
	}
	f.advance(totpPeriodSecs * time.Second)
	if _, err := f.m.VerifySecondFactor(context.Background(), f.challenge(t), f.code(t, secret), ""); err != nil {
		t.Fatalf("next step's code: %v", err)
	}
}

func TestTwoFactorChallengeAttemptsAndExpiry(t *testing.T) {
	f := newTwoFactorFixture(t)
	secret, _, _ := f.enable(t)

	challenge := f.challenge(t)
	for i := 0; i < secondFactorChallengeAttempts; i++ {
		if _, err := f.m.VerifySecondFactor(context.Background(), challenge, f.wrongCode(t, secret), ""); err == nil {
			t.Fatal("a wrong code was accepted")
		}
	}
	if _, err := f.m.VerifySecondFactor(context.Background(), challenge, f.code(t, secret), ""); !errors.Is(err, ErrSecondFactorChallengeInvalid) {
		t.Fatalf("correct code after %d wrong ones = %v, want the challenge discarded", secondFactorChallengeAttempts, err)
	}

	expiring := f.challenge(t)
	f.advance(secondFactorChallengeTTL)
	if _, ok := f.m.SecondFactorChallengeUsername(expiring); ok {
		t.Fatal("an expired challenge still resolves to a username")
	}
	if _, err := f.m.VerifySecondFactor(context.Background(), expiring, f.code(t, secret), ""); !errors.Is(err, ErrSecondFactorChallengeInvalid) {
		t.Fatalf("expired challenge = %v, want ErrSecondFactorChallengeInvalid", err)
	}
}

func TestTwoFactorNewPasswordStepReplacesEarlierChallenge(t *testing.T) {
	f := newTwoFactorFixture(t)
	secret, _, _ := f.enable(t)
	first := f.challenge(t)
	second := f.challenge(t)
	if username, ok := f.m.SecondFactorChallengeUsername(second); !ok || username != "tess" {
		t.Fatalf("SecondFactorChallengeUsername = (%q, %v), want tess", username, ok)
	}
	if _, err := f.m.VerifySecondFactor(context.Background(), first, f.code(t, secret), ""); !errors.Is(err, ErrSecondFactorChallengeInvalid) {
		t.Fatalf("superseded challenge = %v, want ErrSecondFactorChallengeInvalid", err)
	}
	if _, err := f.m.VerifySecondFactor(context.Background(), second, f.code(t, secret), ""); err != nil {
		t.Fatalf("current challenge: %v", err)
	}
}

func TestTwoFactorChallengeFollowsAccountChanges(t *testing.T) {
	ctx := context.Background()

	t.Run("password changed", func(t *testing.T) {
		f := newTwoFactorFixture(t)
		secret, _, _ := f.enable(t)
		challenge := f.challenge(t)
		if err := f.m.ChangePassword(ctx, f.userID, testPassword, testPassword2); err != nil {
			t.Fatal(err)
		}
		if _, err := f.m.VerifySecondFactor(ctx, challenge, f.code(t, secret), ""); !errors.Is(err, ErrSecondFactorChallengeInvalid) {
			t.Fatalf("challenge after password change = %v, want ErrSecondFactorChallengeInvalid", err)
		}
	})

	t.Run("account deactivated", func(t *testing.T) {
		f := newTwoFactorFixture(t)
		secret, _, _ := f.enable(t)
		challenge := f.challenge(t)
		if err := f.store.DB().Model(&db.User{}).Where("id = ?", f.userID).Update("is_active", false).Error; err != nil {
			t.Fatal(err)
		}
		if _, err := f.m.VerifySecondFactor(ctx, challenge, f.code(t, secret), ""); !errors.Is(err, ErrUserNotActive) {
			t.Fatalf("challenge for a deactivated account = %v, want ErrUserNotActive", err)
		}
	})

	t.Run("second factor reset by an administrator", func(t *testing.T) {
		f := newTwoFactorFixture(t)
		secret, _, _ := f.enable(t)
		challenge := f.challenge(t)
		if err := f.m.ResetUserTwoFactor(ctx, &AuthenticatedUser{ID: "admin-id"}, f.userID); err != nil {
			t.Fatal(err)
		}
		if _, err := f.m.VerifySecondFactor(ctx, challenge, f.code(t, secret), ""); !errors.Is(err, ErrSecondFactorChallengeInvalid) {
			t.Fatalf("challenge after reset = %v, want ErrSecondFactorChallengeInvalid", err)
		}
		// With the factor gone the password alone signs in again.
		mustLogin(t, f.m, "tess", testPassword)
	})

	t.Run("second factor reset and enrolled again", func(t *testing.T) {
		f := newTwoFactorFixture(t)
		f.enable(t)
		challenge := f.challenge(t)
		if err := f.m.ResetUserTwoFactor(ctx, &AuthenticatedUser{ID: "admin-id"}, f.userID); err != nil {
			t.Fatal(err)
		}
		// The new factor's code must not complete the old factor's challenge.
		secret, _, _ := f.enable(t)
		if _, err := f.m.VerifySecondFactor(ctx, challenge, f.code(t, secret), ""); !errors.Is(err, ErrSecondFactorChallengeInvalid) {
			t.Fatalf("old challenge with the new factor's code = %v, want ErrSecondFactorChallengeInvalid", err)
		}
		if _, err := f.m.VerifySecondFactor(ctx, f.challenge(t), f.code(t, secret), ""); err != nil {
			t.Fatalf("new challenge with the new factor's code: %v", err)
		}
	})

	t.Run("local sign-in turned off", func(t *testing.T) {
		f := newTwoFactorFixture(t)
		secret, _, _ := f.enable(t)
		challenge := f.challenge(t)
		f.m.config.Local.Enabled = false
		if _, err := f.m.VerifySecondFactor(ctx, challenge, f.code(t, secret), ""); !errors.Is(err, ErrLocalAuthDisabled) {
			t.Fatalf("challenge with local sign-in off = %v, want ErrLocalAuthDisabled", err)
		}
	})
}

// TestTwoFactorLoginWaitsForEnrollmentOnTheSameAccount holds the account's
// lock, as an enrollment in progress does, while a correct password arrives.
// The sign-in must check for the factor only after the enrollment finishes, so
// it gets a challenge instead of a password-only session that would survive
// enrollment's sign-out of other sessions.
func TestTwoFactorLoginWaitsForEnrollmentOnTheSameAccount(t *testing.T) {
	ctx := context.Background()
	f := newTwoFactorFixture(t)
	before := f.sessionCount(t)

	unlock := f.m.accountLocks.lock(f.userID)
	result := make(chan error, 1)
	go func() {
		_, _, _, _, err := f.m.Login(ctx, "tess", testPassword)
		result <- err
	}()
	time.Sleep(200 * time.Millisecond)
	// Enrollment completes while the lock is held.
	if err := f.store.StartUserTOTPEnrollment(ctx, f.userID, "JBSWY3DPEHPK3PXP", f.now); err != nil {
		t.Fatal(err)
	}
	row, err := f.store.GetUserTOTP(ctx, f.userID)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.store.ConfirmUserTOTP(ctx, db.TOTPConfirmation{UserID: f.userID, FactorID: row.FactorID, Step: 1, ConfirmedAt: f.now}); err != nil {
		t.Fatal(err)
	}
	unlock()

	var required *SecondFactorRequiredError
	if err := <-result; !errors.As(err, &required) {
		t.Fatalf("Login during enrollment = %v, want SecondFactorRequiredError", err)
	}
	if got := f.sessionCount(t); got != before {
		t.Fatalf("sessions = %d, want %d: no password-only session", got, before)
	}
}

// TestTwoFactorOneChallengeCompletesOnce sends two different valid recovery
// codes for one challenge at the same time. Exactly one sign-in completes, and
// the other request neither gets a session nor spends its code.
func TestTwoFactorOneChallengeCompletesOnce(t *testing.T) {
	ctx := context.Background()
	f := newTwoFactorFixture(t)
	_, codes, _ := f.enable(t)
	challenge := f.challenge(t)
	before := f.sessionCount(t)

	// Hold the account's lock so both requests are waiting when it is freed.
	unlock := f.m.accountLocks.lock(f.userID)
	results := make(chan error, 2)
	for _, code := range codes[:2] {
		go func() {
			_, err := f.m.VerifySecondFactor(ctx, challenge, "", code)
			results <- err
		}()
	}
	time.Sleep(200 * time.Millisecond)
	unlock()

	succeeded := 0
	for range 2 {
		err := <-results
		switch {
		case err == nil:
			succeeded++
		case !errors.Is(err, ErrSecondFactorChallengeInvalid):
			t.Fatalf("losing request = %v, want ErrSecondFactorChallengeInvalid", err)
		}
	}
	if succeeded != 1 {
		t.Fatalf("%d sign-ins completed from one challenge, want 1", succeeded)
	}
	if got := f.sessionCount(t); got != before+1 {
		t.Fatalf("sessions = %d, want %d", got, before+1)
	}
	if n, _ := f.store.CountUnusedUserRecoveryCodes(ctx, f.userID); n != int64(recoveryCodeCount-1) {
		t.Fatalf("unused recovery codes = %d, want %d: the losing code must stay usable", n, recoveryCodeCount-1)
	}
}

func TestTwoFactorLookupFailureRefusesSignIn(t *testing.T) {
	f := newTwoFactorFixture(t)
	if err := f.store.DB().Migrator().DropTable(&db.UserRecoveryCode{}, &db.UserTOTP{}); err != nil {
		t.Fatal(err)
	}
	user, _, token, _, err := f.m.Login(context.Background(), "tess", testPassword)
	if err == nil || token != "" || user != nil {
		t.Fatalf("Login with an unreadable two-factor table = (%v, %q, %v), want an error and no session", user, token, err)
	}
	if got := f.sessionCount(t); got != 0 {
		t.Fatalf("sessions = %d, want 0", got)
	}
}

func TestTwoFactorRecoveryCodesAreSingleUse(t *testing.T) {
	f := newTwoFactorFixture(t)
	_, codes, _ := f.enable(t)
	if len(codes) != recoveryCodeCount {
		t.Fatalf("got %d recovery codes, want %d", len(codes), recoveryCodeCount)
	}

	signIn, err := f.m.VerifySecondFactor(context.Background(), f.challenge(t), "", codes[0])
	if err != nil || !signIn.RecoveryCodeUsed {
		t.Fatalf("recovery code sign-in = (%+v, %v), want success flagged as recovery", signIn, err)
	}
	if _, err := f.m.VerifySecondFactor(context.Background(), f.challenge(t), "", codes[0]); !errors.Is(err, ErrSecondFactorInvalid) {
		t.Fatalf("reused recovery code = %v, want ErrSecondFactorInvalid", err)
	}
	status, err := f.m.GetTwoFactorStatus(context.Background(), f.userID)
	if err != nil || !status.Enabled || status.RecoveryCodesRemaining != recoveryCodeCount-1 {
		t.Fatalf("status = (%+v, %v), want enabled with %d codes left", status, err, recoveryCodeCount-1)
	}
	if _, err := f.m.VerifySecondFactor(context.Background(), f.challenge(t), "000000", codes[1]); !errors.Is(err, ErrSecondFactorInvalid) {
		t.Fatalf("both kinds of code at once = %v, want ErrSecondFactorInvalid", err)
	}
	if _, err := f.m.VerifySecondFactor(context.Background(), f.challenge(t), "", ""); !errors.Is(err, ErrSecondFactorInvalid) {
		t.Fatalf("no code = %v, want ErrSecondFactorInvalid", err)
	}
}

func TestTwoFactorEnrollmentRules(t *testing.T) {
	ctx := context.Background()
	f := newTwoFactorFixture(t)
	caller, _ := f.session(t)

	for name, other := range map[string]*AuthenticatedUser{
		"api token":    {ID: caller.ID, Username: caller.Username, Provider: "local"},
		"oidc session": {ID: caller.ID, Username: caller.Username, SessionID: caller.SessionID, SessionProvider: oidcSource},
		"anonymous":    nil,
	} {
		if _, err := f.m.BeginTwoFactorEnrollment(ctx, other, testPassword); !errors.Is(err, ErrTwoFactorLocalSession) {
			t.Errorf("%s: BeginTwoFactorEnrollment = %v, want ErrTwoFactorLocalSession", name, err)
		}
	}
	if _, err := f.m.BeginTwoFactorEnrollment(ctx, caller, testPassword2); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("wrong password = %v, want ErrInvalidCredentials", err)
	}
	if _, err := f.m.ConfirmTwoFactorEnrollment(ctx, caller, "123456"); !errors.Is(err, ErrTwoFactorEnrollmentMissing) {
		t.Fatalf("confirm before begin = %v, want ErrTwoFactorEnrollmentMissing", err)
	}

	enrollment, err := f.m.BeginTwoFactorEnrollment(ctx, caller, testPassword)
	if err != nil {
		t.Fatal(err)
	}
	if enrollment.Account != "tess" || enrollment.Issuer != TOTPIssuer || enrollment.URI != totpURI(enrollment.Secret, "tess") {
		t.Fatalf("enrollment = %+v", enrollment)
	}
	// A pending enrollment does not challenge sign-in.
	mustLogin(t, f.m, "tess", testPassword)

	if _, err := f.m.ConfirmTwoFactorEnrollment(ctx, caller, f.wrongCode(t, enrollment.Secret)); !errors.Is(err, ErrSecondFactorInvalid) {
		t.Fatalf("wrong confirmation code = %v, want ErrSecondFactorInvalid", err)
	}

	f.advance(totpEnrollmentTTL)
	if _, err := f.m.ConfirmTwoFactorEnrollment(ctx, caller, f.code(t, enrollment.Secret)); !errors.Is(err, ErrTwoFactorEnrollmentMissing) {
		t.Fatalf("confirm after %v = %v, want ErrTwoFactorEnrollmentMissing", totpEnrollmentTTL, err)
	}
	if _, err := f.store.GetUserTOTP(ctx, f.userID); err == nil {
		t.Fatal("the expired pending secret was kept")
	}

	// Starting again issues a different secret, which then confirms.
	again, err := f.m.BeginTwoFactorEnrollment(ctx, caller, testPassword)
	if err != nil {
		t.Fatal(err)
	}
	if again.Secret == enrollment.Secret {
		t.Fatal("restarted enrollment reused the old secret")
	}
	other := mustLogin(t, f.m, "tess", testPassword)
	if _, err := f.m.ConfirmTwoFactorEnrollment(ctx, caller, f.code(t, again.Secret)); err != nil {
		t.Fatalf("confirm: %v", err)
	}
	if _, err := f.m.ValidateSession(ctx, other); err == nil {
		t.Fatal("a session created before enrollment survived it")
	}
	if _, err := f.m.ValidateSession(ctx, mustTokenFor(t, f, caller)); err != nil {
		t.Fatalf("the enrolling session was signed out: %v", err)
	}
	if _, err := f.m.BeginTwoFactorEnrollment(ctx, caller, testPassword); !errors.Is(err, ErrTwoFactorAlreadyEnabled) {
		t.Fatalf("begin while enabled = %v, want ErrTwoFactorAlreadyEnabled", err)
	}
}

// mustTokenFor returns the stored token of caller's session.
func mustTokenFor(t *testing.T, f *twoFactorFixture, caller *AuthenticatedUser) string {
	t.Helper()
	var session db.Session
	if err := f.store.DB().First(&session, "id = ?", caller.SessionID).Error; err != nil {
		t.Fatalf("session %s: %v", caller.SessionID, err)
	}
	return session.Token
}

func TestTwoFactorDisableNeedsPasswordAndCode(t *testing.T) {
	ctx := context.Background()
	f := newTwoFactorFixture(t)
	secret, codes, caller := f.enable(t)

	if err := f.m.DisableTwoFactor(ctx, caller, testPassword2, f.code(t, secret), ""); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("wrong password = %v, want ErrInvalidCredentials", err)
	}
	if err := f.m.DisableTwoFactor(ctx, caller, testPassword, f.wrongCode(t, secret), ""); !errors.Is(err, ErrSecondFactorInvalid) {
		t.Fatalf("wrong code = %v, want ErrSecondFactorInvalid", err)
	}
	if err := f.m.DisableTwoFactor(ctx, &AuthenticatedUser{ID: caller.ID, Provider: "local"}, testPassword, f.code(t, secret), ""); !errors.Is(err, ErrTwoFactorLocalSession) {
		t.Fatalf("api token caller = %v, want ErrTwoFactorLocalSession", err)
	}
	if err := f.m.DisableTwoFactor(ctx, caller, testPassword, "", codes[0]); err != nil {
		t.Fatalf("disable with a recovery code: %v", err)
	}
	if err := f.m.DisableTwoFactor(ctx, caller, testPassword, f.code(t, secret), ""); !errors.Is(err, ErrTwoFactorNotEnabled) {
		t.Fatalf("disable twice = %v, want ErrTwoFactorNotEnabled", err)
	}
	var left int64
	f.store.DB().Model(&db.UserRecoveryCode{}).Where("user_id = ?", f.userID).Count(&left)
	if left != 0 {
		t.Fatalf("%d recovery codes left after disable", left)
	}
	mustLogin(t, f.m, "tess", testPassword)
}

func TestTwoFactorRegenerateRecoveryCodes(t *testing.T) {
	ctx := context.Background()
	f := newTwoFactorFixture(t)
	secret, oldCodes, caller := f.enable(t)

	if _, err := f.m.RegenerateRecoveryCodes(ctx, caller, testPassword, oldCodes[0]); !errors.Is(err, ErrSecondFactorInvalid) {
		t.Fatalf("recovery code in place of an authenticator code = %v, want ErrSecondFactorInvalid", err)
	}
	newCodes, err := f.m.RegenerateRecoveryCodes(ctx, caller, testPassword, f.code(t, secret))
	if err != nil {
		t.Fatalf("RegenerateRecoveryCodes: %v", err)
	}
	if len(newCodes) != recoveryCodeCount {
		t.Fatalf("got %d codes, want %d", len(newCodes), recoveryCodeCount)
	}
	if _, err := f.m.VerifySecondFactor(ctx, f.challenge(t), "", oldCodes[1]); !errors.Is(err, ErrSecondFactorInvalid) {
		t.Fatalf("replaced recovery code = %v, want ErrSecondFactorInvalid", err)
	}
	if _, err := f.m.VerifySecondFactor(ctx, f.challenge(t), "", newCodes[0]); err != nil {
		t.Fatalf("new recovery code: %v", err)
	}
}

func TestTwoFactorAdministratorReset(t *testing.T) {
	ctx := context.Background()
	f := newTwoFactorFixture(t)
	_, _, caller := f.enable(t)

	if err := f.m.ResetUserTwoFactor(ctx, caller, f.userID); !errors.Is(err, ErrTwoFactorSelfReset) {
		t.Fatalf("self reset = %v, want ErrTwoFactorSelfReset", err)
	}
	if err := f.m.ResetUserTwoFactor(ctx, &AuthenticatedUser{ID: "admin-id"}, "missing-user"); !errors.Is(err, ErrUserNotFound) {
		t.Fatalf("unknown user = %v, want ErrUserNotFound", err)
	}
	if err := f.m.ResetUserTwoFactor(ctx, &AuthenticatedUser{ID: "admin-id"}, f.userID); err != nil {
		t.Fatalf("reset: %v", err)
	}
	if got := f.sessionCount(t); got != 0 {
		t.Fatalf("%d sessions left after reset, want 0", got)
	}
	if err := f.m.ResetUserTwoFactor(ctx, &AuthenticatedUser{ID: "admin-id"}, f.userID); !errors.Is(err, ErrTwoFactorNotEnabled) {
		t.Fatalf("second reset = %v, want ErrTwoFactorNotEnabled", err)
	}
}

func TestDeletingUsersRemovesTheirSecondFactor(t *testing.T) {
	ctx := context.Background()
	count := func(t *testing.T, f *twoFactorFixture) (totp, codes int64) {
		t.Helper()
		f.store.DB().Model(&db.UserTOTP{}).Count(&totp)
		f.store.DB().Model(&db.UserRecoveryCode{}).Count(&codes)
		return totp, codes
	}

	f := newTwoFactorFixture(t)
	f.enable(t)
	if err := f.store.DeleteUser(ctx, f.userID); err != nil {
		t.Fatal(err)
	}
	if totp, codes := count(t, f); totp != 0 || codes != 0 {
		t.Fatalf("after DeleteUser: %d secrets, %d codes left", totp, codes)
	}

	g := newTwoFactorFixture(t)
	g.enable(t)
	if err := g.store.ResetAllUsers(ctx); err != nil {
		t.Fatal(err)
	}
	if totp, codes := count(t, g); totp != 0 || codes != 0 {
		t.Fatalf("after ResetAllUsers: %d secrets, %d codes left", totp, codes)
	}
}
