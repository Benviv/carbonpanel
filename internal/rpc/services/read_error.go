// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package services

import (
	"context"
	"errors"
	"fmt"

	"connectrpc.com/connect"

	"github.com/athNdev/carbon-panel/pkg/logger"
)

// rowReadError maps a failed read of one row by ID, for any service in this
// package. It maps as ProxyService.readError does, and also asks the context:
// a missing row is NotFound with the handler's own text, and a finished
// context keeps its own code, as in notFoundOrInternal. Any other failure is
// logged here with its cause and reported as a failed read without it.
func rowReadError(ctx context.Context, log *logger.Logger, err error, what, notFound string) error {
	if isRecordNotFound(err) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return notFoundOrInternal(err, notFound)
	}
	// The database driver reports a query that its context cut short with an
	// error of its own, so ask the context too.
	if ctxErr := ctx.Err(); ctxErr != nil {
		return notFoundOrInternal(ctxErr, notFound)
	}
	if log != nil {
		log.Error("Failed to get %s: %v", what, err)
	}
	return connect.NewError(connect.CodeInternal, fmt.Errorf("failed to get %s", what))
}

// serverReadError is rowReadError for the server row, with the text that the
// handlers of this package give a missing server.
func serverReadError(ctx context.Context, log *logger.Logger, err error) error {
	return rowReadError(ctx, log, err, "server", "server not found")
}
