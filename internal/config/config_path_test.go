// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package config

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

// The -config path tests. Before this behaviour was fixed, Load passed the
// path to viper's AddConfigPath, so a file path was treated as a directory to
// search, found nothing, and the panel silently ran on defaults (0.0.0.0:8080
// and the default Docker socket).

const loopbackServerYAML = "server:\n  host: 127.0.0.1\n  port: \"18999\"\n"

func writeFile(t *testing.T, dir, name, body string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func assertLoopbackServer(t *testing.T, cfg *Config) {
	t.Helper()
	if cfg.Server.Host != "127.0.0.1" || cfg.Server.Port != "18999" {
		t.Fatalf("server = %s:%s, want the file's 127.0.0.1:18999 (defaults were used instead)", cfg.Server.Host, cfg.Server.Port)
	}
}

func TestLoadExplicitFilePathIsRead(t *testing.T) {
	path := writeFile(t, t.TempDir(), "panel-custom.yaml", loopbackServerYAML)

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load(%q): %v", path, err)
	}
	assertLoopbackServer(t, cfg)
	if cfg.Source() != path {
		t.Fatalf("Source() = %q, want %q", cfg.Source(), path)
	}
}

func TestLoadExplicitRelativeFilePathIsRead(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "config.yaml", loopbackServerYAML)
	t.Chdir(dir)

	cfg, err := Load("./config.yaml")
	if err != nil {
		t.Fatalf("Load(./config.yaml): %v", err)
	}
	assertLoopbackServer(t, cfg)
	if !filepath.IsAbs(cfg.Source()) {
		t.Fatalf("Source() = %q, want an absolute path", cfg.Source())
	}
}

func TestLoadExplicitDirectoryReadsItsConfig(t *testing.T) {
	dir := t.TempDir()
	want := writeFile(t, dir, "config.yaml", loopbackServerYAML)

	cfg, err := Load(dir)
	if err != nil {
		t.Fatalf("Load(%q): %v", dir, err)
	}
	assertLoopbackServer(t, cfg)
	if cfg.Source() != want {
		t.Fatalf("Source() = %q, want %q", cfg.Source(), want)
	}
}

// An explicit directory without config.yaml must not fall back to another
// location, even when the working directory has a config.yaml.
func TestLoadExplicitDirectoryWithoutConfigFailsClosed(t *testing.T) {
	cwd := t.TempDir()
	writeFile(t, cwd, "config.yaml", "server:\n  port: \"17777\"\n")
	t.Chdir(cwd)
	empty := t.TempDir()

	cfg, err := Load(empty)
	if err == nil {
		t.Fatalf("Load(%q) = server port %s, want an error (fell back to another config)", empty, cfg.Server.Port)
	}
	// The message quotes the path with %q, which escapes Windows backslashes,
	// so look for the quoted form rather than the raw path.
	if !strings.Contains(err.Error(), strconv.Quote(empty)) || !strings.Contains(err.Error(), "config.yaml") {
		t.Fatalf("error %q should name the directory and config.yaml", err)
	}
}

// An explicit directory means exactly <dir>/config.yaml. Viper's extension
// search would otherwise accept config.json, config.yml, config.toml or an
// extensionless config there, contradicting the documented contract.
func TestLoadExplicitDirectoryIgnoresOtherConfigNames(t *testing.T) {
	for _, name := range []string{"config.json", "config.yml", "config.toml", "config"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			// Valid YAML (and JSON) so a lenient reader would load it.
			writeFile(t, dir, name, "{\"server\": {\"port\": \"17778\"}}\n")

			cfg, err := Load(dir)
			if err == nil {
				t.Fatalf("Load(%q) with only %s = server port %s, want an error", dir, name, cfg.Server.Port)
			}
			if !strings.Contains(err.Error(), "does not contain a config.yaml") {
				t.Fatalf("error %q should say the directory has no config.yaml", err)
			}
		})
	}
}

