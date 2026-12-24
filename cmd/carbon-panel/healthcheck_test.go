// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package main

import (
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestHealthcheckURL(t *testing.T) {
	for _, tc := range []struct{ host, want string }{
		{"", "http://127.0.0.1:8080/healthz"},
		{"0.0.0.0", "http://127.0.0.1:8080/healthz"},
		{"[::]", "http://[::1]:8080/healthz"},
		{"::", "http://[::1]:8080/healthz"},
		{"127.0.0.1", "http://127.0.0.1:8080/healthz"},
		{"192.0.2.10", "http://192.0.2.10:8080/healthz"},
		{"[2001:db8::1]", "http://[2001:db8::1]:8080/healthz"},
		{"[fe80::1%eth0]", "http://[fe80::1%25eth0]:8080/healthz"},
		{"panel.example", "http://panel.example:8080/healthz"},
	} {
		if got := healthcheckURL(tc.host, "8080"); got != tc.want {
			t.Errorf("healthcheckURL(%q) = %q, want %q", tc.host, got, tc.want)
		}
		if _, err := url.Parse(tc.want); err != nil {
			t.Errorf("the client cannot parse %q: %v", tc.want, err)
		}
	}
}

func TestRunHealthcheck(t *testing.T) {
	serve := func(t *testing.T, handler http.HandlerFunc) (host, port string) {
		t.Helper()
		ts := httptest.NewServer(handler)
		t.Cleanup(ts.Close)
		host, port, err := net.SplitHostPort(ts.Listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		return host, port
	}

	t.Run("healthy", func(t *testing.T) {
		host, port := serve(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/healthz" {
				w.WriteHeader(http.StatusNotFound)
			}
		})
		if err := runHealthcheck(host, port); err != nil {
			t.Fatalf("runHealthcheck: %v", err)
		}
	})

	t.Run("unhealthy status", func(t *testing.T) {
		host, port := serve(t, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
		})
		if err := runHealthcheck(host, port); err == nil || !strings.Contains(err.Error(), "503") {
			t.Fatalf("runHealthcheck = %v, want the 503 status", err)
		}
	})

	t.Run("redirect is not healthy", func(t *testing.T) {
		host, port := serve(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/healthz" {
				http.Redirect(w, r, "/elsewhere", http.StatusFound)
			}
		})
		if err := runHealthcheck(host, port); err == nil || !strings.Contains(err.Error(), "302") {
			t.Fatalf("runHealthcheck = %v, want the 302 status", err)
		}
	})

	t.Run("nothing listening", func(t *testing.T) {
		ts := httptest.NewServer(http.NotFoundHandler())
		host, port, err := net.SplitHostPort(ts.Listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		ts.Close()
		if err := runHealthcheck(host, port); err == nil {
			t.Fatal("runHealthcheck succeeded with no listener")
		}
	})
}
