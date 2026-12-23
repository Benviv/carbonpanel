// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package db

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/athNdev/carbon-panel/internal/config"
)

func twoFactorTestUser(t *testing.T, store *Store, username string) *User {
	t.Helper()
	user := &User{Username: username, PasswordHash: "x", AuthProvider: "local", IsActive: true}
	if err := store.CreateUser(context.Background(), user); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	return user
}

func enabledTwoFactorUser(t *testing.T, store *Store, username string, codeHashes ...string) *User {
	t.Helper()
	user := twoFactorTestUser(t, store, username)
	enableTwoFactor(t, store, user.ID, codeHashes...)
	return user
}

// enableTwoFactor starts and confirms an enrollment for userID and returns
// the new factor's ID.
func enableTwoFactor(t *testing.T, store *Store, userID string, codeHashes ...string) string {
	t.Helper()
	ctx := context.Background()
	if err := store.StartUserTOTPEnrollment(ctx, userID, "SECRET", time.Now()); err != nil {
		t.Fatalf("StartUserTOTPEnrollment: %v", err)
	}
	factorID := pendingFactorID(t, store, userID)
	if err := store.ConfirmUserTOTP(ctx, TOTPConfirmation{
		UserID: userID, FactorID: factorID, Step: 100, CodeHashes: codeHashes, ConfirmedAt: time.Now(),
	}); err != nil {
		t.Fatalf("ConfirmUserTOTP: %v", err)
	}
	return factorID
}

func pendingFactorID(t *testing.T, store *Store, userID string) string {
	t.Helper()
	row, err := store.GetUserTOTP(context.Background(), userID)
	if err != nil {
		t.Fatalf("GetUserTOTP: %v", err)
	}
	if row.FactorID == "" {
		t.Fatal("enrollment has no factor ID")
	}
	return row.FactorID
}

func createTestSessions(t *testing.T, store *Store, sessions ...*Session) {
	t.Helper()
	for _, s := range sessions {
		s.ExpiresAt = time.Now().Add(time.Hour)
		if err := store.CreateSession(context.Background(), s); err != nil {
			t.Fatal(err)
		}
	}
}

func sessionIDs(t *testing.T, store *Store) []string {
	t.Helper()
	var ids []string
	if err := store.DB().Model(&Session{}).Order("id").Pluck("id", &ids).Error; err != nil {
		t.Fatal(err)
	}
	return ids
}

