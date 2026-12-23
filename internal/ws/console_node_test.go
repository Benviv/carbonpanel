// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package ws

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/docker"
	"github.com/athNdev/carbon-panel/internal/rbac"
	"github.com/athNdev/carbon-panel/pkg/logger"
	v1 "github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1"
	"github.com/gorilla/websocket"
)

func TestRemoteConsoleStreamsAndReplaysRequestedTail(t *testing.T) {
	h, token := newHandshakeTestHub(t, false)
	t.Cleanup(h.Stop)
	ctx := t.Context()
	var err error
	h.enforcer, err = rbac.NewEnforcer(h.store.DB())
	if err != nil {
		t.Fatal(err)
	}
	if err := h.enforcer.SeedDefaultPolicies(false); err != nil {
		t.Fatal(err)
	}
	if err := h.store.AssignRole(ctx, "user-1", "user", "local"); err != nil {
		t.Fatal(err)
	}

	var localContainerRequests, remoteStreams atomic.Int32
	localAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/containers/") {
			localContainerRequests.Add(1)
		}
		w.Header().Set("API-Version", "1.45")
	}))
	t.Cleanup(localAPI.Close)
	local, err := docker.NewClient(localAPI.URL, h.log)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = local.Close() })

	emit := make(chan struct{})
	remoteAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/_ping":
			w.Header().Set("API-Version", "1.45")
		case strings.HasSuffix(r.URL.Path, "/networks"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `[{"Name":"carbon-panel-network"}]`)
		case strings.HasSuffix(r.URL.Path, "/containers/game/json"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"Config":{"Tty":true}}`)
		case strings.HasSuffix(r.URL.Path, "/containers/game/logs"):
			remoteStreams.Add(1)
			select {
			case <-emit:
			case <-r.Context().Done():
				return
			}
			_, _ = fmt.Fprintln(w, "node B starting")
			_, _ = fmt.Fprintln(w, "node B ready")
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(remoteAPI.Close)
	node := &db.Node{ID: "node-b", Name: "B", Host: "tcp://" + strings.TrimPrefix(remoteAPI.URL, "http://"), Enabled: true}
	if err := h.store.CreateNode(ctx, node); err != nil {
		t.Fatal(err)
	}
	if err := h.store.CreateServer(ctx, &db.Server{ID: "s1", Name: "Game", NodeID: node.ID, ContainerID: "game", ModLoader: db.ModLoaderVanilla, MCVersion: "1.21"}); err != nil {
		t.Fatal(err)
	}
	pool := docker.NewClientPool(h.store, local, h.log)
	t.Cleanup(func() { _ = pool.Close() })
	h.logStreamer = logger.NewLogStreamer(local.GetDockerClient(), h.log, 100)
	h.logStreamer.SetClientResolver(docker.NewContainerLogClientResolver(h.store, pool))
	t.Cleanup(func() { h.logStreamer.StopStreaming("game") })
	panel := httptest.NewServer(h)
	t.Cleanup(panel.Close)

	read := func(conn *websocket.Conn) *v1.WebSocketServerMessage {
		t.Helper()
		_ = conn.SetReadDeadline(time.Now().Add(8 * time.Second))
		_, data, err := conn.ReadMessage()
		if err != nil {
			t.Fatal(err)
		}
		return unmarshalServerMessage(t, data)
	}
	subscribe := func(tail int32) (*websocket.Conn, []*v1.LogEntry) {
		t.Helper()
		conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(panel.URL, "http")+"/ws", http.Header{"Authorization": {"Bearer " + token}})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		data := mustMarshalMsg(t, &v1.WebSocketClientMessage{
			Type:    v1.WSMessageType_WS_MESSAGE_TYPE_SUBSCRIBE,
			Payload: &v1.WebSocketClientMessage_Subscribe{Subscribe: &v1.SubscribeMessage{ServerId: "s1", Tail: tail}},
		})
		if err := conn.WriteMessage(websocket.BinaryMessage, data); err != nil {
			t.Fatal(err)
		}
		msg := read(conn)
		if msg.GetLogs().GetServerId() != "s1" {
			t.Fatalf("expected server's buffered logs, got %v", msg)
		}
		if ack := read(conn); ack.GetSubscribed().GetServerId() != "s1" {
			t.Fatalf("subscription ack = %v", ack)
		}
		return conn, msg.GetLogs().GetLogs()
	}

	first, history := subscribe(2)
	if len(history) != 0 {
		t.Fatalf("initial history = %v", history)
	}
	close(emit)
	for _, want := range []string{"node B starting", "node B ready"} {
		if msg := read(first); msg.GetLog().GetServerId() != "s1" || logText(msg) != want {
			t.Fatalf("console message = %v, want %q for s1", msg, want)
		}
	}
	_ = first.Close()
	_, history = subscribe(1)
	if len(history) != 1 || history[0].GetMessage() != "node B ready" {
		t.Fatalf("reconnected tail = %v", history)
	}
	if remoteStreams.Load() != 1 || localContainerRequests.Load() != 0 {
		t.Fatalf("remote log streams = %d, local container requests = %d", remoteStreams.Load(), localContainerRequests.Load())
	}
}
