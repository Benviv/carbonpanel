// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package worldview

import (
	"bufio"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/athNdev/carbon-panel/internal/auth"
	"github.com/athNdev/carbon-panel/internal/rbac"
	v1 "github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1"
)

func newBlueMapTileStreamFixture(t *testing.T, upstream http.Handler, seeded bool, ttl time.Duration) (*proxyFixture, string) {
	t.Helper()
	renderer := httptest.NewServer(upstream)
	t.Cleanup(renderer.Close)
	module := installedModuleFixture()
	facts := readyFacts(module, renderer.URL)
	facts.ManagedMapEvents = seeded
	store := newFakeStore()
	store.addServer(module.serverID, module.nodeID)
	users := &fakeAuth{users: map[string]*auth.AuthenticatedUser{
		"tok-a": {ID: "user-a", Username: "alice", Roles: []string{"user"}},
		"tok-b": {ID: "user-b", Username: "bob", Roles: []string{"user"}},
	}}
	resolver := NewResolverWithDiscovery(Config{}, &fakeLocator{local: map[string]bool{module.nodeID: true}},
		&fakeDiscovery{facts: facts})
	sessions := NewSessionRegistry()
	doer := newCountingDoer(renderer.Client())
	handler := NewProxyHandler(ProxyDeps{
		Auth: users, Authorizer: &fakeEnforcer{allow: func([]string, string, string, string) (bool, error) { return true, nil }},
		Servers: store, Resolver: resolver, Sessions: sessions, Client: doer,
	})
	ref := &v1.WorldRef{Kind: v1.WorldRef_KIND_SERVER_LOCAL, ServerId: module.serverID, LevelName: module.worldName}
	key, _, err := sessions.issue(module.serverID, worldKey(ref), "user-a", ttl, nativeScope{}, true)
	if err != nil {
		t.Fatal(err)
	}
	return &proxyFixture{handler: handler, doer: doer, sessions: sessions, store: store}, key
}

func TestBlueMapTileStreamFlushesFirstSafeFrame(t *testing.T) {
	const original = "event: tile\ndata: {\"x\":-5,\"y\":17,\"lod\":0}\n\n"
	checkFirstTileFrame(t, original)
}

func TestBlueMapTileStreamDropsPrivateAndMalformedFrames(t *testing.T) {
	checkFirstTileFrame(t, ": ignored renderer comment\n\n"+
		"event: player\ndata: {}\n\n"+
		"event: fixture\ndata: "+strings.Repeat("m", blueMapMarkerDataBytes+100)+"\n\n"+
		"event: tile\ndata: {\"x\":41,\"y\":1,\"lod\":0,\"extra\":\"ignored\"}\n\n"+
		"event: tile\ndata: {\"x\":42,\"x\":43,\"y\":1,\"lod\":0}\n\n"+
		"event: tile\ndata: {\"x\":44,\"y\":null,\"lod\":0}\n\n"+
		"event: tile\ndata: {\"x\":45,\"y\":1,\"lod\":-1}\n\n"+
		"event: tile\ndata: {\"x\":46,\"y\":1,\"lod\":0}\nid: renderer-id\n\n"+
		"event: tile\r\ndata: { \"y\": 17, \"lod\": 0, \"x\": -5 }\r\n\r\n")
}