// TestTwoFactorTablesMigrateOntoExistingDatabase opens a database from before
// two-factor sign-in, with an account and a session, and checks the upgrade
// adds the tables without touching existing rows.
func TestTwoFactorTablesMigrateOntoExistingDatabase(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "panel.db")
	cfg := &config.Config{Database: config.DatabaseConfig{Path: path, AutoMigrate: true}}

	old, err := NewSQLiteStore(cfg)
	if err != nil {
		t.Fatal(err)
	}
	user := twoFactorTestUser(t, old, "veteran")
	if err := old.CreateSession(ctx, &Session{UserID: user.ID, Token: "tok", AuthProvider: "local", ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	// Recreate the previous schema: no two-factor tables.
	if err := old.DB().Migrator().DropTable(&UserRecoveryCode{}, &UserTOTP{}); err != nil {
		t.Fatal(err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}

	upgraded, err := NewSQLiteStore(cfg)
	if err != nil {
		t.Fatalf("reopen and migrate: %v", err)
	}
	t.Cleanup(func() { _ = upgraded.Close() })
	for _, model := range []any{&UserTOTP{}, &UserRecoveryCode{}} {
		if !upgraded.DB().Migrator().HasTable(model) {
			t.Fatalf("migration did not create the table for %T", model)
		}
	}
	if _, err := upgraded.GetUser(ctx, user.ID); err != nil {
		t.Fatalf("existing account lost: %v", err)
	}
	if _, err := upgraded.GetSession(ctx, "tok"); err != nil {
		t.Fatalf("existing session lost: %v", err)
	}
	enabled, err := upgraded.UserTwoFactorEnabled(ctx, user.ID)
	if err != nil || enabled {
		t.Fatalf("UserTwoFactorEnabled after upgrade = (%v, %v), want off", enabled, err)
	}
}

func TestTwoFactorEnrollmentStoreRules(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	t.Cleanup(func() { _ = store.Close() })
	user := twoFactorTestUser(t, store, "uma")

	if err := store.ConfirmUserTOTP(ctx, TOTPConfirmation{UserID: user.ID, Step: 1, ConfirmedAt: time.Now()}); !errors.Is(err, ErrTwoFactorNotPending) {
		t.Fatalf("confirm without enrollment = %v, want ErrTwoFactorNotPending", err)
	}
	if err := store.StartUserTOTPEnrollment(ctx, user.ID, "FIRST", time.Now()); err != nil {
		t.Fatal(err)
	}
	first := pendingFactorID(t, store, user.ID)
	if enabled, _ := store.UserTwoFactorEnabled(ctx, user.ID); enabled {
		t.Fatal("a pending enrollment counts as enabled")
	}
	// Starting again replaces the pending secret with a new factor ID.
	if err := store.StartUserTOTPEnrollment(ctx, user.ID, "SECOND", time.Now()); err != nil {
		t.Fatal(err)
	}
	row, err := store.GetUserTOTP(ctx, user.ID)
	if err != nil || row.Secret != "SECOND" || row.FactorID == first {
		t.Fatalf("pending row = (%+v, %v), want the second secret with a new factor ID", row, err)
	}
	second := row.FactorID
	// Cleanup and confirmation checked against the replaced enrollment leave
	// the replacement alone.
	if err := store.DeletePendingUserTOTP(ctx, user.ID, first); err != nil {
		t.Fatal(err)
	}
	if err := store.ConfirmUserTOTP(ctx, TOTPConfirmation{UserID: user.ID, FactorID: first, Step: 7, ConfirmedAt: time.Now()}); !errors.Is(err, ErrTwoFactorNotPending) {
		t.Fatalf("confirm a replaced enrollment = %v, want ErrTwoFactorNotPending", err)
	}
	if row, err := store.GetUserTOTP(ctx, user.ID); err != nil || row.FactorID != second || row.ConfirmedAt != nil {
		t.Fatalf("replacement after stale cleanup and confirm = (%+v, %v), want it pending", row, err)
	}
	if err := store.ConfirmUserTOTP(ctx, TOTPConfirmation{
		UserID: user.ID, FactorID: second, Step: 7, CodeHashes: []string{"h1", "h2"}, ConfirmedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.StartUserTOTPEnrollment(ctx, user.ID, "THIRD", time.Now()); !errors.Is(err, ErrTwoFactorAlreadyEnabled) {
		t.Fatalf("enroll over a confirmed factor = %v, want ErrTwoFactorAlreadyEnabled", err)
	}
	if err := store.DeletePendingUserTOTP(ctx, user.ID, second); err != nil {
		t.Fatal(err)
	}
	if enabled, _ := store.UserTwoFactorEnabled(ctx, user.ID); !enabled {
		t.Fatal("DeletePendingUserTOTP removed a confirmed factor")
	}
	if n, _ := store.CountUnusedUserRecoveryCodes(ctx, user.ID); n != 2 {
		t.Fatalf("recovery codes = %d, want 2", n)
	}
}

// TestConsumeUserTOTPStepAcceptsEachStepOnce races the same code from several
// requests: exactly one may succeed.
func TestConsumeUserTOTPStepAcceptsEachStepOnce(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	t.Cleanup(func() { _ = store.Close() })
	user := twoFactorTestUser(t, store, "vic")
	factorID := enableTwoFactor(t, store, user.ID)

	const racers = 8
	var wg sync.WaitGroup
	results := make([]bool, racers)
	errs := make([]error, racers)
	for i := range racers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i], errs[i] = store.ConsumeUserTOTPStep(ctx, user.ID, factorID, 101)
		}()
	}
	wg.Wait()
	accepted := 0
	for i := range racers {
		if errs[i] != nil {
			t.Fatalf("racer %d: %v", i, errs[i])
		}
		if results[i] {
			accepted++
		}
	}
	if accepted != 1 {
		t.Fatalf("step 101 accepted %d times, want exactly once", accepted)
	}
	for _, step := range []int64{100, 101, 50} {
		if ok, err := store.ConsumeUserTOTPStep(ctx, user.ID, factorID, step); err != nil || ok {
			t.Fatalf("step %d after 101 = (%v, %v), want refused", step, ok, err)
		}
	}
	if ok, err := store.ConsumeUserTOTPStep(ctx, user.ID, "replaced-factor", 103); err != nil || ok {
		t.Fatalf("step for a replaced factor = (%v, %v), want refused", ok, err)
	}
	if ok, err := store.ConsumeUserTOTPStep(ctx, user.ID, factorID, 102); err != nil || !ok {
		t.Fatalf("newer step 102 = (%v, %v), want accepted", ok, err)
	}
}

func TestConsumeUserRecoveryCodeRedeemsOnce(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	t.Cleanup(func() { _ = store.Close() })
	user := twoFactorTestUser(t, store, "wes")
	factorID := enableTwoFactor(t, store, user.ID, "hash-a", "hash-b")
	other := enabledTwoFactorUser(t, store, "xia", "hash-c")

	const racers = 8
	var wg sync.WaitGroup
	results := make([]bool, racers)
	errs := make([]error, racers)
	for i := range racers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i], errs[i] = store.ConsumeUserRecoveryCode(ctx, user.ID, "hash-a", time.Now())
		}()
	}
	wg.Wait()
	accepted := 0
	for i := range racers {
		if errs[i] != nil {
			t.Fatalf("racer %d: %v", i, errs[i])
		}
		if results[i] {
			accepted++
		}
	}
	if accepted != 1 {
		t.Fatalf("recovery code redeemed %d times, want exactly once", accepted)
	}
	if ok, _ := store.ConsumeUserRecoveryCode(ctx, user.ID, "hash-c", time.Now()); ok {
		t.Fatal("another account's recovery code was accepted")
	}
	if n, _ := store.CountUnusedUserRecoveryCodes(ctx, user.ID); n != 1 {
		t.Fatalf("unused codes = %d, want 1", n)
	}
	if err := store.ReplaceUserRecoveryCodes(ctx, user.ID, "replaced-factor", []string{"hash-x"}); !errors.Is(err, ErrTwoFactorNotEnabled) {
		t.Fatalf("replace for a replaced factor = %v, want ErrTwoFactorNotEnabled", err)
	}
	if err := store.ReplaceUserRecoveryCodes(ctx, user.ID, factorID, []string{"hash-d"}); err != nil {
		t.Fatal(err)
	}
	if ok, _ := store.ConsumeUserRecoveryCode(ctx, user.ID, "hash-b", time.Now()); ok {
		t.Fatal("a replaced recovery code was accepted")
	}
	if n, _ := store.CountUnusedUserRecoveryCodes(ctx, other.ID); n != 1 {
		t.Fatalf("replacing one account's codes changed another's: %d left", n)
	}
	plain := twoFactorTestUser(t, store, "yan")
	if err := store.ReplaceUserRecoveryCodes(ctx, plain.ID, "", []string{"hash-e"}); !errors.Is(err, ErrTwoFactorNotEnabled) {
		t.Fatalf("replace without a factor = %v, want ErrTwoFactorNotEnabled", err)
	}
}

