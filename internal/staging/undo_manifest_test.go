// SPDX-License-Identifier: MPL-2.0
package staging

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/nodestorage"
	"github.com/athNdev/carbon-panel/internal/storageworker"
)

// manifestAccessor records how a batch's recovery manifest is written and
// read, and can fail each step of it.
type manifestAccessor struct {
	nodestorage.Accessor
	calls                                   []string
	failStat, failOpen, failRead, failClose error
	failBegin, failWrite, failCommit        error
	statSize                                int64
	streamed                                int64
	open                                    int
}

func isManifest(rel string) bool { return path.Base(rel) == "manifest.json" }

func (a *manifestAccessor) WriteFile(rel string, data []byte) error {
	if isManifest(rel) {
		a.calls = append(a.calls, "small write")
	}
	return a.Accessor.WriteFile(rel, data)
}

func (a *manifestAccessor) ReadFile(rel string) ([]byte, error) {
	if isManifest(rel) {
		a.calls = append(a.calls, "small read")
	}
	return a.Accessor.ReadFile(rel)
}

func (a *manifestAccessor) Stat(rel string) (os.FileInfo, error) {
	info, err := a.Accessor.Stat(rel)
	if !isManifest(rel) || err != nil {
		return info, err
	}
	if a.failStat != nil {
		return nil, a.failStat
	}
	if a.statSize != 0 {
		return sizedInfo{info, a.statSize}, nil
	}
	return info, nil
}

type sizedInfo struct {
	os.FileInfo
	size int64
}

func (i sizedInfo) Size() int64 { return i.size }

func (a *manifestAccessor) OpenRead(ctx context.Context, rel string) (storageworker.ReadHandle, error) {
	if !isManifest(rel) {
		return a.Accessor.OpenRead(ctx, rel)
	}
	a.calls = append(a.calls, "stream read")
	if a.failOpen != nil {
		return nil, a.failOpen
	}
	r, err := a.Accessor.OpenRead(ctx, rel)
	if err != nil {
		return nil, err
	}
	a.open++
	return &countedRead{ReadHandle: r, given: &a.streamed, open: &a.open, err: a.failRead, closeErr: a.failClose}, nil
}

// countedRead counts what it gives and whether it is closed. With err set it
// gives one mebibyte and then fails. With closeErr set its close fails.
type countedRead struct {
	storageworker.ReadHandle
	given         *int64
	open          *int
	err, closeErr error
}

func (r *countedRead) Close() error {
	*r.open--
	return errors.Join(r.ReadHandle.Close(), r.closeErr)
}

func (r *countedRead) Read(p []byte) (int, error) {
	if r.err != nil {
		if *r.given >= 1<<20 {
			return 0, r.err
		}
		p = p[:min(int64(len(p)), 1<<20-*r.given)]
	}
	n, err := r.ReadHandle.Read(p)
	*r.given += int64(n)
	return n, err
}

func (a *manifestAccessor) BeginWrite(ctx context.Context, rel string, limit int64) (storageworker.AtomicWriter, error) {
	if !isManifest(rel) {
		return a.Accessor.BeginWrite(ctx, rel, limit)
	}
	a.calls = append(a.calls, fmt.Sprintf("stream write up to %d", limit))
	if a.failBegin != nil {
		return nil, a.failBegin
	}
	w, err := a.Accessor.BeginWrite(ctx, rel, limit)
	if err != nil {
		return nil, err
	}
	return &failingWrite{AtomicWriter: w, write: a.failWrite, commit: a.failCommit}, nil
}

type failingWrite struct {
	storageworker.AtomicWriter
	write, commit error
}

func (w *failingWrite) Write(p []byte) (int, error) {
	if w.write != nil {
		// Half of it arrives before the failure.
		n, _ := w.AtomicWriter.Write(p[:len(p)/2])
		return n, w.write
	}
	return w.AtomicWriter.Write(p)
}

func (w *failingWrite) Commit() error {
	if w.commit != nil {
		return w.commit
	}
	return w.AtomicWriter.Commit()
}

const manifestTestFiles = 10

