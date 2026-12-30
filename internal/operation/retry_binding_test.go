// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package operation

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/docker"
	"github.com/athNdev/carbon-panel/pkg/logger"
)

// fakeDaemon is a Docker daemon with an ID that lists one container, or none
// when container is empty. onPing and onList, when set, run once, before the
// first such request is answered. While infoFails is set it does not give its
// ID. While listFails is set it cannot list containers.
type fakeDaemon struct {
	host           string
	state          string // of the container
	lists, infos   atomic.Int32
	infoFails      atomic.Bool
	listFails      atomic.Bool
	onPing, onList func()
}

func newFakeDaemon(t *testing.T, id, container string) *fakeDaemon {
	t.Helper()
	d := &fakeDaemon{state: "running"}
	var ping, list sync.Once
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Api-Version", "1.45")
		w.Header().Set("Ostype", "linux")
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/_ping"):
			if d.onPing != nil {
				ping.Do(d.onPing)
			}
			_, _ = w.Write([]byte("OK"))
		case strings.HasSuffix(r.URL.Path, "/info"):
			d.infos.Add(1)
			if d.infoFails.Load() {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"message":"not ready"}`))
				return
			}
			_, _ = w.Write([]byte(`{"ID":"` + id + `"}`))
		case strings.HasSuffix(r.URL.Path, "/containers/json"):
			if d.onList != nil {
				list.Do(d.onList)
			}
			d.lists.Add(1)
			if d.listFails.Load() {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"message":"not ready"}`))
				return
			}
			if container == "" {
				_, _ = w.Write([]byte(`[]`))
				return
			}
			_, _ = w.Write([]byte(`[{"Id":"` + container + `","Names":["/` + container + `"],"State":"` + d.state + `"}]`))
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"not found"}`))
		}
	}))
	t.Cleanup(api.Close)
	d.host = "tcp://" + strings.TrimPrefix(api.URL, "http://")
	return d
}

// retryStore runs beforeRelease once, just before the first release is written.
type retryStore struct {
	*db.Store
	once          sync.Once
	beforeRelease func()
	refused       int // releases the store did not write
}

func (s *retryStore) RecoverServerOperation(ctx context.Context, id, from, detail string, binding db.ServerBinding) error {
	if s.beforeRelease != nil {
		s.once.Do(s.beforeRelease)
	}
	err := s.Store.RecoverServerOperation(ctx, id, from, detail, binding)
	if err != nil {
		s.refused++
	}
	return err
}

// retryFixture is an interrupted operation on node-1 with a real store, client
// pool and locator. recorded is the daemon the operation was recorded against,
// moved is that same daemon at another address, and other is a second daemon.
type retryFixture struct {
	t                      *testing.T
	store                  *retryStore
	pool                   *docker.ClientPool
	recorded, moved, other *fakeDaemon
	observer               Observer
	op                     db.ServerOperation
	ids                    []string
	beforeChoice           func() // runs once, after the binding check
}

// newRetryFixture records daemonID on the node, so also on the operation.
func newRetryFixture(t *testing.T, daemonID, otherContainer string) *retryFixture {
	t.Helper()
	ctx := context.Background()
	f := &retryFixture{
		t: t, store: &retryStore{Store: newRealOperationStore(t)},
		recorded: newFakeDaemon(t, "daemon-1", "container-1"),
		moved:    newFakeDaemon(t, "daemon-1", "container-1"),
		other:    newFakeDaemon(t, "daemon-2", otherContainer),
	}
	for _, node := range []*db.Node{
		{ID: "node-1", Name: "node-1", Host: f.recorded.host, Enabled: true, DaemonID: daemonID},
		{ID: "node-2", Name: "node-2", Host: f.other.host, Enabled: true, DaemonID: "daemon-2"},
	} {
		if err := f.store.CreateNode(ctx, node); err != nil {
			t.Fatalf("CreateNode: %v", err)
		}
	}
	if err := f.store.CreateServer(ctx, &db.Server{ID: "server-1", Name: "server-1", NodeID: "node-1"}); err != nil {
		t.Fatalf("CreateServer: %v", err)
	}
	f.op = beginInterruptedOperation(t, f.store.Store, "server-1", "node-1")
	if f.op.EndpointGeneration != 1 || f.op.DaemonID != daemonID {
		t.Fatalf("operation recorded generation %d and daemon %q", f.op.EndpointGeneration, f.op.DaemonID)
	}
	f.ids = []string{f.op.ID}

	f.pool = docker.NewClientPool(f.store, nil, logger.New())
	locator := docker.NewLocator(f.pool, nil, f.store)
	var once sync.Once
	f.observer = NewNodeDockerObserver(func(ctx context.Context, serverID string) (*docker.Client, error) {
		if f.beforeChoice != nil {
			once.Do(f.beforeChoice)
		}
		server, err := f.store.GetServer(ctx, serverID)
		if err != nil {
			return nil, err
		}
		return locator.For(ctx, server.NodeID)
	})
	return f
}

func (f *retryFixture) editHost(host string) {
	f.editNode(func(node *db.Node) { node.Host = host })
}

func (f *retryFixture) editNode(edit func(*db.Node)) {
	ctx := context.Background()
	node, err := f.store.GetNode(ctx, "node-1")
	if err != nil {
		f.t.Errorf("GetNode: %v", err)
		return
	}
	edit(node)
	if err := f.store.UpdateNode(ctx, node); err != nil {
		f.t.Errorf("UpdateNode: %v", err)
	}
}

func (f *retryFixture) moveServer(nodeID string) {
	if err := f.store.UpdateServerFields(context.Background(), "server-1", map[string]interface{}{"node_id": nodeID}); err != nil {
		f.t.Errorf("UpdateServerFields: %v", err)
	}
}

// pass runs one retry pass and returns the operation as it left it.
func (f *retryFixture) pass() db.ServerOperation {
	f.t.Helper()
	f.ids = retryOnce(context.Background(), f.store, f.observer, logger.New(), f.ids)
	op, err := f.store.GetServerOperation(context.Background(), f.op.ID)
	if err != nil {
		f.t.Fatalf("GetServerOperation: %v", err)
	}
	return *op
}

func (f *retryFixture) wantReleased(op db.ServerOperation, detail string) {
	f.t.Helper()
	if op.ActiveServer != nil || len(f.ids) != 0 || !strings.Contains(op.LastError, detail) {
		f.t.Fatalf("lock held = %v, retry = %v, detail = %q, want a release on %q", op.ActiveServer != nil, f.ids, op.LastError, detail)
	}
}

func (f *retryFixture) wantRetried(op db.ServerOperation) {
	f.t.Helper()
	if op.ActiveServer == nil || len(f.ids) != 1 {
		f.t.Fatalf("lock held = %v, retry = %v, detail = %q, want the lock kept for the next pass", op.ActiveServer != nil, f.ids, op.LastError)
	}
}

func (f *retryFixture) wantHeldForReview(op db.ServerOperation) {
	f.t.Helper()
	const reason = "Operation no longer matches the server's node binding"
	if op.ActiveServer == nil || len(f.ids) != 0 || !strings.Contains(op.LastError, reason) {
		f.t.Fatalf("lock held = %v, retry = %v, detail = %q, want the lock held for review", op.ActiveServer != nil, f.ids, op.LastError)
	}
}

const recordedAnswer = "container running (container-1)"

func TestRetryOnceReleasesOnTheRecordedDaemon(t *testing.T) {
	cases := []struct {
		name  string
		setup func(f *retryFixture)
		infos int32 // how often a daemon is asked for its ID
	}{
		{"nothing changes", func(*retryFixture) {}, 0},
		{"same daemon at a new address", func(f *retryFixture) {
			f.beforeChoice = func() { f.editHost(f.moved.host) }
		}, 1},
		{"node edited and changed back", func(f *retryFixture) {
			f.beforeChoice = func() { f.editHost(f.other.host); f.editHost(f.recorded.host) }
		}, 1},
		{"node renamed before the release is written", func(f *retryFixture) {
			f.store.beforeRelease = func() { f.editNode(func(node *db.Node) { node.Name = "renamed" }) }
		}, 0},
		{"server moved to another node row for the same daemon", func(f *retryFixture) {
			f.beforeChoice = func() {
				node := &db.Node{ID: "node-3", Name: "node-3", Host: f.moved.host, Enabled: true}
				if err := f.store.CreateNode(context.Background(), node); err != nil {
					f.t.Errorf("CreateNode: %v", err)
				}
				f.moveServer("node-3")
			}
		}, 1},
		{"another caller caches the same daemon's new client first", func(f *retryFixture) {
			f.recorded.onPing = func() { f.editHost(f.moved.host); f.cacheClient() }
		}, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newRetryFixture(t, "daemon-1", "")
			tc.setup(f)
			f.wantReleased(f.pass(), recordedAnswer)
			if n := f.recorded.infos.Load() + f.moved.infos.Load(); n != tc.infos {
				t.Errorf("daemon asked for its ID %d times, want %d", n, tc.infos)
			}
		})
	}
}

// cacheClient is another caller using node-1 while the retry connects to it.
func (f *retryFixture) cacheClient() {
	if _, err := f.pool.GetClient("node-1"); err != nil {
		f.t.Errorf("GetClient: %v", err)
	}
}

func TestRetryOnceKeepsTheLockWhenAnotherDaemonAnswers(t *testing.T) {
	cases := []struct {
		name           string
		otherContainer string
		setup          func(f *retryFixture)
	}{
		{"node edited", "", func(f *retryFixture) {
			f.beforeChoice = func() { f.editHost(f.other.host) }
		}},
		{"node edited to a daemon with its own container", "container-2", func(f *retryFixture) {
			f.beforeChoice = func() { f.editHost(f.other.host) }
		}},
		{"server on another node", "", func(f *retryFixture) {
			f.beforeChoice = func() { f.moveServer("node-2") }
		}},
		{"another caller caches the new daemon's client first", "", func(f *retryFixture) {
			f.recorded.onPing = func() { f.editHost(f.other.host); f.cacheClient() }
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newRetryFixture(t, "daemon-1", tc.otherContainer)
			tc.setup(f)
			f.wantRetried(f.pass())
			if f.other.lists.Load() == 0 {
				t.Fatal("the other daemon was not asked, so this case does not reach the comparison")
			}
			// The next pass reads the changed binding and holds for review.
			f.wantHeldForReview(f.pass())
		})
	}
}

// The recorded daemon answered, but the server's node changed before the release
// was written.
func TestRetryOnceKeepsTheLockWhenTheBindingChangesAfterTheAnswer(t *testing.T) {
	cases := []struct {
		name  string
		setup func(f *retryFixture)
	}{
		{"node edited while the daemon connects", func(f *retryFixture) {
			f.recorded.onPing = func() { f.editHost(f.other.host) }
		}},
		{"node edited while the daemon answers", func(f *retryFixture) {
			f.recorded.onList = func() { f.editHost(f.other.host) }
		}},
		{"node edited before the release is written", func(f *retryFixture) {
			f.store.beforeRelease = func() { f.editHost(f.other.host) }
		}},
		{"node edited again after the daemon gave its ID", func(f *retryFixture) {
			f.beforeChoice = func() { f.editHost(f.moved.host) }
			f.store.beforeRelease = func() { f.editHost(f.other.host) }
		}},
		{"server moved before the release is written", func(f *retryFixture) {
			f.store.beforeRelease = func() { f.moveServer("node-2") }
		}},
		{"node edited after an answer that names no node", func(f *retryFixture) {
			f.observer = &oss545Observer{}
			f.store.beforeRelease = func() { f.editHost(f.other.host) }
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newRetryFixture(t, "daemon-1", "")
			tc.setup(f)
			f.wantRetried(f.pass())
			if f.store.refused != 1 || f.other.lists.Load() != 0 {
				t.Fatalf("%d releases refused, other daemon asked %d times; want the release refused after the recorded daemon answered", f.store.refused, f.other.lists.Load())
			}
			f.wantHeldForReview(f.pass())
		})
	}
}

// With no node edit, nothing that the binding check accepts is refused when the
// release is written.
func TestRetryOnceReleasesAnUnchangedBinding(t *testing.T) {
	cases := []struct {
		name       string
		opNode     string
		serverNode any
		node       string // the ID of the node row, if there is one
		answer     Observed
	}{
		{"remote node", "node-1", "node-1", "node-1", Observed{NodeID: "node-1", EndpointGeneration: 1}},
		{"remote node, answer without a node", "node-1", "node-1", "node-1", Observed{}},
		{"local node", "default", "default", "default", Observed{}},
		{"local node without a row", "default", "default", "", Observed{}},
		{"local alias without a row", "local", "default", "", Observed{}},
		{"operation without a node, local alias", "", "default", "default", Observed{}},
		{"server without a node", "", "", "", Observed{}},
		{"server without a node, answer from the default node", "", "", "default", Observed{NodeID: "default", EndpointGeneration: 1}},
		{"server with a null node", "", nil, "", Observed{}},
	}
	for _, tc := range cases {
		for _, generation := range []int64{0, 1} {
			ctx := context.Background()
			store := newRealOperationStore(t)
			if tc.node != "" {
				node := &db.Node{ID: tc.node, Name: tc.node, Host: "tcp://127.0.0.1:1", Enabled: true, IsLocal: tc.node == "default"}
				if err := store.CreateNode(ctx, node); err != nil {
					t.Fatalf("CreateNode: %v", err)
				}
			}
			if err := store.CreateServer(ctx, &db.Server{ID: "server-1", Name: "server-1"}); err != nil {
				t.Fatalf("CreateServer: %v", err)
			}
			op := beginInterruptedOperation(t, store, "server-1", tc.opNode)
			for _, update := range []error{
				store.DB().Model(&db.Server{}).Where("id = ?", "server-1").Update("node_id", tc.serverNode).Error,
				store.DB().Model(&db.ServerOperation{}).Where("id = ?", op.ID).Update("endpoint_generation", generation).Error,
			} {
				if update != nil {
					t.Fatal(update)
				}
			}
			if still := retryOnce(ctx, store, &flakyObserver{observed: tc.answer}, logger.New(), []string{op.ID}); len(still) != 0 {
				t.Errorf("%s, generation %d: retry = %v, want a release", tc.name, generation, still)
			}
			if got, err := store.GetServerOperation(ctx, op.ID); err != nil || got.ActiveServer != nil || got.Phase != db.ServerOperationRecovered {
				t.Errorf("%s, generation %d: operation = %+v, err = %v, want it recovered", tc.name, generation, got, err)
			}
		}
	}
}

// An operation without a generation cannot be compared with the edited node, so
// it is not held: the next pass asks the node as it is then.
func TestRetryOnceAsksAgainWithoutARecordedGeneration(t *testing.T) {
	f := newRetryFixture(t, "daemon-1", "")
	if err := f.store.DB().Model(&db.ServerOperation{}).Where("id = ?", f.op.ID).Update("endpoint_generation", 0).Error; err != nil {
		t.Fatal(err)
	}
	f.store.beforeRelease = func() { f.editHost(f.moved.host) }
	f.wantRetried(f.pass())
	f.wantReleased(f.pass(), recordedAnswer)
}

// A daemon that does not give its ID proves nothing, even if it is the recorded
// one. The next pass then finds the binding changed.
func TestRetryOnceKeepsTheLockWhenTheDaemonGivesNoID(t *testing.T) {
	f := newRetryFixture(t, "daemon-1", "")
	f.beforeChoice = func() { f.editHost(f.moved.host) }
	f.moved.infoFails.Store(true)
	f.wantRetried(f.pass())
	f.wantHeldForReview(f.pass())
}

func TestRetryOnceKeepsTheLockWhenTheListFails(t *testing.T) {
	f := newRetryFixture(t, "daemon-1", "")
	f.recorded.listFails.Store(true)
	f.wantRetried(f.pass())
	f.recorded.listFails.Store(false)
	f.wantReleased(f.pass(), recordedAnswer)
}

// An operation begun before its node was first reached has no daemon ID. The
// node row can have one by the time of the retry.
func TestRetryOnceWithoutARecordedDaemon(t *testing.T) {
	learnID := func(f *retryFixture) {
		f.editNode(func(node *db.Node) { node.DaemonID = "daemon-1" })
	}
	t.Run("the node has none either", func(t *testing.T) {
		f := newRetryFixture(t, "", "")
		f.beforeChoice = func() { f.editHost(f.other.host) }
		f.wantReleased(f.pass(), "container absent")
	})
	t.Run("the node's daemon answers", func(t *testing.T) {
		f := newRetryFixture(t, "", "")
		learnID(f)
		f.beforeChoice = func() { f.editHost(f.moved.host) }
		f.wantReleased(f.pass(), recordedAnswer)
	})
	t.Run("another daemon answers", func(t *testing.T) {
		f := newRetryFixture(t, "", "")
		learnID(f)
		f.beforeChoice = func() { f.editHost(f.other.host) }
		f.wantRetried(f.pass())
		f.wantHeldForReview(f.pass())
	})
	t.Run("a generation is missing", func(t *testing.T) {
		f := newRetryFixture(t, "", "")
		learnID(f)
		for _, generations := range [][2]int64{{0, 1}, {1, 0}, {0, 0}} {
			f.op.EndpointGeneration = generations[0]
			store := generationStore{f.store.Store, generations[1]}
			verdict := bindingReview(context.Background(), store, f.op)
			other := Observed{Daemon: namedDaemon("daemon-2")}
			if err := checkDaemon(context.Background(), f.op, verdict.binding, other); verdict.changed || err != nil {
				t.Errorf("generations %v: verdict = %+v, err = %v, want any daemon accepted", generations, verdict, err)
			}
		}
	})
}

type namedDaemon string

func (d namedDaemon) DaemonID(context.Context) (string, error) { return string(d), nil }

// generationStore returns its nodes at a fixed endpoint generation.
type generationStore struct {
	*db.Store
	generation int64
}

func (s generationStore) GetNode(ctx context.Context, id string) (*db.Node, error) {
	node, err := s.Store.GetNode(ctx, id)
	if node != nil {
		node.EndpointGeneration = s.generation
	}
	return node, err
}

func TestCheckDaemonThatCannotBeAsked(t *testing.T) {
	op := db.ServerOperation{DaemonID: "daemon-1"}
	if err := checkDaemon(context.Background(), op, db.ServerBinding{}, Observed{}); err == nil {
		t.Error("an answer that cannot be identified was accepted")
	}
}

func TestAnsweredElsewhere(t *testing.T) {
	cases := []struct {
		name          string
		opNode        string
		opGeneration  int64
		node          string
		generation    int64
		wantElsewhere bool
	}{
		{"same endpoint", "node-1", 2, "node-1", 2, false},
		{"later generation", "node-1", 1, "node-1", 2, true},
		{"another node at the same generation", "node-1", 1, "node-2", 1, true},
		{"no recorded node, remote answer", "", 0, "node-1", 1, true},
		{"operation without a generation", "node-1", 0, "node-1", 2, false},
		{"answer without a generation", "node-1", 1, "node-1", 0, false},
		{"answer that names no node", "node-1", 1, "", 0, false},
		{"two local aliases", "local", 0, "default", 1, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			op := db.ServerOperation{NodeID: tc.opNode, EndpointGeneration: tc.opGeneration}
			observed := Observed{NodeID: tc.node, EndpointGeneration: tc.generation}
			if got := answeredElsewhere(op, observed); got != tc.wantElsewhere {
				t.Errorf("answeredElsewhere = %v, want %v", got, tc.wantElsewhere)
			}
		})
	}
}
