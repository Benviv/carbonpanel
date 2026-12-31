// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package logger

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	v1 "github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1"
	"github.com/moby/moby/client"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestLogStreamerWatchesSameContainerRestart(t *testing.T) {
	ls := NewLogStreamer(nil, nil, 10)
	const id = "game"
	if err := ls.StartStreaming(id); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ls.StopStreaming(id) })
	_, before := ls.WatchAvailability(id)
	ls.StopStreaming(id)
	select {
	case <-before:
	default:
		t.Fatal("stopping the container did not wake its availability watcher")
	}
	unavailable, absent := ls.WatchAvailability(id)
	if unavailable {
		t.Fatal("a stopped container was shown as unavailable")
	}
	if err := ls.StartStreaming(id); err != nil {
		t.Fatal(err)
	}
	select {
	case <-absent:
	case <-time.After(time.Second):
		t.Fatal("the original availability watcher missed the restart without any log output")
	}
	for {
		unavailable, changed := ls.WatchAvailability(id)
		if unavailable {
			return
		}
		select {
		case <-changed:
		case <-time.After(time.Second):
			t.Fatal("the restarted container's unavailable state was not observed")
		}
	}
}

func TestLogStreamerReplaysTruncatedDockerRecord(t *testing.T) {
	const stamp = "2026-01-01T12:00:00.123456789Z "
	for _, tty := range []bool{true, false} {
		t.Run(fmt.Sprintf("tty=%t", tty), func(t *testing.T) {
			var attempts atomic.Int32
			ls := testDockerLogStreamer(t, tty, nil, func(w http.ResponseWriter, r *http.Request) {
				if attempts.Add(1) == 1 {
					writeTestDockerLog(t, w, tty, stamp+"first\n")
					fragment := testDockerLogFrame(tty, stamp+"complete message\n")
					_, _ = w.Write(fragment[:len(fragment)-5])
					return
				}
				if since := r.URL.Query().Get("since"); since != "1767268800.123456789" {
					t.Errorf("replay since = %q", since)
				}
				writeTestDockerLog(t, w, tty, stamp+"first\n")
				writeTestDockerLog(t, w, tty, stamp+"complete message\n")
			})
			stream := &ContainerLogStream{containerID: "game", maxEntries: 10, historyReady: true}
			_, _ = ls.followLogs(t.Context(), stream)
			_, _ = ls.followLogs(t.Context(), stream)
			if want := []string{"first", "complete message"}; !slices.Equal(logMessages(stream.logs), want) {
				t.Fatalf("received %q, want %q", logMessages(stream.logs), want)
			}
		})
	}
}

func TestLogStreamerReplaysTruncatedFirstDockerRecord(t *testing.T) {
	const stamp = "2026-01-01T12:00:00.123456789Z "
	for _, tty := range []bool{true, false} {
		t.Run(fmt.Sprintf("tty=%t", tty), func(t *testing.T) {
			var attempts atomic.Int32
			logs := []string{"first complete message"}
			for i := range 101 {
				logs = append(logs, fmt.Sprintf("later record %d", i))
			}
			ls := testDockerLogStreamer(t, tty, nil, func(w http.ResponseWriter, r *http.Request) {
				query := r.URL.Query()
				if query.Get("follow") == "" {
					if query.Get("tail") != "100" || query.Get("since") != "" {
						t.Errorf("empty initial snapshot query = %s", r.URL.RawQuery)
					}
					return
				}
				if attempts.Add(1) == 1 {
					if query.Get("tail") != "" || query.Get("since") != "" {
						t.Errorf("first follow after empty history = %s", r.URL.RawQuery)
					}
					fragment := testDockerLogFrame(tty, stamp+logs[0]+"\n")
					_, _ = w.Write(fragment[:len(fragment)-5])
					return
				}
				replay := logs
				switch {
				case query.Get("since") == "1767268800.123456789" && query.Get("tail") == "":
					// The Docker SDK omits Tail=all because it is the API default.
				case query.Get("since") == "" && query.Get("tail") == "100":
					replay = logs[len(logs)-100:]
				default:
					t.Errorf("unexpected replay query = %s", r.URL.RawQuery)
					http.Error(w, "invalid replay cursor", http.StatusBadRequest)
					return
				}
				for _, message := range replay {
					writeTestDockerLog(t, w, tty, stamp+message+"\n")
				}
			})
			stream := &ContainerLogStream{containerID: "game", maxEntries: len(logs)}
			if retry, _ := ls.followLogs(t.Context(), stream); !retry || len(stream.logs) != 0 {
				t.Fatalf("cut first follow: retry=%v, entries=%d", retry, len(stream.logs))
			}
			_, _ = ls.followLogs(t.Context(), stream)
			if got := logMessages(stream.logs); !slices.Equal(got, logs) {
				t.Fatalf("replay delivered %d of %d records, want the complete first record and every later record", len(got), len(logs))
			}
		})
	}
}

