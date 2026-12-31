// SPDX-License-Identifier: MIT AND MPL-2.0
// This file includes DiscoPanel material under the MIT License,
// Copyright (c) 2025 Nicholas W. Heyer. The MIT license text is in LICENSE
// and still applies to that inherited material.
// Maintainer changes are licensed under the Mozilla Public License, v. 2.0.
// If a copy of the MPL was not distributed with this file, You can obtain
// one at https://mozilla.org/MPL/2.0/.

package ws

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/athNdev/carbon-panel/internal/auth"
	"github.com/athNdev/carbon-panel/internal/command"
	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/docker"
	"github.com/athNdev/carbon-panel/internal/rbac"
	"github.com/athNdev/carbon-panel/pkg/logger"
	v1 "github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1"
	"github.com/gorilla/websocket"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	// Time allowed to write a message to the peer
	writeWait = 10 * time.Second

	// Time allowed to read the next pong message from the peer
	pongWait = 60 * time.Second

	// Send pings to peer with this period (must be less than pongWait)
	pingPeriod = (pongWait * 9) / 10

	// Maximum message size allowed from peer
	maxMessageSize = 512 * 1024 // 512KB

	// Console commands are forwarded to RCON/exec; bound them so a single
	// socket cannot send an arbitrarily large command line.
	maxConsoleCommandBytes = 4096

	// Bound the tail requested by a log subscription. Unbounded tails make a
	// single subscriber able to force large in-memory reads.
	maxLogTail = 5000
)

// controlSendTimeout bounds how long a control message waits for room in a
// congested client channel. Log lines are droppable (see sendLog); control
// messages (auth results, acks, errors) block up to this long instead. It is
// a var so tests can shrink it.
var controlSendTimeout = 5 * time.Second

// Hub manages WebSocket connections and log subscriptions
type Hub struct {
	logStreamer *logger.LogStreamer
	authManager *auth.Manager
	enforcer    *rbac.Enforcer
	store       *storage.Store
	docker      *docker.Client
	pool        *docker.ClientPool
	poolMu      sync.RWMutex
	log         *logger.Logger
	sender      *command.Sender

	upgrader websocket.Upgrader

	// Active clients
	clients   map[*Client]bool
	clientsMu sync.RWMutex

	// Register/unregister channels
	register   chan *Client
	unregister chan *Client

	// quit terminates the Run loop and releases every producer that would
	// otherwise block forever on the unbuffered register/unregister channels.
	//
	// ServeHTTP sent on h.register unconditionally. With no Run loop running -
	// or after it exited - that send never completed, hanging the HTTP handler
	// goroutine indefinitely. readPump's unregister send had the same problem.
	quit     chan struct{}
	quitOnce sync.Once

	// registerTimeout bounds how long a handshake waits to be accepted by the
	// Run loop. A request goroutine must never block indefinitely on internal
	// coordination: if the loop is wedged or was never started, the connection
	// is rejected instead of leaking the handler.
	registerTimeout time.Duration
}

// defaultRegisterTimeout bounds handshake acceptance by the hub loop.
const defaultRegisterTimeout = 5 * time.Second

// Client represents a single WebSocket connection
type Client struct {
	hub  *Hub
	conn *websocket.Conn
	send chan []byte

	// done is closed exactly once when the client is unregistered. It
	// signals writePump to exit. send is deliberately NEVER closed: a
	// forwardLogs goroutine may still be selecting on it while unregister
	// runs, and a send on a closed channel panics even inside a select.
	// The send channel is simply garbage-collected once every sender has
	// stopped observing done.
	done      chan struct{}
	closeOnce sync.Once

	// droppedLogs counts log lines discarded because send was full. The
	// count is injected as a "… N lines skipped …" sentinel before the next
	// delivered line so bursts are visible instead of silent. Touched from
	// forwardLogs goroutines and the read pump; hence atomic.
	droppedLogs atomic.Uint64

	// Authentication
	user          *auth.AuthenticatedUser
	authenticated bool

	// Subscriptions: serverId -> subscription (log channel + the containerID
	// it was registered under in the log streamer)
	subscriptions   map[string]*subscription
	subscriptionsMu sync.RWMutex
}

// subscription tracks a client's log subscription for a server. The
// containerID is captured at subscribe time so unsubscribe/cleanup can
// always route through the LogStreamer with the exact key the channel was
// registered under — even if the server row has since been deleted or the
// container has changed. This avoids re-deriving the containerID from a
// fresh DB lookup, which can fail (server deleted) and previously led to
// closing an already-closed channel.
type subscription struct {
	ch               chan *v1.LogEntry
	overflow         <-chan struct{}
	tail             int
	needsSnapshot    bool
	containerID      string
	containerChanged chan struct{}
}

