// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package packwiz

import (
	"context"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/athNdev/carbon-panel/pkg/logger"
)

// A bake names every server-side entry that it did not install, with the
// reason, and reports whether a file of the server may be different.
func TestBakeNamesWhatItDidNotInstall(t *testing.T) {
	t.Setenv("DISCO_ALLOW_LOOPBACK_TEST", "1")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok":
			_, _ = w.Write([]byte("jar"))
		case "/cut":
			// The body ends before the length that was announced.
			w.Header().Set("Content-Length", "10")
			_, _ = w.Write([]byte("jar"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()

	const cut = "it could not be downloaded in full or saved"
	for _, tc := range []struct {
		name    string
		item    ModItem
		dir     bool // a directory has the name of the file
		had     bool // the server has a file of that name
		missing string
		changed bool
		logged  string
	}{
		{name: "installed", item: ModItem{FileName: "a.jar", DownloadURL: srv.URL + "/ok"}, changed: true},
		{name: "not found", item: ModItem{FileName: "a.jar", DownloadURL: srv.URL + "/gone?key=hidden"}, missing: "the download answered 404", logged: "the download answered 404"},
		{name: "no connection", item: ModItem{FileName: "a.jar", DownloadURL: closed.URL + "/?key=hidden"}, missing: "it could not be downloaded", logged: "it could not be downloaded: "},
		{name: "cut off", item: ModItem{FileName: "a.jar", DownloadURL: srv.URL + "/cut"}, missing: cut, logged: "unexpected EOF"},
		{name: "cut off over an older file", item: ModItem{FileName: "a.jar", DownloadURL: srv.URL + "/cut"}, had: true, missing: cut, changed: true},
		{name: "cannot be created", item: ModItem{FileName: "a.jar", DownloadURL: srv.URL + "/ok"}, dir: true, missing: cut},
		{name: "no download URL", item: ModItem{FileName: "a.jar"}, missing: "it has no download URL"},
		{name: "invalid download URL", item: ModItem{FileName: "a.jar", DownloadURL: "http://[::1"}, missing: "its download URL is not valid"},
		{name: "no file name", item: ModItem{DownloadURL: srv.URL + "/ok"}, missing: "its file name cannot be used"},
	} {
		for _, optional := range []bool{false, true} {
			name := tc.name
			if optional {
				name += ", optional"
			}
			t.Run(name, func(t *testing.T) {
				log := logger.New()
				mgr := NewManager(t.TempDir(), log)
				item := tc.item
				item.Name, item.Side, item.Optional = "Example", "server", optional
				dir := t.TempDir()
				target := filepath.Join(dir, "a.jar")
				if tc.dir {
					require.NoError(t, os.Mkdir(target, 0o755))
				}
				if tc.had {
					require.NoError(t, os.WriteFile(target, []byte("old"), 0o600))
				}
				sink, err := newDirSink(dir)
				require.NoError(t, err)

				// The item after it is still installed.
				next := ModItem{Name: "Next", FileName: "next.jar", DownloadURL: srv.URL + "/ok"}
				var alone, res BakeResult
				mgr.installArchives(context.Background(), &Pack{ID: "pack", Mods: []ModItem{item}}, ContentKindMod, sink, &alone)
				require.Equal(t, tc.changed, alone.Changed)
				installed := mgr.installArchives(context.Background(), &Pack{ID: "pack", Mods: []ModItem{item, next}}, ContentKindMod, sink, &res)
				require.FileExists(t, filepath.Join(dir, "next.jar"))
				require.True(t, res.Changed)

				var want, wantOptional []string
				wantInstalled := 2
				if tc.missing != "" {
					wantInstalled = 1
					want = []string{"Example (" + tc.missing + ")"}
					if optional {
						want, wantOptional = nil, want
					}
				}
				require.Equal(t, wantInstalled, installed)
				require.Equal(t, want, res.Missing)
				require.Equal(t, wantOptional, res.MissingOptional)
				logs := strings.Join(log.GetRecentLogs(), "\n")
				require.Contains(t, logs, tc.logged)
				require.NotContains(t, logs, "hidden")
			})
		}
	}
}

// refusingSink fails every write and says that it may have changed a file.
type refusingSink struct{ changed bool }

func (s refusingSink) WriteArchive(context.Context, string, io.Reader, int64) (bool, error) {
	return s.changed, errors.New("node is gone")
}

// The result of a bake through a sink covers mods and datapacks together.
func TestBakeThroughASinkCollectsMissingEntries(t *testing.T) {
	t.Setenv("DISCO_ALLOW_LOOPBACK_TEST", "1")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("jar")) }))
	defer srv.Close()
	mgr := NewManager(t.TempDir(), logger.New())
	pack, err := mgr.CreatePack(&Pack{
		Name: "Sink", MCVersion: "1.21.1", ModLoader: "fabric",
		Mods: []ModItem{
			{Name: "Mod", FileName: "mod.jar", Side: "server", DownloadURL: srv.URL},
			{Name: "Client", FileName: "client.jar", Side: "client", DownloadURL: srv.URL},
		},
		Datapacks: []ModItem{{Name: "Data", FileName: "data.zip", DownloadURL: srv.URL}},
	})
	require.NoError(t, err)
	want := []string{"Mod (it could not be downloaded in full or saved)", "Data (it could not be downloaded in full or saved)"}
	for _, changed := range []bool{false, true} {
		res, err := mgr.BakeToServerContentThrough(context.Background(), pack.ID, refusingSink{}, refusingSink{changed: changed})
		require.NoError(t, err)
		require.Equal(t, BakeResult{ClientOnly: 1, Missing: want, Changed: changed}, res)
	}
	// Without a place to put it, content is not expected.
	res, err := mgr.BakeToServerContentThrough(context.Background(), pack.ID, nil, nil)
	require.NoError(t, err)
	require.Equal(t, BakeResult{ClientOnly: 1}, res)
}

