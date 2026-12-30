// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package ws

import (
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"slices"
	"strings"
	"sync"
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
	burst := make(chan struct{})
	drained := make(chan struct{})
	afterBurst := make(chan struct{})
	resumed := make(chan string, 1)
	resumedClosed := make(chan struct{})
	const before = "2026-01-01T12:00:00.123456788Z node B starting"
	const boundary = "2026-01-01T12:00:00.123456789Z repeat"
	const after = "2026-01-01T12:00:00.123456790Z node B restored"
	const imperfectLine = "recovered 129\uFFFD"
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
			select {
			case <-burst:
			case <-r.Context().Done():
				close(resumedClosed)
				return
			}
			for i := 0; i < 130; i++ {
				suffix := ""
				if i == 129 {
					suffix = "\xff"
				}
				_, _ = fmt.Fprintf(w, "2026-01-01T12:01:%02d.%09dZ recovered %03d%s\n", i/60, i, i, suffix)
				if (i+1)%20 == 0 {
					w.(http.Flusher).Flush()
					select {
					case <-drained:
					case <-r.Context().Done():
						close(resumedClosed)
						return
					}
				}
			}
			w.(http.Flusher).Flush()
			select {
			case <-afterBurst:
				_, _ = fmt.Fprintln(w, "2026-01-01T12:02:00.000000001Z live after recovery burst")
				w.(http.Flusher).Flush()
			case <-r.Context().Done():
			}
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
	panel := httptest.NewUnstartedServer(h)
	listener := &consoleWriteGate{Listener: panel.Listener}
	panel.Listener = listener
	panel.Start()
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
	requestSubscribe := func(conn *websocket.Conn, tail int32) {
		t.Helper()
		data := mustMarshalMsg(t, &v1.WebSocketClientMessage{
			Type:    v1.WSMessageType_WS_MESSAGE_TYPE_SUBSCRIBE,
			Payload: &v1.WebSocketClientMessage_Subscribe{Subscribe: &v1.SubscribeMessage{ServerId: "s1", Tail: tail}},
		})
		if err := conn.WriteMessage(websocket.BinaryMessage, data); err != nil {
			t.Fatal(err)
		}
	}
	subscribe := func(tail int32) (*websocket.Conn, []*v1.LogEntry) {
		t.Helper()
		conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(panel.URL, "http")+"/ws", http.Header{"Authorization": {"Bearer " + token}})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		requestSubscribe(conn, tail)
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

	// Block only the first socket's forwarder while its owning Docker daemon
	// sends a recovery burst wider than the logger's subscriber queue.
	findClient := func(conn *websocket.Conn) *Client {
		t.Helper()
		h.clientsMu.RLock()
		defer h.clientsMu.RUnlock()
		for client := range h.clients {
			if client.conn.RemoteAddr().String() == conn.LocalAddr().String() {
				return client
			}
		}
		t.Fatal("expected a live socket subscriber to pause")
		return nil
	}
	blocked := findClient(first)
	blocked.subscriptionsMu.Lock()
	unblock := sync.OnceFunc(blocked.subscriptionsMu.Unlock)
	defer unblock()
	fast, fastHistory := subscribe(1)
	if len(fastHistory) != 1 || fastHistory[0].GetMessage() != "node B restored" {
		t.Fatalf("second subscriber history = %v", fastHistory)
	}
	close(burst)
	for i := 0; i < 130; i++ {
		want := fmt.Sprintf("recovered %03d", i)
		if i == 129 {
			want = imperfectLine
		}
		if msg := read(fast); logText(msg) != want {
			t.Fatalf("independent subscriber frame = %v, want %q", msg, want)
		}
		if (i+1)%20 == 0 {
			drained <- struct{}{}
		}
	}
	unblock()
	for {
		msg := read(first)
		if snapshot := msg.GetLogs(); snapshot != nil {
			if logs := snapshot.GetLogs(); snapshot.GetServerId() != "s1" || len(logs) != 2 ||
				logs[0].GetMessage() != "recovered 128" || logs[1].GetMessage() != imperfectLine {
				t.Fatalf("resynced tail = %v", snapshot)
			}
			break
		}
	}
	close(afterBurst)
	if msg := read(first); logText(msg) != "live after recovery burst" {
		t.Fatalf("socket did not resume without duplicated buffered entries: %v", msg)
	}

	// Saturate only the outgoing socket queue. No further log arrives to
	// carry the legacy skip notice, so the retained line must trigger resync.
	pauseSocketQueue := func(conn *websocket.Conn, client *Client, freeSlots int) func() {
		t.Helper()
		pause := &consoleWritePause{remote: conn.LocalAddr().String(), entered: make(chan struct{}), release: make(chan struct{})}
		listener.pause.Store(pause)
		release := sync.OnceFunc(func() { close(pause.release) })
		t.Cleanup(release)
		ping := mustMarshalMsg(t, &v1.WebSocketClientMessage{Type: v1.WSMessageType_WS_MESSAGE_TYPE_PING})
		if err := conn.WriteMessage(websocket.BinaryMessage, ping); err != nil {
			t.Fatal(err)
		}
		select {
		case <-pause.entered:
		case <-time.After(2 * time.Second):
			t.Fatal("socket writer did not pause")
		}
		pong, err := proto.Marshal(&v1.WebSocketServerMessage{Type: v1.WSMessageType_WS_MESSAGE_TYPE_PONG})
		if err != nil {
			t.Fatal(err)
		}
		for range cap(client.send) - freeSlots {
			if !client.trySend(pong) {
				t.Fatal("socket queue contained unexpected frames")
			}
		}
		return release
	}
	releaseWriter := pauseSocketQueue(first, blocked, 0)
	const lost = "last retained while the socket queue is full"
	h.logStreamer.AddCommandEntry("game", lost, time.Now())
	deadline := time.Now().Add(2 * time.Second)
	for {
		blocked.subscriptionsMu.Lock()
		sub := blocked.subscriptions["s1"]
		ready := sub.needsSnapshot || blocked.droppedLogs.Load() != 0
		loggerGap := len(sub.overflow) != 0
		blocked.subscriptionsMu.Unlock()
		if loggerGap {
			t.Fatal("single retained line filled the logger queue")
		}
		if ready {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("forwarder did not encounter the full socket queue")
		}
		runtime.Gosched()
	}
	releaseWriter()
	for {
		msg := read(first)
		if msg.GetType() == v1.WSMessageType_WS_MESSAGE_TYPE_PONG {
			continue
		}
		if logs := msg.GetLogs().GetLogs(); len(logs) != 2 || logs[0].GetMessage() != "live after recovery burst" ||
			logs[1].GetMessage() != "\u001b[0m"+lost {
			t.Fatalf("full socket queue recovery did not deliver its final retained line: %v", msg)
		}
		break
	}
	blocked.subscriptionsMu.Lock()
	previous := blocked.subscriptions["s1"]
	blocked.subscriptionsMu.Unlock()
	requestSubscribe(first, 1)
	if msg := read(first).GetLogs(); len(msg.GetLogs()) != 1 || msg.GetLogs()[0].GetMessage() != "\u001b[0m"+lost {
		t.Fatalf("repeated subscribe did not replace recovery with the requested tail: %v", msg)
	}
	if msg := read(first).GetSubscribed(); msg.GetServerId() != "s1" {
		t.Fatalf("repeated subscribe did not acknowledge after the snapshot: %v", msg)
	}
	if msg := read(first).GetLog(); msg.GetServerId() != "s1" || msg.StreamUnavailable == nil {
		t.Fatalf("repeated subscribe sent an old log before new availability: %v", msg)
	}
	blocked.subscriptionsMu.Lock()
	replacement := blocked.subscriptions["s1"]
	blocked.subscriptionsMu.Unlock()
	if replacement.ch == previous.ch {
		t.Fatal("repeated subscribe left the previous recovery worker attached")
	}
	select {
	case _, ok := <-previous.overflow:
		if ok {
			t.Fatal("previous subscriber could still signal recovery")
		}
	default:
		t.Fatal("repeated subscribe leaked the previous subscriber")
	}
	h.logStreamer.AddCommandEntry("game", "live after repeat", time.Now())
	if msg := read(first); logText(msg) != "\u001b[0mlive after repeat" {
		t.Fatalf("previous worker duplicated an entry after repeated subscription: %v", msg)
	}
	for _, freeSlots := range []int{0, 1} {
		// With no room for LOGS, or room for LOGS but not SUBSCRIBED, the
		// initial exchange must end so the same tail can be requested again.
		release := pauseSocketQueue(first, findClient(first), freeSlots)
		requestSubscribe(first, 1)
		_ = first.SetReadDeadline(time.Now().Add(8 * time.Second))
		_, _, err := first.ReadMessage()
		release()
		var timeout net.Error
		if err == nil || (errors.As(err, &timeout) && timeout.Timeout()) {
			t.Fatalf("incomplete subscription with %d control slots did not close the socket: %v", freeSlots, err)
		}
		first, history = subscribe(1)
		if len(history) != 1 || history[0].GetMessage() != "\u001b[0mlive after repeat" {
			t.Fatalf("reconnected socket did not recover its requested tail: %v", history)
		}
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

type consoleWriteGate struct {
	net.Listener
	pause atomic.Pointer[consoleWritePause]
}

func (g *consoleWriteGate) Accept() (net.Conn, error) {
	conn, err := g.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &consoleWriteConn{Conn: conn, gate: g}, nil
}

type consoleWriteConn struct {
	net.Conn
	gate *consoleWriteGate
}

type consoleWritePause struct {
	remote           string
	entered, release chan struct{}
	once             sync.Once
}

func (conn *consoleWriteConn) Write(data []byte) (int, error) {
	if pause := conn.gate.pause.Load(); pause != nil && pause.remote == conn.RemoteAddr().String() {
		pause.once.Do(func() { close(pause.entered) })
		<-pause.release
	}
	return conn.Conn.Write(data)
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

func TestConsoleResyncRetriesFullSocketQueueAfterOwnerChanges(t *testing.T) {
	h := newUnregisterTestHub()
	c := newUnregisterTestClient(h)
	t.Cleanup(func() { close(c.done) })
	c.send = make(chan []byte, 1)
	c.send <- nil // Pause the socket writer while recovery and migration occur.
	const serverID, oldID, newID = "game", "old-container", "replacement"
	ch, overflow, _ := h.logStreamer.SubscribeWithOverflow(oldID)
	c.subscriptions[serverID] = &subscription{ch: ch, overflow: overflow, containerID: oldID, tail: 1}
	for i := 0; i <= cap(ch); i++ {
		h.logStreamer.AddCommandEntry(oldID, "old owner", time.Time{})
	}
	go c.forwardLogs(serverID, ch)
	deadline := time.Now().Add(2 * time.Second)
	for len(overflow) != 0 {
		if time.Now().After(deadline) {
			t.Fatal("forwarder did not begin recovery while the outgoing queue was full")
		}
		runtime.Gosched()
	}
	h.logStreamer.AddCommandEntry(newID, "replacement history", time.Time{})
	h.logStreamer.MigrateSubscribers(oldID, newID)
	c.migrateSubscription(serverID, newID)
	<-c.send
	if msg := recvServerMessage(t, c.send).GetLog(); msg.GetServerId() != serverID || msg.StreamUnavailable == nil {
		t.Fatalf("expected availability for the live subscription, got %v", msg)
	}
	msg := recvServerMessage(t, c.send).GetLogs()
	if logs := msg.GetLogs(); msg.GetServerId() != serverID || len(logs) != 1 || logs[0].GetMessage() != "\u001b[0mreplacement history" {
		t.Fatalf("snapshot retry did not follow its current owner: %v", msg)
	}
	h.logStreamer.AddCommandEntry(newID, "replacement live", time.Time{})
	if msg := recvServerMessage(t, c.send); logText(msg) != "\u001b[0mreplacement live" {
		t.Fatalf("expected the next live entry without stale buffered copies, got %v", msg)
	}
}

func TestConsoleResyncWaitsForSocketQueueToDrain(t *testing.T) {
	h := newUnregisterTestHub()
	slow := newUnregisterTestClient(h)
	fast := newUnregisterTestClient(h)
	slow.send = make(chan []byte, 4)
	const serverID, containerID = "game", "container"
	h.logStreamer.AddCommandEntry(containerID, "seed", time.Time{})
	for _, client := range []*Client{slow, fast} {
		t.Cleanup(func() { close(client.done) })
		ch, overflow, owner := h.logStreamer.SubscribeWithOverflow(containerID)
		client.subscriptions[serverID] = &subscription{ch: ch, overflow: overflow, containerID: owner, tail: 1}
		go client.forwardLogs(serverID, ch)
		if msg := recvServerMessage(t, client.send).GetLog(); msg.GetServerId() != serverID || msg.StreamUnavailable == nil {
			t.Fatalf("expected initial stream availability, got %v", msg)
		}
	}
	pong, err := proto.Marshal(&v1.WebSocketServerMessage{Type: v1.WSMessageType_WS_MESSAGE_TYPE_PONG})
	if err != nil {
		t.Fatal(err)
	}
	for range cap(slow.send) {
		slow.send <- pong
	}
	publish := func(line string) {
		t.Helper()
		h.logStreamer.AddCommandEntry(containerID, line, time.Time{})
		if msg := recvServerMessage(t, fast.send); logText(msg) != "\u001b[0m"+line {
			t.Fatalf("healthy subscriber missed %q: %v", line, msg)
		}
	}
	waitForRecovery := func() {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for {
			slow.subscriptionsMu.Lock()
			pending := slow.subscriptions[serverID].needsSnapshot
			slow.subscriptionsMu.Unlock()
			if pending {
				return
			}
			if time.Now().After(deadline) {
				t.Fatal("the blocked forwarder did not enter recovery")
			}
			runtime.Gosched()
		}
	}
	publish("first queue gap")
	waitForRecovery()

	var last string
	for drain := range 3 {
		if msg := recvServerMessage(t, slow.send); msg.GetType() != v1.WSMessageType_WS_MESSAGE_TYPE_PONG {
			t.Fatalf("the writer did not dequeue an original control frame: %v", msg)
		}
		// Keep the queue nonempty across multiple retries after making room
		// for one frame, then give the forwarders another live burst.
		time.Sleep(250 * time.Millisecond)
		for record := range 102 {
			last = fmt.Sprintf("paced recovery %d/%d", drain, record)
			publish(last)
		}
		waitForRecovery()
		slow.trySend(pong)
	}

	var queuedSnapshots int
	for range len(slow.send) {
		msg := recvServerMessage(t, slow.send)
		if msg.GetLogs() != nil {
			queuedSnapshots++
		} else if msg.GetType() != v1.WSMessageType_WS_MESSAGE_TYPE_PONG {
			t.Fatalf("unexpected traffic queued before recovery: %v", msg)
		}
	}
	if queuedSnapshots != 0 {
		t.Fatalf("paced one-slot drain queued %d overlapping recovery snapshots", queuedSnapshots)
	}
	msg := recvServerMessage(t, slow.send).GetLogs()
	if logs := msg.GetLogs(); msg.GetServerId() != serverID || len(logs) != 1 || logs[0].GetMessage() != "\u001b[0m"+last {
		t.Fatalf("drained socket did not recover its latest requested tail: %v", msg)
	}
	publish("next live line")
	if msg := recvServerMessage(t, slow.send); logText(msg) != "\u001b[0mnext live line" {
		t.Fatalf("existing socket did not resume with the next live entry: %v", msg)
	}
}

func TestConsoleMigrationDiscardsBufferedOldOwnerWithoutOverflow(t *testing.T) {
	h := newUnregisterTestHub()
	c := newUnregisterTestClient(h)
	t.Cleanup(func() { close(c.done) })
	const serverID, oldID, newID = "game", "old-container", "replacement"
	ch, overflow, _ := h.logStreamer.SubscribeWithOverflow(oldID)
	c.subscriptions[serverID] = &subscription{ch: ch, overflow: overflow, containerID: oldID, tail: 1}
	h.logStreamer.AddCommandEntry(oldID, "queued old line", time.Time{})
	h.logStreamer.AddCommandEntry(newID, "replacement history", time.Time{})
	h.logStreamer.MigrateSubscribers(oldID, newID)
	c.migrateSubscription(serverID, newID)
	go c.forwardLogs(serverID, ch)
	if msg := recvServerMessage(t, c.send).GetLog(); msg.GetServerId() != serverID || msg.StreamUnavailable == nil {
		t.Fatalf("expected availability for the replacement subscription, got %v", msg)
	}
	msg := recvServerMessage(t, c.send).GetLogs()
	if logs := msg.GetLogs(); msg.GetServerId() != serverID || len(logs) != 1 || logs[0].GetMessage() != "\u001b[0mreplacement history" {
		t.Fatalf("expected new owner's snapshot before any buffered old lines: %v", msg)
	}
	h.logStreamer.AddCommandEntry(newID, "replacement live", time.Time{})
	if msg := recvServerMessage(t, c.send); logText(msg) != "\u001b[0mreplacement live" {
		t.Fatalf("new owner received a buffered old line: %v", msg)
	}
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
