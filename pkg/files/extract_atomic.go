// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package files

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"
)

// ExtractArchiveAtomic extracts an archive into a clean staging directory
// beside targetRoot and swaps it in only after extraction fully succeeds
// (OSS-235). A restore never merges into the live tree: stale files cannot
// survive a successful restore, and a failed extraction leaves the current
// tree untouched. The previous tree is moved aside for the duration of the
// swap and removed only after the new tree is in place; an interrupted swap
// leaves both trees on disk for recovery.
func ExtractArchiveAtomic(ctx context.Context, archivePath, targetRoot string) (int, error) {
	return ExtractArchiveAtomicLimit(ctx, archivePath, targetRoot, DefaultMaxExtractedBytes)
}

// ErrTreeInPlace marks a failed ExtractArchiveAtomic or
// ExtractArchiveAtomicLimit after which the tree that was at targetRoot before
// the call is at targetRoot: the archive could not be extracted beside it, the
// tree could not be moved aside, or it was moved back after the extracted tree
// could not take its place. A failure without the mark promises nothing: the
// tree could not be moved back, or there was none. Test for it with errors.Is.
var ErrTreeInPlace = errors.New("the tree at the target is as it was")

// treeInPlace adds ErrTreeInPlace to an error and leaves its text as it is.
type treeInPlace struct{ error }

func (e treeInPlace) Unwrap() error        { return e.error }
func (e treeInPlace) Is(target error) bool { return target == ErrTreeInPlace }

// ExtractArchiveAtomicLimit is ExtractArchiveAtomic with an explicit aggregate
// uncompressed budget, as ExtractArchiveLimit is to ExtractArchive.
func ExtractArchiveAtomicLimit(ctx context.Context, archivePath, targetRoot string, maxBytes int64) (int, error) {
	return extractArchiveAtomic(ctx, archivePath, targetRoot, maxBytes, os.Rename)
}

// extractArchiveAtomic takes the function that moves a tree, so that a test can
// make one move fail.
func extractArchiveAtomic(ctx context.Context, archivePath, targetRoot string, maxBytes int64, rename func(from, to string) error) (int, error) {
	suffix := fmt.Sprintf("-%d", time.Now().UnixNano())
	staging := targetRoot + ".restore-stage" + suffix
	previous := targetRoot + ".restore-old" + suffix

	count, err := ExtractArchiveLimit(ctx, archivePath, staging, nil, maxBytes)
	if err != nil {
		_ = os.RemoveAll(staging)
		if _, serr := os.Stat(targetRoot); serr != nil {
			return 0, err
		}
		return 0, treeInPlace{err}
	}

	// Remember who owned the tree being replaced. The replacement was
	// extracted by this process, which is usually root while the game runs as
	// an unprivileged user; without this, a restore leaves a data directory the
	// game cannot write and the server will not start.
	previousOwner, hadPreviousOwner := ownerOf(targetRoot)

	hadPrevious := false
	if _, err := os.Stat(targetRoot); err == nil {
		if err := rename(targetRoot, previous); err != nil {
			_ = os.RemoveAll(staging)
			return 0, treeInPlace{fmt.Errorf("preserve current data before restore: %w", err)}
		}
		hadPrevious = true
	}
	if err := rename(staging, targetRoot); err != nil {
		_ = os.RemoveAll(staging)
		if hadPrevious {
			if rerr := rename(previous, targetRoot); rerr != nil {
				return 0, fmt.Errorf("activate restored tree: %v (also failed to move the previous tree back: %w)", err, rerr)
			}
			return 0, treeInPlace{fmt.Errorf("activate restored tree: %w", err)}
		}
		return 0, fmt.Errorf("activate restored tree: %w", err)
	}
	if hadPreviousOwner {
		// Best-effort: a restore that already produced the right bytes must not
		// be reported as failed because of an ownership detail.
		_ = applyOwnership(previousOwner, targetRoot, true)
	}
	if hadPrevious {
		_ = os.RemoveAll(previous)
	}
	return count, nil
}