func checkFirstTileFrame(t *testing.T, input string) {
	t.Helper()
	upstreamCancelled := make(chan struct{})
	f, key := newBlueMapTileStreamFixture(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(upstreamCancelled)
		if r.URL.Path != "/maps/world_end/live/sse" {
			t.Errorf("renderer got unexpected path %q", r.URL.Path)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Set-Cookie", "renderer-fixture=private")
		_, _ = io.WriteString(w, input)
		err := http.NewResponseController(w).Flush()
		if err != nil {
			t.Error(err)
		}
		<-r.Context().Done()
	}), true, time.Minute)
	gateway := httptest.NewServer(f.handler)
	t.Cleanup(gateway.Close)

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		gateway.URL+ProxyPrefix+key+"/maps/world_end/live/sse", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer tok-a")
	req.Header.Set("Accept", "text/event-stream")
	response, err := gateway.Client().Do(req)
	if err != nil {
		t.Fatalf("first safe event did not flush while renderer remained open: %v", err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != 200 || response.Header.Get("Content-Type") != "text/event-stream" ||
		response.Header.Get("Cache-Control") != proxyCachePolicy || response.Header.Get("Set-Cookie") != "" {
		t.Fatalf("unexpected stream response: %d %v", response.StatusCode, response.Header)
	}
	reader := bufio.NewReader(response.Body)
	var frame strings.Builder
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		frame.WriteString(line)
		if line == "\n" {
			break
		}
	}
	if got, want := frame.String(), "event: tile\ndata: {\"x\":-5,\"y\":17,\"lod\":0}\n\n"; got != want {
		t.Fatalf("first frame = %q, want canonical tile %q", got, want)
	}
	cancel()
	select {
	case <-upstreamCancelled:
	case <-time.After(time.Second):
		t.Fatal("downstream disconnect did not cancel the renderer request")
	}
}

func TestBlueMapProxyKeepsStandalonePlayerDataPrivate(t *testing.T) {
	f := newAssetProxyFixture(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/maps/world/live/markers.json" {
			t.Errorf("unwanted renderer request %s", r.URL.Path)
		}
		_, _ = io.WriteString(w, "{}")
	}))
	key, _ := f.sessions.Issue("srv-a", "fixture-world", "user-a", time.Minute)

	for _, asset := range []string{
		"maps/world/live/players.json", "maps/world/assets/playerheads/fixture.png",
		"renderer-live/main/live/players.json", "renderer-data/main/assets/playerheads/fixture.png",
	} {
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			if got := callAssetProxy(t, f, key, "tok-a", method, asset, "").Code; got != 404 {
				t.Errorf("%s %s = %d, want 404", method, asset, got)
			}
		}
	}
	rec := callAssetProxy(t, f, key, "tok-a", http.MethodGet, "maps/world/live/markers.json", "")
	if rec.Code != 200 || rec.Body.String() != "{}" {
		t.Fatalf("ordinary marker data = %d %q", rec.Code, rec.Body.String())
	}
}

func TestBlueMapProxyRefusesUnrecognizedEventStreamRoute(t *testing.T) {
	f := newAssetProxyFixture(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		_, _ = io.WriteString(w, "event: player\ndata: {}\n\n")
	}))
	key, _ := f.sessions.Issue("srv-a", "fixture-world", "user-a", time.Minute)
	rec := callAssetProxy(t, f, key, "tok-a", http.MethodGet, "fixture-stream", "")
	if rec.Code != 502 || strings.Contains(rec.Body.String(), "event: player") {
		t.Fatalf("unrecognized renderer stream = %d %q", rec.Code, rec.Body.String())
	}
}

func TestBlueMapTileStreamKeepsConfiguredAndLegacyMarkerPolling(t *testing.T) {
	for _, name := range []string{"explicit", "legacy-installed"} {
		t.Run(name, func(t *testing.T) {
			upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/maps/world/live/markers.json" && r.URL.Path != "/assets/steve.png" && r.URL.Path != "/renderer-data/main/assets/steve.png" {
					t.Errorf("unwanted renderer request %s", r.URL.Path)
				}
				_, _ = io.WriteString(w, "ordinary-map-asset")
			})
			var f *proxyFixture
			var key string
			if name == "explicit" {
				f = newAssetProxyFixture(t, upstream)
				key, _ = f.sessions.Issue("srv-a", "fixture-world", "user-a", time.Minute)
			} else {
				f, key = newBlueMapTileStreamFixture(t, upstream, false, time.Minute)
			}
			if got := callAssetProxy(t, f, key, "tok-a", http.MethodGet, "maps/world/live/sse", "").Code; got != 404 {
				t.Fatalf("ineligible tile stream status = %d, want polling fallback 404", got)
			}
			for _, asset := range []string{"maps/world/live/markers.json", "assets/steve.png", "renderer-data/main/assets/steve.png"} {
				rec := callAssetProxy(t, f, key, "tok-a", http.MethodGet, asset, "")
				if rec.Code != 200 || rec.Body.String() != "ordinary-map-asset" {
					t.Fatalf("ordinary %s = %d %q", asset, rec.Code, rec.Body.String())
				}
			}
		})
	}
}