// sinkFunc is an ArchiveSink made of a function.
type sinkFunc func(ctx context.Context, name string, body io.Reader, limit int64) (bool, error)

func (f sinkFunc) WriteArchive(ctx context.Context, name string, body io.Reader, limit int64) (bool, error) {
	return f(ctx, name, body, limit)
}

// A file that is stored in the pack is installed from there if it has the hash
// of its entry. Every other entry is downloaded.
func TestBakePrefersTheFileStoredInThePack(t *testing.T) {
	t.Setenv("DISCO_ALLOW_LOOPBACK_TEST", "1")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("downloaded")) }))
	defer srv.Close()
	sum256, sum512 := sha256.Sum256([]byte("stored")), sha512.Sum512([]byte("stored"))
	hex256, hex512 := hex.EncodeToString(sum256[:]), hex.EncodeToString(sum512[:])
	empty := sha256.Sum256(nil)
	const unused = "is not used: "
	for _, tc := range []struct {
		name     string
		item     ModItem
		datapack bool
		dir      bool // a directory has the name of the stored file
		empty    bool // the stored file is empty
		want     string
		logged   string
	}{
		{name: "SHA-512", item: ModItem{FileName: "a.zip", DownloadURL: srv.URL, HashFormat: "sha512", Hash: hex512}, want: "stored"},
		{name: "SHA-256 in capitals", item: ModItem{FileName: "a.zip", DownloadURL: srv.URL, HashFormat: "sha256", Hash: strings.ToUpper(hex256)}, want: "stored"},
		{name: "datapack", item: ModItem{FileName: "a.zip", DownloadURL: srv.URL, HashFormat: "sha512", Hash: hex512}, datapack: true, want: "stored"},
		{name: "renamed entry", item: ModItem{FileName: "b.zip", DownloadURL: srv.URL + "/files/a.zip", HashFormat: "sha512", Hash: hex512}, want: "stored"},
		{name: "renamed to the name of another file", item: ModItem{FileName: "other.zip", DownloadURL: srv.URL + "/a.zip", HashFormat: "sha512", Hash: hex512}, want: "stored", logged: unused + "the file does not have the hash of its entry"},
		{name: "empty file", item: ModItem{FileName: "a.zip", HashFormat: "sha256", Hash: hex.EncodeToString(empty[:])}, empty: true},
		{name: "no URL", item: ModItem{FileName: "a.zip", HashFormat: "sha512", Hash: hex512}, want: "stored"},
		{name: "another hash", item: ModItem{FileName: "a.zip", DownloadURL: srv.URL + "/a.zip", HashFormat: "sha512", Hash: hex256}, want: "downloaded", logged: unused + "the file does not have the hash of its entry"},
		{name: "no hash", item: ModItem{FileName: "a.zip", DownloadURL: srv.URL}, want: "downloaded"},
		{name: "not stored, URL without a name", item: ModItem{FileName: "b.zip", DownloadURL: srv.URL + "/", HashFormat: "sha512", Hash: hex512}, want: "downloaded"},
		{name: "hash that is not checked", item: ModItem{FileName: "a.zip", DownloadURL: srv.URL, HashFormat: "sha1", Hash: hex256}, want: "downloaded"},
		{name: "not stored", item: ModItem{FileName: "b.zip", DownloadURL: srv.URL + "/b.zip", HashFormat: "sha512", Hash: hex512}, want: "downloaded"},
		{name: "directory", item: ModItem{FileName: "a.zip", DownloadURL: srv.URL, HashFormat: "sha512", Hash: hex512}, dir: true, want: "downloaded", logged: unused + "it is not a regular file"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log := logger.New()
			mgr := NewManager(t.TempDir(), log)
			pack, kind, folder := &Pack{ID: "pack", Mods: []ModItem{tc.item}}, ContentKindMod, "mods"
			if tc.datapack {
				pack, kind, folder = &Pack{ID: "pack", Datapacks: []ModItem{tc.item}, DatapackFolder: "config/packs"}, ContentKindDatapack, "config/packs"
			}
			stored := filepath.Join(mgr.packDir("pack"), filepath.FromSlash(folder), "a.zip")
			require.NoError(t, os.MkdirAll(filepath.Dir(stored), 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(filepath.Dir(stored), "other.zip"), []byte("other"), 0o600))
			switch {
			case tc.dir:
				require.NoError(t, os.Mkdir(stored, 0o755))
			case tc.empty:
				require.NoError(t, os.WriteFile(stored, nil, 0o600))
			default:
				require.NoError(t, os.WriteFile(stored, []byte("stored"), 0o600))
			}
			sink := sinkFunc(func(_ context.Context, name string, body io.Reader, limit int64) (bool, error) {
				require.Equal(t, tc.item.FileName, name)
				got, err := io.ReadAll(body)
				require.Equal(t, tc.want, string(got))
				if tc.want != "downloaded" {
					require.Equal(t, int64(max(len(got), 1)), limit) // a node refuses a limit of 0
				}
				return true, err
			})

			var res BakeResult
			require.Equal(t, 1, mgr.installArchives(context.Background(), pack, kind, sink, &res), res.Missing)
			logs := strings.Join(log.GetRecentLogs(), "\n")
			require.Contains(t, logs, tc.logged)
			if tc.logged == "" {
				require.NotContains(t, logs, unused)
			} else {
				require.Equal(t, 1, strings.Count(logs, unused), logs)
			}
		})
	}
}

