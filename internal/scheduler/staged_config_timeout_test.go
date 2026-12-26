// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package scheduler

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestStagedConfigSweepContextIsBoundedAndCancelsOnShutdown(t *testing.T) {
	s := &Scheduler{shutDown: make(chan struct{})}

	ctx, cancel := s.stagedConfigSweepContext()
	defer cancel()

	deadline, ok := ctx.Deadline()
	require.True(t, ok, "sweep context must carry a deadline")
	remaining := time.Until(deadline)
	require.Greater(t, remaining, time.Duration(0))
	require.LessOrEqual(t, remaining, stagedConfigSweepTimeout)

	close(s.shutDown)
	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("sweep context did not cancel when shutdown began")
	}
}
