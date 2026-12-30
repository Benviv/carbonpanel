// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package worldstore

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/athNdev/carbon-panel/internal/nodestorage"
	"github.com/athNdev/carbon-panel/internal/storageworker"
)

// longNames is a tree of one directory whose files have names of 4000 bytes,
// so that a few of them make a large manifest. Each file holds its own name.
type longNames struct {
	nodestorage.Accessor
	names  int
	last   int // the length of one more name, or 0 for none
	unread bool
	reads  int
}

func longNameOf(i int) string { return fmt.Sprintf("%06d-%s", i, strings.Repeat("n", 3993)) }

type longName struct{ name string }

func (n longName) Name() string               { return n.name }
func (n longName) IsDir() bool                { return false }
func (n longName) Type() fs.FileMode          { return 0 }
func (n longName) Info() (fs.FileInfo, error) { return n, nil }
func (n longName) Size() int64                { return int64(len(n.name)) }
func (n longName) Mode() fs.FileMode          { return 0o600 }
func (n longName) ModTime() time.Time         { return time.Time{} }
func (n longName) Sys() any                   { return nil }

func (a *longNames) ReadDir(string) ([]os.DirEntry, error) {
	entries := make([]os.DirEntry, a.names)
	for i := range entries {
		if a.unread {
			// Nothing is read of this tree, so its names can share their bytes.
			entries[i] = longName{longNameOf(0)}
			continue
		}
		entries[i] = longName{longNameOf(i)}
	}
	if a.last > 0 {
		entries = append(entries, longName{strings.Repeat("z", a.last)})
	}
	return entries, nil
}

func (a *longNames) Stat(rel string) (os.FileInfo, error) { return longName{rel}, nil }

type longNameFile struct{ *strings.Reader }

func (longNameFile) Close() error { return nil }

func (a *longNames) OpenRead(_ context.Context, rel string) (storageworker.ReadHandle, error) {
	a.reads++
	if a.unread {
		return nil, errors.New("the backup read a file of a tree that it cannot describe")
	}
	return longNameFile{strings.NewReader(rel)}, nil
}

func newLongNames(t *testing.T, names, last int, unread bool) *longNames {
	t.Helper()
	local, err := nodestorage.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = local.Close() })
	return &longNames{Accessor: local, names: names, last: last, unread: unread}
}

// A manifest had a limit of a mebibyte whatever the number of files, which is
// about 9,000 files with paths of ordinary length. The backup of a larger tree
// was refused after every file had been read, and a restore refused an archive
// with such a manifest.
func TestBackupWritesAndRestoreReadsAManifestOverAMebibyte(t *testing.T) {
	const names = 300
	archive := filepath.Join(t.TempDir(), "backup.zip")
	if _, err := BackupToAccessor(newLongNames(t, names, 0, false), archive, nil); err != nil {
		t.Fatalf("backup: %v", err)
	}
	sx, err := openZipArchive(archive)
	if err != nil {
		t.Fatalf("an archive that the backup wrote cannot be read: %v", err)
	}
	defer func() { _ = sx.Close() }()
	if len(sx.manifest) != names || sx.manifest[longNameOf(names-1)].Size != 4000 {
		t.Fatalf("manifest holds %d files, the last of %d bytes", len(sx.manifest), sx.manifest[longNameOf(names-1)].Size)
	}
	for _, f := range sx.zr.File {
		if f.Name == manifestName && f.UncompressedSize64 <= 1<<20 {
			t.Fatalf("manifest is %d bytes, so the tree does not test the limit", f.UncompressedSize64)
		}
	}
}

