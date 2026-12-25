// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/athNdev/carbon-panel/internal/db"
	"gorm.io/gorm"
)

const (
	// secondFactorChallengeTTL is how long a sign-in challenge issued after a
	// correct password stays valid.
	secondFactorChallengeTTL = 5 * time.Minute
	// secondFactorChallengeAttempts is how many codes one challenge accepts
	// before it is discarded and the password must be entered again.
	secondFactorChallengeAttempts = 5
	// totpEnrollmentTTL is how long a started enrollment can be confirmed.
	totpEnrollmentTTL = 10 * time.Minute
)

var (
	// ErrSecondFactorInvalid is returned for a wrong, malformed, replayed or
	// already redeemed authenticator or recovery code.
	ErrSecondFactorInvalid = errors.New("invalid two-factor code")
	// ErrSecondFactorChallengeInvalid is returned when a sign-in challenge is
	// unknown, expired, exhausted or no longer matches the account.
	ErrSecondFactorChallengeInvalid = errors.New("sign-in challenge expired or invalid; sign in again")
	// ErrTwoFactorLocalSession is returned when two-factor settings are changed
	// from anything but a session signed in with the local password.
	ErrTwoFactorLocalSession = errors.New("sign in with your local password to manage two-factor authentication")
	// ErrTwoFactorAlreadyEnabled is returned when enrolling an account that
	// already has a confirmed second factor.
	ErrTwoFactorAlreadyEnabled = errors.New("two-factor authentication is already enabled")
	// ErrTwoFactorNotEnabled is returned when an operation needs a confirmed
	// second factor and the account has none.
	ErrTwoFactorNotEnabled = errors.New("two-factor authentication is not enabled")
	// ErrTwoFactorEnrollmentMissing is returned when confirming without a live
	// enrollment, including one that expired.
	ErrTwoFactorEnrollmentMissing = errors.New("no two-factor enrollment is in progress; start again")
	// ErrTwoFactorSelfReset is returned when an administrator tries to reset
	// their own second factor through the administrative path.
	ErrTwoFactorSelfReset = errors.New("use your own security settings to turn off two-factor authentication")
	// ErrUserNotFound is returned when the target account does not exist.
	ErrUserNotFound = errors.New("user not found")
)

// SecondFactorRequiredError is returned by Login when the password was correct
// and the account has two-factor authentication. No session exists yet: the
// caller completes sign-in with VerifySecondFactor and Challenge. Callers that
// do not recognise this error treat it as a failed login, so an unaware caller
// can never hand out a session without the second factor.
type SecondFactorRequiredError struct {
	Challenge string
	ExpiresAt time.Time
}

func (e *SecondFactorRequiredError) Error() string { return "second factor required" }

// SecondFactorSignIn is the session issued by VerifySecondFactor.
type SecondFactorSignIn struct {
	User      *db.User
	Roles     []string
	Token     string
	ExpiresAt time.Time
	// RecoveryCodeUsed reports that a recovery code, not an authenticator
	// code, completed sign-in.
	RecoveryCodeUsed bool
}

// TwoFactorEnrollment is the secret shown to the user while they add the
// account to an authenticator app.
type TwoFactorEnrollment struct {
	Secret    string
	URI       string
	Issuer    string
	Account   string
	ExpiresAt time.Time
}

// TwoFactorStatus describes an account's second factor.
type TwoFactorStatus struct {
	Enabled                bool
	EnabledAt              *time.Time
	RecoveryCodesRemaining int64
}

// pendingChallenge is one sign-in waiting for its second factor.
type pendingChallenge struct {
	userID   string
	username string
	// passwordHash is the stored hash the password was checked against. A
	// password change before the challenge completes invalidates it.
	passwordHash string
	// factorID is the second factor the challenge was issued for. A reset or
	// re-enrollment before the challenge completes invalidates it.
	factorID  string
	expiresAt time.Time
	attempts  int
}

// challengeStore holds sign-in challenges in memory, keyed by the SHA-256 of
// the challenge value. Each account has at most one live challenge, so the
// store's size is bounded by the number of accounts with a second factor. A
// panel restart discards challenges; users then enter their password again.
type challengeStore struct {
	mu     sync.Mutex
	byHash map[string]*pendingChallenge
	byUser map[string]string
}

func newChallengeStore() *challengeStore {
	return &challengeStore{byHash: map[string]*pendingChallenge{}, byUser: map[string]string{}}
}

func challengeHash(challenge string) string {
	sum := sha256.Sum256([]byte(challenge))
	return hex.EncodeToString(sum[:])
}

