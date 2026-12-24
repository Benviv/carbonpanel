// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package dockerlogs_test

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"os/exec"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/athNdev/carbon-panel/pkg/dockerlogs"
)

func TestCopyDockerLogs(t *testing.T) {
	var frames bytes.Buffer
	for _, frame := range []struct {
		stream byte
		text   string
	}{{0, "in:"}, {1, "par"}, {2, "warn\n"}, {1, ""}, {1, "tial"}} {
		writeFrame(&frames, frame.stream, frame.text)
	}

	var out, errs bytes.Buffer
	n, err := dockerlogs.CopyDockerLogs(&out, &errs, iotest.OneByteReader(&frames))
	if err != nil || n != 15 || out.String() != "in:partial" || errs.String() != "warn\n" {
		t.Fatalf("CopyDockerLogs = %d bytes, stdout %q, stderr %q, error %v", n, &out, &errs, err)
	}

	readErr := errors.New("read interrupted")
	if _, err := dockerlogs.CopyDockerLogs(io.Discard, io.Discard, iotest.ErrReader(readErr)); !errors.Is(err, readErr) {
		t.Fatalf("CopyDockerLogs error = %v, want %v", err, readErr)
	}
}

func TestCopyDockerLogsRejectsInvalidAndTruncatedFrames(t *testing.T) {
	t.Run("oversized header rejected without allocation", func(t *testing.T) {
		var header [8]byte
		header[0] = 1
		binary.BigEndian.PutUint32(header[4:], 0xFFFFFFFF)

		n, err := dockerlogs.CopyDockerLogs(io.Discard, io.Discard, bytes.NewReader(header[:]))
		if err == nil || !strings.Contains(err.Error(), "exceeds limit") || n != 0 {
			t.Fatalf("CopyDockerLogs = (%d, %v), want size-limit error with 0 bytes", n, err)
		}
	})

	t.Run("truncated header returns unexpected EOF", func(t *testing.T) {
		n, err := dockerlogs.CopyDockerLogs(io.Discard, io.Discard, bytes.NewReader([]byte{1, 0, 0, 0}))
		if !errors.Is(err, io.ErrUnexpectedEOF) || n != 0 {
			t.Fatalf("CopyDockerLogs = (%d, %v), want (0, io.ErrUnexpectedEOF)", n, err)
		}
	})

	t.Run("truncated payload returns unexpected EOF", func(t *testing.T) {
		var header [8]byte
		header[0] = 1
		binary.BigEndian.PutUint32(header[4:], 10)
		src := append(header[:], "abc"...)

		var out bytes.Buffer
		n, err := dockerlogs.CopyDockerLogs(&out, io.Discard, bytes.NewReader(src))
		if !errors.Is(err, io.ErrUnexpectedEOF) || n != 3 || out.String() != "abc" {
			t.Fatalf("CopyDockerLogs = (%d, %q, %v), want (3, %q, io.ErrUnexpectedEOF)", n, out.String(), err, "abc")
		}
	})

	t.Run("unknown stream rejected", func(t *testing.T) {
		var buf bytes.Buffer
		writeFrame(&buf, 4, "bad")

		n, err := dockerlogs.CopyDockerLogs(io.Discard, io.Discard, &buf)
		if err == nil || !strings.Contains(err.Error(), "unrecognized stream: 4") || n != 0 {
			t.Fatalf("CopyDockerLogs = (%d, %v), want unrecognized stream error with 0 bytes", n, err)
		}
	})

	t.Run("system error stream returns daemon error", func(t *testing.T) {
		var buf bytes.Buffer
		writeFrame(&buf, 1, "ok")
		writeFrame(&buf, 3, "daemon boom")

		var out bytes.Buffer
		n, err := dockerlogs.CopyDockerLogs(&out, io.Discard, &buf)
		if err == nil || !strings.Contains(err.Error(), "daemon boom") || n != 2 || out.String() != "ok" {
			t.Fatalf("CopyDockerLogs = (%d, %q, %v), want (2, %q, daemon boom)", n, out.String(), err, "ok")
		}
	})

	t.Run("oversized system error rejected", func(t *testing.T) {
		var header [8]byte
		header[0] = 3
		binary.BigEndian.PutUint32(header[4:], 64<<10+1)

		n, err := dockerlogs.CopyDockerLogs(io.Discard, io.Discard, bytes.NewReader(header[:]))
		if err == nil || !strings.Contains(err.Error(), "exceeds limit") || n != 0 {
			t.Fatalf("CopyDockerLogs = (%d, %v), want system error size-limit error with 0 bytes", n, err)
		}
	})

	t.Run("truncated system error returns unexpected EOF", func(t *testing.T) {
		var header [8]byte
		header[0] = 3
		binary.BigEndian.PutUint32(header[4:], 10)
		src := append(header[:], "hi"...)

		n, err := dockerlogs.CopyDockerLogs(io.Discard, io.Discard, bytes.NewReader(src))
		if !errors.Is(err, io.ErrUnexpectedEOF) || n != 0 {
			t.Fatalf("CopyDockerLogs = (%d, %v), want (0, io.ErrUnexpectedEOF)", n, err)
		}
	})
}

func writeFrame(buf *bytes.Buffer, stream byte, text string) {
	header := [8]byte{stream}
	binary.BigEndian.PutUint32(header[4:], uint32(len(text)))
	buf.Write(header[:])
	buf.WriteString(text)
}

func TestPublicPrimitiveDependencies(t *testing.T) {
	const panel = "github.com/athNdev/carbon-panel/pkg/"
	deps, err := exec.Command("go", "list", "-deps", panel+"dockerlogs", panel+"files").CombinedOutput()
	if err != nil {
		t.Fatalf("go list -deps: %v\n%s", err, deps)
	}
	for _, dep := range strings.Fields(string(deps)) {
		if dep == panel+"proto" || strings.HasPrefix(dep, panel+"proto/") {
			t.Fatalf("public file and log primitives depend on %s", dep)
		}
	}
}