// The archive that is built in memory has the same manifest and its own limit.
func TestRestoreInMemoryReadsAManifestOverAMebibyte(t *testing.T) {
	const names = 300
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	manifest := archiveManifest{Version: 1}
	for i := range names {
		name := longNameOf(i)
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte("x")); err != nil {
			t.Fatal(err)
		}
		manifest.Files = append(manifest.Files, Entry{Path: name, Size: 1, SHA256: "2d711642b726b04401627ca9fbac32f5c8530fb1903cc4db02258717921a4881"})
	}
	body, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if len(body) <= 1<<20 {
		t.Fatalf("manifest is %d bytes, so the archive does not test the limit", len(body))
	}
	w, err := zw.Create(manifestName)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(body); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	files, err := decodeArchive(buf.Bytes())
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(files) != names {
		t.Fatalf("archive holds %d files, want %d", len(files), names)
	}
}

// Each limit on the manifest follows from the limit on the number of files: a
// tree with that many files of the largest size, and paths of 149 bytes, can
// be described.
func TestManifestLimitsHoldAsManyFilesAsTheEntryLimits(t *testing.T) {
	for _, limit := range []struct {
		name            string
		entries         int
		size            int64
		manifest, exact int
	}{
		{"streaming", streamMaxEntries, streamMaxFileBytes, streamMaxManifestBytes, 128_000_000},
		{"in memory", maxEntries, maxFileBytes, maxManifestBytes, 25_600_000},
	} {
		t.Run(limit.name, func(t *testing.T) {
			if limit.manifest != limit.exact {
				t.Fatalf("manifest limit is %d bytes, want %d", limit.manifest, limit.exact)
			}
			entries := make([]Entry, limit.entries)
			for i := range entries {
				entries[i] = Entry{Path: strings.Repeat("p", 149), Size: limit.size}
			}
			size, err := manifestBytesFor(entries)
			if err != nil {
				t.Fatal(err)
			}
			if size > limit.manifest {
				t.Fatalf("a full tree needs a manifest of %d bytes, over the limit of %d", size, limit.manifest)
			}
		})
	}
}

// The size that is checked before the files are read is the size of the
// manifest that is written after.
func TestManifestSizeIsKnownFromTheListing(t *testing.T) {
	for _, paths := range [][]string{nil, {"level.dat"}, {"a", "world/r.0.0.mca", `mods/a "quoted" <name> & more.jar`, "world/données/é.dat"}} {
		manifest := archiveManifest{Version: 1, Files: make([]Entry, 0, len(paths))}
		listed := make([]Entry, 0, len(paths))
		for i, p := range paths {
			listed = append(listed, Entry{Path: p, Size: int64(i) * 1000})
			manifest.Files = append(manifest.Files, Entry{Path: p, Size: int64(i) * 1000, SHA256: strings.Repeat("f", 64)})
		}
		want, err := json.Marshal(manifest)
		if err != nil {
			t.Fatal(err)
		}
		got, err := manifestBytesFor(listed)
		if err != nil {
			t.Fatal(err)
		}
		if got != len(want) {
			t.Fatalf("%d paths: expected size %d, manifest is %d bytes", len(paths), got, len(want))
		}
	}
}

// A tree that the manifest cannot describe is refused from its listing. It was
// refused after every file had been read and written to the archive.
func TestBackupRefusesATreeThatItsManifestCannotDescribeBeforeItReadsAFile(t *testing.T) {
	// An entry is 95 bytes of fields and hash, its name, the digits of its
	// size, and a comma. The names of 4000 bytes leave room for one more name,
	// whose length puts the manifest at the limit to the byte.
	const entry = 95 + 4000 + 4 + 1
	room := streamMaxManifestBytes - len(`{"version":1,"files":[]}`) + 1
	names := room / entry
	last := room - names*entry - (95 + 4 + 1)
	if last < 1000 || last > 9998 {
		t.Fatalf("the last name would be %d bytes, and its size must have four digits", last)
	}
	for _, tree := range []struct {
		last    int
		refused bool
	}{{last + 1, true}, {last, false}} {
		acc := newLongNames(t, names, tree.last, true)
		dir := t.TempDir()
		_, err := BackupToAccessor(acc, filepath.Join(dir, "backup.zip"), nil)
		if tree.refused {
			if err == nil || err.Error() != "worldstore: manifest exceeds streaming limit" || acc.reads != 0 {
				t.Fatalf("a manifest one byte over the limit: error %v after %d reads, want the manifest limit and no read", err, acc.reads)
			}
		} else if errors.Is(err, errManifestLimit) || acc.reads != 1 {
			t.Fatalf("a manifest at the limit: error %v after %d reads, want the first read to be tried", err, acc.reads)
		}
		left, err := os.ReadDir(dir)
		if err != nil || len(left) != 0 {
			t.Fatalf("the backup that failed left %v, %v", left, err)
		}
	}
}