// The selected entry must be a regular file. A directory named config.yaml
// is the portable case; FIFOs are covered in config_path_unix_test.go.
func TestLoadExplicitDirectoryConfigMustBeRegularFile(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "config.yaml"), 0o755); err != nil {
		t.Fatal(err)
	}

	cfg, err := Load(dir)
	if err == nil {
		t.Fatalf("Load(%q) with a config.yaml directory = server port %s, want an error", dir, cfg.Server.Port)
	}
	if !strings.Contains(err.Error(), "is not a regular file") {
		t.Fatalf("error %q should say the entry is not a regular file", err)
	}
}

func TestLoadExplicitMissingFileFailsClosed(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "does-not-exist.yaml")

	cfg, err := Load(missing)
	if err == nil {
		t.Fatalf("Load(%q) succeeded with server %s:%s, want an error", missing, cfg.Server.Host, cfg.Server.Port)
	}
	if !errors.Is(err, fs.ErrNotExist) || !strings.Contains(err.Error(), missing) {
		t.Fatalf("error %q should be not-exist and name the path", err)
	}
}

func TestLoadExplicitInvalidFileFailsClosed(t *testing.T) {
	path := writeFile(t, t.TempDir(), "broken.yaml", "server: [unterminated\n")

	if _, err := Load(path); err == nil {
		t.Fatalf("Load(%q) accepted invalid YAML", path)
	}
}

func TestLoadNoPathSearchesInOrder(t *testing.T) {
	empty := t.TempDir()
	withConfig := t.TempDir()
	want := writeFile(t, withConfig, "config.yaml", loopbackServerYAML)

	cfg, err := loadFrom("", []string{empty, withConfig})
	if err != nil {
		t.Fatal(err)
	}
	assertLoopbackServer(t, cfg)
	if cfg.Source() != want {
		t.Fatalf("Source() = %q, want %q", cfg.Source(), want)
	}
}

func TestLoadNoPathNothingFoundUsesDefaults(t *testing.T) {
	cfg, err := loadFrom("", []string{t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Server.Host != "0.0.0.0" || cfg.Server.Port != "8080" {
		t.Fatalf("server = %s:%s, want defaults 0.0.0.0:8080", cfg.Server.Host, cfg.Server.Port)
	}
	if cfg.Source() != "" {
		t.Fatalf("Source() = %q, want empty when no file was read", cfg.Source())
	}
}

// Packaged images run ./carbon-panel with no -config and rely on the working
// directory being searched.
func TestLoadNoPathReadsWorkingDirectory(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "config.yaml", loopbackServerYAML)
	t.Chdir(dir)

	cfg, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	assertLoopbackServer(t, cfg)
}

func TestDefaultSearchPathsUnchanged(t *testing.T) {
	want := []string{".", "./config", "/etc/carbon-panel"}
	if !reflect.DeepEqual(DefaultSearchPaths, want) {
		t.Fatalf("DefaultSearchPaths = %v, want %v", DefaultSearchPaths, want)
	}
}

func TestLoadEnvironmentOverridesEveryMode(t *testing.T) {
	dir := t.TempDir()
	file := writeFile(t, dir, "config.yaml", loopbackServerYAML)
	t.Setenv("CARBONPANEL_SERVER_PORT", "18555")

	modes := map[string]func() (*Config, error){
		"explicit file":      func() (*Config, error) { return Load(file) },
		"explicit directory": func() (*Config, error) { return Load(dir) },
		"search":             func() (*Config, error) { return loadFrom("", []string{dir}) },
		"defaults":           func() (*Config, error) { return loadFrom("", []string{t.TempDir()}) },
	}
	for name, load := range modes {
		cfg, err := load()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if cfg.Server.Port != "18555" {
			t.Fatalf("%s: server port = %s, want the environment override 18555", name, cfg.Server.Port)
		}
	}
}