// issue stores a new challenge for the account's factor factorID, replacing
// the account's previous challenge.
func (c *challengeStore) issue(user *db.User, factorID string, now time.Time) (string, time.Time, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", time.Time{}, fmt.Errorf("generate sign-in challenge: %w", err)
	}
	challenge := base64.RawURLEncoding.EncodeToString(raw)
	hash := challengeHash(challenge)
	expiresAt := now.Add(secondFactorChallengeTTL)

	c.mu.Lock()
	defer c.mu.Unlock()
	for h, p := range c.byHash {
		if !now.Before(p.expiresAt) {
			c.removeLocked(h)
		}
	}
	if previous, ok := c.byUser[user.ID]; ok {
		c.removeLocked(previous)
	}
	c.byHash[hash] = &pendingChallenge{
		userID:       user.ID,
		username:     user.Username,
		passwordHash: user.PasswordHash,
		factorID:     factorID,
		expiresAt:    expiresAt,
	}
	c.byUser[user.ID] = hash
	return challenge, expiresAt, nil
}

// peek returns a copy of the live challenge without spending an attempt.
func (c *challengeStore) peek(challenge string, now time.Time) (pendingChallenge, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	hash := challengeHash(challenge)
	p, ok := c.byHash[hash]
	if !ok {
		return pendingChallenge{}, false
	}
	if !now.Before(p.expiresAt) {
		c.removeLocked(hash)
		return pendingChallenge{}, false
	}
	return *p, true
}

// spend counts one verification attempt against the challenge and returns a
// copy of it. The challenge is discarded once its attempts are used up.
func (c *challengeStore) spend(challenge string, now time.Time) (pendingChallenge, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	hash := challengeHash(challenge)
	p, ok := c.byHash[hash]
	if !ok {
		return pendingChallenge{}, false
	}
	if !now.Before(p.expiresAt) {
		c.removeLocked(hash)
		return pendingChallenge{}, false
	}
	p.attempts++
	snapshot := *p
	// The last allowed attempt still runs, but the challenge is gone after it.
	if p.attempts >= secondFactorChallengeAttempts {
		c.removeLocked(hash)
	}
	return snapshot, true
}

// remove discards a challenge, whether it succeeded or became invalid.
func (c *challengeStore) remove(challenge string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.removeLocked(challengeHash(challenge))
}

func (c *challengeStore) removeLocked(hash string) {
	if p, ok := c.byHash[hash]; ok {
		if c.byUser[p.userID] == hash {
			delete(c.byUser, p.userID)
		}
		delete(c.byHash, hash)
	}
}

// clock returns the manager's current time; tests replace it.
func (m *Manager) clock() time.Time {
	if m.now != nil {
		return m.now()
	}
	return time.Now()
}

// accountLocks serialises sign-in and two-factor changes per account, so the
// check a request makes and the write that depends on it cannot interleave
// with another request for the same account. The panel is one process, as the
// in-memory challenges already assume, so an in-process lock is enough.
type accountLocks struct {
	mu    sync.Mutex
	locks map[string]*accountLock
}

type accountLock struct {
	mu   sync.Mutex
	refs int
}

// lock blocks until no other request holds userID's lock, and returns the
// function that releases it.
func (a *accountLocks) lock(userID string) (unlock func()) {
	a.mu.Lock()
	if a.locks == nil {
		a.locks = map[string]*accountLock{}
	}
	l := a.locks[userID]
	if l == nil {
		l = &accountLock{}
		a.locks[userID] = l
	}
	l.refs++
	a.mu.Unlock()

	l.mu.Lock()
	return func() {
		l.mu.Unlock()
		a.mu.Lock()
		if l.refs--; l.refs == 0 {
			delete(a.locks, userID)
		}
		a.mu.Unlock()
	}
}

// confirmedFactor returns userID's confirmed second factor, or nil when the
// account has none. A lookup failure is returned, so a database error refuses
// sign-in instead of skipping the second factor.
func (m *Manager) confirmedFactor(ctx context.Context, userID string) (*db.UserTOTP, error) {
	row, err := m.store.GetUserTOTP(ctx, userID)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("check two-factor status: %w", err)
	}
	if row.ConfirmedAt == nil {
		return nil, nil
	}
	return row, nil
}

// requireConfirmedFactor is confirmedFactor for operations that need one.
func (m *Manager) requireConfirmedFactor(ctx context.Context, userID string) (*db.UserTOTP, error) {
	factor, err := m.confirmedFactor(ctx, userID)
	if err != nil {
		return nil, err
	}
	if factor == nil {
		return nil, ErrTwoFactorNotEnabled
	}
	return factor, nil
}

