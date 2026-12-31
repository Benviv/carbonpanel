// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package operation

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/docker"
	"github.com/athNdev/carbon-panel/pkg/logger"
)

// saveFunc is a server that takes save-on.
type saveFunc func() error

func (f saveFunc) ResumeWorldSaves(context.Context, string) error { return f() }

// answerFunc answers an observation, or fails it.
type answerFunc func() (Observed, error)

func (f answerFunc) Observe(context.Context, string, string) (Observed, error) { return f() }

// backupFixture is an interrupted backup on node-1 with a real store. answer and
// save can be replaced; saves counts the save-on commands that were sent.
type backupFixture struct {
	t      *testing.T
	store  *retryStore
	op     *db.ServerOperation
	answer answerFunc
	save   saveFunc
	saves  int
}

func newBackupFixture(t *testing.T) *backupFixture {
	t.Helper()
	ctx := context.Background()
	f := &backupFixture{t: t, store: &retryStore{Store: newRealOperationStore(t)}}
	for _, err := range []error{
		f.store.CreateNode(ctx, &db.Node{ID: "node-1", Name: "node-1", Host: "tcp://first:2375", Enabled: true, DaemonID: "daemon-1"}),
		f.store.CreateServer(ctx, &db.Server{ID: "server-1", Name: "server-1", NodeID: "node-1"}),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	f.op = f.begin("backup-1")
	f.answer = func() (Observed, error) { return f.observed("daemon-1", 1), nil }
	f.save = func() error { return nil }
	return f
}

func (f *backupFixture) begin(request string) *db.ServerOperation {
	f.t.Helper()
	ctx := context.Background()
	op, _, err := f.store.BeginServerOperation(ctx, "server-1", "node-1", "container-1", request, "backup", "digest")
	if err != nil {
		f.t.Fatal(err)
	}
	if err := f.store.AdvanceServerOperation(ctx, op.ID, op.Phase, db.ServerOperationExecuting, ""); err != nil {
		f.t.Fatal(err)
	}
	return op
}

func (f *backupFixture) observed(daemon string, generation int64) Observed {
	return Observed{Exists: true, Running: true, ContainerID: "container-1", NodeID: "node-1", EndpointGeneration: generation, Daemon: namedDaemon(daemon)}
}

func (f *backupFixture) saver() SaveResumer {
	return saveFunc(func() error { f.saves++; return f.save() })
}

func (f *backupFixture) editHost() {
	ctx := context.Background()
	node, err := f.store.GetNode(ctx, "node-1")
	if err != nil {
		f.t.Fatal(err)
	}
	node.Host = "tcp://second:2375"
	if err := f.store.UpdateNode(ctx, node); err != nil {
		f.t.Fatal(err)
	}
}

func (f *backupFixture) resolve() {
	if err := f.store.ResolveServerOperation(context.Background(), f.op.ID, "resolved by the operator"); err != nil {
		f.t.Fatal(err)
	}
}

// nodes makes the node rows unreadable, or readable again.
func (f *backupFixture) nodes(readable bool) {
	f.t.Helper()
	from, to := "nodes", "nodes_away"
	if readable {
		from, to = to, from
	}
	if err := f.store.DB().Exec("ALTER TABLE " + from + " RENAME TO " + to).Error; err != nil {
		f.t.Fatal(err)
	}
}

func (f *backupFixture) pass() (again bool) {
	return retryBackup(context.Background(), f.store, f.answer, f.saver(), logger.New(), f.op.ID)
}

func (f *backupFixture) row() *db.ServerOperation {
	f.t.Helper()
	op, err := f.store.GetServerOperation(context.Background(), f.op.ID)
	if err != nil {
		f.t.Fatal(err)
	}
	return op
}

func (f *backupFixture) want(again, held bool, saves int) {
	f.t.Helper()
	if got := f.pass(); got != again {
		f.t.Errorf("try again = %v, want %v", got, again)
	}
	if op := f.row(); (op.ActiveServer != nil) != held {
		f.t.Errorf("lock held = %v, want %v: %s", op.ActiveServer != nil, held, op.LastError)
	}
	if f.saves != saves {
		f.t.Errorf("save-on sent %d times, want %d", f.saves, saves)
	}
}

// The node row of an interrupted backup cannot be read at startup. Once it can,
// saves come back on and the lock is released, without a restart.
func TestInterruptedBackupIsFinishedOnceItsNodeRowIsReadable(t *testing.T) {
	f := newBackupFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	f.nodes(false)
	recovered, err := RecoverInterrupted(ctx, f.store, f.answer, logger.New())
	if err != nil || len(recovered.ReviewIDs) != 0 {
		t.Fatalf("RecoverInterrupted = %+v, %v; a backup is not for RetryReview", recovered, err)
	}
	resumed, err := ResumeInterruptedBackups(ctx, f.store, f.answer, f.saver(), logger.New())
	if err != nil || len(resumed.ReviewIDs) != 1 || resumed.ReviewIDs[0] != f.op.ID {
		t.Fatalf("ResumeInterruptedBackups = %+v, %v; want the backup left for a retry", resumed, err)
	}
	f.want(true, true, 0)

	f.nodes(true)
	RetryInterruptedBackups(ctx, f.store, f.answer, f.saver(), logger.New(), resumed.ReviewIDs, 5*time.Millisecond)
	if ctx.Err() != nil {
		t.Fatal("the retry did not finish")
	}
	op := f.row()
	if op.ActiveServer != nil || op.Phase != db.ServerOperationRecovered || !strings.Contains(op.LastError, "run the backup again") {
		t.Fatalf("operation = %+v, want it recovered with the next action", op)
	}
	if f.saves != 1 {
		t.Fatalf("save-on sent %d times, want once", f.saves)
	}
}

// Startup hands on each backup that a later pass can still settle, and no other.
func TestResumeInterruptedBackupsNamesWhatCanBeRetried(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(f *backupFixture)
		retry bool
	}{
		{"node row unreadable", func(f *backupFixture) { f.nodes(false) }, true},
		{"container not observed", func(f *backupFixture) {
			f.answer = func() (Observed, error) { return Observed{}, errors.New("node unreachable") }
		}, true},
		{"save-on failed", func(f *backupFixture) { f.save = func() error { return errors.New("rcon refused") } }, true},
		{"release not written", func(f *backupFixture) {
			f.save = func() error {
				return f.store.DB().Exec("CREATE TRIGGER refuse BEFORE UPDATE ON server_operations BEGIN SELECT RAISE(ABORT, 'refused'); END").Error
			}
		}, true},
		{"node edited", func(f *backupFixture) { f.editHost() }, false},
		{"finished", func(*backupFixture) {}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newBackupFixture(t)
			tc.setup(f)
			summary, err := ResumeInterruptedBackups(context.Background(), f.store, f.answer, f.saver(), logger.New())
			if err != nil {
				t.Fatal(err)
			}
			if got := len(summary.ReviewIDs) == 1; got != tc.retry {
				t.Fatalf("ReviewIDs = %v, want a retry: %v", summary.ReviewIDs, tc.retry)
			}
		})
	}
}

