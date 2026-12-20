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
	ctx := context.Background()
	user := twoFactorTestUser(t, store, username)
	if err := store.StartUserTOTPEnrollment(ctx, user.ID, "SECRET", time.Now()); err != nil {
		t.Fatalf("StartUserTOTPEnrollment: %v", err)
	}
	if err := store.ConfirmUserTOTP(ctx, user.ID, 100, codeHashes, time.Now()); err != nil {
		t.Fatalf("ConfirmUserTOTP: %v", err)
	}
	return user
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

	if err := store.ConfirmUserTOTP(ctx, user.ID, 1, nil, time.Now()); !errors.Is(err, ErrTwoFactorNotPending) {
		t.Fatalf("confirm without enrollment = %v, want ErrTwoFactorNotPending", err)
	}
	if err := store.StartUserTOTPEnrollment(ctx, user.ID, "FIRST", time.Now()); err != nil {
		t.Fatal(err)
	}
	if enabled, _ := store.UserTwoFactorEnabled(ctx, user.ID); enabled {
		t.Fatal("a pending enrollment counts as enabled")
	}
	// Starting again replaces the pending secret.
	if err := store.StartUserTOTPEnrollment(ctx, user.ID, "SECOND", time.Now()); err != nil {
		t.Fatal(err)
	}
	row, err := store.GetUserTOTP(ctx, user.ID)
	if err != nil || row.Secret != "SECOND" {
		t.Fatalf("pending row = (%+v, %v), want the second secret", row, err)
	}
	if err := store.ConfirmUserTOTP(ctx, user.ID, 7, []string{"h1", "h2"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := store.StartUserTOTPEnrollment(ctx, user.ID, "THIRD", time.Now()); !errors.Is(err, ErrTwoFactorAlreadyEnabled) {
		t.Fatalf("enroll over a confirmed factor = %v, want ErrTwoFactorAlreadyEnabled", err)
	}
	if err := store.DeletePendingUserTOTP(ctx, user.ID); err != nil {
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
	user := enabledTwoFactorUser(t, store, "vic")

	const racers = 8
	var wg sync.WaitGroup
	results := make([]bool, racers)
	errs := make([]error, racers)
	for i := range racers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i], errs[i] = store.ConsumeUserTOTPStep(ctx, user.ID, 101)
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
		if ok, err := store.ConsumeUserTOTPStep(ctx, user.ID, step); err != nil || ok {
			t.Fatalf("step %d after 101 = (%v, %v), want refused", step, ok, err)
		}
	}
	if ok, err := store.ConsumeUserTOTPStep(ctx, user.ID, 102); err != nil || !ok {
		t.Fatalf("newer step 102 = (%v, %v), want accepted", ok, err)
	}
}

func TestConsumeUserRecoveryCodeRedeemsOnce(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	t.Cleanup(func() { _ = store.Close() })
	user := enabledTwoFactorUser(t, store, "wes", "hash-a", "hash-b")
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
	if err := store.ReplaceUserRecoveryCodes(ctx, user.ID, []string{"hash-d"}); err != nil {
		t.Fatal(err)
	}
	if ok, _ := store.ConsumeUserRecoveryCode(ctx, user.ID, "hash-b", time.Now()); ok {
		t.Fatal("a replaced recovery code was accepted")
	}
	if n, _ := store.CountUnusedUserRecoveryCodes(ctx, other.ID); n != 1 {
		t.Fatalf("replacing one account's codes changed another's: %d left", n)
	}
	plain := twoFactorTestUser(t, store, "yan")
	if err := store.ReplaceUserRecoveryCodes(ctx, plain.ID, []string{"hash-e"}); !errors.Is(err, ErrTwoFactorNotEnabled) {
		t.Fatalf("replace without a factor = %v, want ErrTwoFactorNotEnabled", err)
	}
}

func TestDeleteUserSessionsExceptIDKeepsOnlyThatSession(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	t.Cleanup(func() { _ = store.Close() })
	user := twoFactorTestUser(t, store, "zed")
	other := twoFactorTestUser(t, store, "amy")
	for _, s := range []*Session{
		{ID: "keep", UserID: user.ID, Token: "t1"},
		{ID: "drop", UserID: user.ID, Token: "t2"},
		{ID: "theirs", UserID: other.ID, Token: "t3"},
	} {
		s.ExpiresAt = time.Now().Add(time.Hour)
		if err := store.CreateSession(ctx, s); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.DeleteUserSessionsExceptID(ctx, user.ID, "keep"); err != nil {
		t.Fatal(err)
	}
	var ids []string
	store.DB().Model(&Session{}).Order("id").Pluck("id", &ids)
	if len(ids) != 2 || ids[0] != "keep" || ids[1] != "theirs" {
		t.Fatalf("sessions left = %v, want [keep theirs]", ids)
	}
}
