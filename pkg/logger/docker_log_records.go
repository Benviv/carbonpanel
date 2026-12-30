// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package logger

import (
	"bufio"
	"bytes"
	"io"
	"time"
)

const (
	maxLogPayload = 1 << 20
	// Moby's json-file logger splits a logical line at 16 KiB and stamps
	// every fragment with the same timestamp. TTY mode has no frame headers.
	dockerLogFragment = 16 << 10
	maxTimestampSize  = len("2006-01-02T15:04:05.000000000+00:00 ")
	maxLogRecord      = maxLogPayload + maxTimestampSize*(1+maxLogPayload/dockerLogFragment)
)

// readDockerLogRecords uses only bounded space per logical line. Complete
// oversized lines still reach the cursor, which must advance beyond them.
// An incomplete final record can return its timestamp without being delivered.
func readDockerLogRecords(src io.Reader, follow bool, record func(string, time.Time, bool) error) (time.Time, error) {
	reader := bufio.NewReader(src)
	var line []byte
	oversized := false
	for {
		part, err := reader.ReadSlice('\n')
		terminated := err == nil
		if terminated {
			part = part[:len(part)-1]
		}
		if !oversized {
			kept := min(len(part), maxLogRecord-len(line))
			line = append(line, part[:kept]...)
			oversized = kept < len(part)
		}
		if err == bufio.ErrBufferFull {
			continue
		}
		// A finite, clean replay may have a last line without a newline.
		// A follow or an interrupted response leaves it for inclusive replay.
		if terminated || (err == io.EOF && !follow && len(line) > 0) {
			payload, timestamp := dockerLogPayload(line)
			oversized = oversized || len(payload) > maxLogPayload
			var message string
			if !oversized {
				message = string(payload)
			}
			if err := record(message, timestamp, oversized); err != nil {
				return time.Time{}, err
			}
			line = line[:0]
			oversized = false
		}
		if err != nil {
			_, incompleteTimestamp := dockerLogPayload(line)
			return incompleteTimestamp, err
		}
	}
}

func dockerLogPayload(line []byte) ([]byte, time.Time) {
	end := bytes.IndexByte(line[:min(len(line), maxTimestampSize)], ' ')
	if end < 0 {
		return line, time.Time{}
	}
	timestamp, err := time.Parse(time.RFC3339Nano, string(line[:end]))
	if err != nil {
		return line, time.Time{}
	}
	prefix := line[:end+1]
	payload := line[end+1:]
	read, written := dockerLogFragment, dockerLogFragment
	for read < len(payload) && bytes.HasPrefix(payload[read:], prefix) {
		read += len(prefix)
		fragment := min(dockerLogFragment, len(payload)-read)
		copy(payload[written:], payload[read:read+fragment])
		read += fragment
		written += fragment
	}
	if read != written {
		written += copy(payload[written:], payload[read:])
		payload = payload[:written]
	}
	return payload, timestamp
}