func TestLogStreamerStartDuringFiniteReplayAttachesFollow(t *testing.T) {
	const stamp = "2026-01-01T12:00:00.123456789Z "
	const id = "game"
	var stopped atomic.Bool
	stopped.Store(true)
	finiteOpened := make(chan struct{})
	finishReplay := make(chan struct{})
	followClosed := make(chan struct{})
	ls := testDockerLogStreamer(t, true, &stopped, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("follow") != "1" {
			if r.URL.Query().Get("since") != "" {
				writeTestDockerLog(t, w, true, stamp+"history\n")
				return
			}
			close(finiteOpened)
			select {
			case <-finishReplay:
			case <-r.Context().Done():
				return
			}
			writeTestDockerLog(t, w, true, stamp+"history\n")
			return
		}
		if since := r.URL.Query().Get("since"); since != "1767268800.123456789" {
			t.Errorf("follower did not retain the replay cursor, since=%q", since)
		}
		writeTestDockerLog(t, w, true, stamp+"history\n")
		writeTestDockerLog(t, w, true, stamp+"live\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
		close(followClosed)
	})
	entries := ls.Subscribe(id)
	t.Cleanup(func() { ls.StopStreaming(id) })
	t.Cleanup(func() { ls.Unsubscribe(id, entries) })
	if err := ls.StartStreaming(id); err != nil {
		t.Fatal(err)
	}
	select {
	case <-finiteOpened:
	case <-time.After(3 * time.Second):
		t.Fatal("stopped container did not start finite replay")
	}
	stopped.Store(false)
	if err := ls.StartStreaming(id); err != nil {
		t.Fatal(err)
	}
	close(finishReplay)
	for _, want := range []string{"history", "live"} {
		select {
		case entry := <-entries:
			if entry.GetMessage() != want {
				t.Fatalf("subscriber received %q, want %q", entry.GetMessage(), want)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("original subscriber did not receive %q after the start", want)
		}
	}
	ls.StopStreaming(id)
	select {
	case <-followClosed:
	case <-time.After(3 * time.Second):
		t.Fatal("stopping the log stream did not cancel the renewed Docker request")
	}
}

func TestLogStreamerFiniteReplayDeliversFinalUnterminatedRecord(t *testing.T) {
	const stamp = "2026-01-01T12:00:00.123456789Z "
	for _, tty := range []bool{true, false} {
		t.Run(fmt.Sprintf("tty=%t", tty), func(t *testing.T) {
			var stopped atomic.Bool
			ls := testDockerLogStreamer(t, tty, &stopped, func(w http.ResponseWriter, r *http.Request) {
				if stopped.Load() && r.URL.Query().Get("since") != "1767268800.123456789" {
					t.Errorf("finite replay did not use the last complete timestamp: %s", r.URL.RawQuery)
				}
				writeTestDockerLog(t, w, tty, stamp+"first\n")
				// json-file preserves the lack of a newline on the final
				// partial record emitted when the application's output closes.
				writeTestDockerLog(t, w, tty, stamp+"final line from application")
			})
			stream := &ContainerLogStream{containerID: "game", maxEntries: 10, historyReady: true}
			if retry, err := ls.followLogs(t.Context(), stream); !retry || !errors.Is(err, io.EOF) {
				t.Fatalf("first follow ended with retry=%v, error=%v", retry, err)
			}
			if got := logMessages(stream.logs); !slices.Equal(got, []string{"first"}) {
				t.Fatalf("follow delivered an unconfirmed record: %q", got)
			}
			stopped.Store(true)
			if retry, err := ls.followLogs(t.Context(), stream); retry || err != nil {
				t.Fatalf("finite replay ended with retry=%v, error=%v", retry, err)
			}
			if got := logMessages(stream.logs); !slices.Equal(got, []string{"first", "final line from application"}) {
				t.Fatalf("finite replay logs = %q", got)
			}
		})
	}
}

func TestLogStreamerRestartsAfterFinalUnterminatedRecord(t *testing.T) {
	const previous = "2026-01-01T12:00:00.123456789Z "
	const next = "2026-01-01T12:00:01.123456789Z "
	final := "old output contains literal " + next + "inside the line"
	for _, tty := range []bool{true, false} {
		t.Run(fmt.Sprintf("tty=%t", tty), func(t *testing.T) {
			var stopped atomic.Bool
			stopped.Store(true)
			ls := testDockerLogStreamer(t, tty, &stopped, func(w http.ResponseWriter, r *http.Request) {
				writeTestDockerLog(t, w, tty, previous+final)
				if r.URL.Query().Get("follow") == "1" {
					writeTestDockerLog(t, w, tty, next+"new run output\n")
				}
			})
			stream := &ContainerLogStream{containerID: "game", maxEntries: 10}
			if retry, err := ls.followLogs(t.Context(), stream); retry || err != nil {
				t.Fatalf("finite replay ended with retry=%v, error=%v", retry, err)
			}
			if got := logMessages(stream.logs); !slices.Equal(got, []string{final}) {
				t.Fatalf("replay changed the literal timestamp in %q", got)
			}
			stopped.Store(false)
			_, _ = ls.followLogs(t.Context(), stream)
			if want := []string{final, "new run output"}; !slices.Equal(logMessages(stream.logs), want) {
				t.Fatalf("received %q, want %q", logMessages(stream.logs), want)
			}
		})
	}
}

func TestLogStreamerKeepsStoppedBoundaryAcrossHistorySnapshots(t *testing.T) {
	const earlier = "2026-01-01T12:00:00Z "
	const previous = "2026-01-01T12:00:01Z "
	const next = "2026-01-01T12:00:02Z "
	const partial = "prior partial"
	const literal = partial + next + "appears inside earlier app output"
	const live = "new process output"
	for _, tty := range []bool{true, false} {
		t.Run(fmt.Sprintf("tty=%t", tty), func(t *testing.T) {
			var stopped atomic.Bool
			stopped.Store(true)
			ls := testDockerLogStreamer(t, tty, &stopped, func(w http.ResponseWriter, r *http.Request) {
				query := r.URL.Query()
				if query.Get("follow") == "1" {
					if since := query.Get("since"); since != "1767268802.000000000" {
						t.Errorf("live replay since = %q, want the new process record's timestamp", since)
					}
					writeTestDockerLog(t, w, tty, next+live+"\n")
					return
				}
				writeTestDockerLog(t, w, tty, earlier+"prior complete\n")
				writeTestDockerLog(t, w, tty, previous+literal+"\n")
				writeTestDockerLog(t, w, tty, previous+partial)
				if query.Get("since") != "" {
					// The stopped probe attests the last partial before the
					// next process writes during the second finite read.
					stopped.Store(false)
					writeTestDockerLog(t, w, tty, next+live+"\n")
				}
			})
			stream := &ContainerLogStream{containerID: "game", maxEntries: 10}
			if retry, err := ls.followLogs(t.Context(), stream); retry || err != nil {
				t.Fatalf("finite replay ended with retry=%v, error=%v", retry, err)
			}
			want := []string{"prior complete", literal, partial, live}
			if got := logMessages(stream.logs); !slices.Equal(got, want) {
				t.Fatalf("finite replay received %q, want %q", got, want)
			}
			if retry, err := ls.followLogs(t.Context(), stream); !retry || !errors.Is(err, io.EOF) {
				t.Fatalf("live replay ended with retry=%v, error=%v", retry, err)
			}
			if got := logMessages(stream.logs); !slices.Equal(got, want) {
				t.Fatalf("live replay received %q, want %q", got, want)
			}
		})
	}
}

func TestLogStreamerRetriesStoppedHistoryWithoutLosingBoundary(t *testing.T) {
	const first = "2026-01-01T12:00:00Z "
	const previous = "2026-01-01T12:00:01Z "
	const next = "2026-01-01T12:00:02Z "
	const partial = "prior partial"
	const literal = partial + next + "appears inside earlier app output"
	const newRun = "new process output"
	const firstSince = "1767268800.000000000"
	const nextSince = "1767268802.000000000"
	for _, tty := range []bool{true, false} {
		t.Run(fmt.Sprintf("tty=%t", tty), func(t *testing.T) {
			var stopped atomic.Bool
			stopped.Store(true)
			var probes, calibrations, follows atomic.Int32
			before := slices.Concat(testDockerLogFrame(tty, first+"prior complete\n"),
				testDockerLogFrame(tty, previous+literal+"\n"), testDockerLogFrame(tty, previous+partial))
			newRecord := testDockerLogFrame(tty, next+newRun+"\n")
			after := slices.Concat(before, newRecord)
			ls := testDockerLogStreamer(t, tty, &stopped, func(w http.ResponseWriter, r *http.Request) {
				q := r.URL.Query()
				if q.Get("follow") == "1" {
					follows.Add(1)
					var overlap []byte
					switch q.Get("since") {
					case firstSince:
						overlap = after
					case nextSince:
						overlap = newRecord
					default:
						t.Errorf("unexpected follow query: %s", r.URL.RawQuery)
						http.Error(w, "invalid follow cursor", http.StatusBadRequest)
						return
					}
					_, _ = w.Write(overlap)
					writeTestDockerLog(t, w, tty, next+"additional live output\n")
					return
				}
				switch {
				case q.Get("tail") == "100" && q.Get("since") == "":
					probes.Add(1)
					_, _ = w.Write(before)
				case q.Get("tail") == "" && q.Get("since") == firstSince:
					switch calibrations.Add(1) {
					case 1:
						http.Error(w, "transient Docker failure", http.StatusServiceUnavailable)
						return
					case 2:
						// The decoder has enough data to use the witness, but
						// the incomplete HTTP body cannot commit its results.
						w.Header().Set("Content-Length", strconv.Itoa(len(after)+1))
					}
					_, _ = w.Write(after)
				default:
					t.Errorf("unexpected finite query: %s", r.URL.RawQuery)
					http.Error(w, "invalid history query", http.StatusBadRequest)
				}
			})
			stream := &ContainerLogStream{containerID: "game", maxEntries: 10}
			if retry, err := ls.followLogs(t.Context(), stream); !retry || err == nil || len(stream.logs) != 0 {
				t.Fatalf("failed calibration: retry=%v, error=%v, published=%q", retry, err, logMessages(stream.logs))
			}
			stopped.Store(false)
			if retry, err := ls.followLogs(t.Context(), stream); !retry || err == nil || errors.Is(err, io.EOF) || len(stream.logs) != 0 {
				t.Fatalf("interrupted calibration after restart: retry=%v, error=%v, published=%q", retry, err, logMessages(stream.logs))
			}
			if retry, err := ls.followLogs(t.Context(), stream); !retry || !errors.Is(err, io.EOF) {
				t.Fatalf("recovered history and follow: retry=%v, error=%v", retry, err)
			}
			want := []string{"prior complete", literal, partial, newRun, "additional live output"}
			if got := logMessages(stream.logs); !slices.Equal(got, want) {
				t.Fatalf("received %q, want %q", got, want)
			}
			if probes.Load() != 1 || calibrations.Load() != 3 || follows.Load() != 1 {
				t.Fatalf("probes=%d, calibrations=%d, follows=%d", probes.Load(), calibrations.Load(), follows.Load())
			}
			if stream.stoppedHistory != nil {
				t.Fatal("published history retained the pending probe")
			}
		})
	}
}

func TestLogStreamerSettlesPendingStoppedHistory(t *testing.T) {
	const first = "2026-01-01T12:00:00Z "
	const previous = "2026-01-01T12:00:01Z "
	const next = "2026-01-01T12:00:02Z "
	for _, rotated := range []bool{false, true} {
		t.Run(fmt.Sprintf("rotated=%t", rotated), func(t *testing.T) {
			var stopped, failed atomic.Bool
			stopped.Store(true)
			ls := testDockerLogStreamer(t, true, &stopped, func(w http.ResponseWriter, r *http.Request) {
				q := r.URL.Query()
				if q.Get("follow") == "1" {
					wantSince := "1767268801.000000000"
					if rotated {
						wantSince = "1767268800.000000000"
					} else {
						writeTestDockerLog(t, w, true, previous+"closed prior line")
					}
					if since := q.Get("since"); since != wantSince {
						t.Errorf("live replay since = %q, want %q", since, wantSince)
					}
					writeTestDockerLog(t, w, true, next+"first live line\n")
					return
				}
				if q.Get("since") != "" {
					if !failed.Swap(true) {
						http.Error(w, "temporary failure", http.StatusServiceUnavailable)
						return
					}
					if rotated {
						writeTestDockerLog(t, w, true, next+"first live line\n")
						return
					}
				}
				writeTestDockerLog(t, w, true, first+"prior complete\n")
				writeTestDockerLog(t, w, true, previous+"closed prior line")
			})
			stream := &ContainerLogStream{containerID: "game", maxEntries: 10}
			if retry, err := ls.followLogs(t.Context(), stream); !retry || err == nil || len(stream.logs) != 0 {
				t.Fatalf("failed calibration: retry=%v, error=%v, published=%q", retry, err, logMessages(stream.logs))
			}
			stopped.Store(false)
			if rotated {
				if retry, err := ls.followLogs(t.Context(), stream); !retry || err == nil || len(stream.logs) != 0 {
					t.Fatalf("shorter retained history: retry=%v, error=%v, published=%q", retry, err, logMessages(stream.logs))
				}
			}
			if retry, err := ls.followLogs(t.Context(), stream); !retry || !errors.Is(err, io.EOF) {
				t.Fatalf("live follow: retry=%v, error=%v", retry, err)
			}
			want := []string{"prior complete", "closed prior line", "first live line"}
			if rotated {
				want = want[2:]
			}
			if got := logMessages(stream.logs); !slices.Equal(got, want) {
				t.Fatalf("received %q, want %q", got, want)
			}
			if stream.stoppedHistory != nil {
				t.Fatal("settled history retained the pending probe")
			}
		})
	}
}

func TestLogStreamerReplaysStoppedSeamAcrossFiniteAndLiveReads(t *testing.T) {
	const first = "2026-01-01T12:00:00Z "
	const previous = "2026-01-01T12:00:01Z "
	const next = "2026-01-01T12:00:02Z "
	const high = "2026-01-01T12:00:10Z "
	for _, tty := range []bool{true, false} {
		for _, interior := range []bool{false, true} {
			t.Run(fmt.Sprintf("tty=%t/interior=%t", tty, interior), func(t *testing.T) {
				var stopped, failed atomic.Bool
				stopped.Store(true)
				var follows atomic.Int32
				fragment := strings.Repeat("x", dockerLogFragment)
				ls := testDockerLogStreamer(t, tty, &stopped, func(w http.ResponseWriter, r *http.Request) {
					q := r.URL.Query()
					follow := q.Get("follow") == "1"
					since := q.Get("since")
					if since != "" && !follow && !failed.Swap(true) {
						http.Error(w, "temporary finite-read failure", http.StatusServiceUnavailable)
						return
					}
					nextOnly := since == "1767268802.000000000"
					if !nextOnly && since != "1767268801.000000000" && since != "1767268810.000000000" {
						writeTestDockerLog(t, w, tty, first+"prior complete\n")
					}
					if interior {
						writeTestDockerLog(t, w, tty, high+"early high timestamp\n")
					}
					if !nextOnly {
						writeTestDockerLog(t, w, tty, previous+"closed old line")
					}
					if since != "" || follow {
						writeTestDockerLog(t, w, tty, next+fragment)
						if interior || follow {
							writeTestDockerLog(t, w, tty, next+" completed\n")
						}
					}
					if follow {
						writeTestDockerLog(t, w, tty, next+"live one\n")
						if follows.Add(1) == 2 {
							writeTestDockerLog(t, w, tty, next+"live two\n")
						}
					}
				})
				stream := &ContainerLogStream{containerID: "game", maxEntries: 10}
				if retry, err := ls.followLogs(t.Context(), stream); !retry || err == nil || len(stream.logs) != 0 {
					t.Fatalf("failed calibration: retry=%v, error=%v, entries=%d", retry, err, len(stream.logs))
				}
				stopped.Store(false)
				for range 2 {
					if retry, err := ls.followLogs(t.Context(), stream); !retry || !errors.Is(err, io.EOF) {
						t.Fatalf("history and follow: retry=%v, error=%v", retry, err)
					}
				}
				want := []string{"prior complete"}
				if interior {
					want = append(want, "early high timestamp")
				}
				want = append(want, "closed old line", fragment+" completed", "live one", "live two")
				if got := logMessages(stream.logs); !slices.Equal(got, want) {
					var lengths []int
					for _, message := range got {
						lengths = append(lengths, len(message))
					}
					t.Fatalf("got %d log records with lengths %v, want all %d records once, including the complete restarted line", len(got), lengths, len(want))
				}
			})
		}
	}
}

func TestLogStreamerUsesOrdinaryTailAfterBoundedBootstrapFailures(t *testing.T) {
	const first = "2026-01-01T12:00:00Z "
	const previous = "2026-01-01T12:00:01Z "
	const next = "2026-01-01T12:00:02Z "
	for _, kind := range []string{"deadline-without-timestamp", "deadline-with-witness", "repeated-fast-failures"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			witness := kind != "deadline-without-timestamp"
			fast := kind == "repeated-fast-failures"
			failures := 1
			if fast {
				failures = 3
			}
			var stopped atomic.Bool
			stopped.Store(witness)
			var finiteAttempts atomic.Int32
			ls := testDockerLogStreamer(t, true, &stopped, func(w http.ResponseWriter, r *http.Request) {
				q := r.URL.Query()
				if q.Get("follow") == "1" {
					if q.Get("tail") != "100" || q.Get("since") != "" {
						t.Errorf("ordinary startup query must be a bounded tail: %s", r.URL.RawQuery)
					}
					if witness {
						writeTestDockerLog(t, w, true, first+"old complete\n")
						writeTestDockerLog(t, w, true, previous+"closed old line")
					}
					writeTestDockerLog(t, w, true, next+"first live line\n")
					return
				}
				if witness && q.Get("since") == "" && stopped.Load() {
					writeTestDockerLog(t, w, true, first+"old complete\n")
					writeTestDockerLog(t, w, true, previous+"closed old line")
					return
				}
				finiteAttempts.Add(1)
				stopped.Store(false)
				if fast {
					http.Error(w, "temporary finite-request failure", http.StatusServiceUnavailable)
					return
				}
				// The endpoint serves ordinary requests promptly, but finite
				// bootstrap requests never finish before their real deadline.
				<-r.Context().Done()
			})
			stream := &ContainerLogStream{containerID: "game", maxEntries: 10}
			for range failures {
				if retry, err := ls.followLogs(t.Context(), stream); !retry || err == nil || len(stream.logs) != 0 {
					t.Fatalf("failed bootstrap: retry=%v, error=%v, entries=%d", retry, err, len(stream.logs))
				}
			}
			if retry, err := ls.followLogs(t.Context(), stream); !retry || !errors.Is(err, io.EOF) {
				t.Fatalf("bounded bootstrap did not permit ordinary delivery: retry=%v, error=%v", retry, err)
			}
			want := []string{"old complete", "closed old line", "first live line"}
			if !witness {
				want = want[2:]
			}
			if got := logMessages(stream.logs); !slices.Equal(got, want) || finiteAttempts.Load() != int32(failures) {
				t.Fatalf("received %q after %d finite failures, want %q after %d", got, finiteAttempts.Load(), want, failures)
			}
		})
	}
}