func TestBlueMapTileStreamRefusesUnauthenticatedWrongUserAndRange(t *testing.T) {
	f, key := newBlueMapTileStreamFixture(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("renderer received a refused request")
		w.WriteHeader(http.StatusBadRequest)
	}), true, time.Minute)
	asset := "maps/world/live/sse"
	for _, tc := range []struct {
		token string
		code  int
	}{
		{"", http.StatusUnauthorized}, {"tok-b", http.StatusForbidden},
	} {
		if got := callAssetProxy(t, f, key, tc.token, http.MethodGet, asset, "").Code; got != tc.code {
			t.Errorf("SSE status = %d, want %d", got, tc.code)
		}
	}
	if got := callAssetProxy(t, f, key, "tok-a", http.MethodPost, asset, "").Code; got != http.StatusMethodNotAllowed {
		t.Errorf("SSE POST status = %d, want 405", got)
	}
	req := httptest.NewRequest(http.MethodGet, ProxyPrefix+key+"/"+asset, nil)
	req.Header.Set("Authorization", "Bearer tok-a")
	req.Header.Set("Range", "bytes=0-100")
	rec := httptest.NewRecorder()
	f.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest || f.doer.hits() != 0 {
		t.Fatalf("range status = %d, unexpected upstream requests = %d", rec.Code, f.doer.hits())
	}
}

func TestBlueMapTileStreamClosesAtSessionExpiry(t *testing.T) {
	stopped := make(chan struct{})
	f, key := newBlueMapTileStreamFixture(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(stopped)
		w.Header().Set("Content-Type", "text/event-stream")
		if err := http.NewResponseController(w).Flush(); err != nil {
			t.Error(err)
		}
		<-r.Context().Done()
	}), true, 1200*time.Millisecond)
	gateway := httptest.NewServer(f.handler)
	t.Cleanup(gateway.Close)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		gateway.URL+ProxyPrefix+key+"/maps/world/live/sse", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer tok-a")
	response, err := gateway.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != 200 {
		t.Fatalf("stream status = %d", response.StatusCode)
	}
	select {
	case <-stopped:
		if ctx.Err() != nil {
			t.Fatal("session expiry did not cancel upstream before the caller deadline")
		}
	case <-ctx.Done():
		t.Fatal("session expiry did not cancel upstream")
	}
	if got := callAssetProxy(t, f, key, "tok-a", http.MethodGet, "maps/world/live/sse", "").Code; got != 403 {
		t.Fatalf("expired session reconnect = %d, want 403", got)
	}
}

func TestOtherRendererKeepsItsOwnEventStreamBehavior(t *testing.T) {
	const body = "event: renderer\ndata: {}\n\n"
	f := newAssetProxyFixtureWithKind(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, body)
	}), RendererSquaremap)
	key, _ := f.sessions.Issue("srv-a", "fixture-world", "user-a", time.Minute)
	rec := callAssetProxy(t, f, key, "tok-a", http.MethodGet, "maps/world/live/sse", "")
	if rec.Code != 200 || rec.Body.String() != body {
		t.Fatalf("other renderer status/body = %d %q", rec.Code, rec.Body.String())
	}
}

