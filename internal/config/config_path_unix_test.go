// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

//go:build unix

package config

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// loadWithin runs Load and fails the test if it does not return within d.
// Opening a FIFO for reading blocks until a writer appears, so a regression
// here would hang rather than fail.
func loadWithin(t *testing.T, path string, d time.Duration) (*Config, error) {
	t.Helper()
	type result struct {
		cfg *Config
		err error
	}
	done := make(chan result, 1)
	go func() {
		cfg, err := Load(path)
		done <- result{cfg, err}
	}()
	select {
	case r := <-done:
		return r.cfg, r.err
	case <-time.After(d):
		// Unblock the reader so the goroutine can exit, then fail.
		if f, err := os.OpenFile(path, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
			_ = f.Close()
		}
		t.Fatalf("Load(%q) did not return within %s; it opened a non-regular file", path, d)
		return nil, nil
	}
}

func mkfifo(t *testing.T, path string) {
	t.Helper()
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Skipf("mkfifo not supported here: %v", err)
	}
}

// An explicit FIFO, given directly or as a directory's config.yaml, is
// refused before it is opened instead of blocking startup.
func TestLoadExplicitFIFOIsRefused(t *testing.T) {
	direct := filepath.Join(t.TempDir(), "panel.yaml")
	mkfifo(t, direct)

	dir := t.TempDir()
	mkfifo(t, filepath.Join(dir, "config.yaml"))

	for _, path := range []string{direct, dir} {
		cfg, err := loadWithin(t, path, 5*time.Second)
		if err == nil {
			t.Fatalf("Load(%q) = server port %s, want an error for a FIFO", path, cfg.Server.Port)
		}
		if !strings.Contains(err.Error(), "is not a regular file") {
			t.Fatalf("Load(%q) error %q should say the entry is not a regular file", path, err)
		}
	}
}

// A symlink to a regular file is still accepted: the regular-file check
// follows links.
func TestLoadExplicitSymlinkToFileIsRead(t *testing.T) {
	dir := t.TempDir()
	target := writeFile(t, dir, "real.yaml", "server:\n  port: \"17779\"\n")
	link := filepath.Join(dir, "panel.yaml")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks not supported here: %v", err)
	}

	cfg, err := Load(link)
	if err != nil {
		t.Fatalf("Load(%q): %v", link, err)
	}
	if cfg.Server.Port != "17779" {
		t.Fatalf("server port = %s, want 17779 from the linked file", cfg.Server.Port)
	}
}
