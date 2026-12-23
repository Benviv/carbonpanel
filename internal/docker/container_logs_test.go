// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package docker

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/client"
)

// logFrame is one multiplexed Docker log frame fixture.
type logFrame struct {
	stream  stdcopy.StdType
	payload string
}

// capturingResponseWriter records the body bytes the fake daemon actually
// writes so the test can assert the wire format rather than merely the
// request the production code sent.
type capturingResponseWriter struct {
	http.ResponseWriter
	mu   sync.Mutex
	body bytes.Buffer
}

func (w *capturingResponseWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	_, _ = w.body.Write(p)
	w.mu.Unlock()
	return w.ResponseWriter.Write(p)
}

func (w *capturingResponseWriter) bytes() []byte {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]byte(nil), w.body.Bytes()...)
}

// logDecoderTransport wraps the /logs response body so reads can be inspected.
// Seeing the shared logger decoder on the read stack proves the production path
// goes through logger.CopyDockerLogs; a revert to stdcopy.StdCopy bypasses it
// and leaves the flag unset.
type logDecoderTransport struct {
	base http.RoundTripper
	used atomic.Bool
}

func (t *logDecoderTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	if strings.HasSuffix(req.URL.Path, "/logs") {
		resp.Body = &logDecoderBody{ReadCloser: resp.Body, transport: t}
	}
	return resp, nil
}

type logDecoderBody struct {
	io.ReadCloser
	transport *logDecoderTransport
}

func (b *logDecoderBody) Read(p []byte) (int, error) {
	if stackUsesLoggerDecoder() {
		b.transport.used.Store(true)
	}
	return b.ReadCloser.Read(p)
}

// stackUsesLoggerDecoder reports whether logger.CopyDockerLogs is an active
// frame (including inlined frames) on the current call stack.
func stackUsesLoggerDecoder() bool {
	pcs := make([]uintptr, 64)
	n := runtime.Callers(2, pcs)
	frames := runtime.CallersFrames(pcs[:n])
	for {
		frame, more := frames.Next()
		if strings.HasSuffix(frame.Function, "/pkg/logger.CopyDockerLogs") {
			return true
		}
		if !more {
			return false
		}
	}
}

// assertMultiplexedFrames decodes the standard 8-byte Docker stream header
// (stream byte, three zero bytes, big-endian uint32 payload length) and checks
// every frame against the fixture.
func assertMultiplexedFrames(t *testing.T, got []byte, want []logFrame) {
	t.Helper()
	offset := 0
	for i, frame := range want {
		if len(got)-offset < 8 {
			t.Fatalf("frame %d: %d trailing bytes, want an 8-byte header", i, len(got)-offset)
		}
		header := got[offset : offset+8]
		if header[0] != byte(frame.stream) {
			t.Errorf("frame %d stream = %d, want %d (stdout=%d stderr=%d)", i, header[0], byte(frame.stream), stdcopy.Stdout, stdcopy.Stderr)
		}
		if header[1] != 0 || header[2] != 0 || header[3] != 0 {
			t.Errorf("frame %d reserved header bytes = % x, want 00 00 00", i, header[1:4])
		}
		length := binary.BigEndian.Uint32(header[4:8])
		offset += 8
		if int(length) != len(frame.payload) {
			t.Fatalf("frame %d payload length = %d, want %d", i, length, len(frame.payload))
		}
		if len(got)-offset < int(length) {
			t.Fatalf("frame %d: %d payload bytes available, want %d", i, len(got)-offset, length)
		}
		if payload := string(got[offset : offset+int(length)]); payload != frame.payload {
			t.Errorf("frame %d payload = %q, want %q", i, payload, frame.payload)
		}
		offset += int(length)
	}
	if offset != len(got) {
		t.Errorf("unexpected %d trailing bytes after %d frames", len(got)-offset, len(want))
	}
}

func TestTailContainerLogsPreservesTimeline(t *testing.T) {
	want := []string{
		"2026-01-01T00:00:01Z starting",
		"2026-01-01T00:00:02Z warning",
		"2026-01-01T00:00:03Z stopped",
	}
	frames := []logFrame{
		{stdcopy.Stdout, want[0] + "\n"},
		{stdcopy.Stderr, want[1] + "\r\n"},
		{stdcopy.Stdout, want[2]},
	}
	var multiplexed bytes.Buffer
	for _, frame := range frames {
		writeExecFrame(t, &multiplexed, frame.stream, frame.payload)
	}

	for _, tc := range []struct {
		name        string
		tty         bool
		wire        []byte
		multiplexed bool
	}{
		{"multiplexed stdout and stderr", false, multiplexed.Bytes(), true},
		{"raw TTY", true, []byte(strings.Join(want, "\r\n")), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			written := make(chan []byte, 1)
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/_ping":
					w.Header().Set("API-Version", "1.45")
				case "/v1.45/containers/game/json":
					w.Header().Set("Content-Type", "application/json")
					_, _ = fmt.Fprintf(w, `{"Config":{"Tty":%t}}`, tc.tty)
				case "/v1.45/containers/game/logs":
					query := r.URL.Query()
					if query.Get("stdout") != "1" || query.Get("stderr") != "1" || query.Get("timestamps") != "1" || query.Get("tail") != "3" || query.Get("follow") == "1" {
						t.Errorf("unexpected one-shot log request: %v", query)
					}
					recorder := &capturingResponseWriter{ResponseWriter: w}
					_, _ = recorder.Write(tc.wire)
					select {
					case written <- recorder.bytes():
					default:
						t.Error("fake daemon received more than one log request")
					}
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(api.Close)

			baseTransport := http.DefaultTransport.(*http.Transport).Clone()
			baseTransport.Proxy = nil
			transport := &logDecoderTransport{base: baseTransport}
			sdk, err := NewAPIClient(
				client.WithHost(fakeDockerHost(t, api)),
				client.WithHTTPClient(&http.Client{Transport: transport}),
			)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = sdk.Close() })

			c := &Client{docker: sdk}
			got, err := c.TailContainerLogs(t.Context(), "game", 3)
			if err != nil || !slices.Equal(got, want) {
				t.Fatalf("TailContainerLogs = %q, %v; want %q", got, err, want)
			}

			gotWire := <-written
			if !bytes.Equal(gotWire, tc.wire) {
				t.Fatalf("fake daemon wrote % x, want % x", gotWire, tc.wire)
			}
			if tc.multiplexed {
				assertMultiplexedFrames(t, gotWire, frames)
				if !transport.used.Load() {
					t.Fatal("log read never entered logger.CopyDockerLogs; a revert to stdcopy.StdCopy bypasses the shared decoder")
				}
			}
		})
	}
}