// TestConfirmUserTOTPSignsOutOtherSessionsAtomically checks that confirming
// keeps only the confirming session, and that a failed sign-out rolls the
// confirmation back instead of leaving it on with the other sessions alive.
func TestConfirmUserTOTPSignsOutOtherSessionsAtomically(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	t.Cleanup(func() { _ = store.Close() })
	user := twoFactorTestUser(t, store, "zed")
	other := twoFactorTestUser(t, store, "amy")
	createTestSessions(t, store,
		&Session{ID: "keep", UserID: user.ID, Token: "t1"},
		&Session{ID: "drop", UserID: user.ID, Token: "t2"},
		&Session{ID: "theirs", UserID: other.ID, Token: "t3"},
	)
	if err := store.StartUserTOTPEnrollment(ctx, user.ID, "SECRET", time.Now()); err != nil {
		t.Fatal(err)
	}
	confirm := TOTPConfirmation{
		UserID: user.ID, FactorID: pendingFactorID(t, store, user.ID), Step: 1,
		CodeHashes: []string{"h1"}, ConfirmedAt: time.Now(), KeepSessionID: "keep",
	}

	// Make the sign-out fail inside the transaction.
	if err := store.DB().Exec("CREATE TRIGGER block_session_delete BEFORE DELETE ON sessions BEGIN SELECT RAISE(ABORT, 'blocked'); END").Error; err != nil {
		t.Fatal(err)
	}
	if err := store.ConfirmUserTOTP(ctx, confirm); err == nil {
		t.Fatal("confirmation succeeded although the sign-out failed")
	}
	if enabled, _ := store.UserTwoFactorEnabled(ctx, user.ID); enabled {
		t.Fatal("a failed sign-out left two-factor turned on")
	}
	if n, _ := store.CountUnusedUserRecoveryCodes(ctx, user.ID); n != 0 {
		t.Fatalf("a failed sign-out left %d recovery codes", n)
	}
	if err := store.DB().Exec("DROP TRIGGER block_session_delete").Error; err != nil {
		t.Fatal(err)
	}

	if err := store.ConfirmUserTOTP(ctx, confirm); err != nil {
		t.Fatal(err)
	}
	if ids := sessionIDs(t, store); len(ids) != 2 || ids[0] != "keep" || ids[1] != "theirs" {
		t.Fatalf("sessions left = %v, want [keep theirs]", ids)
	}
}

