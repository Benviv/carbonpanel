// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package db

import (
	"context"

	"gorm.io/gorm"
)

// ServerRuntime is the Minecraft version and mod loader a server runs.
type ServerRuntime struct {
	MCVersion string
	ModLoader ModLoader
	// LoaderVersion is the loader build pinned for ModLoader. It is written only
	// together with another loader, and it does not count when two runtimes are
	// compared.
	LoaderVersion string
}

// SameAs reports whether both have the same Minecraft version and mod loader.
func (r ServerRuntime) SameAs(other ServerRuntime) bool {
	return r.MCVersion == other.MCVersion && r.ModLoader == other.ModLoader
}

// SetServerRuntime stores runtime on the server and its config. With packwizURL
// set it also stores that on the config. Without it, the config also takes the
// server's port and player limit, and nothing is written if the server already
// has that version and loader. If the loader changes, the pinned loader build
// changes to the one in runtime, which clears it when that is empty. It returns
// the runtime it replaced, read in the same transaction, so that
// RestoreServerRuntime can put it back.
func (s *Store) SetServerRuntime(ctx context.Context, id string, runtime ServerRuntime, packwizURL *string) (ServerRuntime, error) {
	previous, _, err := s.writeServerRuntime(ctx, id, nil, runtime, packwizURL)
	return previous, err
}

// RestoreServerRuntime puts previous back if the server still has the runtime
// in current. Like SetServerRuntime without a packwizURL, it then also copies
// the server's port and player limit to the config. A loader build pinned since
// then is replaced only if the loader changes. It reports false, and writes
// nothing, when the server has another runtime. It cannot tell a later write of
// the same version and loader apart.
func (s *Store) RestoreServerRuntime(ctx context.Context, id string, current, previous ServerRuntime) (bool, error) {
	_, restored, err := s.writeServerRuntime(ctx, id, &current, previous, nil)
	return restored, err
}

// writeServerRuntime writes the columns SetServerRuntime names in one
// transaction. Every other setting keeps the value it has at that point. With
// expected set, it writes only if the server has that runtime.
func (s *Store) writeServerRuntime(ctx context.Context, id string, expected *ServerRuntime, next ServerRuntime, packwizURL *string) (previous ServerRuntime, wrote bool, err error) {
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// Start with a write that changes nothing. It takes SQLite's write lock
		// before the read, so the row cannot change until this commits.
		lock := tx.Model(&Server{}).Where("id = ?", id).UpdateColumn("mc_version", gorm.Expr("mc_version"))
		if lock.Error != nil {
			return lock.Error
		}
		if lock.RowsAffected == 0 {
			return ErrServerNotFound
		}
		var server Server
		if err := tx.First(&server, "id = ?", id).Error; err != nil {
			return err
		}
		previous = ServerRuntime{MCVersion: server.MCVersion, ModLoader: server.ModLoader, LoaderVersion: server.LoaderVersion}
		if expected != nil && !previous.SameAs(*expected) {
			return nil
		}
		if expected == nil && packwizURL == nil && previous.SameAs(next) {
			return nil
		}
		columns := map[string]any{"mc_version": next.MCVersion, "mod_loader": next.ModLoader}
		if next.ModLoader != previous.ModLoader {
			columns["loader_version"] = next.LoaderVersion
		}
		if err := tx.Model(&Server{}).Where("id = ?", id).Updates(columns).Error; err != nil {
			return err
		}
		fields := map[string]any{
			"type":    NormalizeModLoaderForType(next.ModLoader),
			"version": next.MCVersion,
		}
		if packwizURL != nil {
			fields["packwiz_url"] = *packwizURL
		} else {
			fields["server_port"] = server.Port
			fields["max_players"] = server.MaxPlayers
		}
		config := tx.Model(&ServerConfig{}).Where("server_id = ?", id).Updates(fields)
		if config.Error != nil {
			return config.Error
		}
		if config.RowsAffected == 0 {
			return ErrServerConfigNotFound
		}
		wrote = true
		return nil
	})
	return previous, wrote && err == nil, err
}