// A manifest of the largest size could name millions of files that the archive
// does not hold. The restore refuses it by its count.
func TestRestoreRefusesAManifestThatNamesMoreFilesThanAnArchiveMayHold(t *testing.T) {
	for _, named := range []struct {
		files int
		want  string
	}{
		{streamMaxEntries + 1, "manifest entry count outside limits"},
		{streamMaxEntries, "manifest does not match archive contents"},
	} {
		var body bytes.Buffer
		body.WriteString(`{"version":1,"files":[`)
		for i := range named.files {
			if i > 0 {
				body.WriteByte(',')
			}
			fmt.Fprintf(&body, `{"path":"%x"}`, i)
		}
		body.WriteString("]}")
		path := filepath.Join(t.TempDir(), "archive.zip")
		out, err := os.Create(path)
		if err != nil {
			t.Fatal(err)
		}
		zw := zip.NewWriter(out)
		w, err := zw.Create(manifestName)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(body.Bytes()); err != nil {
			t.Fatal(err)
		}
		if err := errors.Join(zw.Close(), out.Close()); err != nil {
			t.Fatal(err)
		}
		sx, err := openZipArchive(path)
		if err == nil {
			_ = sx.Close()
		}
		if err == nil || !strings.Contains(err.Error(), named.want) {
			t.Fatalf("a manifest that names %d files and an archive that holds none: %v, want %q", named.files, err, named.want)
		}
	}
}

// The restore refuses a manifest over the limit from its header, and reads one
// that is at the limit.
func TestRestoreReadsAManifestUpToTheLimit(t *testing.T) {
	archiveWith := func(t *testing.T, declared uint64) []byte {
		t.Helper()
		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		header := &zip.FileHeader{Name: manifestName, Method: zip.Store, UncompressedSize64: declared}
		header.SetMode(0o600)
		if _, err := zw.CreateRaw(header); err != nil {
			t.Fatal(err)
		}
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}
		return buf.Bytes()
	}
	readers := map[string]struct {
		limit uint64
		read  func(t *testing.T, archive []byte) error
	}{
		"streaming": {streamMaxManifestBytes, func(t *testing.T, archive []byte) error {
			path := filepath.Join(t.TempDir(), "archive.zip")
			if err := os.WriteFile(path, archive, 0o600); err != nil {
				t.Fatal(err)
			}
			sx, err := openZipArchive(path)
			if err == nil {
				_ = sx.Close()
			}
			return err
		}},
		"in memory": {maxManifestBytes, func(_ *testing.T, archive []byte) error {
			_, err := decodeArchive(archive)
			return err
		}},
	}
	for name, reader := range readers {
		t.Run(name, func(t *testing.T) {
			err := reader.read(t, archiveWith(t, reader.limit+1))
			if err == nil || !strings.Contains(err.Error(), "manifest too large") {
				t.Fatalf("a manifest over the limit: %v", err)
			}
			err = reader.read(t, archiveWith(t, reader.limit))
			if err == nil || strings.Contains(err.Error(), "manifest too large") {
				t.Fatalf("a manifest at the limit, with no body to read: %v", err)
			}
		})
	}
}
