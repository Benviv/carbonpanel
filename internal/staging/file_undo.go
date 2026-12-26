// SPDX-License-Identifier: MPL-2.0
package staging

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strings"

	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/nodestorage"
	"github.com/athNdev/carbon-panel/internal/storageworker"
	"github.com/google/uuid"
)

const undoRoot = ".carbon-panel/undo"

type undoEntry struct {
	RowID   string `json:"row_id,omitempty"`
	Target  string `json:"target"`
	Source  string `json:"source,omitempty"`
	Action  string `json:"action,omitempty"`
	Backup  string `json:"backup,omitempty"`
	Existed bool   `json:"existed"`
	Size    int64  `json:"size"`
	SHA256  string `json:"sha256,omitempty"`
}

type streamCopy struct {
	size            int64
	sha256          string
	commitAttempted bool
}

func copyStream(ctx context.Context, acc nodestorage.Accessor, src, dst string, want *undoEntry, limit int64) (streamCopy, error) {
	var result streamCopy
	r, err := acc.OpenRead(ctx, src)
	if err != nil {
		return result, err
	}
	defer func() { _ = r.Close() }()
	w, err := acc.BeginWrite(ctx, dst, max(1, limit))
	if err != nil {
		return result, err
	}
	defer func() { _ = w.Close() }()
	h := sha256.New()
	n, err := io.CopyBuffer(io.MultiWriter(w, h), io.LimitReader(r, limit+1), make([]byte, storageworker.ChunkBytes))
	err = errors.Join(err, r.Close())
	result.size = n
	if err != nil {
		return result, err
	}
	if n > limit {
		return result, fmt.Errorf("staged transfer exceeds %d bytes", limit)
	}
	sum := hex.EncodeToString(h.Sum(nil))
	result.sha256 = sum
	if want != nil && (n != want.Size || sum != want.SHA256) {
		return result, fmt.Errorf("staged recovery checksum mismatch for %s", want.Target)
	}
	// Mark before Commit so an unacknowledged commit still triggers recovery
	// restoration rather than silently skipping a possibly written target.
	result.commitAttempted = true
	if err = w.Commit(); err != nil {
		return result, err
	}
	return result, nil
}

func fileSHA256(ctx context.Context, acc nodestorage.Accessor, target string) (int64, string, error) {
	before, err := acc.Stat(target)
	if err != nil {
		return 0, "", err
	}
	if !before.Mode().IsRegular() {
		return 0, "", fmt.Errorf("staged target %s is not a regular file", target)
	}
	r, err := acc.OpenRead(ctx, target)
	if err != nil {
		return 0, "", err
	}
	defer func() { _ = r.Close() }()
	h := sha256.New()
	n, err := io.CopyBuffer(h, io.LimitReader(r, storageworker.MaxStreamBytes+1), make([]byte, storageworker.ChunkBytes))
	err = errors.Join(err, r.Close())
	if err != nil {
		return 0, "", err
	}
	if n > storageworker.MaxStreamBytes {
		return 0, "", fmt.Errorf("staged target %s exceeds %d bytes", target, storageworker.MaxStreamBytes)
	}
	after, err := acc.Stat(target)
	if err != nil {
		return 0, "", err
	}
	if !after.Mode().IsRegular() || after.Size() != before.Size() || !after.ModTime().Equal(before.ModTime()) {
		return 0, "", fmt.Errorf("staged target %s changed while reading checksum", target)
	}
	return n, hex.EncodeToString(h.Sum(nil)), nil
}

type pendingFile struct {
	rowID  string
	kind   string
	source string
	target string
	action string
}

func normalizeStagedTarget(target string) string {
	return strings.ToLower(path.Clean(strings.ReplaceAll(target, "\\", "/")))
}