// A stopped backup whose release was not written is for RetryInterruptedBackups
// too. RetryReview would drop it as one that only an operator can settle.
func TestRecoverInterruptedLeavesAnUnreleasedBackupToItsOwnRetry(t *testing.T) {
	store := &fakeStore{
		ops:        []db.ServerOperation{{ID: "op-backup", ServerID: "srv-1", Kind: "backup", Phase: db.ServerOperationExecuting}},
		advanceErr: errors.New("database locked"),
	}
	observer := &fakeObserver{observed: map[string]Observed{"srv-1": {Exists: true}}}
	summary, err := RecoverInterrupted(context.Background(), store, observer, logger.New())
	if err != nil || summary.NeedsReview != 1 || len(summary.ReviewIDs) != 0 {
		t.Fatalf("summary = %+v, %v", summary, err)
	}
}

// A frozen container is neither running nor stopped.
func TestDockerObserverTellsAFrozenContainerApart(t *testing.T) {
	for state, want := range map[string]Observed{"running": {Running: true}, "paused": {Paused: true}, "exited": {}} {
		daemon := newFakeDaemon(t, "daemon-1", "container-1")
		daemon.state = state
		client, err := docker.NewClient(daemon.host, logger.New())
		if err != nil {
			t.Fatal(err)
		}
		got, err := NewDockerObserver(client).Observe(context.Background(), "server-1", "")
		_ = client.Close()
		if err != nil || !got.Exists || got.Running != want.Running || got.Paused != want.Paused {
			t.Errorf("%s: observed %+v, %v", state, got, err)
		}
	}
}