// SecondFactorChallengeUsername returns the username a live challenge belongs
// to, without spending an attempt, so the caller can apply its per-account
// sign-in throttle before verifying a code.
func (m *Manager) SecondFactorChallengeUsername(challenge string) (string, bool) {
	p, ok := m.challenges.peek(challenge, m.clock())
	if !ok {
		return "", false
	}
	return p.username, true
}

// VerifySecondFactor completes a sign-in that Login answered with
// SecondFactorRequiredError. Exactly one of totpCode and recoveryCode is
// expected. The account must still be active, still have the same password
// and still have the second factor the challenge was issued for; otherwise the
// challenge is discarded and the user signs in again.
func (m *Manager) VerifySecondFactor(ctx context.Context, challenge, totpCode, recoveryCode string) (*SecondFactorSignIn, error) {
	if !m.config.Local.Enabled {
		m.challenges.remove(challenge)
		return nil, ErrLocalAuthDisabled
	}
	// Find the account without spending an attempt, then spend it under the
	// account's lock: a second request for the same challenge waits, and finds
	// the challenge gone once the first completes sign-in.
	peeked, ok := m.challenges.peek(challenge, m.clock())
	if !ok {
		return nil, ErrSecondFactorChallengeInvalid
	}
	unlock := m.accountLocks.lock(peeked.userID)
	defer unlock()
	now := m.clock()
	pending, ok := m.challenges.spend(challenge, now)
	if !ok {
		return nil, ErrSecondFactorChallengeInvalid
	}

	user, err := m.store.GetUser(ctx, pending.userID)
	if err != nil || user.AuthProvider != "local" || user.PasswordHash != pending.passwordHash {
		m.challenges.remove(challenge)
		return nil, ErrSecondFactorChallengeInvalid
	}
	if !user.IsActive {
		m.challenges.remove(challenge)
		return nil, ErrUserNotActive
	}
	factor, err := m.confirmedFactor(ctx, user.ID)
	if err != nil {
		return nil, err
	}
	if factor == nil || factor.FactorID != pending.factorID {
		m.challenges.remove(challenge)
		return nil, ErrSecondFactorChallengeInvalid
	}

	usedRecovery, err := m.consumeSecondFactor(ctx, factor, totpCode, recoveryCode, true, now)
	if err != nil {
		return nil, err
	}
	m.challenges.remove(challenge)

	roles, token, expiresAt, err := m.issueLocalSession(ctx, user)
	if err != nil {
		return nil, err
	}
	return &SecondFactorSignIn{
		User: user, Roles: roles, Token: token, ExpiresAt: expiresAt, RecoveryCodeUsed: usedRecovery,
	}, nil
}

// consumeSecondFactor checks and spends one authenticator code for factor or,
// when allowRecovery is set, one of its recovery codes. It reports whether a
// recovery code was used. Callers hold the account's lock.
func (m *Manager) consumeSecondFactor(ctx context.Context, factor *db.UserTOTP, totpCode, recoveryCode string, allowRecovery bool, now time.Time) (bool, error) {
	switch {
	case totpCode != "" && recoveryCode != "":
		return false, ErrSecondFactorInvalid
	case recoveryCode != "":
		if !allowRecovery {
			return false, ErrSecondFactorInvalid
		}
		normalized, ok := normalizeRecoveryCode(recoveryCode)
		if !ok {
			return false, ErrSecondFactorInvalid
		}
		used, err := m.store.ConsumeUserRecoveryCode(ctx, factor.UserID, hashRecoveryCode(normalized), now)
		if err != nil {
			return false, fmt.Errorf("redeem recovery code: %w", err)
		}
		if !used {
			return false, ErrSecondFactorInvalid
		}
		return true, nil
	case totpCode != "":
		step, ok := matchTOTP(factor.Secret, totpCode, now)
		if !ok {
			return false, ErrSecondFactorInvalid
		}
		fresh, err := m.store.ConsumeUserTOTPStep(ctx, factor.UserID, factor.FactorID, step)
		if err != nil {
			return false, fmt.Errorf("record authenticator code: %w", err)
		}
		if !fresh {
			return false, ErrSecondFactorInvalid
		}
		return false, nil
	default:
		return false, ErrSecondFactorInvalid
	}
}

