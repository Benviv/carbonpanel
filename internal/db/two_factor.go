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
// replacing an earlier pending one. It refuses to replace a confirmed factor.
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
			Secret:              secret,
			EnrollmentStartedAt: startedAt,
		}).Error
	})
}

// DeletePendingUserTOTP removes an unconfirmed enrollment. A confirmed factor
// is left untouched.
func (s *Store) DeletePendingUserTOTP(ctx context.Context, userID string) error {
	return s.db.WithContext(ctx).
		Where("user_id = ? AND confirmed_at IS NULL", userID).
		Delete(&UserTOTP{}).Error
}

// ConfirmUserTOTP turns the pending enrollment on, records step as the newest
// accepted code and replaces the account's recovery codes with codeHashes, in
// one transaction.
func (s *Store) ConfirmUserTOTP(ctx context.Context, userID string, step int64, codeHashes []string, confirmedAt time.Time) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		result := tx.Model(&UserTOTP{}).
			Where("user_id = ? AND confirmed_at IS NULL", userID).
			Updates(map[string]any{"confirmed_at": confirmedAt, "last_used_step": step})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return ErrTwoFactorNotPending
		}
		return replaceRecoveryCodes(tx, userID, codeHashes)
	})
}

// ConsumeUserTOTPStep records step as used when it is newer than every step
// accepted before. It reports false for a replayed or older step, and is safe
// against two concurrent requests presenting the same code: only one update
// can match.
func (s *Store) ConsumeUserTOTPStep(ctx context.Context, userID string, step int64) (bool, error) {
	result := s.db.WithContext(ctx).Model(&UserTOTP{}).
		Where("user_id = ? AND confirmed_at IS NOT NULL AND last_used_step < ?", userID, step).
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
// when the account has no confirmed second factor.
func (s *Store) ReplaceUserRecoveryCodes(ctx context.Context, userID string, codeHashes []string) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var count int64
		if err := tx.Model(&UserTOTP{}).
			Where("user_id = ? AND confirmed_at IS NOT NULL", userID).
			Count(&count).Error; err != nil {
			return err
		}
		if count == 0 {
			return ErrTwoFactorNotEnabled
		}
		return replaceRecoveryCodes(tx, userID, codeHashes)
	})
}

// DeleteUserTwoFactor removes the account's TOTP row and recovery codes. It
// reports whether a confirmed second factor was removed.
func (s *Store) DeleteUserTwoFactor(ctx context.Context, userID string) (bool, error) {
	removed := false
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		result := tx.Where("user_id = ? AND confirmed_at IS NOT NULL", userID).Delete(&UserTOTP{})
		if result.Error != nil {
			return result.Error
		}
		removed = result.RowsAffected > 0
		return deleteUserTwoFactorRows(tx, userID)
	})
	return removed, err
}

// DeleteUserSessionsExceptID removes every stored session for userID except the
// one whose ID is keepSessionID (pass "" to remove all).
func (s *Store) DeleteUserSessionsExceptID(ctx context.Context, userID, keepSessionID string) error {
	q := s.db.WithContext(ctx).Where("user_id = ?", userID)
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