func TestLogStreamerDegradedTailDoesNotInventAnInclusiveOffset(t *testing.T) {
	const timestamp = "2026-01-01T12:00:00Z "
	const higher = "2026-01-01T12:00:10Z "
	for _, tty := range []bool{true, false} {
		for _, excludedHigh := range []bool{false, true} {
			t.Run(fmt.Sprintf("tty=%t/excludedHigh=%t", tty, excludedHigh), func(t *testing.T) {
				var finite, follows atomic.Int32
				ls := testDockerLogStreamer(t, tty, nil, func(w http.ResponseWriter, r *http.Request) {
					q := r.URL.Query()
					if q.Get("follow") == "" {
						finite.Add(1)
						http.Error(w, "finite history temporarily unavailable", http.StatusServiceUnavailable)
						return
					}
					attempt := follows.Add(1)
					end := 101 + int(attempt)/2
					if attempt == 5 {
						// A full non-overlapping tail should still begin delivery.
						end = 220
					}
					var wire []byte
					start := 0
					if q.Get("tail") == "100" {
						start = end - 100
					} else if q.Get("since") != "1767268800.000000000" {
						t.Errorf("unexpected degraded follow query: %s", r.URL.RawQuery)
					}
					if attempt == 2 {
						end = start + 30
					}
					for i := start; i < end; i++ {
						stamp := timestamp
						if i == 0 && excludedHigh {
							stamp = higher
						}
						wire = append(wire, testDockerLogFrame(tty, stamp+fmt.Sprintf("record %d\n", i))...)
					}
					if attempt == 2 {
						// Cut the replay while its overlap is still tentative.
						w.Header().Set("Content-Length", strconv.Itoa(len(wire)+1))
					}
					_, _ = w.Write(wire)
				})
				stream := &ContainerLogStream{containerID: "game", maxEntries: 220}
				for range 3 {
					if retry, err := ls.followLogs(t.Context(), stream); !retry || err == nil || len(stream.logs) != 0 {
						t.Fatalf("failed calibration: retry=%v, error=%v, entries=%d", retry, err, len(stream.logs))
					}
				}
				want := make([]string, 0, 102)
				for i := 1; i <= 100; i++ {
					want = append(want, fmt.Sprintf("record %d", i))
				}
				for attempt := 1; attempt <= 5; attempt++ {
					retry, err := ls.followLogs(t.Context(), stream)
					if !retry || err == nil || (attempt != 2 && !errors.Is(err, io.EOF)) {
						t.Fatalf("follow %d: retry=%v, error=%v", attempt, retry, err)
					}
					if attempt == 5 {
						for i := 120; i < 220; i++ {
							want = append(want, fmt.Sprintf("record %d", i))
						}
					} else if attempt >= 3 {
						want = append(want, fmt.Sprintf("record %d", attempt+98))
					}
					if got := logMessages(stream.logs); !slices.Equal(got, want) {
						t.Fatalf("follow %d produced %d entries, want %d and each record once", attempt, len(got), len(want))
					}
				}
				if finite.Load() != 3 || follows.Load() != 5 {
					t.Fatalf("finite=%d and follows=%d, want 3 and 5", finite.Load(), follows.Load())
				}
			})
		}
	}
}

