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
	"slices"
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
	"google.golang.org/protobuf/proto"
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
	cut := make(chan struct{})
	restore := make(chan struct{})
	resumed := make(chan string, 1)
	resumedClosed := make(chan struct{})
	const before = "2026-01-01T12:00:00.123456788Z node B starting"
	const boundary = "2026-01-01T12:00:00.123456789Z repeat"
	const after = "2026-01-01T12:00:00.123456790Z node B restored"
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
			if query := r.URL.Query(); query.Get("timestamps") == "1" && query.Get("follow") == "" && query.Get("tail") == "100" {
				// The node had no console history before the live subscription.
				w.WriteHeader(http.StatusOK)
				return
			}
			attempt := remoteStreams.Add(1)
			if r.URL.Query().Get("timestamps") != "1" || r.URL.Query().Get("follow") != "1" {
				http.Error(w, "expected timestamped follow", http.StatusBadRequest)
				return
			}
			if attempt == 1 {
				select {
				case <-emit:
				case <-r.Context().Done():
					return
				}
				_, _ = fmt.Fprintln(w, before)
				_, _ = fmt.Fprintln(w, boundary)
				_, _ = fmt.Fprintln(w, boundary)
				w.(http.Flusher).Flush()
				select {
				case <-cut:
				case <-r.Context().Done():
				}
				return
			}
			select {
			case <-restore:
			default:
				http.Error(w, "node B offline", http.StatusServiceUnavailable)
				return
			}
			select {
			case resumed <- r.URL.Query().Get("since"):
			case <-r.Context().Done():
				return
			}
			for _, record := range []string{before, boundary, boundary, boundary, after} {
				_, _ = fmt.Fprintln(w, record)
			}
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			close(resumedClosed)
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
		status := read(conn).GetLog()
		if status.GetServerId() != "s1" || status.StreamUnavailable == nil || status.GetStreamUnavailable() {
			t.Fatalf("healthy subscribe must establish console availability, got %v", status)
		}
		return conn, msg.GetLogs().GetLogs()
	}

	first, history := subscribe(2)
	if len(history) != 0 {
		t.Fatalf("initial history = %v", history)
	}
	close(emit)
	for _, want := range []string{"node B starting", "repeat", "repeat"} {
		if msg := read(first); msg.GetLog().GetServerId() != "s1" || logText(msg) != want {
			t.Fatalf("console message = %v, want %q for s1", msg, want)
		}
	}
	second, history := subscribe(1)
	if len(history) != 1 || history[0].GetMessage() != "repeat" {
		t.Fatalf("reconnected tail = %v", history)
	}
	_ = second.Close()
	if remoteStreams.Load() != 1 || localContainerRequests.Load() != 0 {
		t.Fatalf("remote log streams = %d, local container requests = %d", remoteStreams.Load(), localContainerRequests.Load())
	}

	close(cut)
	unavailable := read(first).GetLog()
	if unavailable.GetServerId() != "s1" || !unavailable.GetStreamUnavailable() || unavailable.GetLog() != nil {
		t.Fatalf("expected an out-of-band status for the existing subscription, got %v", unavailable)
	}
	var buffered []string
	for _, log := range h.logStreamer.GetLogs("game", 0) {
		buffered = append(buffered, log.GetMessage())
	}
	if want := []string{"node B starting", "repeat", "repeat"}; !slices.Equal(buffered, want) {
		t.Fatalf("log history during node loss = %q, want %q", buffered, want)
	}

	close(restore)
	select {
	case since := <-resumed:
		if since != "1767268800.123456789" {
			t.Fatalf("resumed Docker log cursor = %q", since)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("Docker follow did not resume with the same browser subscription")
	}
	var appended []string
	var recovered bool
	for len(appended) < 2 || !recovered {
		message := read(first).GetLog()
		if message.GetServerId() != "s1" {
			t.Fatalf("unexpected server after resuming: %v", message)
		}
		switch {
		case message.StreamUnavailable != nil:
			if *message.StreamUnavailable {
				t.Fatal("stream unexpectedly stayed unavailable")
			}
			recovered = true
		case message.GetLog() != nil:
			appended = append(appended, message.GetLog().GetMessage())
		default:
			t.Fatalf("unexpected frame: %v", message)
		}
	}
	if want := []string{"repeat", "node B restored"}; !slices.Equal(appended, want) {
		t.Fatalf("new frames after inclusive replay = %q, want %q", appended, want)
	}
	buffered = buffered[:0]
	for _, log := range h.logStreamer.GetLogs("game", 0) {
		buffered = append(buffered, log.GetMessage())
	}
	if want := []string{"node B starting", "repeat", "repeat", "repeat", "node B restored"}; !slices.Equal(buffered, want) {
		t.Fatalf("log history after node recovery = %q, want %q", buffered, want)
	}
	if got := localContainerRequests.Load(); got != 0 {
		t.Fatalf("remote stream fell back to local Docker %d times", got)
	}
	h.logStreamer.StopStreaming("game")
	select {
	case <-resumedClosed:
	case <-time.After(4 * time.Second):
		t.Fatal("stopping the stream did not cancel its renewed Docker follow request")
	}
}