// manifestBatch stages manifestTestFiles files that each replace a live file.
// The row ids are idBytes long, so that a few files make a manifest of any
// size. With ids as the panel makes them, a manifest passes 8 MiB at about
// 21,000 files.
func manifestBatch(t *testing.T, idBytes int) (*manifestAccessor, []storage.StagedContentChange, string) {
	t.Helper()
	local, err := nodestorage.NewLocal(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = local.Close() })
	require.NoError(t, local.MkdirAll("config"))
	require.NoError(t, local.MkdirAll(".carbon-panel/staged/pack"))
	batch := uuid.NewString()
	rows := make([]storage.StagedContentChange, 0, manifestTestFiles)
	for i := range manifestTestFiles {
		target := fmt.Sprintf("config/setting-%d.toml", i)
		stage := fmt.Sprintf(".carbon-panel/staged/pack/setting-%d.toml", i)
		require.NoError(t, local.WriteFile(target, []byte("old")))
		require.NoError(t, local.WriteFile(stage, []byte("new")))
		rows = append(rows, storage.StagedContentChange{
			ID: fmt.Sprintf("%d-%s", i, strings.Repeat("r", idBytes)), BatchID: batch,
			Kind: storage.StagedKindFile, Action: storage.StagedActionReplace, TargetPath: target, StagePath: stage,
		})
	}
	return &manifestAccessor{Accessor: local}, rows, batch
}

const (
	smallManifestIDs = 36
	// Ten ids of a mebibyte make a manifest of ten: over the 8 MiB of a
	// small-file write.
	largeManifestIDs = 1 << 20
)

func requireLiveFiles(t *testing.T, acc nodestorage.Accessor, want string) {
	t.Helper()
	for i := range manifestTestFiles {
		got, err := acc.ReadFile(fmt.Sprintf("config/setting-%d.toml", i))
		require.NoError(t, err)
		require.Equal(t, want, string(got), "live file %d", i)
	}
}

func requireRecoveryTree(t *testing.T, acc nodestorage.Accessor, batch string, kept bool) {
	t.Helper()
	_, err := acc.Stat(path.Join(undoRoot, batch))
	if kept {
		require.NoError(t, err, "the recovery tree is gone")
		return
	}
	require.True(t, os.IsNotExist(err), "the recovery tree is still there: %v", err)
}

func lowerUndoManifestLimit(t *testing.T, limit int64) {
	t.Helper()
	old := undoManifestMaxBytes
	undoManifestMaxBytes = limit
	t.Cleanup(func() { undoManifestMaxBytes = old })
}

// A batch whose recovery manifest is over 8 MiB is published, and can be put
// back by the run that published it and by a later recovery from the manifest.
// Before, it was refused after every file it would replace had been copied.
func TestBatchWithAnUndoManifestOverTheSmallFileLimit(t *testing.T) {
	for name, undo := range map[string]func(context.Context, nodestorage.Accessor, []fileSnap, string) error{
		"is put back by the run that published it": func(ctx context.Context, acc nodestorage.Accessor, snaps []fileSnap, _ string) error {
			return restoreFiles(ctx, acc, snaps)
		},
		"is put back from its manifest": func(ctx context.Context, acc nodestorage.Accessor, _ []fileSnap, batch string) error {
			return restoreBatchRecovery(ctx, acc, batch)
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			acc, rows, batch := manifestBatch(t, largeManifestIDs)

			snaps, err := commitFiles(ctx, acc, rows)
			require.NoError(t, err)
			require.Len(t, snaps, manifestTestFiles)
			requireLiveFiles(t, acc, "new")
			info, err := acc.Accessor.Stat(path.Join(undoRoot, batch, "manifest.json"))
			require.NoError(t, err)
			require.Greater(t, info.Size(), storageworker.SmallFileBytes)
			// 1,024 bytes for each of the 500,000 files that a batch may hold.
			require.Equal(t, []string{"stream write up to 512000000"}, acc.calls)

			acc.calls = nil
			require.NoError(t, undo(ctx, acc, snaps, batch))
			requireLiveFiles(t, acc, "old")
			requireRecoveryTree(t, acc, batch, false)
			require.Zero(t, acc.open, "a stream of the manifest was left open")
			if strings.Contains(name, "manifest") {
				require.Equal(t, []string{"stream read"}, acc.calls)
			}
		})
	}
}

// A manifest that a small-file write takes is written and read as before.
func TestUndoManifestWithinTheSmallFileLimitIsWrittenAndReadAsBefore(t *testing.T) {
	ctx := context.Background()
	acc, rows, batch := manifestBatch(t, smallManifestIDs)

	_, err := commitFiles(ctx, acc, rows)
	require.NoError(t, err)
	requireLiveFiles(t, acc, "new")
	require.Equal(t, []string{"small write"}, acc.calls)

	acc.calls = nil
	require.NoError(t, restoreBatchRecovery(ctx, acc, batch))
	requireLiveFiles(t, acc, "old")
	requireRecoveryTree(t, acc, batch, false)
	require.Equal(t, []string{"small read"}, acc.calls)
}

