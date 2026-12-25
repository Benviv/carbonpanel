// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package mcp

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// TestInitializeAdvertisesInjectedVersion locks the production wiring: the
// version argument reaches serverInfo.version unchanged. Reverting newServer to
// a hard-coded version (or to DevelopmentVersion) fails this test.
func TestInitializeAdvertisesInjectedVersion(t *testing.T) {
	clients, err := NewClients(nil, "http://127.0.0.1:1", "dp_version_test")
	if err != nil {
		t.Fatalf("NewClients: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	const injected = "v9.9.9-version-test"
	session := connectStdioSession(t, newServer(clients, injected), ctx)
	init := session.InitializeResult()
	if init == nil || init.ServerInfo == nil {
		t.Fatalf("initialize returned no serverInfo: %+v", init)
	}
	if got := init.ServerInfo.Version; got != injected {
		t.Fatalf("initialize serverInfo.version = %q, want %q", got, injected)
	}
}

func TestResolveVersionRejectsMissingBuildMetadata(t *testing.T) {
	for _, version := range []string{"", "   ", "\t\n", "unknown", "UNKNOWN", " Unknown "} {
		t.Run("reject_"+version, func(t *testing.T) {
			resolved, err := ResolveVersion(version)
			if !errors.Is(err, ErrUnversionedBuild) {
				t.Fatalf("ResolveVersion(%q) error = %v, want ErrUnversionedBuild", version, err)
			}
			if resolved != "" {
				t.Fatalf("ResolveVersion(%q) = %q, want empty result on failure", version, resolved)
			}
		})
	}
	for _, version := range []string{"dev", "v0.1.0", "  v1.2.3-rc.1  "} {
		t.Run("accept_"+version, func(t *testing.T) {
			resolved, err := ResolveVersion(version)
			if err != nil {
				t.Fatalf("ResolveVersion(%q): %v", version, err)
			}
			if resolved != strings.TrimSpace(version) {
				t.Fatalf("ResolveVersion(%q) = %q, want trimmed input", version, resolved)
			}
		})
	}
}

// TestRunRefusesUnversionedBuild proves the refusal happens before credential
// or endpoint lookup, so an empty ldflag can never reach initialize.
func TestRunRefusesUnversionedBuild(t *testing.T) {
	for _, version := range []string{"", "  ", "unknown"} {
		t.Run("refuse_"+version, func(t *testing.T) {
			t.Setenv(TokenEnv, "dp_should_not_be_read")
			t.Setenv(URLEnv, "http://127.0.0.1:1")
			err := Run(context.Background(), version)
			if !errors.Is(err, ErrUnversionedBuild) {
				t.Fatalf("Run(%q) error = %v, want ErrUnversionedBuild", version, err)
			}
		})
	}
}

func TestNewServerPanicsWithoutBuildVersion(t *testing.T) {
	clients, err := NewClients(nil, "http://127.0.0.1:1", "dp_version_test")
	if err != nil {
		t.Fatalf("NewClients: %v", err)
	}
	defer func() {
		if recovered := recover(); recovered == nil {
			t.Fatal("newServer accepted an empty version")
		}
	}()
	_ = newServer(clients, "")
}
