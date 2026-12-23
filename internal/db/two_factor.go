// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package db

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

var (
	// ErrTwoFactorAlreadyEnabled is returned when an enrollment would replace
	// a confirmed second factor.
	ErrTwoFactorAlreadyEnabled = errors.New("two-factor authentication is already enabled")
	// ErrTwoFactorNotPending is returned when there is no unconfirmed
	// enrollment to confirm.
	ErrTwoFactorNotPending = errors.New("no two-factor enrollment is in progress")
	// ErrTwoFactorNotEnabled is returned when an operation needs a confirmed
	// second factor and the account has none.
	ErrTwoFactorNotEnabled = errors.New("two-factor authentication is not enabled")
)

// GetUserTOTP returns the account's TOTP row, confirmed or pending. It returns
// gorm.ErrRecordNotFound when the account has never started an enrollment.
func (s *Store) GetUserTOTP(ctx context.Context, userID string) (*UserTOTP, error) {
	var row UserTOTP
	if err := s.db.WithContext(ctx).First(&row, "user_id = ?", userID).Error; err != nil {
		return nil, err
	}
	return &row, nil
}

// UserTwoFactorEnabled reports whether the account has a confirmed second
// factor.
func (s *Store) UserTwoFactorEnabled(ctx context.Context, userID string) (bool, error) {
	var count int64
	err := s.db.WithContext(ctx).Model(&UserTOTP{}).
		Where("user_id = ? AND confirmed_at IS NOT NULL", userID).
		Count(&count).Error
	return count > 0, err
}

// StartUserTOTPEnrollment stores secret as the account's pending enrollment,
// with a new factor ID, replacing an earlier pending one. It refuses to replace
// a confirmed factor.
func (s *Store) StartUserTOTPEnrollment(ctx context.Context, userID, secret string, startedAt time.Time) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var existing UserTOTP
		err := tx.First(&existing, "user_id = ?", userID).Error
		switch {
		case err == nil && existing.ConfirmedAt != nil:
			return ErrTwoFactorAlreadyEnabled
		case err == nil:
			if err := tx.Delete(&UserTOTP{}, "user_id = ?", userID).Error; err != nil {
				return err
			}
		case !errors.Is(err, gorm.ErrRecordNotFound):
			return err
		}
		return tx.Create(&UserTOTP{
			UserID:              userID,
			FactorID:            uuid.New().String(),
			Secret:              secret,
			EnrollmentStartedAt: startedAt,
		}).Error
	})
}

// DeletePendingUserTOTP removes the unconfirmed enrollment factorID. A
// confirmed factor, or an enrollment that replaced factorID, is left untouched.
func (s *Store) DeletePendingUserTOTP(ctx context.Context, userID, factorID string) error {
	return s.db.WithContext(ctx).
		Where("user_id = ? AND factor_id = ? AND confirmed_at IS NULL", userID, factorID).
		Delete(&UserTOTP{}).Error
}

// TOTPConfirmation turns on the pending enrollment whose code was checked.
type TOTPConfirmation struct {
	UserID string
	// FactorID is the enrollment the code was checked against. Confirmation
	// fails if another enrollment replaced it.
	FactorID string
	// Step is the time step of the accepted code.
	Step        int64
	CodeHashes  []string
	ConfirmedAt time.Time
	// KeepSessionID is the session that confirmed; every other session of the
	// account is signed out.
	KeepSessionID string
}

// ConfirmUserTOTP turns the pending enrollment on, records the accepted step,
// replaces the account's recovery codes and signs out its other sessions, in
// one transaction. It returns ErrTwoFactorNotPending when that enrollment is no
// longer pending.
func (s *Store) ConfirmUserTOTP(ctx context.Context, c TOTPConfirmation) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		result := tx.Model(&UserTOTP{}).
			Where("user_id = ? AND factor_id = ? AND confirmed_at IS NULL", c.UserID, c.FactorID).
			Updates(map[string]any{"confirmed_at": c.ConfirmedAt, "last_used_step": c.Step})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return ErrTwoFactorNotPending
		}
		if err := replaceRecoveryCodes(tx, c.UserID, c.CodeHashes); err != nil {
			return err
		}
		return deleteUserSessions(tx, c.UserID, c.KeepSessionID)
	})
}

// ConsumeUserTOTPStep records step as used for the confirmed factor factorID
// when it is newer than every step accepted before. It reports false for a
// replayed or older step, or a factor that was replaced, and is safe against
// two concurrent requests presenting the same code: only one update can match.
func (s *Store) ConsumeUserTOTPStep(ctx context.Context, userID, factorID string, step int64) (bool, error) {
	result := s.db.WithContext(ctx).Model(&UserTOTP{}).
		Where("user_id = ? AND factor_id = ? AND confirmed_at IS NOT NULL AND last_used_step < ?", userID, factorID, step).
		Update("last_used_step", step)
	if result.Error != nil {
		return false, result.Error
	}
	return result.RowsAffected == 1, nil
}