// A stored file that changes, or a request that ends, while the file is copied
// leaves nothing on the server.
func TestBakeOfAStoredFileThatStopsHalfway(t *testing.T) {
	sum := sha512.Sum512([]byte("stored"))
	for _, tc := range []struct {
		name   string
		during func(t *testing.T, stored string, leave func())
		logged string
	}{
		{"file changed", func(t *testing.T, stored string, _ func()) {
			require.NoError(t, os.WriteFile(stored, []byte("other"), 0o600))
		}, "its file in the pack could not be read or saved: the file does not have the hash of its entry"},
		{"request over", func(_ *testing.T, _ string, leave func()) { leave() }, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, leave := context.WithCancel(context.Background())
			defer leave()
			log := logger.New()
			mgr, dir := NewManager(t.TempDir(), log), t.TempDir()
			stored := filepath.Join(mgr.packDir("pack"), "mods", "a.jar")
			require.NoError(t, os.MkdirAll(filepath.Dir(stored), 0o755))
			require.NoError(t, os.WriteFile(stored, []byte("stored"), 0o600))
			sink := sinkFunc(func(ctx context.Context, name string, body io.Reader, limit int64) (bool, error) {
				tc.during(t, stored, leave)
				return dirSink{dir}.WriteArchive(ctx, name, body, limit)
			})

			var res BakeResult
			item := ModItem{Name: "A", FileName: "a.jar", HashFormat: "sha512", Hash: hex.EncodeToString(sum[:])}
			require.Zero(t, mgr.installArchives(ctx, &Pack{ID: "pack", Mods: []ModItem{item}}, ContentKindMod, sink, &res))
			require.Equal(t, BakeResult{Missing: []string{"A (its file in the pack could not be read or saved)"}}, res)
			require.NoFileExists(t, filepath.Join(dir, "a.jar"))
			require.Contains(t, strings.Join(log.GetRecentLogs(), "\n"), tc.logged)
		})
	}
}