// TestResetAndDisableUserTwoFactor checks the administrative reset signs the
// account out in the same transaction, and that turning off or resetting
// changes nothing unless a matching confirmed factor exists.
func TestResetAndDisableUserTwoFactor(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	t.Cleanup(func() { _ = store.Close() })
	user := twoFactorTestUser(t, store, "bea")
	other := twoFactorTestUser(t, store, "cal")
	enableTwoFactor(t, store, user.ID, "hash-a")
	createTestSessions(t, store,
		&Session{ID: "s1", UserID: user.ID, Token: "t1"},
		&Session{ID: "s2", UserID: user.ID, Token: "t2"},
		&Session{ID: "theirs", UserID: other.ID, Token: "t3"},
	)

	if removed, err := store.DisableUserTwoFactor(ctx, user.ID, "replaced-factor"); err != nil || removed {
		t.Fatalf("disable a replaced factor = (%v, %v), want nothing removed", removed, err)
	}
	if enabled, _ := store.UserTwoFactorEnabled(ctx, user.ID); !enabled {
		t.Fatal("disabling a replaced factor removed the current one")
	}

	if err := store.DB().Exec("CREATE TRIGGER block_session_delete BEFORE DELETE ON sessions BEGIN SELECT RAISE(ABORT, 'blocked'); END").Error; err != nil {
		t.Fatal(err)
	}
	if _, err := store.ResetUserTwoFactor(ctx, user.ID); err == nil {
		t.Fatal("reset succeeded although the sign-out failed")
	}
	if enabled, _ := store.UserTwoFactorEnabled(ctx, user.ID); !enabled {
		t.Fatal("a failed sign-out still removed the factor")
	}
	if err := store.DB().Exec("DROP TRIGGER block_session_delete").Error; err != nil {
		t.Fatal(err)
	}

	if removed, err := store.ResetUserTwoFactor(ctx, user.ID); err != nil || !removed {
		t.Fatalf("reset = (%v, %v), want removed", removed, err)
	}
	if ids := sessionIDs(t, store); len(ids) != 1 || ids[0] != "theirs" {
		t.Fatalf("sessions left = %v, want [theirs]", ids)
	}
	if n, _ := store.CountUnusedUserRecoveryCodes(ctx, user.ID); n != 0 {
		t.Fatalf("recovery codes after reset = %d, want 0", n)
	}
	if removed, err := store.ResetUserTwoFactor(ctx, user.ID); err != nil || removed {
		t.Fatalf("second reset = (%v, %v), want nothing removed", removed, err)
	}

	factorID := enableTwoFactor(t, store, user.ID, "hash-b")
	createTestSessions(t, store, &Session{ID: "s3", UserID: user.ID, Token: "t4"})
	if removed, err := store.DisableUserTwoFactor(ctx, user.ID, factorID); err != nil || !removed {
		t.Fatalf("disable = (%v, %v), want removed", removed, err)
	}
	if n, _ := store.CountUnusedUserRecoveryCodes(ctx, user.ID); n != 0 {
		t.Fatalf("recovery codes after disable = %d, want 0", n)
	}
	if ids := sessionIDs(t, store); len(ids) != 2 {
		t.Fatalf("turning it off signed sessions out: %v", ids)
	}
}
