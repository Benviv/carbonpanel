// SPDX-License-Identifier: MPL-2.0
package worldstore

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func manifestOf(version int, path, content string) string {
	sum := sha256.Sum256([]byte(content))
	return fmt.Sprintf(`{"version":%d,"files":[{"path":%q,"size":%d,"sha256":%q}]}`, version, path, len(content), hex.EncodeToString(sum[:]))
}

// CheckArchive refuses what a restore refuses before it writes anything, and
// for the same reason.
func TestCheckArchiveRefusesWhatARestoreRefusesBeforeItWrites(t *testing.T) {
	for name, entries := range map[string]map[string]string{
		"a manifest of a later version":      {"world/level.dat": "level", manifestName: manifestOf(2, "world/level.dat", "level")},
		"a manifest that names another file": {"world/level.dat": "level", manifestName: manifestOf(1, "world/other.dat", "level")},
		"a manifest with another size":       {"world/level.dat": "level", manifestName: manifestOf(1, "world/level.dat", "levels")},
		"a file the manifest does not name":  {"world/level.dat": "level", "world/extra.dat": "x", manifestName: manifestOf(1, "world/level.dat", "level")},
		"no manifest":                        {"world/level.dat": "level"},
	} {
		t.Run(name, func(t *testing.T) {
			s, id, root := testStore(t)
			writeFileRel(t, root, "keep.marker", "original")
			archive := filepath.Join(t.TempDir(), "refused.zip")
			zipFromEntries(t, archive, entries)

			checked := CheckArchive(archive)
			restored := s.RestoreFrom(id, archive)
			if checked == nil || restored == nil || checked.Error() != restored.Error() {
				t.Fatalf("the check said %v, the restore said %v", checked, restored)
			}
			if got := readFileRel(t, root, "keep.marker"); got != "original" {
				t.Fatalf("the refused restore changed the tree: %q", got)
			}
		})
	}
}

// The check reads no file of the archive, so it passes an archive whose
// manifest fits and leaves the hashes to the restore. It holds nothing open.
func TestCheckArchivePassesAnArchiveItsRestoreTakes(t *testing.T) {
	s, id, root := testStore(t)
	writeFileRel(t, root, "world/level.dat", "level at the backup")
	archive := filepath.Join(t.TempDir(), "backup.zip")
	if _, err := s.BackupTo(id, archive, nil); err != nil {
		t.Fatal(err)
	}
	if err := CheckArchive(archive); err != nil {
		t.Fatal(err)
	}
	writeFileRel(t, root, "world/level.dat", "level after the backup")
	if err := s.RestoreFrom(id, archive); err != nil {
		t.Fatal(err)
	}
	if got := readFileRel(t, root, "world/level.dat"); got != "level at the backup" {
		t.Fatalf("restored %q", got)
	}

	hashOnly := filepath.Join(t.TempDir(), "hash.zip")
	zipFromEntries(t, hashOnly, map[string]string{"world/level.dat": "other", manifestName: manifestOf(1, "world/level.dat", "level")})
	if err := CheckArchive(hashOnly); err != nil {
		t.Fatalf("the check read a file: %v", err)
	}
	if err := s.RestoreFrom(id, hashOnly); err == nil {
		t.Fatal("the restore took a file with another hash")
	}
	// A file that is still open cannot be removed on Windows.
	if err := os.Remove(hashOnly); err != nil {
		t.Fatal(err)
	}
}