func TestLogStreamerDegradedTailKeepsPartialAcrossShortenedOverlap(t *testing.T) {
	const earlier = "2026-01-01T12:00:00Z "
	const previous = "2026-01-01T12:00:01Z "
	const next = "2026-01-01T12:00:02Z "
	for _, tty := range []bool{true, false} {
		t.Run(fmt.Sprintf("tty=%t", tty), func(t *testing.T) {
			var stopped atomic.Bool
			stopped.Store(true)
			var finite atomic.Int32
			ls := testDockerLogStreamer(t, tty, &stopped, func(w http.ResponseWriter, r *http.Request) {
				q := r.URL.Query()
				if q.Get("tail") != "100" || q.Get("since") != "" {
					t.Errorf("degraded request did not stay bounded: %s", r.URL.RawQuery)
				}
				if q.Get("follow") == "" && finite.Add(1) <= 3 {
					http.Error(w, "finite history temporarily unavailable", http.StatusServiceUnavailable)
					return
				}
				start := 0
				if q.Get("follow") == "1" {
					// The appended record displaces only the oldest of the
					// 99 predecessors from Docker's numeric tail.
					start = 1
				}
				for i := start; i < 99; i++ {
					writeTestDockerLog(t, w, tty, earlier+fmt.Sprintf("prior record %d\n", i))
				}
				writeTestDockerLog(t, w, tty, previous+"closed prior line")
				if q.Get("follow") == "1" {
					writeTestDockerLog(t, w, tty, next+"first restarted line\n")
				}
			})
			stream := &ContainerLogStream{containerID: "game", maxEntries: 220}
			for range 3 {
				if retry, err := ls.followLogs(t.Context(), stream); !retry || err == nil || len(stream.logs) != 0 {
					t.Fatalf("failed bootstrap: retry=%v, error=%v, entries=%d", retry, err, len(stream.logs))
				}
			}
			if retry, err := ls.followLogs(t.Context(), stream); retry || err != nil || len(stream.logs) != 100 {
				t.Fatalf("stopped tail: retry=%v, error=%v, entries=%d", retry, err, len(stream.logs))
			}
			want := append(logMessages(stream.logs), "first restarted line")
			stopped.Store(false)
			// The same numeric tail now contains the stopped partial before
			// the restarted line, including on the next connection.
			for attempt := 1; attempt <= 2; attempt++ {
				if retry, err := ls.followLogs(t.Context(), stream); !retry || !errors.Is(err, io.EOF) {
					t.Fatalf("restarted follow %d: retry=%v, error=%v", attempt, retry, err)
				}
				if got := logMessages(stream.logs); !slices.Equal(got, want) {
					t.Fatalf("restarted follow %d got %d records, want %d with only the separate restarted line added", attempt, len(got), len(want))
				}
			}
		})
	}
}