// A frozen server whose backup was interrupted has its saves on, because a backup
// sends it no save-off. The lock would keep it frozen: nothing wakes or starts a
// server that an operation owns.
func TestInterruptedBackupOfAFrozenServerIsReleasedAtStartup(t *testing.T) {
	ctx := context.Background()
	for name, recover := range map[string]func(*backupFixture, answerFunc) (Summary, error){
		"by the first pass": func(f *backupFixture, frozen answerFunc) (Summary, error) {
			return RecoverInterrupted(ctx, f.store, frozen, logger.New())
		},
		"by the second pass": func(f *backupFixture, frozen answerFunc) (Summary, error) {
			return ResumeInterruptedBackups(ctx, f.store, frozen, f.saver(), logger.New())
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newBackupFixture(t)
			summary, err := recover(f, func() (Observed, error) {
				o := f.observed("daemon-1", 1)
				o.Running, o.Paused = false, true
				return o, nil
			})
			if err != nil || summary.Recovered != 1 || len(summary.ReviewIDs) != 0 || f.saves != 0 {
				t.Fatalf("summary = %+v, %v, save-on sent %d times; want it released without a command", summary, err, f.saves)
			}
			if err := f.store.AssertNoServerOperation(ctx, "server-1"); err != nil {
				t.Fatalf("the server cannot be woken: %v", err)
			}
			if op := f.row(); !strings.Contains(op.LastError, "container frozen") {
				t.Fatalf("LastError = %q, want the state", op.LastError)
			}
		})
	}
}

func TestRetryBackupOutcomes(t *testing.T) {
	stopped := func(o Observed) Observed { o.Running = false; return o }
	for _, tc := range []struct {
		name        string
		setup       func(f *backupFixture)
		again, held bool
		saves       int
	}{
		{"running", func(*backupFixture) {}, false, false, 1},
		{"stopped", func(f *backupFixture) {
			f.answer = func() (Observed, error) { return stopped(f.observed("daemon-1", 1)), nil }
		}, false, false, 0},
		{"absent", func(f *backupFixture) {
			f.answer = func() (Observed, error) {
				return Observed{NodeID: "node-1", EndpointGeneration: 1, Daemon: namedDaemon("daemon-1")}, nil
			}
		}, false, false, 0},
		{"frozen with its saves off", func(f *backupFixture) {
			f.answer = func() (Observed, error) {
				o := stopped(f.observed("daemon-1", 1))
				o.Paused = true
				return o, nil
			}
		}, true, true, 0},
		{"not observed", func(f *backupFixture) {
			f.answer = func() (Observed, error) { return Observed{}, errors.New("node unreachable") }
		}, true, true, 0},
		{"save-on failed", func(f *backupFixture) { f.save = func() error { return errors.New("rcon refused") } }, true, true, 1},
		{"operation not read", func(f *backupFixture) { f.op.ID = "" }, true, true, 0},
		{"resolved before the pass", func(f *backupFixture) { f.resolve() }, false, false, 0},
		{"node edited before the pass", func(f *backupFixture) { f.editHost() }, false, true, 0},
		{"another daemon answers", func(f *backupFixture) {
			f.answer = func() (Observed, error) { f.editHost(); return f.observed("daemon-2", 2), nil }
		}, true, true, 0},
		{"the same daemon answers at a new address", func(f *backupFixture) {
			f.answer = func() (Observed, error) { f.editHost(); return f.observed("daemon-1", 2), nil }
		}, false, false, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newBackupFixture(t)
			id := f.op.ID
			tc.setup(f)
			if f.op.ID != id {
				if !f.pass() {
					t.Error("a backup whose operation could not be read was dropped")
				}
				return
			}
			f.want(tc.again, tc.held, tc.saves)
		})
	}
}

