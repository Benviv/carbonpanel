// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package services

import (
	"bytes"
	"context"
	"crypto/sha512"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"
	"time"

	"connectrpc.com/connect"
	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/nodestorage"
	"github.com/athNdev/carbon-panel/internal/staging"
	"github.com/athNdev/carbon-panel/internal/storageworker"
	"github.com/google/uuid"
)

// stagedContentRoot is outside mods, datapacks, and the world. Apply (a later
// change) is what copies these bytes onto the live tree.
const stagedContentRoot = ".carbon-panel/staged"

// maxStagedContentBytes bounds one staged content stream. It is a variable so
// tests can inject a small cap; production keeps the accessor stream ceiling.
var maxStagedContentBytes int64 = storageworker.MaxStreamBytes

var errStagedPath = errors.New("invalid staged path")

// errStagedModValidation marks a definitive refusal of the reviewed mod bytes
// or identity. It is not a storage failure and must not be retried.
var errStagedModValidation = errors.New("invalid staged mod")

// contentStageFence is the batch identity an operator reviewed before staging
// content. A nil fence keeps the unfenced test seam.
type contentStageFence struct {
	batchID  string
	revision int64
}

func safeStageTarget(rel string) (string, error) {
	rel = strings.TrimSpace(strings.ReplaceAll(rel, "\\", "/"))
	if rel == "" || strings.HasPrefix(rel, "/") || strings.Contains(rel, ":") {
		return "", fmt.Errorf("%w: %q", errStagedPath, rel)
	}
	clean := path.Clean(rel)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return "", fmt.Errorf("%w: %q", errStagedPath, rel)
	}
	for _, reserved := range []string{stagedContentRoot, ".carbon-panel/undo"} {
		folded := strings.ToLower(clean)
		if folded == reserved || strings.HasPrefix(folded, reserved+"/") {
			return "", fmt.Errorf("%w: %q", errStagedPath, rel)
		}
	}
	return clean, nil
}

func stagedFileBase(name string) (string, error) {
	base := path.Base(strings.ReplaceAll(name, "\\", "/"))
	if base == "" || base == "." || base == ".." {
		return "", fmt.Errorf("%w: file name %q", errStagedPath, name)
	}
	return base, nil
}

func serverAccessor(ctx context.Context, store *storage.Store, server *storage.Server, resolver *nodestorage.Resolver) (nodestorage.Accessor, error) {
	if _, err := dataRootFor(ctx, store, server, true, resolver); err != nil {
		return nil, err
	}
	info, err := storageNodeInfo(ctx, store, server.NodeID)
	if err != nil {
		return nil, err
	}
	return resolver.ForNode(ctx, info, server.DataPath)
}

// stageContentBytes records an install, replace, or delete on the open batch.
// Install and replace bytes are written through nodestorage under
// .carbon-panel/staged. A delete records the live path and writes nothing.
// The server's mods directory, datapacks directory, and world are not modified.
// Callers that already hold a stream should use stageContentReader so the
// payload is never buffered in controller memory.
func stageContentBytes(ctx context.Context, store *storage.Store, server *storage.Server, resolver *nodestorage.Resolver, kind, action, targetRel, fileName string, data []byte) (*storage.StagedContentChange, error) {
	return stageContentReader(ctx, store, server, resolver, kind, action, targetRel, fileName, bytes.NewReader(data), maxStagedContentBytes)
}

// stageContentReader writes an install or replace payload to the staged area
// directly from src, enforcing limit while streaming. A payload that exceeds
// the limit, fails mid-read or is canceled leaves no partial staged file and
// no staged row.
func stageContentReader(ctx context.Context, store *storage.Store, server *storage.Server, resolver *nodestorage.Resolver, kind, action, targetRel, fileName string, src io.Reader, limit int64) (*storage.StagedContentChange, error) {
	return stageContentReaderExpectingRevision(ctx, store, server, resolver, kind, action, targetRel, fileName, src, limit, nil)
}

// stageContentReaderExpectingRevision stages a content stream only when the
// open batch is still the identity the caller reviewed. It is the production
// path for content staged from a reviewed screen; the fence also refuses a
// repeated stage for the same target instead of adding an unreviewed row.
func stageContentReaderExpectingRevision(ctx context.Context, store *storage.Store, server *storage.Server, resolver *nodestorage.Resolver, kind, action, targetRel, fileName string, src io.Reader, limit int64, fence *contentStageFence) (*storage.StagedContentChange, error) {
	target, err := safeStageTarget(targetRel)
	if err != nil {
		return nil, err
	}
	base, err := stagedFileBase(fileName)
	if err != nil {
		return nil, err
	}
	acc, err := serverAccessor(ctx, store, server, resolver)
	if err != nil {
		return nil, err
	}
	defer func() { _ = acc.Close() }()

	id := uuid.New().String()
	stagePath := ""
	if action != storage.StagedActionDelete {
		stagePath = stagedContentRoot + "/" + id + "/" + base
		if _, err := nodestorage.WriteFrom(ctx, acc, stagePath, src, limit); err != nil {
			_ = acc.RemoveAll(stagedContentRoot + "/" + id)
			return nil, err
		}
	}
	staged := &storage.StagedContentChange{
		ID:         id,
		ServerID:   server.ID,
		Kind:       kind,
		Action:     action,
		TargetPath: target,
		StagePath:  stagePath,
		FileName:   base,
	}
	var row *storage.StagedContentChange
	if fence != nil {
		row, err = store.AddStagedContentExpectingRevision(ctx, staged, fence.batchID, fence.revision)
	} else {
		row, err = store.AddStagedContent(ctx, staged)
	}
	if err != nil {
		if stagePath != "" {
			_ = acc.RemoveAll(stagedContentRoot + "/" + id)
		}
		return nil, err
	}
	return row, nil
}