func TestLogStreamerReplaysFirstTailTimestampWithoutDuplicatingItsSuffix(t *testing.T) {
	const stamp = "2026-01-01T12:00:00.123456789Z "
	const next = "2026-01-01T12:00:00.123456790Z "
	const regressed = "2026-01-01T12:00:00.123456788Z "
	const seconds = "1767268800.123456789"
	history := []string{"equal bytes", "omitted before tail", "equal bytes"}
	for i := range 99 {
		history = append(history, fmt.Sprintf("record %d", i))
	}
	for _, tty := range []bool{true, false} {
		t.Run(fmt.Sprintf("tty=%t", tty), func(t *testing.T) {
			var follows, calibrations atomic.Int32
			ls := testDockerLogStreamer(t, tty, nil, func(w http.ResponseWriter, r *http.Request) {
				query := r.URL.Query()
				var records []string
				var upperNeighbor bool
				switch {
				case query.Get("follow") == "" && query.Get("tail") == "100" && query.Get("since") == "":
					records = history[2:]
				case query.Get("follow") == "" && query.Get("since") == seconds && query.Get("until") == "" && query.Get("tail") == "":
					calibrations.Add(1)
					records = history
				case query.Get("follow") == "1" && query.Get("since") == seconds && query.Get("tail") == "":
					// The first follow is cut after the beginning of the
					// inclusive group. The second returns the whole group.
					if follows.Add(1) == 1 {
						records = history[:2]
					} else {
						records = append(slices.Clone(history), "equal bytes", "other output")
						upperNeighbor = true
					}
				default:
					t.Errorf("unexpected logs query = %s", r.URL.RawQuery)
					http.Error(w, "invalid replay cursor", http.StatusBadRequest)
					return
				}
				for _, message := range records {
					timestamp := stamp
					if message == "record 42" {
						timestamp = regressed
					}
					writeTestDockerLog(t, w, tty, timestamp+message+"\n")
				}
				if upperNeighbor {
					writeTestDockerLog(t, w, tty, next+"adjacent timestamp\n")
				}
			})
			stream := &ContainerLogStream{containerID: "game", maxEntries: 110}
			_, _ = ls.followLogs(t.Context(), stream)
			_, _ = ls.followLogs(t.Context(), stream)
			if calibrations.Load() != 1 || follows.Load() != 2 {
				t.Fatalf("calibrations=%d, follows=%d", calibrations.Load(), follows.Load())
			}
			want := append(slices.Clone(history[2:]), "equal bytes", "other output", "adjacent timestamp")
			if got := logMessages(stream.logs); !slices.Equal(got, want) {
				t.Fatalf("received %q, want %q", got, want)
			}
		})
	}
}

func TestLogStreamerBootstrapsAnIncreasingStoppedTail(t *testing.T) {
	var stopped atomic.Bool
	stopped.Store(true)
	var requests atomic.Int32
	first := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	ls := testDockerLogStreamer(t, true, &stopped, func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		switch requests.Add(1) {
		case 1:
			if query.Get("tail") != "100" || query.Get("since") != "" {
				t.Errorf("unexpected initial tail query: %s", r.URL.RawQuery)
			}
		case 2:
			if query.Get("tail") != "" || query.Get("since") != fmt.Sprintf("%d.000000000", first.Unix()) || query.Get("until") != "" {
				t.Errorf("finite snapshot must start at the beginning of the requested tail: %s", r.URL.RawQuery)
			}
		default:
			t.Errorf("unexpected logs query: %s", r.URL.RawQuery)
		}
		for i := range 100 {
			stamp := first.Add(time.Duration(i) * time.Second).Format(time.RFC3339Nano)
			writeTestDockerLog(t, w, true, stamp+fmt.Sprintf(" record %d\n", i))
		}
	})
	stream := &ContainerLogStream{containerID: "game", maxEntries: 100}
	if retry, err := ls.followLogs(t.Context(), stream); retry || err != nil {
		t.Fatalf("finite replay ended with retry=%v, error=%v", retry, err)
	}
	if requests.Load() != 2 || stream.lastTimestampCount != 1 || !stream.lastTimestamp.Equal(first.Add(99*time.Second)) {
		t.Fatalf("requests=%d, final group size=%d", requests.Load(), stream.lastTimestampCount)
	}
	if got := logMessages(stream.logs); len(got) != 100 || got[0] != "record 0" || got[99] != "record 99" {
		t.Fatalf("initial display received %q, want the entire increasing tail", got)
	}
}

