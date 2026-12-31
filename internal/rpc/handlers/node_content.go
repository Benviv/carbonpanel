// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package handlers

import (
	"context"
	"io"
	"path/filepath"

	"github.com/athNdev/carbon-panel/internal/nodestorage"
)

// nodeArchiveSink publishes a baked pack archive into one directory of a
// node-owned data root. Paths are relative to the accessor's root, so a
// transport-only node's content never touches a controller-side path.
type nodeArchiveSink struct {
	accessor nodestorage.Accessor
	dir      string
}

func (s nodeArchiveSink) WriteArchive(ctx context.Context, name string, body io.Reader, limit int64) (changed bool, err error) {
	out, err := s.accessor.BeginWrite(ctx, filepath.Join(s.dir, name), limit)
	if err != nil {
		return false, err
	}
	if _, err := io.Copy(out, body); err != nil {
		_ = out.Close()
		return false, err
	}
	// The archive can be in place even if the commit reports an error.
	return true, out.Commit()
}