func buildStreamingFiles(acc nodestorage.Accessor, rows []storage.StagedContentChange) ([]pendingFile, error) {
	var files []pendingFile
	byTarget := make(map[string]int)
	appendFile := func(item pendingFile) error {
		norm := normalizeStagedTarget(item.target)
		if norm == undoRoot || strings.HasPrefix(norm, undoRoot+"/") {
			return fmt.Errorf("staged target %q is reserved for recovery", item.target)
		}
		if prev, exists := byTarget[norm]; exists {
			return fmt.Errorf("staged batch has duplicate target %q (entries %d and %d)", item.target, prev, len(files))
		}
		byTarget[norm] = len(files)
		files = append(files, item)
		return nil
	}
	for _, row := range rows {
		if row.Kind == storage.StagedKindModule {
			continue
		}
		norm := normalizeStagedTarget(row.TargetPath)
		if norm == undoRoot || strings.HasPrefix(norm, undoRoot+"/") {
			return nil, fmt.Errorf("staged target %q is reserved for recovery", row.TargetPath)
		}
		if row.Kind == storage.StagedKindModpack {
			entries, err := modpackFiles(acc, row.StagePath)
			if err != nil {
				return nil, err
			}
			for _, e := range entries {
				if err := appendFile(pendingFile{rowID: row.ID, kind: row.Kind, source: e.stage, target: e.live, action: storage.StagedActionReplace}); err != nil {
					return nil, err
				}
			}
		} else {
			if err := appendFile(pendingFile{rowID: row.ID, kind: row.Kind, source: row.StagePath, target: row.TargetPath, action: row.Action}); err != nil {
				return nil, err
			}
		}
	}
	return files, nil
}

