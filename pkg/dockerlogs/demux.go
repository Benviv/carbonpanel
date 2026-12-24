// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

// Package dockerlogs decodes non-TTY Docker log streams independently of Panel's RPC types.
package dockerlogs

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

const (
	frameHeaderLen = 8

	streamStdin     byte = 0
	streamStdout    byte = 1
	streamStderr    byte = 2
	streamSystemErr byte = 3

	// MaxFrameBytes caps the declared payload length of a single Docker log frame
	// so a corrupt or hostile header cannot trigger unbounded allocation or copies.
	MaxFrameBytes uint32 = 16 << 20

	maxSystemErrBytes = 64 << 10
	copyBufBytes      = 32 << 10
)

// CopyDockerLogs writes each frame's payload to its stdout or stderr writer.
// On success it returns the number of payload bytes copied. Pass the same writer
// twice to retain frame order.
//
// Frames are decoded incrementally with a fixed buffer and bounded by
// MaxFrameBytes. Truncated frame headers or payloads return io.ErrUnexpectedEOF.
func CopyDockerLogs(stdout, stderr io.Writer, src io.Reader) (int64, error) {
	var (
		header  [frameHeaderLen]byte
		copyBuf = make([]byte, copyBufBytes)
		written int64
	)

	for {
		_, err := io.ReadFull(src, header[:])
		if errors.Is(err, io.EOF) {
			return written, nil
		}
		if err != nil {
			return written, err
		}

		stream := header[0]
		frameSize := binary.BigEndian.Uint32(header[4:])
		if frameSize > MaxFrameBytes {
			return written, fmt.Errorf("docker log frame size %d exceeds limit %d", frameSize, MaxFrameBytes)
		}

		var out io.Writer
		switch stream {
		case streamStdin, streamStdout:
			out = stdout
		case streamStderr:
			out = stderr
		case streamSystemErr:
			if frameSize > maxSystemErrBytes {
				return written, fmt.Errorf("docker log system error frame size %d exceeds limit %d", frameSize, maxSystemErrBytes)
			}
			var msg bytes.Buffer
			if _, err := io.CopyBuffer(&msg, io.LimitReader(src, int64(frameSize)), copyBuf); err != nil {
				return written, err
			}
			if msg.Len() != int(frameSize) {
				return written, io.ErrUnexpectedEOF
			}
			return written, fmt.Errorf("error from daemon in stream: %s", msg.String())
		default:
			return written, fmt.Errorf("unrecognized stream: %d", stream)
		}

		if frameSize == 0 {
			continue
		}
		n, err := io.CopyBuffer(out, io.LimitReader(src, int64(frameSize)), copyBuf)
		written += n
		if err != nil {
			return written, err
		}
		if n != int64(frameSize) {
			return written, io.ErrUnexpectedEOF
		}
	}
}