func TestConsoleAvailabilityOnlyFollowsTheCurrentSubscription(t *testing.T) {
	h := newUnregisterTestHub()
	c := newUnregisterTestClient(h)
	t.Cleanup(func() { close(c.done) })

	const serverID, oldID, newID = "game", "old-container", "replacement"
	if err := h.logStreamer.StartStreaming(oldID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { h.logStreamer.StopStreaming(oldID) })
	timer := time.NewTimer(time.Second)
	defer timer.Stop()
	for {
		unavailable, changed := h.logStreamer.WatchAvailability(oldID)
		if unavailable {
			break
		}
		select {
		case <-changed:
		case <-timer.C:
			t.Fatal("old stream did not become unavailable")
		}
	}

	old := h.logStreamer.Subscribe(oldID)
	c.subscriptions[serverID] = &subscription{ch: old, containerID: oldID}
	go c.forwardLogs(serverID, old)
	read := func(wantUnavailable bool) {
		t.Helper()
		select {
		case data := <-c.send:
			status := unmarshalServerMessage(t, data).GetLog()
			if status.GetServerId() != serverID || status.StreamUnavailable == nil || status.GetStreamUnavailable() != wantUnavailable {
				t.Fatalf("availability frame = %v, want unavailable %v for %s", status, wantUnavailable, serverID)
			}
		case <-time.After(time.Second):
			t.Fatal("availability frame not delivered")
		}
	}
	read(true)

	// Controller reconciliation keeps the channel and advances ownership to
	// the replacement. It must clear the old warning before any new log line.
	h.logStreamer.MigrateSubscribers(oldID, newID)
	c.migrateSubscription(serverID, newID)
	read(false)

	// Model an old forwarder resuming after the user's new subscription took
	// ownership, while the old upstream is still unavailable.
	newChannel := h.logStreamer.Subscribe(newID)
	c.subscriptionsMu.Lock()
	h.logStreamer.Unsubscribe(newID, old)
	c.subscriptions[serverID] = &subscription{ch: newChannel, containerID: newID}
	c.subscriptionsMu.Unlock()
	obsoleteExited := make(chan struct{})
	go func() {
		defer close(obsoleteExited)
		c.forwardLogs(serverID, old)
	}()
	select {
	case <-obsoleteExited:
	case <-time.After(time.Second):
		t.Fatal("obsolete forwarder did not exit")
	}
	select {
	case frame := <-c.send:
		t.Fatalf("obsolete forwarder emitted frame %v", unmarshalServerMessage(t, frame))
	default:
	}
	go c.forwardLogs(serverID, newChannel)
	read(false)
}

func TestConsoleAvailabilityRecoversFromFullSendQueueAndTailResubscribe(t *testing.T) {
	h := newUnregisterTestHub()
	c := newUnregisterTestClient(h)
	c.send = make(chan []byte, 1)
	t.Cleanup(func() { close(c.done) })
	const serverID, oldID, newID = "game", "old-container", "replacement-container"

	if err := h.logStreamer.StartStreaming(oldID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { h.logStreamer.StopStreaming(oldID) })
	unavailable, changed := h.logStreamer.WatchAvailability(oldID)
	if !unavailable {
		select {
		case <-changed:
		case <-time.After(time.Second):
			t.Fatal("old stream did not become unavailable")
		}
	}

	// A queued old warning is already on its way to the browser when a Tail
	// change removes the old subscription and installs a healthy one.
	oldWarning, err := proto.Marshal(&v1.WebSocketServerMessage{
		Type: v1.WSMessageType_WS_MESSAGE_TYPE_LOG,
		Payload: &v1.WebSocketServerMessage_Log{Log: &v1.LogMessage{
			ServerId:          serverID,
			StreamUnavailable: proto.Bool(true),
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	c.send <- oldWarning
	ch := make(chan *v1.LogEntry)
	c.subscriptions[serverID] = &subscription{ch: ch, containerID: oldID}
	go c.forwardLogs(serverID, ch)
	select {
	case ch <- &v1.LogEntry{Message: "send queue full"}:
	case <-time.After(time.Second):
		t.Fatal("full output queue blocked the forwarder from reaching its select")
	}

	newChannel := h.logStreamer.Subscribe(newID)
	replaced := make(chan struct{})
	go func() {
		defer close(replaced)
		c.subscriptionsMu.Lock()
		close(ch)
		delete(c.subscriptions, serverID)
		c.subscriptions[serverID] = &subscription{ch: newChannel, containerID: newID}
		c.subscriptionsMu.Unlock()
		go c.forwardLogs(serverID, newChannel)
	}()
	select {
	case <-replaced:
	case <-time.After(time.Second):
		t.Fatal("full output queue blocked subscription replacement")
	}
	if queued := unmarshalServerMessage(t, <-c.send).GetLog(); !queued.GetStreamUnavailable() {
		t.Fatal("expected the preceding outage frame")
	}
	select {
	case data := <-c.send:
		status := unmarshalServerMessage(t, data).GetLog()
		if status.GetServerId() != serverID || status.StreamUnavailable == nil || status.GetStreamUnavailable() {
			t.Fatalf("resubscribe did not clear the queued stale warning: %v", status)
		}
	case <-time.After(time.Second):
		t.Fatal("healthy stream did not announce its status after queue drained")
	}
}