// requireLocalPasswordSession loads the caller's account and refuses unless
// the caller is a browser session signed in with the local password. API
// tokens and OIDC sessions, including those of a linked local account, cannot
// change the second factor.
func (m *Manager) requireLocalPasswordSession(ctx context.Context, caller *AuthenticatedUser) (*db.User, error) {
	if caller == nil || caller.ID == "" || caller.SessionID == "" || caller.SessionProvider != "local" {
		return nil, ErrTwoFactorLocalSession
	}
	user, err := m.store.GetUser(ctx, caller.ID)
	if err != nil {
		return nil, ErrUserNotFound
	}
	if user.AuthProvider != "local" {
		return nil, ErrTwoFactorLocalSession
	}
	return user, nil
}

// CanManageTwoFactor reports whether caller's session may change two-factor
// settings.
func (m *Manager) CanManageTwoFactor(ctx context.Context, caller *AuthenticatedUser) bool {
	_, err := m.requireLocalPasswordSession(ctx, caller)
	return err == nil
}

// BeginTwoFactorEnrollment re-checks the caller's password and stores a new
// pending authenticator secret. The secret does nothing until
// ConfirmTwoFactorEnrollment proves the app produces matching codes.
func (m *Manager) BeginTwoFactorEnrollment(ctx context.Context, caller *AuthenticatedUser, password string) (*TwoFactorEnrollment, error) {
	user, err := m.requireLocalPasswordSession(ctx, caller)
	if err != nil {
		return nil, err
	}
	if !m.verifyPassword(user.PasswordHash, password) {
		return nil, ErrInvalidCredentials
	}
	secret, err := generateTOTPSecret()
	if err != nil {
		return nil, fmt.Errorf("generate two-factor secret: %w", err)
	}
	unlock := m.accountLocks.lock(user.ID)
	defer unlock()
	now := m.clock()
	if err := m.store.StartUserTOTPEnrollment(ctx, user.ID, secret, now); err != nil {
		if errors.Is(err, db.ErrTwoFactorAlreadyEnabled) {
			return nil, ErrTwoFactorAlreadyEnabled
		}
		return nil, fmt.Errorf("store two-factor enrollment: %w", err)
	}
	return &TwoFactorEnrollment{
		Secret:    secret,
		URI:       totpURI(secret, user.Username),
		Issuer:    TOTPIssuer,
		Account:   user.Username,
		ExpiresAt: now.Add(totpEnrollmentTTL),
	}, nil
}

// ConfirmTwoFactorEnrollment turns the pending secret on when code matches it,
// returns the new recovery codes (shown once) and signs out the account's other
// sessions, which were created without the second factor. Sign-in holds the
// same account lock, so no password-only session can be issued between the
// two.
func (m *Manager) ConfirmTwoFactorEnrollment(ctx context.Context, caller *AuthenticatedUser, code string) ([]string, error) {
	user, err := m.requireLocalPasswordSession(ctx, caller)
	if err != nil {
		return nil, err
	}
	unlock := m.accountLocks.lock(user.ID)
	defer unlock()
	row, err := m.store.GetUserTOTP(ctx, user.ID)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrTwoFactorEnrollmentMissing
	}
	if err != nil {
		return nil, fmt.Errorf("load two-factor enrollment: %w", err)
	}
	if row.ConfirmedAt != nil {
		return nil, ErrTwoFactorAlreadyEnabled
	}
	now := m.clock()
	if !now.Before(row.EnrollmentStartedAt.Add(totpEnrollmentTTL)) {
		if err := m.store.DeletePendingUserTOTP(ctx, user.ID, row.FactorID); err != nil {
			return nil, fmt.Errorf("discard expired two-factor enrollment: %w", err)
		}
		return nil, ErrTwoFactorEnrollmentMissing
	}
	step, ok := matchTOTP(row.Secret, code, now)
	if !ok {
		return nil, ErrSecondFactorInvalid
	}
	codes, hashes, err := newRecoveryCodes()
	if err != nil {
		return nil, err
	}
	err = m.store.ConfirmUserTOTP(ctx, db.TOTPConfirmation{
		UserID:        user.ID,
		FactorID:      row.FactorID,
		Step:          step,
		CodeHashes:    hashes,
		ConfirmedAt:   now,
		KeepSessionID: caller.SessionID,
	})
	if errors.Is(err, db.ErrTwoFactorNotPending) {
		return nil, ErrTwoFactorEnrollmentMissing
	}
	if err != nil {
		return nil, fmt.Errorf("enable two-factor authentication: %w", err)
	}
	return codes, nil
}

