// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package auth

import (
	"errors"
	"testing"

	"github.com/athNdev/carbon-panel/internal/config"
	"github.com/athNdev/carbon-panel/internal/db"
	"golang.org/x/crypto/bcrypt"
)

// dummyPasswordPlaintext is the input hashed into dummyPasswordHash. A login
// that submits it must still fail: the dummy comparison result is discarded.
const dummyPasswordPlaintext = "carbon-panel-login-timing-equalizer"

// compareRecorder wraps the real bcrypt comparison and records each hash it
// was asked to compare against.
type compareRecorder struct{ hashes []string }

func (r *compareRecorder) compare(hash, password string) bool {
	r.hashes = append(r.hashes, hash)
	return checkPassword(hash, password)
}

func newLoginTimingManager(t *testing.T) (*Manager, *db.Store) {
	t.Helper()
	return newTestManager(t, &config.AuthConfig{
		SessionTimeout: 3600,
		JWTSecret:      "test-secret-value-0123456789",
		Local:          config.LocalConfig{Enabled: true},
	})
}

// TestLoginFailuresCostOneBcryptComparison is the regression test for local
// username enumeration by response time. An unknown username, or an account
// without a usable password hash, used to return before any bcrypt work, so
// a failed login for an existing account was measurably slower. Every outcome
// must now perform exactly one comparison and fail with the same error.
func TestLoginFailuresCostOneBcryptComparison(t *testing.T) {
	m, store := newLoginTimingManager(t)
	ctx := t.Context()

	const password = "TimingEqual!2345"
	real, err := m.CreateLocalUser(ctx, "alice", "", password)
	if err != nil {
		t.Fatalf("CreateLocalUser alice: %v", err)
	}
	inactive, err := m.CreateLocalUser(ctx, "dormant", "", password)
	if err != nil {
		t.Fatalf("CreateLocalUser dormant: %v", err)
	}
	if err := store.DB().Model(&db.User{}).Where("id = ?", inactive.ID).Update("is_active", false).Error; err != nil {
		t.Fatalf("deactivate user: %v", err)
	}
	for _, u := range []*db.User{
		{Username: "nohash", AuthProvider: "local"},
		{Username: "badhash", AuthProvider: "local", PasswordHash: "not-a-bcrypt-hash"},
	} {
		if err := store.CreateUser(ctx, u); err != nil {
			t.Fatalf("CreateUser %s: %v", u.Username, err)
		}
	}

	cases := []struct {
		name      string
		username  string
		password  string
		wantErr   error
		wantDummy bool
	}{
		{name: "unknown username", username: "nobody", password: password, wantErr: ErrInvalidCredentials, wantDummy: true},
		{name: "empty password hash", username: "nohash", password: password, wantErr: ErrInvalidCredentials, wantDummy: true},
		{name: "malformed password hash", username: "badhash", password: password, wantErr: ErrInvalidCredentials, wantDummy: true},
		{name: "wrong password", username: "alice", password: "Wrong-Password!99", wantErr: ErrInvalidCredentials},
		{name: "inactive user with wrong password", username: "dormant", password: "Wrong-Password!99", wantErr: ErrInvalidCredentials},
		{name: "correct password", username: "alice", password: password},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := &compareRecorder{}
			m.comparePassword = rec.compare
			t.Cleanup(func() { m.comparePassword = nil })

			user, _, _, _, err := m.Login(ctx, tc.username, tc.password)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("Login(%q) error = %v, want %v", tc.username, err, tc.wantErr)
			}
			if tc.wantErr == nil && (user == nil || user.ID != real.ID) {
				t.Fatalf("Login(%q) returned user %+v, want %s", tc.username, user, real.ID)
			}
			if len(rec.hashes) != 1 {
				t.Fatalf("Login(%q) performed %d bcrypt comparisons, want exactly 1", tc.username, len(rec.hashes))
			}
			if gotDummy := rec.hashes[0] == dummyPasswordHash(); gotDummy != tc.wantDummy {
				t.Fatalf("Login(%q) compared against dummy hash = %v, want %v", tc.username, gotDummy, tc.wantDummy)
			}
		})
	}
}

// TestDummyPasswordHashNeverAuthenticates guards the fail-closed half of the
// fix: the dummy hash is a real bcrypt hash, so its plaintext would match it.
// verifyPassword must discard that result, and Login must refuse an account
// with no usable hash even when the submitted password is the dummy input.
func TestDummyPasswordHashNeverAuthenticates(t *testing.T) {
	m, store := newLoginTimingManager(t)
	ctx := t.Context()

	if !checkPassword(dummyPasswordHash(), dummyPasswordPlaintext) {
		t.Fatal("test premise: dummy hash should match its own plaintext")
	}
	if m.verifyPassword("", dummyPasswordPlaintext) {
		t.Fatal("verifyPassword accepted the dummy plaintext for an empty hash")
	}

	if err := store.CreateUser(ctx, &db.User{Username: "nohash", AuthProvider: "local"}); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	for _, username := range []string{"nohash", "nobody"} {
		if _, _, _, _, err := m.Login(ctx, username, dummyPasswordPlaintext); !errors.Is(err, ErrInvalidCredentials) {
			t.Fatalf("Login(%q, dummy plaintext) error = %v, want ErrInvalidCredentials", username, err)
		}
	}
}

// TestDummyPasswordHashMatchesStoredCost keeps the equalizing comparison as
// expensive as a real one: new passwords are hashed at bcrypt.DefaultCost.
func TestDummyPasswordHashMatchesStoredCost(t *testing.T) {
	cost, err := bcrypt.Cost([]byte(dummyPasswordHash()))
	if err != nil {
		t.Fatalf("dummy hash is not a valid bcrypt hash: %v", err)
	}
	stored, err := hashPassword("Any-Password!123")
	if err != nil {
		t.Fatalf("hashPassword: %v", err)
	}
	storedCost, err := bcrypt.Cost([]byte(stored))
	if err != nil {
		t.Fatalf("stored hash cost: %v", err)
	}
	if cost != storedCost {
		t.Fatalf("dummy hash cost = %d, stored password cost = %d", cost, storedCost)
	}
}