func TestBlueMapPlayerAssetsRequireExplicitFeedAndScopedObservation(t *testing.T) {
	const synthetic = "fixture-provider-asset"
	for _, tc := range []struct {
		name      string
		feed      bool
		observeOn string
		want      int
	}{
		{"configured bridge and observer", true, "srv-a", 200},
		{"configured bridge and reader", true, "", 404},
		{"configured bridge and other server observer", true, "srv-b", 404},
		{"observer without configured bridge", false, "srv-a", 404},
	} {
		t.Run(tc.name, func(t *testing.T) {
			enforcer := &fakeEnforcer{allow: func(_ []string, resource, action, object string) (bool, error) {
				return resource == rbac.ResourceWorldView &&
					(action == rbac.ActionRead && object == "srv-a" ||
						action == rbac.ActionObservePlayers && object == tc.observeOn), nil
			}}
			f := newAssetProxyFixtureWithPolicy(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, synthetic)
			}), RendererBlueMap, tc.feed, enforcer)
			key, _ := f.sessions.Issue("srv-a", "fixture-world", "user-a", time.Minute)
			for _, asset := range []string{
				"maps/world/live/players.json", "maps/world/assets/playerheads/fixture.png",
				"renderer-live/main/live/players.json", "renderer-data/main/assets/playerheads/fixture.png",
			} {
				for _, method := range []string{http.MethodGet, http.MethodHead} {
					rec := callAssetProxy(t, f, key, "tok-a", method, asset, "")
					if rec.Code != tc.want {
						t.Errorf("%s %s status = %d, want %d", method, asset, rec.Code, tc.want)
					}
					if rec.Code == 200 && method == http.MethodGet && rec.Body.String() != synthetic {
						t.Errorf("authorized bridge asset = %q", rec.Body.String())
					}
				}
			}
			hits := 0
			if tc.want == http.StatusOK {
				hits = 8
			}
			if got := f.doer.hits(); got != hits {
				t.Fatalf("renderer requests = %d, want %d", got, hits)
			}
		})
	}

	f, key := newBlueMapTileStreamFixture(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("managed renderer received a player asset request")
		w.WriteHeader(http.StatusBadRequest)
	}), true, time.Minute)
	if got := callAssetProxy(t, f, key, "tok-a", http.MethodGet, "maps/world/live/players.json", "").Code; got != 404 {
		t.Errorf("managed CLI player asset = %d, want 404", got)
	}
}

func TestBlueMapTileStreamKeepsTheConfiguredServerWriteTimeout(t *testing.T) {
	releaseTile := make(chan struct{})
	f, key := newBlueMapTileStreamFixture(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		if err := http.NewResponseController(w).Flush(); err != nil {
			t.Error(err)
			return
		}
		select {
		case <-releaseTile:
			_, _ = io.WriteString(w, "event: tile\ndata: {\"x\":-5,\"y\":17,\"lod\":0}\n\n")
			_ = http.NewResponseController(w).Flush()
		case <-r.Context().Done():
		}
	}), true, time.Minute)
	const configured = 400 * time.Millisecond
	f.handler.(*proxyHandler).deps.ServerWriteTimeout = configured
	gateway := httptest.NewUnstartedServer(f.handler)
	gateway.Config.WriteTimeout = configured
	gateway.Start()
	t.Cleanup(gateway.Close)

	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, gateway.URL+ProxyPrefix+key+"/maps/world/live/sse", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer tok-a")
	response, err := gateway.Client().Do(req)
	if err != nil {
		t.Fatalf("initial stream headers: %v", err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != 200 {
		t.Fatalf("stream status = %d", response.StatusCode)
	}

	// Release a valid tile only after the configured connection deadline.
	timer := time.NewTimer(gateway.Config.WriteTimeout + 50*time.Millisecond)
	defer timer.Stop()
	select {
	case <-timer.C:
		close(releaseTile)
	case <-ctx.Done():
		t.Fatal("client deadline expired before exercising the server timeout")
	}
	payload, _ := io.ReadAll(response.Body)
	if len(payload) != 0 || ctx.Err() != nil {
		t.Fatalf("response crossed the original write deadline: %d bytes, client error %v", len(payload), ctx.Err())
	}
}

func TestManagedBlueMapStreamRefreshesMarkersWhileConnected(t *testing.T) {
	const markerSet = `{ "district": { "label": "District", "toggleable": true, "defaultHidden": false, "sorting": 0, "markers": { "gate": { "type": "poi", "position": { "x": 10, "y": 64, "z": 20 }, "label": "Public gate" } } } }`
	const canonical = `{"district":{"label":"District","toggleable":true,"defaultHidden":false,"sorting":0,"markers":{"gate":{"type":"poi","position":{"x":10,"y":64,"z":20},"label":"Public gate"}}}}`
	f, key := newBlueMapTileStreamFixture(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/maps/world/live/sse" {
			t.Errorf("unexpected renderer request %s", r.URL.Path)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: player\ndata: {}\n\n"+
			"event: marker\ndata: "+markerSet+"\n\n"+
			"event: tile\ndata: {\"x\":5,\"y\":8,\"lod\":0}\n\n")
		if err := http.NewResponseController(w).Flush(); err != nil {
			t.Error(err)
			return
		}
		<-r.Context().Done()
	}), true, time.Minute)

	gateway := httptest.NewServer(f.handler)
	t.Cleanup(gateway.Close)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		gateway.URL+ProxyPrefix+key+"/maps/world/live/sse", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer tok-a")
	resp, err := gateway.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("stream status = %d", resp.StatusCode)
	}
	want := "event: marker\ndata: " + canonical + "\n\n" + "event: tile\ndata: {\"x\":5,\"y\":8,\"lod\":0}\n\n"
	body := make([]byte, len(want))
	if n, err := io.ReadFull(resp.Body, body); err != nil || string(body) != want {
		t.Fatalf("connected viewer got %q (%v), want the canonical marker and tile before reconnect", body[:n], err)
	}
}