func TestLogStreamerBootstrapsTailWithExcludedHigherTimestamp(t *testing.T) {
	const first = "2026-01-01T12:00:01Z "
	const middle = "2026-01-01T12:00:02Z "
	const maximum = "2026-01-01T12:00:03Z "
	const excluded = "2026-01-01T12:00:04Z "
	const newer = "2026-01-01T12:00:05Z "
	const earlier = "2026-01-01T12:00:00Z "
	const equal = "equal bytes"
	snapshot := []string{excluded + "old high record outside tail", earlier + "other old record outside tail", first + "first displayed record"}
	for i := range 97 {
		snapshot = append(snapshot, middle+fmt.Sprintf("displayed record %d", i))
	}
	snapshot = append(snapshot, maximum+equal, maximum+equal)
	for _, tty := range []bool{true, false} {
		t.Run(fmt.Sprintf("tty=%t", tty), func(t *testing.T) {
			var follows atomic.Int32
			ls := testDockerLogStreamer(t, tty, nil, func(w http.ResponseWriter, r *http.Request) {
				query := r.URL.Query()
				records := snapshot
				if query.Get("follow") == "1" && follows.Add(1) == 2 {
					records = append(slices.Clone(snapshot), maximum+equal, earlier+"late old record", newer+"new maximum", earlier+"after new maximum")
				}
				if query.Get("tail") == "100" {
					records = records[max(0, len(records)-100):]
				}
				since := query.Get("since")
				var sinceSeconds int64
				if since != "" {
					seconds, fraction, _ := strings.Cut(since, ".")
					var err error
					sinceSeconds, err = strconv.ParseInt(seconds, 10, 64)
					if err != nil || fraction != "000000000" {
						t.Errorf("unexpected fixture log timestamp: %q", since)
						return
					}
				}
				// Docker applies the inclusive lower bound only until the first
				// qualifying record, then returns the remaining source order.
				for _, line := range records {
					if since != "" {
						stamp, err := time.Parse(time.RFC3339, line[:len(first)-1])
						if err != nil {
							t.Error(err)
							return
						}
						if stamp.Unix() < sinceSeconds {
							continue
						}
						since = ""
					}
					writeTestDockerLog(t, w, tty, line+"\n")
				}
			})
			stream := &ContainerLogStream{containerID: "game", maxEntries: 220}
			want := make([]string, 0, 104)
			for _, line := range snapshot[2:] {
				want = append(want, line[len(first):])
			}
			if retry, err := ls.followLogs(t.Context(), stream); !retry || !errors.Is(err, io.EOF) {
				t.Fatalf("first follow ended with retry=%v, error=%v", retry, err)
			}
			if got := logMessages(stream.logs); !slices.Equal(got, want) {
				t.Fatalf("initial display contains %d records, want exactly the %d requested history records", len(got), len(want))
			}
			if retry, err := ls.followLogs(t.Context(), stream); !retry || !errors.Is(err, io.EOF) {
				t.Fatalf("recovery follow ended with retry=%v, error=%v", retry, err)
			}
			want = append(want, equal, "late old record", "new maximum", "after new maximum")
			if got := logMessages(stream.logs); !slices.Equal(got, want) {
				t.Fatalf("last records after replay = %q (total %d), want %q (total %d)", got[len(got)-min(len(got), 6):], len(got), want[len(want)-6:], len(want))
			}
		})
	}
}

func TestLogStreamerReplaysRecordsAfterAClockRegression(t *testing.T) {
	const early = "2026-01-01T12:00:00.123456788Z "
	const boundary = "2026-01-01T12:00:00.123456789Z "
	const newer = "2026-01-01T12:00:00.123456790Z "
	const afterRotation = "2026-01-01T12:00:00.123456791Z "
	const boundarySince = "1767268800.123456789"
	const newerSince = "1767268800.123456790"
	base := []string{boundary + "maximum", early + "below snapshot maximum", boundary + "at maximum"}
	firstFollow := append(slices.Clone(base), early+"equal bytes")
	secondFollow := append(slices.Clone(firstFollow), early+"equal bytes", newer+"next maximum", early+"after next maximum")
	thirdFollow := []string{newer + "next maximum", early + "after next maximum", early + "last new record"}
	rotatedFollow := []string{afterRotation + "first retained after rotation", early + "after rotated maximum"}
	for _, tty := range []bool{true, false} {
		t.Run(fmt.Sprintf("tty=%t", tty), func(t *testing.T) {
			var follows atomic.Int32
			ls := testDockerLogStreamer(t, tty, nil, func(w http.ResponseWriter, r *http.Request) {
				query := r.URL.Query()
				var records []string
				var since string
				if query.Get("follow") == "1" {
					switch follows.Add(1) {
					case 1:
						records, since = firstFollow, boundarySince
					case 2:
						records, since = secondFollow, boundarySince
					case 3:
						records, since = thirdFollow, newerSince
					case 4:
						// The previous anchor is gone, and a strictly newer
						// retained record starts the response.
						records, since = rotatedFollow, newerSince
					default:
						t.Errorf("unexpected additional follow query: %s", r.URL.RawQuery)
					}
				} else {
					records = append([]string{early + "before first maximum"}, base...)
					if query.Get("tail") == "" {
						since = "1767268800.123456788"
					}
				}
				if query.Get("since") != since {
					t.Errorf("since = %q, want %q", query.Get("since"), since)
				}
				// As on Moby, Since applies only until the first qualifying
				// record. Lower timestamps after it remain in source order.
				for _, line := range records {
					writeTestDockerLog(t, w, tty, line+"\n")
				}
			})
			stream := &ContainerLogStream{containerID: "game", maxEntries: 20}
			for range 4 {
				if retry, err := ls.followLogs(t.Context(), stream); !retry || !errors.Is(err, io.EOF) {
					t.Fatalf("follow ended with retry=%v, error=%v", retry, err)
				}
			}
			want := []string{"before first maximum", "maximum", "below snapshot maximum", "at maximum", "equal bytes", "equal bytes", "next maximum", "after next maximum", "last new record", "first retained after rotation", "after rotated maximum"}
			if got := logMessages(stream.logs); !slices.Equal(got, want) {
				t.Fatalf("received %q, want %q", got, want)
			}
			if follows.Load() != 4 || stream.lastTimestampCount != 2 {
				t.Fatalf("follows=%d, records since the new maximum=%d", follows.Load(), stream.lastTimestampCount)
			}
		})
	}
}