// approvedModRelease is the provider release the operator reviewed. Admission
// records it only after the staged bytes match SHA512, so publication can rely
// on the durable row instead of a mutable sidecar.
type approvedModRelease struct {
	SHA512    string
	Provider  string
	ProjectID string
	VersionID string
	Filename  string
}

// stageModContentToBatch writes candidate bytes and inserts the staged row
// only while the reviewed batch is still open with the reviewed window.
func stageModContentToBatch(ctx context.Context, store *storage.Store, server *storage.Server, resolver *nodestorage.Resolver,
	batchID string, window storage.UpdateWindow, applyAt *time.Time, idleMinutes int,
	targetRel, fileName string, data []byte, expectedLiveSha512 string, approved approvedModRelease,
	reviewedLoader storage.ModLoader, reviewedVersion string) (*storage.StagedContentChange, error) {
	target, err := safeStageTarget(targetRel)
	if err != nil {
		return nil, err
	}
	base, err := stagedFileBase(fileName)
	if err != nil {
		return nil, err
	}
	if approved.SHA512 != "" {
		sum := sha512.Sum512(data)
		if !strings.EqualFold(hex.EncodeToString(sum[:]), approved.SHA512) {
			return nil, fmt.Errorf("%w: candidate bytes do not match the approved SHA-512", errStagedModValidation)
		}
		approved.SHA512 = strings.ToLower(approved.SHA512)
		approved.Provider = strings.ToLower(strings.TrimSpace(approved.Provider))
		approved.ProjectID = strings.TrimSpace(approved.ProjectID)
		approved.VersionID = strings.TrimSpace(approved.VersionID)
		approved.Filename = strings.TrimSpace(approved.Filename)
		if approved.Filename != "" && (strings.ContainsAny(approved.Filename, "/\\") || !strings.HasSuffix(strings.ToLower(approved.Filename), ".jar")) {
			return nil, fmt.Errorf("%w: approved candidate filename is not a bare JAR name", errStagedModValidation)
		}
	}
	acc, err := serverAccessor(ctx, store, server, resolver)
	if err != nil {
		return nil, err
	}
	defer func() { _ = acc.Close() }()
	id := uuid.New().String()
	stagePath := stagedContentRoot + "/" + id + "/" + base
	if _, err := nodestorage.WriteFrom(ctx, acc, stagePath, bytes.NewReader(data), maxModUpdateBytes); err != nil {
		_ = acc.RemoveAll(stagedContentRoot + "/" + id)
		return nil, err
	}
	row := &storage.StagedContentChange{
		ID:                     id,
		ServerID:               server.ID,
		Kind:                   storage.StagedKindMod,
		Action:                 storage.StagedActionReplace,
		TargetPath:             target,
		StagePath:              stagePath,
		FileName:               base,
		ExpectedLiveSha512:     expectedLiveSha512,
		ReviewedRuntimeLoader:  string(reviewedLoader),
		ReviewedRuntimeVersion: reviewedVersion,
		ApprovedSha512:         approved.SHA512,
		ApprovedProvider:       approved.Provider,
		ApprovedProjectID:      approved.ProjectID,
		ApprovedVersionID:      approved.VersionID,
		ApprovedFilename:       approved.Filename,
	}
	if err := store.AddStagedContentToBatch(ctx, row, batchID, window, applyAt, idleMinutes); err != nil {
		_ = acc.RemoveAll(stagedContentRoot + "/" + id)
		return nil, err
	}
	return row, nil
}

// discardStagedContent replaces the row before it removes staged bytes. The row
// update is the durable effect: a crash after it leaves only unreferenced
// bytes, which startup reconciliation removes. A discarded DELETE row therefore
// never stays staged for a later apply to remove live data.
func discardStagedContent(ctx context.Context, store *storage.Store, server *storage.Server, resolver *nodestorage.Resolver, id string) error {
	row, err := store.GetStagedContent(ctx, id)
	if err != nil {
		return err
	}
	if row.ServerID != server.ID {
		return fmt.Errorf("staged content %s is not on this server", id)
	}
	discarded, err := store.DiscardStagedContent(ctx, id)
	if err != nil {
		return err
	}
	return removeStagedContentBytes(ctx, store, server, resolver, *discarded)
}

// removeStagedContentBytes deletes the staged directory for a row that is
// already discarded. A delete item has no bytes to remove.
func removeStagedContentBytes(ctx context.Context, store *storage.Store, server *storage.Server, resolver *nodestorage.Resolver, row storage.StagedContentChange) error {
	if row.StagePath == "" {
		return nil
	}
	acc, err := serverAccessor(ctx, store, server, resolver)
	if err != nil {
		return err
	}
	defer func() { _ = acc.Close() }()
	return staging.RemoveStagedBytes(acc, row.StagePath)
}

func stageContentError(err error) error {
	switch connect.CodeOf(err) {
	case connect.CodeAborted, connect.CodeFailedPrecondition:
		return err
	}
	switch {
	case nodestorage.IsUnavailable(err):
		return connect.NewError(connect.CodeUnavailable, err)
	case nodestorage.IsEscape(err), errors.Is(err, errStagedPath):
		return connect.NewError(connect.CodeInvalidArgument, err)
	case errors.Is(err, storage.ErrUpdateBatchConflict), errors.Is(err, storage.ErrNoOpenUpdateBatch),
		errors.Is(err, storage.ErrDuplicateStagedTarget), errors.Is(err, storage.ErrModpackBatchConflict):
		return connect.NewError(connect.CodeFailedPrecondition, err)
	default:
		return connect.NewError(connect.CodeInternal, err)
	}
}
