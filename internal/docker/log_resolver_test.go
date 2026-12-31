// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package docker

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/athNdev/carbon-panel/internal/db"
)

type logLookupFunc func(context.Context, string) (*db.Server, error)

func (fn logLookupFunc) GetServerByContainerID(ctx context.Context, id string) (*db.Server, error) {
	return fn(ctx, id)
}

func TestResolveLogClientKeepsLookupFailureDistinctFromAbsentContainer(t *testing.T) {
	failed := errors.New("storage temporarily unavailable")
	for _, tc := range []struct {
		name string
		err  error
		want error
	}{
		{name: "lookup failed", err: failed, want: failed},
		{name: "unattributed module container", err: fmt.Errorf("lookup: %w", db.ErrServerNotFound)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lookup := logLookupFunc(func(_ context.Context, id string) (*db.Server, error) {
				if id != "fixture-container" {
					t.Fatalf("lookup id = %q", id)
				}
				return nil, tc.err
			})
			resolver := NewContainerLogClientResolver(lookup, &ClientPool{})
			dock, err := resolver.ResolveLogClient(t.Context(), "fixture-container")
			if dock != nil || !errors.Is(err, tc.want) {
				t.Fatalf("resolver = %v, %v, want no client, %v", dock, err, tc.want)
			}
		})
	}
}
