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

type dockerLogRecord struct {
	message   string
	timestamp time.Time
	oversized bool
	partial   []byte
}

// readDockerLogRecords uses only bounded space per logical line. Complete
// oversized lines still reach the cursor, which must advance beyond them.
// A clean finite response establishes the exact bytes of its last partial
// record. On replay those bytes can precede a new timestamp without a newline.
func readDockerLogRecords(src io.Reader, follow bool, replayPartial func() []byte, record func(dockerLogRecord) error) (time.Time, error) {
	reader := bufio.NewReader(src)
	var line []byte
	oversized := false
	emit := func(raw []byte, oversized, partial bool) error {
		var entry dockerLogRecord
		if partial && !oversized {
			// dockerLogPayload compacts json-file continuations in place.
			entry.partial = bytes.Clone(raw)
		}
		payload, timestamp := dockerLogPayload(raw)
		entry.timestamp = timestamp
		entry.oversized = oversized || len(payload) > maxLogPayload
		if !entry.oversized {
			entry.message = string(payload)
		}
		return record(entry)
	}
	for {
		part, err := reader.ReadSlice('\n')
		terminated := err == nil
		if terminated {
			part = part[:len(part)-1]
		}
		if !oversized {
			// Reserve enough room to recognize a new timestamp after a known
			// finite prefix even if that old record was near the size limit.
			limit := maxLogRecord + maxTimestampSize
			kept := min(len(part), limit-len(line))
			line = append(line, part[:kept]...)
			if prefix := replayPartial(); len(prefix) > 0 && len(line) > len(prefix) && bytes.HasPrefix(line, prefix) {
				_, previous := dockerLogTimestamp(prefix)
				_, next := dockerLogTimestamp(line[len(prefix):])
				if next.After(previous) {
					if err := emit(line[:len(prefix)], false, false); err != nil {
						return time.Time{}, err
					}
					line = append(line[:0], line[len(prefix):]...)
					rest := min(len(part)-kept, limit-len(line))
					line = append(line, part[kept:kept+rest]...)
					kept += rest
				}
			}
			oversized = kept < len(part)
		}
		if err == bufio.ErrBufferFull {
			continue
		}
		// A finite, clean replay may have a last line without a newline.
		// A follow or an interrupted response leaves it for inclusive replay.
		if terminated || (err == io.EOF && !follow && len(line) > 0) {
			if err := emit(line, oversized || len(line) > maxLogRecord, !terminated); err != nil {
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

func dockerLogTimestamp(line []byte) (int, time.Time) {
	end := bytes.IndexByte(line[:min(len(line), maxTimestampSize)], ' ')
	if end < 0 {
		return 0, time.Time{}
	}
	timestamp, err := time.Parse(time.RFC3339Nano, string(line[:end]))
	if err != nil {
		return 0, time.Time{}
	}
	return end + 1, timestamp
}

func dockerLogPayload(line []byte) ([]byte, time.Time) {
	start, timestamp := dockerLogTimestamp(line)
	if start == 0 {
		return line, time.Time{}
	}
	prefix := line[:start]
	payload := line[start:]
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
