// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package logger

import (
	"runtime"
	"slices"
	"testing"
	"time"

	v1 "github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1"
	"google.golang.org/protobuf/proto"
)

func TestRetainedConsoleSnapshotCanEncodeByteOrientedOutput(t *testing.T) {
	ls := NewLogStreamer(nil, nil, 3)
	const id = "game"
	ch, _, _ := ls.SubscribeWithOverflow(id)
	defer ls.Unsubscribe(id, ch)
	ls.AddCommandEntry(id, "command\xff", time.Time{})
	ls.AddCommandOutput(id, "output\xff", true, time.Time{})
	if err := ls.publishDockerRecord(t.Context(), ls.streams[id], dockerLogRecord{message: "log\xff"}); err != nil {
		t.Fatal(err)
	}
	logs, ok := ls.ResyncSubscriber(id, ch, 3)
	if !ok || len(logs) != 3 {
		t.Fatalf("missing retained console entries: %v", logs)
	}
	if _, err := proto.Marshal(&v1.LogsMessage{Logs: logs}); err != nil {
		t.Fatalf("retained text does not encode as a console snapshot: %v", err)
	}
	if logs[2].GetMessage() != "log\uFFFD" {
		t.Fatalf("invalid Docker byte did not retain a visible replacement: %q", logs[2].GetMessage())
	}
}

func TestConsoleSubscribeReturnsAlreadyMigratedOwner(t *testing.T) {
	ls := NewLogStreamer(nil, nil, 2)
	const oldID, newID = "old-container", "replacement"
	ls.AddCommandEntry(oldID, "old history", time.Time{})
	ls.AddCommandEntry(newID, "replacement history", time.Time{})
	ls.MigrateSubscribers(oldID, newID)
	ch, _, owner := ls.SubscribeWithOverflow(oldID)
	defer ls.Unsubscribe(oldID, ch)
	if owner != newID {
		t.Fatalf("registered against stale owner %q", owner)
	}
	if logs, ok := ls.ResyncSubscriber(oldID, ch, 1); ok || len(logs) != 0 {
		t.Fatalf("stale owner authorized a snapshot: %v", logs)
	}
	if logs, ok := ls.ResyncSubscriber(newID, ch, 1); !ok || len(logs) != 1 || logs[0].GetMessage() != "\u001b[0mreplacement history" {
		t.Fatalf("new owner did not have the registered queue: %v", logs)
	}
}

func TestResyncCannotPassAnAppendWaitingToBroadcast(t *testing.T) {
	ls := NewLogStreamer(nil, nil, 2)
	const id = "game"
	ls.AddCommandEntry(id, "seed", time.Time{})
	stream := ls.streams[id]
	ch, _, _ := ls.SubscribeWithOverflow(id)
	defer ls.Unsubscribe(id, ch)

	// Pause broadcast at the subscriber lock after the Docker publisher has
	// reached the retained buffer. A resync must not cross that half-append.
	ls.subMu.Lock()
	published := make(chan error, 1)
	go func() {
		published <- ls.publishDockerRecord(t.Context(), stream, dockerLogRecord{message: "in flight"})
	}()
	deadline := time.Now().Add(2 * time.Second)
	for stream.mu.TryRLock() {
		stream.mu.RUnlock()
		if time.Now().After(deadline) {
			ls.subMu.Unlock()
			t.Fatal("publisher did not hold the buffer lock while awaiting broadcast")
		}
		runtime.Gosched()
	}
	result := make(chan []string, 1)
	go func() {
		logs, ok := ls.ResyncSubscriber(id, ch, 2)
		var messages []string
		if ok {
			for _, log := range logs {
				messages = append(messages, log.GetMessage())
			}
		}
		result <- messages
	}()
	ls.subMu.Unlock()
	select {
	case err := <-published:
		if err != nil {
			t.Fatal(err)
		}
	case <-t.Context().Done():
		t.Fatal("publisher did not finish")
	case <-time.After(2 * time.Second):
		t.Fatal("publisher did not finish after releasing the subscriber lock")
	}
	select {
	case messages := <-result:
		if !slices.Equal(messages, []string{"\u001b[0mseed", "in flight"}) || len(ch) != 0 {
			t.Fatalf("overlapping resync returned %q with %d undrained entries", messages, len(ch))
		}
	case <-time.After(2 * time.Second):
		t.Fatal("resync lock order stalled publication")
	}
}