func TestLogStreamerRunningFiniteHistoryKeepsPartialForLiveFollow(t *testing.T) {
	const stamp = "2026-01-01T12:00:00.123456789Z "
	firstPart := strings.Repeat("a", dockerLogFragment)
	for _, tty := range []bool{true, false} {
		t.Run(fmt.Sprintf("tty=%t", tty), func(t *testing.T) {
			ls := testDockerLogStreamer(t, tty, nil, func(w http.ResponseWriter, r *http.Request) {
				writeTestDockerLog(t, w, tty, stamp+firstPart)
				if r.URL.Query().Get("follow") == "1" {
					writeTestDockerLog(t, w, tty, stamp+"continued\n")
				}
			})
			stream := &ContainerLogStream{containerID: "game", maxEntries: 10}
			_, _ = ls.followLogs(t.Context(), stream)
			if len(stream.logs) != 1 || stream.logs[0].Message != firstPart+"continued" {
				t.Fatalf("received %d log records after continuing a partial line; want one complete record", len(stream.logs))
			}
		})
	}
}

func TestLogStreamerRetainsFirstTimestampFromInterruptedHistory(t *testing.T) {
	const stamp = "2026-01-01T12:00:00.123456789Z "
	for _, tty := range []bool{true, false} {
		t.Run(fmt.Sprintf("tty=%t", tty), func(t *testing.T) {
			ls := testDockerLogStreamer(t, tty, nil, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("since") == "1767268800.123456789" {
					writeTestDockerLog(t, w, tty, stamp+"first complete message\n")
					for i := range 101 {
						writeTestDockerLog(t, w, tty, stamp+fmt.Sprintf("later record %d\n", i))
					}
					return
				}
				fragment := testDockerLogFrame(tty, stamp+"first complete message\n")
				w.Header().Set("Content-Length", strconv.Itoa(len(fragment)))
				_, _ = w.Write(fragment[:len(fragment)-5])
			})
			stream := &ContainerLogStream{containerID: "game", maxEntries: 110}
			if retry, err := ls.followLogs(t.Context(), stream); !retry || err == nil || len(stream.logs) != 0 {
				t.Fatalf("interrupted finite history: retry=%v, error=%v, entries=%d", retry, err, len(stream.logs))
			}
			_, _ = ls.followLogs(t.Context(), stream)
			if len(stream.logs) != 102 || stream.logs[0].Message != "first complete message" {
				t.Fatalf("received %d entries, want intact first history and all later records", len(stream.logs))
			}
		})
	}
}

func TestLogStreamerChecksStoppedStateAgainBeforeAttestingPartial(t *testing.T) {
	const stamp = "2026-01-01T12:00:00.123456789Z "
	firstPart := strings.Repeat("a", dockerLogFragment)
	var stopped atomic.Bool
	stopped.Store(true)
	ls := testDockerLogStreamer(t, true, &stopped, func(w http.ResponseWriter, r *http.Request) {
		writeTestDockerLog(t, w, true, stamp+firstPart)
		if r.URL.Query().Get("follow") != "1" {
			stopped.Store(false)
			return
		}
		writeTestDockerLog(t, w, true, stamp+"continued\n")
	})
	stream := &ContainerLogStream{containerID: "game", maxEntries: 10}
	if retry, err := ls.followLogs(t.Context(), stream); !retry || !errors.Is(err, io.EOF) || len(stream.logs) != 0 {
		t.Fatalf("start during finite replay: retry=%v, error=%v, entries=%d", retry, err, len(stream.logs))
	}
	_, _ = ls.followLogs(t.Context(), stream)
	if len(stream.logs) != 1 || stream.logs[0].Message != firstPart+"continued" {
		t.Fatalf("received %d log records after continuing a partial line; want one complete record", len(stream.logs))
	}
}

func TestLogStreamerDockerRecordLimitAndContinuation(t *testing.T) {
	const stamp = "2026-01-01T12:00:00.123456789Z "
	const size, fragmentSize = 1 << 20, 16 << 10
	for _, tty := range []bool{true, false} {
		t.Run(fmt.Sprintf("tty=%t", tty), func(t *testing.T) {
			nearLimit := strings.Repeat("x", size-16)
			fragmented := strings.Repeat("abc", fragmentSize/3) + stamp + "application content"
			ls := testDockerLogStreamer(t, tty, nil, func(w http.ResponseWriter, _ *http.Request) {
				// Bytes attributed to a framing prefix must not consume the payload limit.
				writeTestDockerLog(t, w, tty, stamp+nearLimit+"\n")
				for _, line := range []string{fragmented, strings.Repeat("x", size+1)} {
					for len(line) > fragmentSize {
						writeTestDockerLog(t, w, tty, stamp+line[:fragmentSize])
						line = line[fragmentSize:]
					}
					writeTestDockerLog(t, w, tty, stamp+line+"\n")
				}
				writeTestDockerLog(t, w, tty, stamp+"after the oversized message\n")
			})
			stream := &ContainerLogStream{containerID: "game", maxEntries: 10, historyReady: true}
			if retry, err := ls.followLogs(t.Context(), stream); !retry || !errors.Is(err, io.EOF) {
				t.Fatalf("complete follow ended with retry=%v, error=%v", retry, err)
			}
			if got := logMessages(stream.logs); !slices.Equal(got, []string{nearLimit, fragmented, "after the oversized message"}) {
				var lengths []int
				for _, line := range got {
					lengths = append(lengths, len(line))
				}
				t.Fatalf("lengths %v, want [%d %d 27] with untouched payload", lengths, len(nearLimit), len(fragmented))
			}
			if stream.lastTimestampCount != 4 {
				t.Fatalf("replay boundary consumed %d records, want 4", stream.lastTimestampCount)
			}
		})
	}
}

func TestLogStreamerTerminalFailureRemainsUnavailable(t *testing.T) {
	ls := testDockerLogStreamer(t, true, nil, http.NotFound)
	const id = "game"
	if err := ls.StartStreaming(id); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ls.StopStreaming(id) })
	unavailable, changed := ls.WatchAvailability(id)
	if !unavailable {
		select {
		case <-changed:
		case <-time.After(time.Second):
			t.Fatal("terminal failure did not notify the console")
		}
	}
	if unavailable, _ := ls.WatchAvailability(id); !unavailable {
		t.Fatal("a missing Docker log source was presented as available")
	}
}

func logMessages(entries []*v1.LogEntry) []string {
	messages := make([]string, 0, len(entries))
	for _, entry := range entries {
		messages = append(messages, entry.GetMessage())
	}
	return messages
}

