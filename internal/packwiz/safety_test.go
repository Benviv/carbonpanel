// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package packwiz

import (
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/athNdev/carbon-panel/pkg/logger"
	"github.com/stretchr/testify/require"
)

func TestCleanRelativePathAndResolveWithinRoot(t *testing.T) {
	root := t.TempDir()

	for _, bad := range []string{
		"",
		".",
		"..",
		"../escape",
		"config/../../escape",
		"/etc/passwd",
		`\windows\system32`,
		"a\x00b",
	} {
		t.Run("reject_"+bad, func(t *testing.T) {
			_, err := cleanRelativePath(bad)
			require.Error(t, err)
			_, err = resolveWithinRoot(root, bad)
			require.Error(t, err)
		})
	}

	if filepath.Separator == '\\' {
		_, err := cleanRelativePath(`C:\evil\file.txt`)
		require.Error(t, err)
	}

	for _, good := range []string{"pack.toml", "config/app.toml", "mods/sodium.pw.toml"} {
		resolved, err := resolveWithinRoot(root, good)
		require.NoError(t, err)
		rel, err := filepath.Rel(root, resolved)
		require.NoError(t, err)
		require.False(t, strings.HasPrefix(rel, ".."))
	}
}

func TestPackwizPathTraversalRejected(t *testing.T) {
	base := t.TempDir()
	outside := filepath.Join(base, "outside.txt")
	require.NoError(t, os.WriteFile(outside, []byte("secret"), 0644))

	packsDir := filepath.Join(base, "packs")
	mgr := NewManager(packsDir, logger.New())
	_, err := mgr.CreatePack(&Pack{ID: "safe-pack", Name: "Safe", MCVersion: "1.21.1", ModLoader: "fabric"})
	require.NoError(t, err)

	_, err = mgr.CreatePack(&Pack{ID: "../escape", Name: "Evil"})
	require.Error(t, err)
	require.Error(t, mgr.UpdatePack(&Pack{ID: "../escape", Name: "Evil"}))
	require.Error(t, mgr.DeletePack("../escape"))

	for _, badRel := range []string{"../outside.txt", "config/../../outside.txt", "/etc/passwd"} {
		_, _, err := mgr.ServePackFile("safe-pack", badRel)
		require.Error(t, err)
		require.Error(t, mgr.SavePackFile("safe-pack", badRel, strings.NewReader("pwn")))
		require.Error(t, mgr.DeletePackFile("safe-pack", badRel))
	}

	require.Error(t, mgr.SetDatapackFolder("safe-pack", "../escape"))
	require.Error(t, mgr.DeleteContent("safe-pack", ContentKindMod, "../outside"))

	// Ensure outside file was never modified or deleted.
	data, err := os.ReadFile(outside)
	require.NoError(t, err)
	require.Equal(t, "secret", string(data))
}

func TestPackwizSSRFRejected(t *testing.T) {
	mgr := NewManager(t.TempDir(), logger.New())
	_, err := mgr.CreatePack(&Pack{ID: "ssrf-pack", Name: "SSRF", MCVersion: "1.21.1", ModLoader: "fabric"})
	require.NoError(t, err)

	blockedURLs := []string{
		"file:///etc/passwd",
		"ftp://example.com/mod.jar",
		"http://127.0.0.1:8080/mod.jar",
		"http://[::1]:8080/mod.jar",
		"http://169.254.169.254/latest/meta-data/",
		"http://10.0.0.1/mod.jar",
		"http://192.168.1.1/mod.jar",
		"http://0.0.0.0/mod.jar",
		"https://user:pass@example.com/mod.jar",
	}

	for _, raw := range blockedURLs {
		t.Run("content_"+raw, func(t *testing.T) {
			_, err := mgr.AddContentFromURL("ssrf-pack", DirectURLContentRequest{
				Kind:        ContentKindDatapack,
				Name:        "Test",
				FileName:    "test.zip",
				DownloadURL: raw,
			})
			require.Error(t, err)
		})
		t.Run("mod_"+raw, func(t *testing.T) {
			_, err := mgr.AddModFromURL("ssrf-pack", DirectURLModRequest{
				Name:        "Test",
				FileName:    "test.jar",
				DownloadURL: raw,
			})
			require.Error(t, err)
		})
	}
}

func TestHTTPGetSafeBlocksRedirectToLoopback(t *testing.T) {
	mgr := NewManager(t.TempDir(), logger.New(), ManagerOptions{
		HTTPClient: &http.Client{
			Transport: packPolicyTransport(func(r *http.Request) (*http.Response, error) {
				if r.URL.Host == "127.0.0.1:9" {
					t.Fatal("redirect reached blocked loopback target")
				}
				return &http.Response{
					StatusCode: http.StatusFound,
					Header:     http.Header{"Location": []string{"http://127.0.0.1:9/secret"}},
					Body:       io.NopCloser(strings.NewReader("")),
					Request:    r,
				}, nil
			}),
		},
	})

	_, err := mgr.httpGetSafe("https://93.184.216.34/start.jar")
	require.Error(t, err)
}