// NewHub creates a new WebSocket hub
func NewHub(logStreamer *logger.LogStreamer, authManager *auth.Manager, enforcer *rbac.Enforcer, store *storage.Store, docker *docker.Client, sender *command.Sender, log *logger.Logger) *Hub {
	return &Hub{
		logStreamer: logStreamer,
		authManager: authManager,
		enforcer:    enforcer,
		store:       store,
		docker:      docker,
		log:         log,
		sender:      sender,
		upgrader: websocket.Upgrader{
			CheckOrigin: func(r *http.Request) bool { return checkOrigin(r, originPolicy{}) },
		},
		clients:    make(map[*Client]bool),
		register:   make(chan *Client),
		unregister: make(chan *Client),
		quit:       make(chan struct{}),

		registerTimeout: defaultRegisterTimeout,
	}
}

// SetPool sets the Docker client pool for multi-node support.
func (h *Hub) SetPool(pool *docker.ClientPool) {
	h.poolMu.Lock()
	defer h.poolMu.Unlock()
	h.pool = pool
}

// dockerFor returns the Docker client responsible for the given nodeID.
// Explicit node IDs must resolve through the pool; using the local daemon as a
// fallback could inspect or command a different server with the same container ID.
func (h *Hub) dockerFor(nodeID string) (*docker.Client, error) {
	h.poolMu.RLock()
	pool := h.pool
	h.poolMu.RUnlock()
	return docker.NewLocator(pool, h.docker, h.store).For(context.Background(), nodeID)
}

// SetCheckOrigin overrides the WebSocket upgrader origin validation function.
func (h *Hub) SetCheckOrigin(check func(r *http.Request) bool) {
	h.upgrader.CheckOrigin = check
}

// SetOriginPolicy sets the browser origins that may open a console socket.
// An empty allowlist keeps same-host checks. X-Forwarded-Host is ignored
// unless trustProxy is set. A missing Origin header stays allowed for CLI clients.
func (h *Hub) SetOriginPolicy(allow []string, trustProxy, requireOrigin bool) {
	policy := originPolicy{
		allow:         append([]string(nil), allow...),
		trustProxy:    trustProxy,
		requireOrigin: requireOrigin,
	}
	h.upgrader.CheckOrigin = func(r *http.Request) bool {
		return checkOrigin(r, policy)
	}
}

