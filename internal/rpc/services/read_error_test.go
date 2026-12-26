// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package services

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/pkg/logger"
)

// TestRowReadError covers the mapping without a handler, for a row other than
// the server, and for errors that wrap the one the store returned.
func TestRowReadError(t *testing.T) {
	cases := []struct {
		name string
		// over is how the context of the read has ended, if it has.
		over     error
		err      error
		wantCode connect.Code
		wantText string
		wantLog  string
	}{
		{name: "missing row", err: gorm.ErrRecordNotFound, wantCode: connect.CodeNotFound, wantText: "listener is gone"},
		{name: "missing server", err: fmt.Errorf("load: %w", storage.ErrServerNotFound), wantCode: connect.CodeNotFound, wantText: "listener is gone"},
		{name: "cancelled", err: fmt.Errorf("query: %w", context.Canceled), wantCode: connect.CodeCanceled, wantText: "query: context canceled"},
		{name: "deadline exceeded", err: fmt.Errorf("query: %w", context.DeadlineExceeded), wantCode: connect.CodeDeadlineExceeded, wantText: "query: context deadline exceeded"},
		// The driver's own error for a query that its context cut short.
		{name: "interrupted by a cancelled context", over: context.Canceled, err: errors.New("interrupted (9)"), wantCode: connect.CodeCanceled, wantText: "context canceled"},
		{name: "interrupted by an expired deadline", over: context.DeadlineExceeded, err: errors.New("interrupted (9)"), wantCode: connect.CodeDeadlineExceeded, wantText: "context deadline exceeded"},
		{
			name: "database error", err: errors.New("disk I/O error"), wantCode: connect.CodeInternal,
			wantText: "failed to get proxy listener", wantLog: "ERROR: Failed to get proxy listener: disk I/O error",
		},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			log := logger.New()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			switch tt.over {
			case context.Canceled:
				cancel()
			case context.DeadlineExceeded:
				ctx, cancel = context.WithDeadline(context.Background(), time.Now().Add(-time.Minute))
				defer cancel()
			}

			err := rowReadError(ctx, log, tt.err, "proxy listener", "listener is gone")
			var rpcErr *connect.Error
			require.ErrorAs(t, err, &rpcErr)
			assert.Equal(t, tt.wantCode, rpcErr.Code())
			assert.Equal(t, tt.wantText, rpcErr.Message())
			lines := log.GetRecentLogs()
			if tt.wantLog == "" {
				assert.Empty(t, lines)
			} else {
				require.Len(t, lines, 1)
				assert.Contains(t, lines[0], tt.wantLog)
			}

			// A service built without a logger answers the same and logs nothing.
			err = rowReadError(ctx, nil, tt.err, "proxy listener", "listener is gone")
			require.ErrorAs(t, err, &rpcErr)
			assert.Equal(t, tt.wantCode, rpcErr.Code())
			assert.Equal(t, tt.wantText, rpcErr.Message())
		})
	}
}
