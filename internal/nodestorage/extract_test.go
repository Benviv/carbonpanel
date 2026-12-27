// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package nodestorage

import (
	"archive/zip"
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func zipBytes(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, body := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestExtractZipWritesOnlyThroughAccessor(t *testing.T) {
	acc, root := testAccessor(t)
	if err := acc.WriteFile("pack.zip", zipBytes(t, map[string]string{
		"mods/a.jar": "jar-a",
		"readme.txt": "hi",
	})); err != nil {
		t.Fatal(err)
	}

	outside := filepath.Join(t.TempDir(), "controller-sibling")
	n, err := ExtractZip(context.Background(), acc, "pack.zip", DestRelFromArchive("pack.zip"), nil)
	if err != nil {
		t.Fatalf("ExtractZip: %v", err)
	}
	if n != 2 {
		t.Fatalf("extracted %d, want 2", n)
	}
	got, err := acc.ReadFile("pack/mods/a.jar")
	if err != nil || string(got) != "jar-a" {
		t.Fatalf("pack/mods/a.jar = %q, %v", got, err)
	}
	got, err = acc.ReadFile("pack/readme.txt")
	if err != nil || string(got) != "hi" {
		t.Fatalf("pack/readme.txt = %q, %v", got, err)
	}
	if _, err := os.Stat(outside); !os.IsNotExist(err) {
		t.Fatalf("extract must not create %s: %v", outside, err)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(root), "pack")); !os.IsNotExist(err) {
		t.Fatalf("extract must not write beside the accessor root: %v", err)
	}
}

func TestReplaceTreeFromZipSwapsThroughAccessor(t *testing.T) {
	acc, root := testAccessor(t)
	if err := acc.WriteFile("stale.txt", []byte("old")); err != nil {
		t.Fatal(err)
	}
	n, err := ReplaceTreeFromZip(context.Background(), acc, zipBytes(t, map[string]string{
		"server.properties": "fresh",
	}))
	if err != nil {
		t.Fatalf("ReplaceTreeFromZip: %v", err)
	}
	if n != 1 {
		t.Fatalf("extracted %d, want 1", n)
	}
	got, err := acc.ReadFile("server.properties")
	if err != nil || string(got) != "fresh" {
		t.Fatalf("restored = %q, %v", got, err)
	}
	if _, err := acc.Stat("stale.txt"); !os.IsNotExist(err) {
		t.Fatalf("stale file survived replace: %v", err)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(root), "server.properties")); !os.IsNotExist(err) {
		t.Fatalf("replace must not write beside the accessor root: %v", err)
	}
}

func TestExtractZipRejectsTraversal(t *testing.T) {
	acc, root := testAccessor(t)
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, err := zw.Create("../evil.txt")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("no")); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := acc.WriteFile("bad.zip", buf.Bytes()); err != nil {
		t.Fatal(err)
	}
	if _, err := ExtractZip(context.Background(), acc, "bad.zip", "out", nil); err == nil || !IsEscape(err) {
		t.Fatalf("want escape rejection, got %v", err)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(root), "evil.txt")); !os.IsNotExist(err) {
		t.Fatalf("traversal wrote outside the accessor root: %v", err)
	}
}

func TestDestRelFromArchive(t *testing.T) {
	if got := DestRelFromArchive("mods/pack.tar.gz"); got != "mods/pack" {
		t.Fatalf("got %q", got)
	}
	if got := DestRelFromArchive("a.zip"); got != "a" {
		t.Fatalf("got %q", got)
	}
}

// Once an archive has used its whole budget an empty file still fits, and
// nothing else: not one more byte, and not an entry that declares no bytes and
// holds one. The refused entries write nothing.
func TestExtractZipFileAtTheLimit(t *testing.T) {
	const budget = 8
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, e := range []struct {
		name, body string
		raw        bool
	}{
		{name: "full.bin", body: "12345678"},
		{name: "empty.txt"},
		{name: "one.bin", body: "x"},
		{name: "liar.bin", body: "x", raw: true},
		{name: "over.bin", body: "123456789"},
	} {
		header := &zip.FileHeader{Name: e.name, Method: zip.Store}
		create := zw.CreateHeader
		if e.raw {
			header.CompressedSize64 = uint64(len(e.body))
			create = zw.CreateRaw
		}
		w, err := create(header)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(e.body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	zr, err := zip.NewReader(bytes.NewReader(buf.Bytes()), int64(buf.Len()))
	if err != nil {
		t.Fatal(err)
	}

	acc, _ := testAccessor(t)
	var total int64
	over := zr.File[4]
	if err := extractZipFile(context.Background(), acc, over, over.Name, &total, budget); err == nil {
		t.Fatalf("%s is one byte more than the whole budget and was extracted", over.Name)
	}
	if _, err := acc.Stat(over.Name); !os.IsNotExist(err) || total != 0 {
		t.Fatalf("%s was written or counted: stat err = %v, total = %d", over.Name, err, total)
	}
	for _, f := range zr.File[:2] {
		if err := extractZipFile(context.Background(), acc, f, f.Name, &total, budget); err != nil {
			t.Fatalf("%s within the budget: %v", f.Name, err)
		}
	}
	if total != budget {
		t.Fatalf("total = %d, want the budget of %d", total, budget)
	}
	if info, err := acc.Stat("empty.txt"); err != nil || info.Size() != 0 {
		t.Fatalf("the empty file after the last byte: %v, %v", info, err)
	}

	for _, f := range zr.File[2:4] {
		err := extractZipFile(context.Background(), acc, f, f.Name, &total, budget)
		if err == nil || !strings.Contains(err.Error(), "archive exceeds maximum extracted size of 8 bytes") {
			t.Fatalf("%s past the budget: err = %v", f.Name, err)
		}
		if _, err := acc.Stat(f.Name); !os.IsNotExist(err) {
			t.Fatalf("%s was written, stat err = %v", f.Name, err)
		}
	}
	if total != budget {
		t.Fatalf("total = %d after the refusals, want %d", total, budget)
	}
	entries, err := acc.ReadDir(".")
	if err != nil || len(entries) != 2 {
		t.Fatalf("the root holds %d entries, %v; want the two that fit", len(entries), err)
	}
}
