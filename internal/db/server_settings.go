// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package db

import (
	"context"
	"errors"
	"fmt"
	"reflect"

	"gorm.io/gorm"
)

// ErrServerSettingsMoved means that a value the request was decided on changed
// before its settings could be saved.
var ErrServerSettingsMoved = errors.New("the server's version, loader or proxy mode changed while its settings were being saved; reload the server and save again")

// ServerSettingsCommit is the server row and optional config row one
// UpdateServer request commits. The reviewed-mod admission check and both
// writes share one writer transaction, so a candidate admitted concurrently
// cannot land between the preflight and the committed pair.
//
// Base and BaseConfig are the rows as the request read them. Only the fields in
// which Proposed and ProposedConfig differ from them are written.
type ServerSettingsCommit struct {
	ServerID string
	Base     *Server
	Proposed *Server
	// ProposedConfig is written when SaveConfig is set.
	BaseConfig     *ServerConfig
	ProposedConfig *ServerConfig
	SaveConfig     bool
	// Recreate records the container of the row as the one to replace.
	Recreate bool
}

// CommitServerSettings atomically re-checks the reviewed-mod runtime-target
// rule against the committed rows and writes the proposed server and config
// pair. The writer lock is taken before the guard reads, so config admission
// (which also starts with a write) serializes with this commit. A refusal rolls
// back both rows and returns ErrStagedModVersionChange, or
// ErrServerSettingsMoved. It returns the server row it saved.
func (s *Store) CommitServerSettings(ctx context.Context, commit ServerSettingsCommit) (*Server, error) {
	if commit.Proposed == nil || commit.Proposed.ID == "" || commit.Proposed.ID != commit.ServerID || commit.Base == nil {
		return nil, fmt.Errorf("server settings commit requires the server as read and as proposed")
	}
	if commit.SaveConfig && (commit.BaseConfig == nil || commit.ProposedConfig == nil) {
		return nil, fmt.Errorf("server settings commit requires the config as read and as proposed")
	}
	var saved Server
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := takeServerConfigWriterLock(tx, commit.ServerID); err != nil {
			return err
		}
		var current Server
		if err := tx.Where("id = ?", commit.ServerID).First(&current).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrServerNotFound
			}
			return err
		}
		currentConfig, err := serverConfigTx(tx, commit.ServerID)
		if err != nil {
			return err
		}
		if commit.decidedOnOtherValues(&current) {
			return ErrServerSettingsMoved
		}
		saved = current
		applyChangedFields(&saved, commit.Base, commit.Proposed)
		if commit.Recreate {
			saved.PendingRecreationContainerID = saved.ContainerID
		}
		// A config row that appeared after the caller's read must still be
		// compared, or a runtime move could bypass the review check.
		proposedConfig := commit.ProposedConfig
		if currentConfig != nil {
			cloned := *currentConfig
			proposedConfig = &cloned
			if commit.SaveConfig {
				applyChangedFields(proposedConfig, commit.BaseConfig, commit.ProposedConfig)
			}
		}
		if err := refuseReviewedModRuntimeChangeTx(tx, &current, currentConfig, &saved, proposedConfig); err != nil {
			return err
		}
		if commit.SaveConfig {
			if err := saveServerConfigTx(tx, proposedConfig); err != nil {
				return err
			}
		}
		if err := tx.Save(&saved).Error; err != nil {
			return err
		}
		return s.syncServerConfigWithServerTx(tx, &saved)
	})
	return &saved, err
}

// decidedOnOtherValues reports whether the request depends on values that
// current no longer has. A version, loader, loader build or modpack is chosen
// for the runtime that was read. Port leases and the container to replace are
// chosen for the proxy mode that was read.
func (c ServerSettingsCommit) decidedOnOtherValues(current *Server) bool {
	runtime := func(s *Server) [3]string {
		return [3]string{s.MCVersion, string(s.ModLoader), s.LoaderVersion}
	}
	setsRuntime := c.SaveConfig || runtime(c.Base) != runtime(c.Proposed)
	return setsRuntime && runtime(current) != runtime(c.Base) ||
		c.Recreate && (current.ProxyHostname == "") != (c.Base.ProxyHostname == "")
}

// applyChangedFields copies to row the fields in which proposed differs from base.
func applyChangedFields[T any](row, base, proposed *T) {
	to, from, next := reflect.ValueOf(row).Elem(), reflect.ValueOf(base).Elem(), reflect.ValueOf(proposed).Elem()
	for i := range to.NumField() {
		if !reflect.DeepEqual(from.Field(i).Interface(), next.Field(i).Interface()) {
			to.Field(i).Set(next.Field(i))
		}
	}
}

func serverConfigTx(tx *gorm.DB, serverID string) (*ServerConfig, error) {
	var config ServerConfig
	err := tx.Where("server_id = ?", serverID).First(&config).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &config, nil
}

// syncServerConfigWithServerTx mirrors SyncServerConfigWithServer inside the
// settings commit so the projected server fields and the guarded save share the
// same writer transaction.
func (s *Store) syncServerConfigWithServerTx(tx *gorm.DB, server *Server) error {
	config, err := serverConfigTx(tx, server.ID)
	if err != nil {
		return err
	}
	if config == nil {
		config = createDefaultServerConfig(tx, server.ID)
	}
	applyServerFieldsToConfig(config, server)
	return saveServerConfigTx(tx, config)
}