func commitStreamingFiles(ctx context.Context, acc nodestorage.Accessor, rows []storage.StagedContentChange, publication *publicationAttempt) ([]fileSnap, error) {
	files, err := buildStreamingFiles(acc, rows)
	if err != nil {
		return nil, err
	}
	if len(files) == 0 {
		if publication != nil && len(rows) > 0 {
			if publication.phase() == storage.PublicationPreparing {
				if err := publication.recordSnapshot(ctx, []undoEntry{}); err != nil {
					return nil, err
				}
			}
			if publication.phase() == storage.PublicationPrepared {
				if err := publication.markApplying(ctx); err != nil {
					return nil, err
				}
			}
		}
		return nil, nil
	}
	if len(files) > 500000 {
		return nil, errors.New("staged batch has too many files")
	}
	batchID := rows[0].BatchID
	if publication != nil && publication.record != nil && publication.record.BatchID != "" {
		batchID = publication.record.BatchID
	}
	if _, err := uuid.Parse(batchID); err != nil {
		return nil, fmt.Errorf("invalid staged batch recovery identity: %w", err)
	}
	recovery := path.Join(undoRoot, batchID)
	if publication != nil {
		restored, err := preparePublicationRecovery(ctx, acc, publication, batchID, recovery)
		if err != nil {
			return nil, err
		}
		if restored {
			reloaded, err := publication.store.ListBatchContent(ctx, batchID)
			if err != nil {
				return nil, err
			}
			rows = reloaded
			files, err = buildStreamingFiles(acc, rows)
			if err != nil {
				return nil, err
			}
			if len(files) == 0 {
				return nil, nil
			}
		}
	} else if _, err := acc.Stat(recovery); err == nil {
		return nil, fmt.Errorf("staged recovery %q exists; recover before retrying", recovery)
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	if err := acc.MkdirAllMode(recovery, 0700); err != nil {
		return nil, err
	}
	abortPreparation := func(err error) ([]fileSnap, error) {
		return nil, fmt.Errorf("staged undo preparation failed at %q: %w", recovery, errors.Join(err, acc.RemoveAll(recovery)))
	}
	snaps := make([]fileSnap, 0, len(files))
	manifest := make([]undoEntry, 0, len(files))
	var total int64
	for i, file := range files {
		info, err := acc.Stat(file.target)
		if err != nil && !os.IsNotExist(err) {
			return abortPreparation(err)
		}
		item := fileSnap{target: file.target, recoveryRoot: recovery}
		record := undoEntry{RowID: file.rowID, Target: file.target, Source: file.source, Action: file.action}
		if err == nil {
			if !info.Mode().IsRegular() {
				return abortPreparation(fmt.Errorf("staged target %s is not a regular file", file.target))
			}
			item.existed = true
			item.backup = path.Join(recovery, fmt.Sprintf("%06d.data", i))
			record.Existed = true
			record.Backup = item.backup
			copied, err := copyStream(ctx, acc, file.target, item.backup, nil, storageworker.MaxStreamBytes-total)
			if err != nil {
				return abortPreparation(err)
			}
			total += copied.size
			if total > storageworker.MaxStreamBytes {
				return abortPreparation(errors.New("staged undo exceeds 64 GiB limit"))
			}
			record.Size = copied.size
			record.SHA256 = copied.sha256
			item.size = copied.size
			item.sha256 = copied.sha256
		}
		snaps = append(snaps, item)
		manifest = append(manifest, record)
	}
	if publication != nil {
		if err := publication.recordSnapshot(ctx, manifest); err != nil {
			return abortPreparation(err)
		}
		if err := publication.markApplying(ctx); err != nil {
			return abortPreparation(err)
		}
	} else {
		body, err := json.Marshal(struct {
			Version int         `json:"version"`
			BatchID string      `json:"batch_id"`
			Entries []undoEntry `json:"entries"`
		}{1, batchID, manifest})
		if err != nil {
			return abortPreparation(err)
		}
		if err := acc.WriteFile(path.Join(recovery, "manifest.json"), body); err != nil {
			return abortPreparation(err)
		}
	}
	// All old contents and the recovery snapshot exist before the first mutation.
	var published int64
	for i, file := range files {
		if err := ctx.Err(); err != nil {
			return snaps, err
		}
		if file.action == storage.StagedActionDelete {
			err := acc.Remove(file.target)
			if err == nil || !os.IsNotExist(err) {
				snaps[i].mutated = true
			}
			if err != nil && !os.IsNotExist(err) {
				return snaps, err
			}
		} else {
			copied, err := copyStream(ctx, acc, file.source, file.target, nil, storageworker.MaxStreamBytes-published)
			snaps[i].mutated = copied.commitAttempted
			if err != nil {
				return snaps, err
			}
			published += copied.size
		}
	}
	return snaps, nil
}

func restoreFiles(ctx context.Context, acc nodestorage.Accessor, snaps []fileSnap) error {
	var failed error
	for i := len(snaps) - 1; i >= 0; i-- {
		item := snaps[i]
		if !item.mutated {
			continue
		}
		if item.existed {
			_, err := copyStream(ctx, acc, item.backup, item.target, &undoEntry{Target: item.target, Size: item.size, SHA256: item.sha256}, item.size)
			if err != nil {
				failed = errors.Join(failed, fmt.Errorf("staged rollback incomplete; recovery %q: %w", item.recoveryRoot, err))
			}
		} else if err := acc.Remove(item.target); err != nil && !os.IsNotExist(err) {
			failed = errors.Join(failed, err)
		}
	}
	if failed != nil {
		return failed
	}
	seen := map[string]bool{}
	for _, item := range snaps {
		if !seen[item.recoveryRoot] {
			seen[item.recoveryRoot] = true
			failed = errors.Join(failed, acc.RemoveAll(item.recoveryRoot))
		}
	}
	return failed
}

func cleanupBatchRecovery(ctx context.Context, store *storage.Store, server *storage.Server, batchID string, resolver *nodestorage.Resolver) error {
	if _, err := uuid.Parse(batchID); err != nil {
		return err
	}
	acc, err := openAccessor(ctx, store, server, resolver)
	if err != nil {
		return err
	}
	defer func() { _ = acc.Close() }()
	return acc.RemoveAll(path.Join(undoRoot, batchID))
}