// A manifest that cannot be written is found before a live file changes: the
// batch is refused and the copies made for it are removed.
func TestUndoManifestThatCannotBeWrittenRefusesTheBatch(t *testing.T) {
	failed := errors.New("the node stopped answering")
	for name, test := range map[string]struct {
		limit int64
		set   func(*manifestAccessor)
		want  string
	}{
		"over its limit":         {limit: 9 << 20, want: "exceeds the 9437184 byte limit"},
		"the stream cannot open": {set: func(a *manifestAccessor) { a.failBegin = failed }, want: failed.Error()},
		"a write fails part way": {set: func(a *manifestAccessor) { a.failWrite = failed }, want: failed.Error()},
		"the commit fails":       {set: func(a *manifestAccessor) { a.failCommit = failed }, want: failed.Error()},
	} {
		t.Run(name, func(t *testing.T) {
			acc, rows, batch := manifestBatch(t, largeManifestIDs)
			if test.limit != 0 {
				lowerUndoManifestLimit(t, test.limit)
			}
			if test.set != nil {
				test.set(acc)
			}

			snaps, err := commitFiles(context.Background(), acc, rows)
			require.ErrorContains(t, err, "staged undo preparation failed")
			require.ErrorContains(t, err, test.want)
			require.Empty(t, snaps)
			requireLiveFiles(t, acc, "old")
			requireRecoveryTree(t, acc, batch, false)
			if test.limit != 0 {
				require.Empty(t, acc.calls, "a manifest over its limit was written")
			}
		})
	}
}

// A manifest that is there and cannot be read is not a missing manifest: the
// recovery fails and keeps the tree, and no live file is touched.
func TestUndoManifestThatCannotBeReadIsKept(t *testing.T) {
	failed := errors.New("the node stopped answering")
	for name, test := range map[string]struct {
		limit int64
		set   func(*manifestAccessor)
		want  string
	}{
		"over its limit":                   {limit: 9 << 20, want: " bytes exceeds the 9437184 byte limit"},
		"larger than when it was examined": {limit: 9 << 20, set: func(a *manifestAccessor) { a.statSize = 9 << 20 }, want: `manifest.json" exceeds the 9437184 byte limit`},
		"it cannot be examined":            {set: func(a *manifestAccessor) { a.failStat = failed }, want: "small-file limit"},
		"the stream cannot open":           {set: func(a *manifestAccessor) { a.failOpen = failed }, want: failed.Error()},
		"a read fails part way":            {set: func(a *manifestAccessor) { a.failRead = failed }, want: failed.Error()},
		"the close fails":                  {set: func(a *manifestAccessor) { a.failClose = failed }, want: failed.Error()},
		"the stream says it is not there":  {set: func(a *manifestAccessor) { a.failOpen = os.ErrNotExist }, want: "was found and could not be read"},
		"a read says it is not there":      {set: func(a *manifestAccessor) { a.failRead = os.ErrNotExist }, want: "was found and could not be read"},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			acc, rows, batch := manifestBatch(t, largeManifestIDs)
			_, err := commitFiles(ctx, acc, rows)
			require.NoError(t, err)
			if test.limit != 0 {
				lowerUndoManifestLimit(t, test.limit)
			}
			if test.set != nil {
				test.set(acc)
			}

			err = restoreBatchRecovery(ctx, acc, batch)
			require.ErrorContains(t, err, test.want)
			require.NotErrorIs(t, err, os.ErrNotExist, "a manifest that was found reads as missing")
			require.Zero(t, acc.open, "a stream of the manifest was left open")
			requireLiveFiles(t, acc, "new")
			requireRecoveryTree(t, acc, batch, true)
			_, err = acc.Accessor.Stat(path.Join(undoRoot, batch, "manifest.json"))
			require.NoError(t, err)
			// No more of it is read than the limit and the byte that shows it is over.
			require.LessOrEqual(t, acc.streamed, undoManifestMaxBytes+1)
			if name == "over its limit" {
				require.Zero(t, acc.streamed)
			}
		})
	}
}

// A recovery tree without a manifest is from a run that changed no live file.
// It is discarded, as before.
func TestRecoveryTreeWithoutAManifestIsDiscarded(t *testing.T) {
	ctx := context.Background()
	acc, _, batch := manifestBatch(t, smallManifestIDs)
	require.NoError(t, acc.MkdirAll(path.Join(undoRoot, batch)))
	require.NoError(t, acc.WriteFile(path.Join(undoRoot, batch, "000000.data"), []byte("old")))

	require.NoError(t, restoreBatchRecovery(ctx, acc, batch))
	requireRecoveryTree(t, acc, batch, false)
	requireLiveFiles(t, acc, "old")
	require.Equal(t, []string{"small read"}, acc.calls)
}