type blueMapDeadlineRecorder struct {
	*httptest.ResponseRecorder
	deadline time.Time
}

func (rec *blueMapDeadlineRecorder) SetWriteDeadline(deadline time.Time) error {
	rec.deadline = deadline
	return nil
}

func TestBlueMapStreamCapsLongOrDisabledListenerDeadline(t *testing.T) {
	for _, timeout := range []time.Duration{0, time.Minute} {
		t.Run(timeout.String(), func(t *testing.T) {
			f, key := newBlueMapTileStreamFixture(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, "event: tile\ndata: {\"x\":5,\"y\":8,\"lod\":0}\n\n")
			}), true, time.Minute)
			f.handler.(*proxyHandler).deps.ServerWriteTimeout = timeout
			req := httptest.NewRequest(http.MethodGet, ProxyPrefix+key+"/maps/world/live/sse", nil)
			req.Header.Set("Authorization", "Bearer tok-a")
			rec := &blueMapDeadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
			before := time.Now().Add(blueMapStreamLifetime)
			f.handler.ServeHTTP(rec, req)
			after := time.Now().Add(blueMapStreamLifetime)
			if rec.Code != http.StatusOK || rec.deadline.Before(before) || rec.deadline.After(after) {
				t.Fatalf("listener allowance %s yielded status %d and deadline %v outside the stream bound", timeout, rec.Code, rec.deadline)
			}
		})
	}
}

func TestManagedBlueMapStreamResumesMarkerPollingForUnsupportedSnapshots(t *testing.T) {
	for _, tc := range []struct {
		name string
		wire string
	}{
		{"oversize", "event: marker\ndata: {\"district\":{\"label\":\"" +
			strings.Repeat("A", blueMapMarkerDataBytes) + "\",\"markers\":{}}}\n\n"},
		{"unrecognized set", "event: marker\ndata: {\"district\":{\"waypoints\":{}}}\n\n"},
		{"unknown marker type", "event: marker\ndata: {\"district\":{\"markers\":{\"gate\":{\"type\":\"fixture\"}}}}\n\n"},
		{"invalid framing", "event: marker\ndata: {}\ndata: {}\n\n"},
		{"truncated frame", "event: marker\ndata: {}\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, key := newBlueMapTileStreamFixture(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, tc.wire)
			}), true, time.Minute)
			req := httptest.NewRequest(http.MethodGet, ProxyPrefix+key+"/maps/world/live/sse", nil)
			req.Header.Set("Authorization", "Bearer tok-a")
			rec := &blueMapDeadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
			f.handler.ServeHTTP(rec, req)
			if rec.Code != 200 || rec.Body.String() != blueMapMarkerRetry {
				t.Fatalf("unsupported snapshot did not allow ordinary marker polling: %d %q", rec.Code, rec.Body.String())
			}
		})
	}
}