// The retry runs while the panel is in use. Each case is something a request, an
// operator or a task does during one pass.
func TestRetryBackupAgainstLiveWork(t *testing.T) {
	t.Run("another operation owns the transition", func(t *testing.T) {
		f := newBackupFixture(t)
		transition, err := docker.TryBeginServerTransition("server-1")
		if err != nil {
			t.Fatal(err)
		}
		f.want(true, true, 0)
		transition.Release()
		f.want(false, false, 1)
	})
	t.Run("resolved after the answer, and a new backup starts", func(t *testing.T) {
		f := newBackupFixture(t)
		var live *db.ServerOperation
		f.answer = func() (Observed, error) {
			f.resolve()
			live = f.begin("backup-2")
			return f.observed("daemon-1", 1), nil
		}
		// Its save-off stays in force, and its lock is its own.
		f.want(true, false, 0)
		f.want(false, false, 0)
		if op, err := f.store.GetServerOperation(context.Background(), live.ID); err != nil || op.ActiveServer == nil {
			t.Fatalf("live backup = %+v, %v, want it untouched", op, err)
		}
	})
	t.Run("resolved while save-on is sent, and a new backup is asked for", func(t *testing.T) {
		f := newBackupFixture(t)
		f.save = func() error {
			f.resolve()
			if transition, err := docker.TryBeginServerTransition("server-1"); err == nil {
				transition.Release()
				t.Error("a backup could turn saves off while save-on was on its way")
			}
			return nil
		}
		f.want(true, false, 1)
		f.want(false, false, 1)
		transition, err := docker.TryBeginServerTransition("server-1")
		if err != nil {
			t.Fatalf("the retry kept the transition: %v", err)
		}
		transition.Release()
	})
	t.Run("a task is at work", func(t *testing.T) {
		f := newBackupFixture(t)
		end, err := BeginDataWork("server-1")
		if err != nil {
			t.Fatal(err)
		}
		f.want(true, true, 0)
		end()
		f.want(false, false, 1)
	})
	// A task could turn saves off after the operator's release, and the save-on
	// that is on its way would turn them on again.
	t.Run("a task starts while save-on is sent, after an operator resolved it", func(t *testing.T) {
		f := newBackupFixture(t)
		f.save = func() error {
			f.resolve()
			if end, err := BeginDataWork("server-1"); !errors.Is(err, ErrDataBeingReplaced) {
				if err == nil {
					end()
				}
				t.Errorf("a task attempt = %v, want it refused", err)
			}
			end, err := BeginDataWork("server-2")
			if err != nil {
				t.Fatalf("a task attempt of another server: %v", err)
			}
			end()
			return nil
		}
		f.want(true, false, 1)
		end, err := BeginDataWork("server-1")
		if err != nil {
			t.Fatalf("the retry still refuses tasks: %v", err)
		}
		end()
	})
	t.Run("a task starts after save-on failed", func(t *testing.T) {
		f := newBackupFixture(t)
		f.save = func() error { return errors.New("rcon refused") }
		f.want(true, true, 1)
		end, err := BeginDataWork("server-1")
		if err != nil {
			t.Fatalf("the retry still refuses tasks: %v", err)
		}
		end()
	})
	t.Run("the node is edited after the answer", func(t *testing.T) {
		f := newBackupFixture(t)
		f.answer = func() (Observed, error) { f.editHost(); return f.observed("daemon-1", 1), nil }
		f.want(true, true, 0)
		f.want(false, true, 0)
	})
	t.Run("the node is edited before the release", func(t *testing.T) {
		f := newBackupFixture(t)
		f.store.beforeRelease = f.editHost
		f.want(true, true, 1)
		f.want(false, true, 1)
		if op := f.row(); !strings.Contains(op.LastError, "no longer matches the server's node binding") {
			t.Fatalf("LastError = %q, want the reason", op.LastError)
		}
	})
}

// A pass that proves nothing leaves the row's age alone. Otherwise an operator
// would never be offered to resolve the operation.
func TestRetryBackupDoesNotRenewTheAgeOfTheOperation(t *testing.T) {
	f := newBackupFixture(t)
	f.save = func() error { return errors.New("rcon refused") }
	before := f.row().UpdatedAt
	f.want(true, true, 1)
	f.nodes(false)
	f.want(true, true, 1)
	if after := f.row().UpdatedAt; !after.Equal(before) {
		t.Fatalf("UpdatedAt moved from %v to %v", before, after)
	}
}

// Tasks of the server are refused while save-on is sent. A console that hangs
// must not keep them out for most of the time.
func TestRetryInterruptedBackupsLeavesAHungConsoleAlone(t *testing.T) {
	const hang = 30 * time.Millisecond
	f := newBackupFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var ended time.Time
	var pause time.Duration
	f.save = func() error {
		if f.saves == 2 {
			pause = time.Since(ended)
			return nil
		}
		time.Sleep(hang)
		ended = time.Now()
		return errors.New("console did not answer")
	}
	RetryInterruptedBackups(ctx, f.store, f.answer, f.saver(), logger.New(), []string{f.op.ID}, time.Millisecond)
	if f.saves != 2 || f.row().ActiveServer != nil {
		t.Fatalf("save-on sent %d times, want 2 and the lock released", f.saves)
	}
	if pause < 10*hang {
		t.Fatalf("save-on was sent again after %v, want at least %v", pause, 10*hang)
	}
}

func TestRetryInterruptedBackupsStopsWithThePanel(t *testing.T) {
	f := newBackupFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	f.save = func() error { cancel(); return errors.New("rcon refused") }
	done := make(chan struct{})
	go func() {
		defer close(done)
		RetryInterruptedBackups(ctx, f.store, f.answer, f.saver(), logger.New(), []string{f.op.ID}, time.Millisecond)
	}()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("the retry outlived its context")
	}
	if f.row().ActiveServer == nil {
		t.Fatal("the lock was released without save-on")
	}
}