func testDockerLogStreamer(t *testing.T, tty bool, stopped *atomic.Bool, logs http.HandlerFunc) *LogStreamer {
	t.Helper()
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		running := stopped == nil || !stopped.Load()
		switch {
		case strings.HasSuffix(r.URL.Path, "/json"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"Config":{"Tty":%t},"State":{"Running":%t}}`, tty, running)
		case strings.HasSuffix(r.URL.Path, "/logs"):
			if r.URL.Query().Get("timestamps") != "1" || (r.URL.Query().Get("follow") == "1" && !running) {
				http.Error(w, "unexpected logs query", http.StatusBadRequest)
				return
			}
			logs(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(api.Close)
	dock, err := client.New(client.WithHost(api.URL), client.WithAPIVersion("1.45"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dock.Close() })
	return NewLogStreamer(dock, nil, 10)
}

func testDockerLogFrame(tty bool, text string) []byte {
	if tty {
		return []byte(text)
	}
	var header [8]byte
	header[0] = 1
	binary.BigEndian.PutUint32(header[4:], uint32(len(text)))
	return append(header[:], text...)
}

func writeTestDockerLog(t *testing.T, w io.Writer, tty bool, text string) {
	t.Helper()
	if _, err := w.Write(testDockerLogFrame(tty, text)); err != nil {
		t.Error(err)
	}
}

func TestLogStreamer_StopStreaming_FreesMemory(t *testing.T) {
	log := New()
	ls := NewLogStreamer(nil, log, 100)

	containerID := "test-container-1"
	// Manually create a stream with logs
	stream := &ContainerLogStream{
		containerID: containerID,
		logs: []*v1.LogEntry{
			{Message: "entry 1", Timestamp: timestamppb.Now()},
			{Message: "entry 2", Timestamp: timestamppb.Now()},
		},
		maxEntries: 100,
		active:     true,
	}
	ls.streams[containerID] = stream

	if len(ls.GetLogs(containerID, 0)) != 2 {
		t.Fatalf("expected 2 log entries before StopStreaming")
	}

	// Stop streaming
	ls.StopStreaming(containerID)

	// Stream should be removed from ls.streams and logs freed
	if len(ls.GetLogs(containerID, 0)) != 0 {
		t.Errorf("expected 0 log entries after StopStreaming")
	}

	ls.mu.RLock()
	_, exists := ls.streams[containerID]
	ls.mu.RUnlock()

	if exists {
		t.Errorf("expected stream to be deleted from ls.streams")
	}
	if stream.logs != nil {
		t.Errorf("expected stream.logs to be nil after StopStreaming")
	}
}

func TestLogStreamer_RemoveContainer_CleansSubscribers(t *testing.T) {
	log := New()
	ls := NewLogStreamer(nil, log, 100)

	containerID := "test-container-2"
	subCh := ls.Subscribe(containerID)

	// Verify subscriber exists
	ls.subMu.RLock()
	subs, ok := ls.subscribers[containerID]
	ls.subMu.RUnlock()
	if !ok || len(subs) != 1 {
		t.Fatalf("expected 1 subscriber registered")
	}

	// Remove container
	ls.RemoveContainer(containerID)

	// Subscriber map should be removed
	ls.subMu.RLock()
	_, ok = ls.subscribers[containerID]
	ls.subMu.RUnlock()
	if ok {
		t.Errorf("expected subscribers to be deleted for container")
	}

	// Channel should be closed
	select {
	case _, open := <-subCh:
		if open {
			t.Errorf("expected subCh to be closed, but received value")
		}
	default:
		// Try reading with timeout
		select {
		case _, open := <-subCh:
			if open {
				t.Errorf("expected subCh to be closed")
			}
		case <-time.After(100 * time.Millisecond):
			t.Errorf("timed out waiting for subCh closure")
		}
	}
}

func TestLogStreamer_ClearLogs(t *testing.T) {
	log := New()
	ls := NewLogStreamer(nil, log, 100)

	containerID := "test-container-3"
	stream := &ContainerLogStream{
		containerID: containerID,
		logs: []*v1.LogEntry{
			{Message: "log 1", Timestamp: timestamppb.Now()},
		},
		maxEntries: 100,
		active:     true,
	}
	ls.streams[containerID] = stream

	ls.ClearLogs(containerID)

	if stream.logs != nil {
		t.Errorf("expected stream.logs to be nil after ClearLogs, got len %d", len(stream.logs))
	}
}

func TestLogStreamer_MigrateSubscribers(t *testing.T) {
	log := New()
	ls := NewLogStreamer(nil, log, 100)

	oldID := "old-container"
	newID := "new-container"

	ch := ls.Subscribe(oldID)

	ls.MigrateSubscribers(oldID, newID)

	ls.subMu.RLock()
	_, oldExists := ls.subscribers[oldID]
	newSubs, newExists := ls.subscribers[newID]
	ls.subMu.RUnlock()

	if oldExists {
		t.Errorf("expected old container subscribers to be deleted")
	}
	if !newExists || !newSubs[ch] {
		t.Errorf("expected subscriber channel to be migrated to new container")
	}
}

func TestLogStreamer_UnsubscribeAfterMigrationResolvesAlias(t *testing.T) {
	log := New()
	ls := NewLogStreamer(nil, log, 100)

	const oldID, newID = "old-container", "new-container"
	ch := ls.Subscribe(oldID)
	ls.MigrateSubscribers(oldID, newID)

	// A client that subscribed before the recreation still holds the old
	// container ID. Unsubscribing must follow the alias, find the channel and
	// close it rather than leaking it (MINE-108).
	ls.Unsubscribe(oldID, ch)

	select {
	case _, open := <-ch:
		if open {
			t.Fatalf("channel should have been closed by Unsubscribe")
		}
	case <-time.After(200 * time.Millisecond):
		t.Fatalf("timed out waiting for the migrated channel to close")
	}

	ls.subMu.RLock()
	_, newExists := ls.subscribers[newID]
	ls.subMu.RUnlock()
	if newExists {
		t.Errorf("expected the emptied subscriber set to be removed")
	}
}

func TestLogStreamer_MigrationChainResolves(t *testing.T) {
	log := New()
	ls := NewLogStreamer(nil, log, 100)

	const first, second, third = "c1", "c2", "c3"
	ch := ls.Subscribe(first)
	ls.MigrateSubscribers(first, second)
	ls.MigrateSubscribers(second, third)

	// Unsubscribing with the very first ID must still resolve through the chain.
	ls.Unsubscribe(first, ch)

	select {
	case _, open := <-ch:
		if open {
			t.Fatalf("channel should have been closed through the alias chain")
		}
	case <-time.After(200 * time.Millisecond):
		t.Fatalf("timed out waiting for the chained channel to close")
	}
}

func TestLogStreamer_RemoveContainerDropsAliases(t *testing.T) {
	log := New()
	ls := NewLogStreamer(nil, log, 100)

	const oldID, newID = "old-container", "new-container"
	ls.MigrateSubscribers(oldID, newID)
	ls.RemoveContainer(newID)

	ls.subMu.RLock()
	_, aliasExists := ls.containerAliases[oldID]
	ls.subMu.RUnlock()
	if aliasExists {
		t.Errorf("expected aliases pointing at a removed container to be dropped")
	}
}
