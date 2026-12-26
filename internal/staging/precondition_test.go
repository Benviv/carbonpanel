// SPDX-License-Identifier: MPL-2.0
package staging

import (
	"context"
	"crypto/sha512"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"

	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/nodestorage"
	"github.com/athNdev/carbon-panel/internal/storageworker"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func digest512(data string) string {
	sum := sha512.Sum512([]byte(data))
	return hex.EncodeToString(sum[:])
}

func TestPublishRefusesDelayedLiveDriftAndPreservesStagedBytes(t *testing.T) {
	ctx := context.Background()
	store, data := newStageStore(t)
	server := &storage.Server{ID: "drift-publish", Name: "drift-publish", DataPath: data, Status: storage.StatusStopped}
	require.NoError(t, store.CreateServer(ctx, server))
	setReviewedRuntimeTarget(t, store, server.ID)

	live := filepath.Join(data, "mods", "mod.jar")
	require.NoError(t, os.MkdirAll(filepath.Dir(live), 0o700))
	require.NoError(t, os.WriteFile(live, []byte("installed"), 0o600))

	expected := digest512("installed")
	row, err := store.AddStagedContent(ctx, &storage.StagedContentChange{
		ID:                 uuid.NewString(),
		ServerID:           server.ID,
		Kind:               storage.StagedKindMod,
		Action:             storage.StagedActionReplace,
		TargetPath:         "mods/mod.jar",
		StagePath:          ".carbon-panel/staged/candidate/mod.jar",
		FileName:           "mod.jar",
		ExpectedLiveSha512: expected,
		ApprovedSha512:     digest512("candidate"),
		ApprovedProvider:   "modrinth",
		ApprovedProjectID:  "project",
		ApprovedVersionID:  "release",
		ApprovedFilename:   "mod.jar",
	})
	require.NoError(t, err)
	batch, err := store.OpenUpdateBatch(ctx, server.ID)
	require.NoError(t, err)
	require.Equal(t, batch.ID, row.BatchID)

	acc, err := nodestorage.NewLocal(data)
	require.NoError(t, err)
	defer func() { _ = acc.Close() }()
	require.NoError(t, acc.MkdirAll(".carbon-panel/staged/candidate"))
	require.NoError(t, acc.WriteFile(row.StagePath, []byte("candidate")))

	// A local edit after review must block the delayed publish.
	require.NoError(t, os.WriteFile(live, []byte("locally-edited"), 0o600))
	rows, err := store.ListBatchContent(ctx, batch.ID)
	require.NoError(t, err)
	_, err = commitStreamingFiles(ctx, acc, rows, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "changed after staging")

	current, err := os.ReadFile(live)
	require.NoError(t, err)
	require.Equal(t, "locally-edited", string(current), "the local edit must survive")
	staged, err := acc.ReadFile(row.StagePath)
	require.NoError(t, err)
	require.Equal(t, "candidate", string(staged), "the candidate bytes must remain for recovery")
}

type editOnBackupAccessor struct {
	nodestorage.Accessor
	edit func() error
}

func (a editOnBackupAccessor) BeginWrite(ctx context.Context, path string, limit int64) (storageworker.AtomicWriter, error) {
	if filepath.Ext(path) == ".data" {
		if err := a.edit(); err != nil {
			return nil, err
		}
	}
	return a.Accessor.BeginWrite(ctx, path, limit)
}

func TestReviewedHashCoversTheActualUndoSnapshot(t *testing.T) {
	ctx := context.Background()
	data := t.TempDir()
	acc, err := nodestorage.NewLocal(data)
	require.NoError(t, err)
	defer func() { _ = acc.Close() }()
	const live, staged = "mods/mod.jar", ".carbon-panel/staged/a/update.jar"
	require.NoError(t, acc.WriteFile(live, []byte("installed")))
	require.NoError(t, acc.WriteFile(staged, []byte("candidate")))
	rows := []storage.StagedContentChange{{
		BatchID: uuid.NewString(), Kind: storage.StagedKindMod, Action: storage.StagedActionReplace,
		TargetPath: live, StagePath: staged, ExpectedLiveSha512: digest512("installed"),
		ApprovedSha512:   digest512("candidate"),
		ApprovedProvider: "modrinth", ApprovedProjectID: "project",
		ApprovedVersionID: "release", ApprovedFilename: "mod.jar",
	}}
	wrapped := editOnBackupAccessor{Accessor: acc, edit: func() error {
		// Modify the already-open inode while the undo write is beginning.
		return os.WriteFile(filepath.Join(data, filepath.FromSlash(live)), []byte("modified!"), 0o600)
	}}
	_, err = commitStreamingFiles(ctx, wrapped, rows, nil)
	require.ErrorContains(t, err, "changed after staging")
	got, err := acc.ReadFile(live)
	require.NoError(t, err)
	require.Equal(t, "modified!", string(got))
	got, err = acc.ReadFile(staged)
	require.NoError(t, err)
	require.Equal(t, "candidate", string(got))
}

func TestPublishAcceptsUnchangedLiveFile(t *testing.T) {
	ctx := context.Background()
	store, data := newStageStore(t)
	server := &storage.Server{ID: "drift-ok", Name: "drift-ok", DataPath: data, Status: storage.StatusStopped}
	require.NoError(t, store.CreateServer(ctx, server))
	setReviewedRuntimeTarget(t, store, server.ID)
	live := filepath.Join(data, "mods", "mod.jar")
	require.NoError(t, os.MkdirAll(filepath.Dir(live), 0o700))
	require.NoError(t, os.WriteFile(live, []byte("installed"), 0o600))

	_, err := store.AddStagedContent(ctx, &storage.StagedContentChange{
		ID:                 uuid.NewString(),
		ServerID:           server.ID,
		Kind:               storage.StagedKindMod,
		Action:             storage.StagedActionReplace,
		TargetPath:         "mods/mod.jar",
		StagePath:          ".carbon-panel/staged/candidate/mod.jar",
		FileName:           "mod.jar",
		ExpectedLiveSha512: digest512("installed"),
		ApprovedSha512:     digest512("candidate"),
		ApprovedProvider:   "modrinth",
		ApprovedProjectID:  "project",
		ApprovedVersionID:  "release",
		ApprovedFilename:   "mod.jar",
	})
	require.NoError(t, err)
	batch, err := store.OpenUpdateBatch(ctx, server.ID)
	require.NoError(t, err)
	acc, err := nodestorage.NewLocal(data)
	require.NoError(t, err)
	defer func() { _ = acc.Close() }()
	require.NoError(t, acc.MkdirAll(".carbon-panel/staged/candidate"))
	require.NoError(t, acc.WriteFile(".carbon-panel/staged/candidate/mod.jar", []byte("candidate")))
	rows, err := store.ListBatchContent(ctx, batch.ID)
	require.NoError(t, err)
	_, err = commitStreamingFiles(ctx, acc, rows, nil)
	require.NoError(t, err)
	current, err := os.ReadFile(live)
	require.NoError(t, err)
	require.Equal(t, "candidate", string(current))
}
