// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package services

import (
	"strings"
	"testing"
)

// TestValidateNodeHostEncodings covers encoded/alternate host forms used to dodge
// the Docker host policy. Every rejected case is decided without DNS, so the
// result is the same on every platform resolver: run with GODEBUG=netdns=go
// and GODEBUG=netdns=cgo to check.
func TestValidateNodeHostEncodings(t *testing.T) {
	rejected := []string{
		"tcp://[::ffff:169.254.169.254]:2375", // IPv4-mapped link-local
		"tcp://0x7f000001:2375",               // hex loopback
		"tcp://2130706433:2375",               // decimal loopback
		"tcp://0xa9fea9fe:2375",               // hex link-local metadata address
		"tcp://0XA9FEA9FE:2375",               // upper-case hex prefix
		"tcp://2852039166:2375",               // decimal link-local metadata address
		"tcp://127.1:2375",                    // shorthand loopback
		"tcp://10.1:2376",                     // shorthand RFC1918
		"tcp://0177.0.0.1:2375",               // leading-zero (octal) octet
		"tcp://127.0.0.1.:2375",               // trailing-dot numeric
		"ssh://user@0xa9fea9fe",               // hex metadata address over ssh
		"ssh://user@169.254.169.254",          // link-local over ssh
		"tcp://[fe80::1]:2375",                // IPv6 link-local
		"unix://",                             // no socket path
		"npipe://",                            // no pipe name
		"tcp://0.0.0.0:2375",                  // unspecified
		"http://169.254.169.254/latest/meta-data/",
	}
	for _, h := range rejected {
		if err := validateNodeHost(h); err == nil {
			t.Errorf("validateNodeHost(%q) = nil, want rejection", h)
		}
	}

	accepted := []string{
		"unix:///var/run/docker.sock",
		"tcp://127.0.0.1:2375",
		"tcp://10.0.0.5:2376",
		"tcp://[::1]:2375",
		"ssh://docker@10.0.0.9",
	}
	for _, h := range accepted {
		if err := validateNodeHost(h); err != nil {
			t.Errorf("validateNodeHost(%q) = %v, want nil", h, err)
		}
	}
}

// TestValidateNodeHostNumericSpellingMessage checks that a numeric spelling is
// refused before any lookup, with a message that says how to fix the host.
func TestValidateNodeHostNumericSpellingMessage(t *testing.T) {
	err := validateNodeHost("tcp://0x7f000001:2375")
	if err == nil {
		t.Fatal("validateNodeHost accepted a hex address")
	}
	msg := err.Error()
	if strings.Contains(msg, "cannot be resolved") || strings.Contains(msg, "resolves to") {
		t.Fatalf("numeric spelling reached DNS resolution: %v", err)
	}
	if !strings.Contains(msg, "dotted-decimal") {
		t.Fatalf("error %q does not say how to write the address", msg)
	}
}

// TestIsNumericHostSpelling covers the label check on its own; it never
// touches DNS.
func TestIsNumericHostSpelling(t *testing.T) {
	numeric := []string{
		"0x7f000001", "0X7F000001", "0x", "2130706433", "127.1", "10.1",
		"0177.0.0.1", "127.0.0.1.", "2852039166.", "1",
	}
	for _, h := range numeric {
		if !isNumericHostSpelling(h) {
			t.Errorf("isNumericHostSpelling(%q) = false, want true", h)
		}
	}

	names := []string{
		"docker-node-1", "node.lan", "host.docker.internal", "node.lan.",
		"localhost", "0xnode", "0x7f000001.lan", "10.0.0.5.nip.io", "node1",
		"123abc", "", ".",
	}
	for _, h := range names {
		if isNumericHostSpelling(h) {
			t.Errorf("isNumericHostSpelling(%q) = true, want false", h)
		}
	}
}