// DisableTwoFactor removes the caller's second factor after checking their
// password and one authenticator or recovery code.
func (m *Manager) DisableTwoFactor(ctx context.Context, caller *AuthenticatedUser, password, totpCode, recoveryCode string) error {
	user, err := m.requireLocalPasswordSession(ctx, caller)
	if err != nil {
		return err
	}
	if !m.verifyPassword(user.PasswordHash, password) {
		return ErrInvalidCredentials
	}
	unlock := m.accountLocks.lock(user.ID)
	defer unlock()
	factor, err := m.requireConfirmedFactor(ctx, user.ID)
	if err != nil {
		return err
	}
	if _, err := m.consumeSecondFactor(ctx, factor, totpCode, recoveryCode, true, m.clock()); err != nil {
		return err
	}
	removed, err := m.store.DisableUserTwoFactor(ctx, user.ID, factor.FactorID)
	if err != nil {
		return fmt.Errorf("turn off two-factor authentication: %w", err)
	}
	if !removed {
		return ErrTwoFactorNotEnabled
	}
	return nil
}

// RegenerateRecoveryCodes replaces the caller's recovery codes after checking
// their password and a current authenticator code. A recovery code is not
// accepted here: replacing the codes proves the user still has the app.
func (m *Manager) RegenerateRecoveryCodes(ctx context.Context, caller *AuthenticatedUser, password, totpCode string) ([]string, error) {
	user, err := m.requireLocalPasswordSession(ctx, caller)
	if err != nil {
		return nil, err
	}
	if !m.verifyPassword(user.PasswordHash, password) {
		return nil, ErrInvalidCredentials
	}
	unlock := m.accountLocks.lock(user.ID)
	defer unlock()
	factor, err := m.requireConfirmedFactor(ctx, user.ID)
	if err != nil {
		return nil, err
	}
	if _, err := m.consumeSecondFactor(ctx, factor, totpCode, "", false, m.clock()); err != nil {
		return nil, err
	}
	codes, hashes, err := newRecoveryCodes()
	if err != nil {
		return nil, err
	}
	if err := m.store.ReplaceUserRecoveryCodes(ctx, user.ID, factor.FactorID, hashes); err != nil {
		if errors.Is(err, db.ErrTwoFactorNotEnabled) {
			return nil, ErrTwoFactorNotEnabled
		}
		return nil, fmt.Errorf("replace recovery codes: %w", err)
	}
	return codes, nil
}

// GetTwoFactorStatus reports whether userID has a confirmed second factor and
// how many recovery codes remain.
func (m *Manager) GetTwoFactorStatus(ctx context.Context, userID string) (*TwoFactorStatus, error) {
	row, err := m.store.GetUserTOTP(ctx, userID)
	if errors.Is(err, gorm.ErrRecordNotFound) || (err == nil && row.ConfirmedAt == nil) {
		return &TwoFactorStatus{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("load two-factor status: %w", err)
	}
	remaining, err := m.store.CountUnusedUserRecoveryCodes(ctx, userID)
	if err != nil {
		return nil, fmt.Errorf("count recovery codes: %w", err)
	}
	return &TwoFactorStatus{Enabled: true, EnabledAt: row.ConfirmedAt, RecoveryCodesRemaining: remaining}, nil
}

// ResetUserTwoFactor is the administrative recovery for a user who lost both
// their authenticator and their recovery codes. It removes the target's second
// factor and signs out all of the target's sessions in one transaction, so a
// failure leaves both in place. Administrators use the self-service path for
// their own account, which needs their password and a code.
func (m *Manager) ResetUserTwoFactor(ctx context.Context, actor *AuthenticatedUser, targetUserID string) error {
	if actor != nil && actor.ID == targetUserID {
		return ErrTwoFactorSelfReset
	}
	if _, err := m.store.GetUser(ctx, targetUserID); err != nil {
		return ErrUserNotFound
	}
	unlock := m.accountLocks.lock(targetUserID)
	defer unlock()
	removed, err := m.store.ResetUserTwoFactor(ctx, targetUserID)
	if err != nil {
		return fmt.Errorf("reset two-factor authentication: %w", err)
	}
	if !removed {
		return ErrTwoFactorNotEnabled
	}
	return nil
}

// newRecoveryCodes returns fresh display codes and their stored hashes.
func newRecoveryCodes() ([]string, []string, error) {
	codes, err := generateRecoveryCodes(recoveryCodeCount)
	if err != nil {
		return nil, nil, fmt.Errorf("generate recovery codes: %w", err)
	}
	hashes := make([]string, len(codes))
	for i, code := range codes {
		normalized, _ := normalizeRecoveryCode(code)
		hashes[i] = hashRecoveryCode(normalized)
	}
	return codes, hashes, nil
}
