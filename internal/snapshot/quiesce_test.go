// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package snapshot

import (
	"context"
	"testing"

	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/pkg/logger"
)

type countingSender struct{ commands int }

func (s *countingSender) SendCommand(context.Context, string, string) (string, error) {
	s.commands++
	return "", nil
}

// TestQuiesceWorldClaimsAStopOnlyForAServerThatIsDown: an archive of a server
// that is up, or may be, and whose world was not flushed is not verified.
func TestQuiesceWorldClaimsAStopOnlyForAServerThatIsDown(t *testing.T) {
	for _, tc := range []struct {
		name        string
		status      storage.ServerStatus
		noContainer bool
		noSender    bool
		want        Consistency
		commands    int
	}{
		{name: "running", status: storage.StatusRunning, want: ConsistencyVerifiedQuiesced, commands: 3},
		{name: "running, no way to send commands", status: storage.StatusRunning, noSender: true, want: ConsistencyCrashConsistent},
		{name: "starting", status: storage.StatusStarting, want: ConsistencyCrashConsistent},
		{name: "unhealthy", status: storage.StatusUnhealthy, want: ConsistencyCrashConsistent},
		{name: "paused", status: storage.StatusPaused, want: ConsistencyCrashConsistent},
		{name: "stopping", status: storage.StatusStopping, want: ConsistencyCrashConsistent},
		{name: "failed", status: storage.StatusError, want: ConsistencyCrashConsistent},
		{name: "stopped", status: storage.StatusStopped, want: ConsistencyVerifiedStopped},
		{name: "stopped, no way to send commands", status: storage.StatusStopped, noSender: true, want: ConsistencyVerifiedStopped},
		{name: "in deep sleep", status: storage.StatusDeepSleep, want: ConsistencyVerifiedStopped},
		{name: "failed, without a container", status: storage.StatusError, noContainer: true, want: ConsistencyVerifiedStopped},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := &storage.Server{ID: "srv-1", Name: "server", Status: tc.status, ContainerID: "c-1"}
			if tc.noContainer {
				server.ContainerID = ""
			}
			counter := &countingSender{}
			var sender CommandSender = counter
			if tc.noSender {
				sender = nil
			}
			resume, level := QuiesceWorld(context.Background(), sender, logger.New(), server)
			if err := resume(); err != nil {
				t.Fatal(err)
			}
			if level != tc.want {
				t.Errorf("level = %q, want %q", level, tc.want)
			}
			if counter.commands != tc.commands {
				t.Errorf("%d commands were sent, want %d", counter.commands, tc.commands)
			}
		})
	}
}