// sendRegister hands a client to the Run loop, reporting false rather than
// blocking indefinitely when the loop is not running, has stopped, or the
// request context is already cancelled.
func (h *Hub) sendRegister(ctx context.Context, client *Client) bool {
	timeout := h.registerTimeout
	if timeout <= 0 {
		timeout = defaultRegisterTimeout
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()

	select {
	case h.register <- client:
		return true
	case <-h.quit:
		h.log.Debug("WebSocket register rejected: hub stopped")
		return false
	case <-ctx.Done():
		return false
	case <-timer.C:
		h.log.Error("WebSocket register rejected: hub did not accept the client within %v", timeout)
		return false
	}
}

// sendUnregister releases a client from the Run loop without ever blocking the
// caller: a pump tearing down after the hub stopped must not hang.
func (h *Hub) sendUnregister(client *Client) {
	select {
	case h.unregister <- client:
	case <-h.quit:
		h.log.Debug("WebSocket unregister skipped: hub stopped")
	}
}

// Stop terminates the Run loop, closes every connected client's done channel so
// their pumps exit, and releases anything blocked on register/unregister.
// Safe to call more than once and safe to call without Run having started.
func (h *Hub) Stop() {
	h.quitOnce.Do(func() {
		close(h.quit)

		h.clientsMu.RLock()
		clients := make([]*Client, 0, len(h.clients))
		for c := range h.clients {
			clients = append(clients, c)
		}
		h.clientsMu.RUnlock()

		for _, c := range clients {
			if c == nil {
				continue
			}
			c.closeOnce.Do(func() { close(c.done) })
			// A client can be tracked before its pump has a live connection
			// (and tests construct clients without one), so nil is expected.
			if c.conn != nil {
				_ = c.conn.Close()
			}
		}
	})
}

// Run starts the hub's main loop
func (h *Hub) Run() {
	for {
		select {
		case <-h.quit:
			h.log.Debug("WebSocket hub stopped")
			return

		case client := <-h.register:
			h.clientsMu.Lock()
			h.clients[client] = true
			h.clientsMu.Unlock()
			h.log.Debug("WebSocket client connected")

		case client := <-h.unregister:
			h.clientsMu.Lock()
			if _, ok := h.clients[client]; ok {
				delete(h.clients, client)
				// Never close(client.send): forwardLogs may still send on
				// it. Signal done instead; writePump exits and the channel
				// is garbage-collected once all senders stop.
				client.closeOnce.Do(func() { close(client.done) })
			}
			h.clientsMu.Unlock()
			h.log.Debug("WebSocket client disconnected")
		}
	}
}

// MigrateServerContainer re-points every live subscription for serverID at the
// container's new ID (MINE-108). Without this, a client that subscribed before
// a container recreation keeps the old containerID, so a later unsubscribe or
// disconnect cleanup asks the LogStreamer to close a channel under a key it no
// longer knows about — leaking the channel and its forwarder goroutine.
//
// It is called by the reconciler once it has observed (or performed) a
// recreation, and is a no-op for clients with no subscription for serverID.
func (h *Hub) MigrateServerContainer(serverID, newContainerID string) {
	if serverID == "" || newContainerID == "" {
		return
	}

	h.clientsMu.RLock()
	clients := make([]*Client, 0, len(h.clients))
	for c := range h.clients {
		clients = append(clients, c)
	}
	h.clientsMu.RUnlock()

	for _, c := range clients {
		c.migrateSubscription(serverID, newContainerID)
	}
}

// migrateSubscription updates the container key recorded for serverID's
// subscription. The LogStreamer has already moved the channel itself (or will
// via its own alias), so only the bookkeeping used on unsubscribe/cleanup needs
// to change.
func (c *Client) migrateSubscription(serverID, newContainerID string) {
	c.subscriptionsMu.Lock()
	defer c.subscriptionsMu.Unlock()

	if sub, ok := c.subscriptions[serverID]; ok && sub.containerID != newContainerID {
		sub.containerID = newContainerID
		if sub.overflow != nil {
			// The logger moves the same channel. Replace any old buffered
			// deltas with a snapshot of the new owner's retained history.
			sub.needsSnapshot = true
		}
		if sub.containerChanged != nil {
			close(sub.containerChanged)
			sub.containerChanged = make(chan struct{})
		}
	}
}

// Pre-upgrade credential failures (MINE-164). The handshake is rejected
// with 401 before a socket exists; the AUTH message path reports the same
// failures over the socket it already holds.
var (
	errWSNoAuthProvider = errors.New("no authentication provider is enabled")
	errWSInvalidToken   = errors.New("invalid token")
	errWSAuthRequired   = errors.New("authentication required")
)

// authenticateToken applies the WS credential policy shared by the
// pre-upgrade handshake check and the AUTH message path: explicit no-auth
// mode, session/API tokens, then the anonymous fallback.
func (h *Hub) authenticateToken(ctx context.Context, token string) (*auth.AuthenticatedUser, error) {
	// If no auth providers are enabled the panel is running without
	// authentication. That is only permitted when the operator explicitly
	// opted in (auth.allow_no_auth); otherwise fail closed rather than grant
	// every client admin.
	if !h.authManager.IsAnyAuthEnabled() {
		if !h.authManager.NoAuthAllowed() {
			return nil, errWSNoAuthProvider
		}
		return &auth.AuthenticatedUser{
			ID:       "admin",
			Username: "admin",
			Roles:    []string{"admin"},
			Provider: "none",
		}, nil
	}

	if token != "" {
		var user *auth.AuthenticatedUser
		var err error
		if strings.HasPrefix(token, "dp_") {
			user, err = h.authManager.ValidateAPIToken(ctx, token)
		} else {
			user, err = h.authManager.ValidateSession(ctx, token)
		}
		if err == nil {
			return user, nil
		}
		// Try anonymous access
		if h.authManager.IsAnonymousAccessEnabled() {
			return h.authManager.AnonymousUser(), nil
		}
		return nil, errWSInvalidToken
	}
	if h.authManager.IsAnonymousAccessEnabled() {
		return h.authManager.AnonymousUser(), nil
	}
	return nil, errWSAuthRequired
}

// handshakeToken extracts the pre-upgrade credential from the Authorization
// header or the cp_session cookie. Session JWTs in the query string are
// ignored (MINE-185). The OIDC callback now returns a one-time exchange code
// and hands the session token to the SPA via POST, so no session token appears
// in any URL; query tokens are not accepted here.
func handshakeToken(r *http.Request) string {
	return auth.SessionTokenFromRequest(r)
}

// ServeHTTP handles WebSocket upgrade requests
func (h *Hub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Authenticate before upgrading (MINE-164): unauthenticated callers
	// get 401 and never hold a socket. The credential policy matches the
	// AUTH message path exactly (see authenticateToken).
	user, err := h.authenticateToken(r.Context(), handshakeToken(r))
	if err != nil {
		http.Error(w, "unauthorized: "+err.Error(), http.StatusUnauthorized)
		return
	}

	conn, err := h.upgrader.Upgrade(w, r, nil)
	if err != nil {
		h.log.Error("WebSocket upgrade failed: %v", err)
		return
	}

	client := &Client{
		hub:           h,
		conn:          conn,
		send:          make(chan []byte, 256),
		done:          make(chan struct{}),
		subscriptions: make(map[string]*subscription),
		// Pre-authenticated from the handshake; the client may still send
		// AUTH to refresh its identity.
		user:          user,
		authenticated: true,
	}

	if !h.sendRegister(r.Context(), client) {
		_ = conn.Close()
		return
	}

	// Start read/write pumps
	go client.writePump()
	go client.readPump()
}

// readPump reads messages from the WebSocket connection
func (c *Client) readPump() {
	defer func() {
		c.cleanup()
		c.hub.sendUnregister(c)
		_ = c.conn.Close()
	}()

	c.conn.SetReadLimit(maxMessageSize)
	c.conn.SetReadDeadline(time.Now().Add(pongWait))
	c.conn.SetPongHandler(func(string) error {
		c.conn.SetReadDeadline(time.Now().Add(pongWait))
		return nil
	})

	for {
		_, message, err := c.conn.ReadMessage()
		if err != nil {
			if websocket.IsUnexpectedCloseError(err, websocket.CloseGoingAway, websocket.CloseAbnormalClosure) {
				c.hub.log.Error("WebSocket read error: %v", err)
			}
			break
		}

		c.handleMessage(message)
	}
}

// writePump writes messages to the WebSocket connection
func (c *Client) writePump() {
	ticker := time.NewTicker(pingPeriod)
	defer func() {
		ticker.Stop()
		c.conn.Close()
	}()

	for {
		select {
		case <-c.done:
			return
		case message := <-c.send:
			c.conn.SetWriteDeadline(time.Now().Add(writeWait))
			if err := c.conn.WriteMessage(websocket.BinaryMessage, message); err != nil {
				return
			}

		case <-ticker.C:
			c.conn.SetWriteDeadline(time.Now().Add(writeWait))
			if err := c.conn.WriteMessage(websocket.PingMessage, nil); err != nil {
				return
			}
		}
	}
}

// handleMessage processes incoming WebSocket messages
func (c *Client) handleMessage(data []byte) {
	msg := &v1.WebSocketClientMessage{}
	if err := proto.Unmarshal(data, msg); err != nil {
		c.hub.log.Error("Failed to unmarshal WebSocket message: %v", err)
		c.sendError("invalid message format")
		return
	}

	switch msg.Type {
	case v1.WSMessageType_WS_MESSAGE_TYPE_AUTH:
		c.handleAuth(msg.GetAuth())
	case v1.WSMessageType_WS_MESSAGE_TYPE_SUBSCRIBE:
		c.handleSubscribe(msg.GetSubscribe())
	case v1.WSMessageType_WS_MESSAGE_TYPE_UNSUBSCRIBE:
		c.handleUnsubscribe(msg.GetUnsubscribe())
	case v1.WSMessageType_WS_MESSAGE_TYPE_COMMAND:
		c.handleCommand(msg.GetCommand())
	case v1.WSMessageType_WS_MESSAGE_TYPE_PING:
		c.sendPong()
	default:
		c.sendError("unknown message type")
	}
}

// handleAuth (re-)authenticates the client over an existing socket using
// the same policy as the pre-upgrade handshake check.
func (c *Client) handleAuth(msg *v1.AuthMessage) {
	if msg == nil {
		c.revokeSocketIdentity("missing auth message")
		return
	}

	user, err := c.hub.authenticateToken(context.Background(), msg.Token)
	if err != nil {
		c.revokeSocketIdentity(err.Error())
		return
	}
	c.user = user
	c.authenticated = true
	c.sendAuthOk()
}

// revokeSocketIdentity clears a failed re-authentication. Keeping the previous
// identity would leave a stale privileged socket after a bad AUTH message.
// Existing log subscriptions are torn down as well so they cannot keep
// streaming server data to a socket that is no longer authenticated.
func (c *Client) revokeSocketIdentity(reason string) {
	c.user = nil
	c.authenticated = false
	c.dropAllSubscriptions()
	c.sendAuthFail(reason)
}

func (c *Client) dropAllSubscriptions() {
	if c.hub == nil || c.hub.logStreamer == nil {
		c.subscriptionsMu.Lock()
		c.subscriptions = nil
		c.subscriptionsMu.Unlock()
		return
	}
	c.subscriptionsMu.Lock()
	for serverID, sub := range c.subscriptions {
		c.hub.logStreamer.Unsubscribe(sub.containerID, sub.ch)
		delete(c.subscriptions, serverID)
	}
	c.subscriptionsMu.Unlock()
}

// authorizeServerAction mirrors the Connect interceptor's object-scoped check,
// including the subuser grant fallback. WebSocket actions must not be more
// permissive than the RPC equivalent for the same server.
func (h *Hub) authorizeServerAction(user *auth.AuthenticatedUser, resource, action, serverID string) bool {
	if h.enforcer == nil || user == nil {
		return false
	}
	allowed, err := h.enforcer.Enforce(user.Roles, resource, action, serverID)
	if err == nil && allowed {
		return true
	}
	if h.store == nil || resource == rbac.ResourceSubusers {
		return false
	}
	want := resource + "." + action
	for _, grant := range h.store.SubuserPermissions(context.Background(), serverID, user.ID) {
		if grant == want {
			return true
		}
	}
	return false
}

// handleSubscribe subscribes to server logs
func (c *Client) handleSubscribe(msg *v1.SubscribeMessage) {
	if !c.authenticated {
		c.sendError("not authenticated")
		return
	}

	if msg == nil || msg.ServerId == "" {
		c.sendError("missing server_id")
		return
	}

	// Check permission, including subuser grants, with the same rule the RPC
	// interceptor uses. Fail closed when the enforcer is unavailable.
	if !c.hub.authorizeServerAction(c.user, rbac.ResourceServers, rbac.ActionRead, msg.ServerId) {
		c.sendError("permission denied")
		return
	}

	// Get server to find container ID
	ctx := context.Background()
	server, err := c.hub.store.GetServer(ctx, msg.ServerId)
	if err != nil {
		c.sendError("server not found")
		return
	}

	tail := int(msg.Tail)
	if tail <= 0 {
		tail = 500
	}
	if tail > maxLogTail {
		tail = maxLogTail
	}

	c.subscriptionsMu.Lock()
	// Explicit resubscribe replaces the forwarder before taking its requested
	// snapshot. An earlier forwarder's recovery cannot overtake the new cut.
	if sub := c.subscriptions[msg.ServerId]; sub != nil {
		delete(c.subscriptions, msg.ServerId)
		c.hub.logStreamer.Unsubscribe(sub.containerID, sub.ch)
	}
	// A server without a container can be subscribed again after it starts.
	if server.ContainerID == "" {
		c.subscriptionsMu.Unlock()
		c.sendSubscriptionStart(msg.ServerId, nil)
		return
	}

	forward, overflow, owner := c.hub.logStreamer.SubscribeWithOverflow(server.ContainerID)
	c.subscriptions[msg.ServerId] = &subscription{ch: forward, overflow: overflow, containerID: owner, tail: tail}
	if err := c.hub.logStreamer.StartStreaming(owner); err != nil {
		c.hub.log.Warn("Failed to start log streaming for container %s: %v", owner, err)
	}
	logs, _ := c.hub.logStreamer.ResyncSubscriber(owner, forward, tail)
	c.subscriptionsMu.Unlock()

	// Send any availability state after the snapshot and subscription ack.
	if c.sendSubscriptionStart(msg.ServerId, logs) {
		go c.forwardLogs(msg.ServerId, forward)
	}
}

// forwardLogs forwards log entries from the log streamer to the client.
// It also exits when the client is unregistered so the goroutine cannot
// outlive the client when the streamer channel stays open.
func (c *Client) forwardLogs(serverID string, ch chan *v1.LogEntry) {
	var statusSent, previousUnavailable bool
	var sawOverflow bool
	var pendingLog *v1.LogEntry
	var pendingOwner <-chan struct{}
	var retryDelivery *time.Timer
	defer func() {
		if retryDelivery != nil {
			retryDelivery.Stop()
		}
	}()

	for {
		c.subscriptionsMu.Lock()
		sub := c.subscriptions[serverID]
		if sub == nil || sub.ch != ch {
			c.subscriptionsMu.Unlock()
			return
		}
		if sub.containerChanged == nil {
			sub.containerChanged = make(chan struct{})
		}
		containerChanged := sub.containerChanged
		overflow := sub.overflow
		if sawOverflow {
			sub.needsSnapshot = true
			sawOverflow = false
		}
		// Prioritize a known queue gap over a line already dequeued below.
		select {
		case _, ok := <-overflow:
			if !ok {
				c.subscriptionsMu.Unlock()
				return
			}
			sub.needsSnapshot = true
		default:
		}
		unavailable, availabilityChanged := c.hub.logStreamer.WatchAvailability(sub.containerID)
		if !statusSent || unavailable != previousUnavailable {
			frame, err := proto.Marshal(&v1.WebSocketServerMessage{
				Type: v1.WSMessageType_WS_MESSAGE_TYPE_LOG,
				Payload: &v1.WebSocketServerMessage_Log{Log: &v1.LogMessage{
					ServerId:          serverID,
					StreamUnavailable: proto.Bool(unavailable),
				}},
			})
			if err != nil {
				c.subscriptionsMu.Unlock()
				c.hub.log.Error("Failed to marshal console stream status: %v", err)
				return
			}

			// Keep the ownership check and enqueue atomic. A full queue is
			// retried outside the subscription lock against its current owner.
			if c.trySend(frame) {
				statusSent = true
				previousUnavailable = unavailable
			} else if retryDelivery == nil {
				retryDelivery = time.NewTimer(100 * time.Millisecond)
			}
		}
		if sub.needsSnapshot {
			pendingLog = nil
			// A slot opening in a slow writer's backlog must not queue another
			// overlapping snapshot. Only take a new cut after the queue drains.
			if len(c.send) == 0 {
				if logs, ok := c.hub.logStreamer.ResyncSubscriber(sub.containerID, ch, sub.tail); ok {
					frame, err := proto.Marshal(logsMessage(serverID, logs))
					if err != nil {
						c.subscriptionsMu.Unlock()
						c.hub.log.Error("Failed to marshal recovered console snapshot: %v", err)
						return
					}
					sub.needsSnapshot = !c.trySend(frame)
				}
			}
		}
		if pendingLog != nil {
			if pendingOwner == containerChanged {
				if overflow == nil {
					c.sendLog(serverID, pendingLog)
				} else {
					sub.needsSnapshot = c.enqueueLog(serverID, pendingLog)
				}
			}
			pendingLog = nil
		}
		logEntries := ch
		if sub.needsSnapshot {
			logEntries = nil
			if retryDelivery == nil {
				retryDelivery = time.NewTimer(100 * time.Millisecond)
			}
		}
		c.subscriptionsMu.Unlock()

		var retry <-chan time.Time
		if retryDelivery != nil {
			retry = retryDelivery.C
		}
		select {
		case <-containerChanged:
		case <-availabilityChanged:
		case <-retry:
			retryDelivery = nil
		case <-c.done:
			return
		case _, ok := <-overflow:
			if !ok {
				return
			}
			sawOverflow = true
		case entry, ok := <-logEntries:
			if !ok {
				return
			}
			pendingLog, pendingOwner = entry, containerChanged
		}
	}
}

// handleUnsubscribe unsubscribes from server logs
func (c *Client) handleUnsubscribe(msg *v1.UnsubscribeMessage) {
	if msg == nil || msg.ServerId == "" {
		c.sendError("missing server_id")
		return
	}

	// Always clean up the subscription. Route through the LogStreamer using
	// the containerID captured at subscribe time rather than re-resolving it
	// via the DB: if the server has since been deleted, the LogStreamer has
	// already closed this channel (via RemoveContainer), so closing it again
	// here directly would panic. LogStreamer.Unsubscribe is a safe no-op in
	// that case.
	c.subscriptionsMu.Lock()
	if sub, exists := c.subscriptions[msg.ServerId]; exists {
		delete(c.subscriptions, msg.ServerId)
		c.hub.logStreamer.Unsubscribe(sub.containerID, sub.ch)
	}
	c.subscriptionsMu.Unlock()

	c.sendUnsubscribed(msg.ServerId)
}

// handleCommand executes a command on the server
func (c *Client) handleCommand(msg *v1.CommandMessage) {
	if !c.authenticated {
		c.sendError("not authenticated")
		return
	}

	if msg == nil || msg.ServerId == "" || msg.Command == "" {
		c.sendError("missing server_id or command")
		return
	}

	silent := false
	if msg.Silent != nil {
		silent = *msg.Silent
	}

	// Check command permission with RPC parity, including subuser grants.
	if !c.hub.authorizeServerAction(c.user, rbac.ResourceServers, rbac.ActionCommand, msg.ServerId) {
		c.sendCommandResult(msg.ServerId, false, "", "permission denied")
		return
	}
	if len(msg.Command) > maxConsoleCommandBytes {
		c.sendCommandResult(msg.ServerId, false, "", "command too long")
		return
	}

	ctx := context.Background()
	server, err := c.hub.store.GetServer(ctx, msg.ServerId)
	if err != nil {
		c.sendCommandResult(msg.ServerId, false, "", "server not found")
		return
	}

	if server.ContainerID == "" {
		c.sendCommandResult(msg.ServerId, false, "", "server has no container")
		return
	}

	// Status-aware rejections for the panel's own frozen and deep-sleep
	// states, with the same messages the command sender returns so every
	// console path reads alike.
	switch server.Status {
	case storage.StatusPaused:
		c.sendCommandResult(msg.ServerId, false, "", command.ErrServerPaused.Error())
		return
	case storage.StatusDeepSleep:
		c.sendCommandResult(msg.ServerId, false, "", "server is in deep sleep; it wakes when a player connects - wake it first to run commands")
		return
	}

	// Check server status
	dockerCli, err := c.hub.dockerFor(server.NodeID)
	if err != nil || dockerCli == nil {
		c.sendCommandResult(msg.ServerId, false, "", "node unavailable")
		return
	}
	status, err := dockerCli.GetContainerStatus(ctx, server.ContainerID)
	if err != nil || status != storage.StatusRunning {
		if status == storage.StatusPaused {
			// A container paused outside the panel is frozen the same way.
			c.sendCommandResult(msg.ServerId, false, "", command.ErrServerPaused.Error())
			return
		}
		c.sendCommandResult(msg.ServerId, false, "", "server is not running")
		return
	}

	// A backup owns the server and keeps world saves off until it archives.
	// Use the same guard as the gRPC handler so the web console cannot turn
	// saves back on mid-backup and race the archive.
	guard, guardErr := command.HoldSaveCommandGuard(ctx, c.hub.store, server, msg.Command)
	if guardErr != nil {
		c.sendCommandResult(msg.ServerId, false, "", guardErr.Error())
		return
	}
	defer guard.Release()

	// Add command to log stream if not silent
	commandTime := time.Now()
	if !silent {
		c.hub.logStreamer.AddCommandEntry(server.ContainerID, msg.Command, commandTime)
	}

	output, err := c.hub.sender.SendCommand(ctx, server.ID, msg.Command)
	success := err == nil

	// Add output to log stream if not silent
	if !silent && (output != "" || !success) {
		c.hub.logStreamer.AddCommandOutput(server.ContainerID, output, success, commandTime)
	}

	if err != nil {
		c.sendCommandResult(msg.ServerId, false, "", err.Error())
		return
	}

	c.sendCommandResult(msg.ServerId, true, output, "")
}

// cleanup removes all subscriptions when client disconnects
func (c *Client) cleanup() {
	c.subscriptionsMu.Lock()
	defer c.subscriptionsMu.Unlock()

	for _, sub := range c.subscriptions {
		c.hub.logStreamer.Unsubscribe(sub.containerID, sub.ch)
	}
	c.subscriptions = make(map[string]*subscription)
}

// sendMessage marshals and best-effort enqueues a server message,
// dropping it if the client's send buffer is full. Log lines use this
// (see sendLog); control messages must use sendControl instead.
func (c *Client) sendMessage(msg *v1.WebSocketServerMessage) {
	data, err := proto.Marshal(msg)
	if err != nil {
		c.hub.log.Error("Failed to marshal WebSocket message: %v", err)
		return
	}
	c.trySend(data)
}

// trySend enqueues one marshalled message, reporting whether buffer space
// was available. Single non-blocking select shared by the log path so drop
// accounting stays exact under concurrent forwardLogs goroutines.
func (c *Client) trySend(data []byte) bool {
	select {
	case c.send <- data:
		return true
	default:
		return false
	}
}

// sendControl marshals and delivers a control message (auth, acks, errors,
// command results, history batches), waiting up to controlSendTimeout for
// buffer space instead of dropping it like log lines. A stuck socket can
// delay the caller briefly but control traffic is tiny and rare, while a
// dropped AUTH_OK or error would leave the console in a wrong state. The
// return value reports whether the frame was enqueued.
func (c *Client) sendControl(msg *v1.WebSocketServerMessage) bool {
	data, err := proto.Marshal(msg)
	if err != nil {
		c.hub.log.Error("Failed to marshal WebSocket message: %v", err)
		return false
	}

	select {
	case c.send <- data:
		return true
	case <-time.After(controlSendTimeout):
		c.hub.log.Warn("Dropped control message to slow WebSocket client (buffer full for %v)", controlSendTimeout)
		return false
	}
}

func (c *Client) sendAuthOk() {
	userId := ""
	username := ""
	if c.user != nil {
		userId = c.user.ID
		username = c.user.Username
	}
	c.sendControl(&v1.WebSocketServerMessage{
		Type: v1.WSMessageType_WS_MESSAGE_TYPE_AUTH_OK,
		Payload: &v1.WebSocketServerMessage_AuthOk{
			AuthOk: &v1.AuthOkMessage{
				UserId:   userId,
				Username: username,
			},
		},
	})
}

func (c *Client) sendAuthFail(errMsg string) {
	c.sendControl(&v1.WebSocketServerMessage{
		Type: v1.WSMessageType_WS_MESSAGE_TYPE_AUTH_FAIL,
		Payload: &v1.WebSocketServerMessage_AuthFail{
			AuthFail: &v1.AuthFailMessage{
				Error: errMsg,
			},
		},
	})
}

func (c *Client) sendSubscribed(serverId string) bool {
	return c.sendControl(&v1.WebSocketServerMessage{
		Type: v1.WSMessageType_WS_MESSAGE_TYPE_SUBSCRIBED,
		Payload: &v1.WebSocketServerMessage_Subscribed{
			Subscribed: &v1.SubscribedMessage{
				ServerId: serverId,
			},
		},
	})
}

func (c *Client) sendUnsubscribed(serverId string) {
	c.sendControl(&v1.WebSocketServerMessage{
		Type: v1.WSMessageType_WS_MESSAGE_TYPE_UNSUBSCRIBED,
		Payload: &v1.WebSocketServerMessage_Unsubscribed{
			Unsubscribed: &v1.UnsubscribedMessage{
				ServerId: serverId,
			},
		},
	})
}

func (c *Client) sendLogs(serverId string, logs []*v1.LogEntry) bool {
	return c.sendControl(logsMessage(serverId, logs))
}

func (c *Client) sendSubscriptionStart(serverID string, logs []*v1.LogEntry) bool {
	if c.sendLogs(serverID, logs) && c.sendSubscribed(serverID) {
		return true
	}
	// The read pump cleans up the interrupted subscription. Reconnect starts
	// a fresh snapshot and acknowledgement before forwarding any live entries.
	_ = c.conn.Close()
	return false
}

func logsMessage(serverId string, logs []*v1.LogEntry) *v1.WebSocketServerMessage {
	return &v1.WebSocketServerMessage{
		Type: v1.WSMessageType_WS_MESSAGE_TYPE_LOGS,
		Payload: &v1.WebSocketServerMessage_Logs{
			Logs: &v1.LogsMessage{
				ServerId: serverId,
				Logs:     logs,
			},
		},
	}
}

func (c *Client) sendLog(serverId string, log *v1.LogEntry) {
	// Flush a pending skip notice first so the gap is visible in the
	// console instead of vanishing silently (MINE-165). If the notice
	// itself drops, the count is re-armed and reported with the next
	// delivered line.
	if skipped := c.droppedLogs.Swap(0); skipped > 0 {
		if notice, err := proto.Marshal(&v1.WebSocketServerMessage{
			Type: v1.WSMessageType_WS_MESSAGE_TYPE_LOG,
			Payload: &v1.WebSocketServerMessage_Log{
				Log: &v1.LogMessage{
					ServerId: serverId,
					Log: &v1.LogEntry{
						Timestamp: timestamppb.New(time.Now()),
						Message:   fmt.Sprintf("… %d log lines skipped (client slow, buffer full) …", skipped),
						Level:     "warn",
						Source:    "panel",
					},
				},
			},
		}); err != nil {
			c.hub.log.Error("Failed to marshal WebSocket message: %v", err)
		} else if !c.trySend(notice) {
			c.droppedLogs.Add(skipped)
		}
	}

	if c.enqueueLog(serverId, log) {
		c.droppedLogs.Add(1)
	}
}

// enqueueLog reports whether an ordinary log hit a full outgoing queue.
func (c *Client) enqueueLog(serverId string, log *v1.LogEntry) (queueFull bool) {
	data, err := proto.Marshal(&v1.WebSocketServerMessage{
		Type: v1.WSMessageType_WS_MESSAGE_TYPE_LOG,
		Payload: &v1.WebSocketServerMessage_Log{
			Log: &v1.LogMessage{
				ServerId: serverId,
				Log:      log,
			},
		},
	})
	if err != nil {
		c.hub.log.Error("Failed to marshal WebSocket message: %v", err)
		return false
	}
	return !c.trySend(data)
}

func (c *Client) sendCommandResult(serverId string, success bool, output, errMsg string) {
	c.sendControl(&v1.WebSocketServerMessage{
		Type: v1.WSMessageType_WS_MESSAGE_TYPE_COMMAND_RESULT,
		Payload: &v1.WebSocketServerMessage_CommandResult{
			CommandResult: &v1.CommandResultMessage{
				ServerId: serverId,
				Success:  success,
				Output:   output,
				Error:    errMsg,
			},
		},
	})
}

func (c *Client) sendError(errMsg string) {
	c.sendControl(&v1.WebSocketServerMessage{
		Type: v1.WSMessageType_WS_MESSAGE_TYPE_ERROR,
		Payload: &v1.WebSocketServerMessage_Error{
			Error: &v1.ErrorMessage{
				Error: errMsg,
			},
		},
	})
}

func (c *Client) sendPong() {
	c.sendControl(&v1.WebSocketServerMessage{
		Type: v1.WSMessageType_WS_MESSAGE_TYPE_PONG,
	})
}

// originPolicy is the WebSocket browser-origin rule (MINE-208).
type originPolicy struct {
	allow         []string
	trustProxy    bool
	requireOrigin bool
}

// checkOrigin verifies that the request Origin matches the request Host,
// a trusted forwarded host, or an explicit allowlist entry.
// Non-browser clients omitting the Origin header are permitted.
func checkOrigin(r *http.Request, policy originPolicy) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		// Non-browser clients (CLI, curl, native tests) omit Origin. Operators
		// serving only browsers can require it via server.require_ws_origin.
		return !policy.requireOrigin
	}

	u, err := url.Parse(origin)
	if err != nil {
		return false
	}

	// Must be an http or https scheme
	if u.Scheme != "http" && u.Scheme != "https" {
		return false
	}

	if originListed(origin, u, policy.allow) {
		return true
	}

	// Exact host:port match with request Host
	if strings.EqualFold(u.Host, r.Host) {
		return true
	}

	// X-Forwarded-Host is attacker-controlled unless the operator trusts the proxy.
	if policy.trustProxy {
		if xfh := r.Header.Get("X-Forwarded-Host"); xfh != "" {
			hosts := strings.Split(xfh, ",")
			firstHost := strings.TrimSpace(hosts[0])
			if strings.EqualFold(u.Host, firstHost) {
				return true
			}
			originHost := u.Hostname()
			if fHost, _, err := net.SplitHostPort(firstHost); err == nil {
				if strings.EqualFold(originHost, fHost) {
					return true
				}
			} else if strings.EqualFold(originHost, firstHost) {
				return true
			}
		}
	}

	// Normalize host and port for default HTTP(S) ports
	originHost := u.Hostname()
	originPort := u.Port()
	if originPort == "" {
		if u.Scheme == "https" {
			originPort = "443"
		} else {
			originPort = "80"
		}
	}

	reqHost, reqPort, err := net.SplitHostPort(r.Host)
	if err != nil {
		reqHost = r.Host
		if r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
			reqPort = "443"
		} else {
			reqPort = "80"
		}
	}

	if strings.EqualFold(originHost, reqHost) && originPort == reqPort {
		return true
	}

	// Allow loopback-to-loopback connections for local development
	if isLoopbackHost(originHost) && isLoopbackHost(reqHost) {
		return true
	}

	return false
}

func originListed(origin string, u *url.URL, allow []string) bool {
	for _, entry := range allow {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		if strings.EqualFold(entry, origin) || strings.EqualFold(entry, u.Host) || strings.EqualFold(entry, u.Hostname()) {
			return true
		}
	}
	return false
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