// ConsumeUserRecoveryCode marks the unused recovery code with codeHash as used.
// It reports false when no unused code matches; a code redeems at most once,
// even under concurrent requests.
func (s *Store) ConsumeUserRecoveryCode(ctx context.Context, userID, codeHash string, usedAt time.Time) (bool, error) {
	result := s.db.WithContext(ctx).Model(&UserRecoveryCode{}).
		Where("user_id = ? AND code_hash = ? AND used_at IS NULL", userID, codeHash).
		Update("used_at", usedAt)
	if result.Error != nil {
		return false, result.Error
	}
	return result.RowsAffected == 1, nil
}

// CountUnusedUserRecoveryCodes returns how many recovery codes the account can
// still redeem.
func (s *Store) CountUnusedUserRecoveryCodes(ctx context.Context, userID string) (int64, error) {
	var count int64
	err := s.db.WithContext(ctx).Model(&UserRecoveryCode{}).
		Where("user_id = ? AND used_at IS NULL", userID).
		Count(&count).Error
	return count, err
}

// ReplaceUserRecoveryCodes swaps every recovery code for codeHashes. It refuses
// unless factorID is still the account's confirmed second factor.
func (s *Store) ReplaceUserRecoveryCodes(ctx context.Context, userID, factorID string, codeHashes []string) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var count int64
		if err := tx.Model(&UserTOTP{}).
			Where("user_id = ? AND factor_id = ? AND confirmed_at IS NOT NULL", userID, factorID).
			Count(&count).Error; err != nil {
			return err
		}
		if count == 0 {
			return ErrTwoFactorNotEnabled
		}
		return replaceRecoveryCodes(tx, userID, codeHashes)
	})
}

// DisableUserTwoFactor removes the confirmed factor factorID and its recovery
// codes. It reports false, changing nothing, when factorID is no longer the
// account's confirmed factor.
func (s *Store) DisableUserTwoFactor(ctx context.Context, userID, factorID string) (bool, error) {
	removed := false
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		result := tx.Where("user_id = ? AND factor_id = ? AND confirmed_at IS NOT NULL", userID, factorID).Delete(&UserTOTP{})
		if result.Error != nil {
			return result.Error
		}
		if removed = result.RowsAffected > 0; !removed {
			return nil
		}
		return deleteUserTwoFactorRows(tx, userID)
	})
	return removed, err
}

// ResetUserTwoFactor removes the account's confirmed factor and recovery codes
// and signs out all of its sessions, in one transaction. It reports false,
// changing nothing, when the account has no confirmed factor.
func (s *Store) ResetUserTwoFactor(ctx context.Context, userID string) (bool, error) {
	removed := false
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		result := tx.Where("user_id = ? AND confirmed_at IS NOT NULL", userID).Delete(&UserTOTP{})
		if result.Error != nil {
			return result.Error
		}
		if removed = result.RowsAffected > 0; !removed {
			return nil
		}
		if err := deleteUserTwoFactorRows(tx, userID); err != nil {
			return err
		}
		return deleteUserSessions(tx, userID, "")
	})
	return removed, err
}

// deleteUserSessions removes every stored session for userID except
// keepSessionID (pass "" to remove all).
func deleteUserSessions(tx *gorm.DB, userID, keepSessionID string) error {
	q := tx.Where("user_id = ?", userID)
	if keepSessionID != "" {
		q = q.Where("id <> ?", keepSessionID)
	}
	return q.Delete(&Session{}).Error
}

func replaceRecoveryCodes(tx *gorm.DB, userID string, codeHashes []string) error {
	if err := tx.Where("user_id = ?", userID).Delete(&UserRecoveryCode{}).Error; err != nil {
		return err
	}
	rows := make([]UserRecoveryCode, 0, len(codeHashes))
	for _, hash := range codeHashes {
		rows = append(rows, UserRecoveryCode{ID: uuid.New().String(), UserID: userID, CodeHash: hash})
	}
	if len(rows) == 0 {
		return nil
	}
	return tx.Create(&rows).Error
}

// deleteUserTwoFactorRows removes every two-factor row for userID, pending
// enrollment included. Callers run it inside their own transaction.
func deleteUserTwoFactorRows(tx *gorm.DB, userID string) error {
	if err := tx.Where("user_id = ?", userID).Delete(&UserRecoveryCode{}).Error; err != nil {
		return err
	}
	return tx.Where("user_id = ?", userID).Delete(&UserTOTP{}).Error
}
