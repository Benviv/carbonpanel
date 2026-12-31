// SPDX-License-Identifier: MIT AND MPL-2.0
// This file includes DiscoPanel material under the MIT License,
// Copyright (c) 2025 Nicholas W. Heyer. The MIT license text is in LICENSE
// and still applies to that inherited material.
// Maintainer changes are licensed under the Mozilla Public License, v. 2.0.
// If a copy of the MPL was not distributed with this file, You can obtain
// one at https://mozilla.org/MPL/2.0/.

package db

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/athNdev/carbon-panel/internal/config"
	"github.com/athNdev/carbon-panel/internal/nodestorage"
	v1 "github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1"
	"github.com/athNdev/carbon-panel/pkg/utils"
	"github.com/glebarez/sqlite"
	"github.com/go-viper/mapstructure/v2"
	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gorm.io/gorm/logger"
)

type Store struct {
	db  *gorm.DB
	cfg *config.Config
}

// sqliteDSN appends per-connection pragma presets to a SQLite DSN. PRAGMAs
// executed on a pooled connection apply to that connection only, and
// database/sql opens replacement connections behind our back, so anything
// that matters under concurrency must live in the DSN: without this, a
// contending writer can hit SQLITE_BUSY on a connection that never received
// the busy timeout (seen as "record create intent: database is locked"
// during server creation).
func sqliteDSN(path string) string {
	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&"
	}
	return path + sep + "_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)"
}

func NewSQLiteStore(cfg *config.Config) (*Store, error) {
	db, err := gorm.Open(sqlite.Open(sqliteDSN(cfg.Database.Path)), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
		NowFunc: func() time.Time {
			return time.Now().UTC()
		},
	})
	if err != nil {
		return nil, fmt.Errorf("failed to open database: %w", err)
	}

	sqlDB, err := db.DB()
	if err != nil {
		return nil, fmt.Errorf("failed to get database handle: %w", err)
	}

	// Enable WAL mode, busy timeout, and normal synchronous for robust production
	// concurrency. Execute each pragma separately: database/sql drivers are not
	// required to accept multiple statements in one Exec call, and ignoring the
	// error would silently leave SQLite using its fragile defaults.
	for _, pragma := range []string{
		"PRAGMA journal_mode=WAL",
		"PRAGMA busy_timeout=5000",
		"PRAGMA synchronous=NORMAL",
	} {
		if _, err := sqlDB.Exec(pragma); err != nil {
			_ = sqlDB.Close()
			return nil, fmt.Errorf("failed to configure sqlite (%s): %w", pragma, err)
		}
	}

	if cfg.Database.MaxConnections > 0 {
		sqlDB.SetMaxOpenConns(cfg.Database.MaxConnections)
	}
	if cfg.Database.MaxIdleConns > 0 {
		sqlDB.SetMaxIdleConns(cfg.Database.MaxIdleConns)
	}
	if cfg.Database.ConnMaxLifetime > 0 {
		sqlDB.SetConnMaxLifetime(time.Duration(cfg.Database.ConnMaxLifetime) * time.Second)
	}

	store := &Store{db: db, cfg: cfg}

	if cfg.Database.AutoMigrate {
		if err := store.Migrate(); err != nil {
			return nil, fmt.Errorf("failed to migrate database: %w", err)
		}
	}

	return store, nil
}

func (s *Store) DB() *gorm.DB {
	return s.db
}

// Transaction binds store operations and any accompanying writes to one commit.
func (s *Store) Transaction(ctx context.Context, fn func(*Store) error) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		return fn(&Store{db: tx, cfg: s.cfg})
	})
}

func (s *Store) Close() error {
	sqlDB, err := s.db.DB()
	if err != nil {
		return err
	}
	return sqlDB.Close()
}

// Server operations
func (s *Store) CreateServer(ctx context.Context, server *Server) error {
	err := s.db.WithContext(ctx).Create(server).Error
	if err != nil {
		return fmt.Errorf("failed to create server: %w", err)
	}

	// Create and sync server config
	return s.SyncServerConfigWithServer(ctx, server)
}

// CreateOnNode runs create in a transaction that holds the row of the node, so
// that DeleteNode comes before all of it or after all of it. It returns
// ErrNodeNotFound, and creates nothing, if the node was deleted before. A local
// alias needs no node row.
func (s *Store) CreateOnNode(ctx context.Context, nodeID string, create func(*Store) error) error {
	return s.Transaction(ctx, func(tx *Store) error {
		// A write that changes nothing takes SQLite's writer lock before create
		// reads anything.
		held := tx.db.Model(&Node{}).Where("id = ?", nodeID).UpdateColumn("id", gorm.Expr("id"))
		if held.Error != nil {
			return held.Error
		}
		if held.RowsAffected == 0 && !nodestorage.IsLegacyLocalNodeID(nodeID) {
			return fmt.Errorf("%w: %s was deleted", ErrNodeNotFound, nodeID)
		}
		return create(tx)
	})
}

// ErrServerNameInUse is returned when creation from an archive would obscure an
// existing server that has the same display name.
var ErrServerNameInUse = errors.New("a server already uses that name")

// CheckArchiveServerName is read-only. CreateArchiveServer repeats the check
// inside its database transaction before publishing the new server.
func (s *Store) CheckArchiveServerName(ctx context.Context, name string) error {
	var count int64
	if err := s.db.WithContext(ctx).Model(&Server{}).
		Where("lower(trim(name)) = lower(trim(?))", name).Count(&count).Error; err != nil {
		return err
	}
	if count != 0 {
		return ErrServerNameInUse
	}
	return nil
}

// ArchiveGameplay is the validated gameplay seed read from an archive's root
// server.properties. Empty or nil fields keep the destination defaults.
type ArchiveGameplay struct {
	LevelName             string
	Difficulty            string
	GameMode              string
	SyncChunkWrites       *bool
	PauseWhenEmptySeconds *int
}

// CreateArchiveServer commits the server, its initial config and the archive
// intent's committed phase together after its data has been verified and
// placed. Marking the intent committed in the same transaction as publication
// means recovery can never mistake published data for an interrupted
// destination. An error leaves no server row and no committed intent.
func (s *Store) CreateArchiveServer(ctx context.Context, server *Server, gameplay ArchiveGameplay, archiveRequestKey, archiveDigest, archiveUploadID string) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		scoped := &Store{db: tx, cfg: s.cfg}
		if err := scoped.CheckArchiveServerName(ctx, server.Name); err != nil {
			return err
		}
		if err := scoped.CreateServer(ctx, server); err != nil {
			return err
		}
		if archiveRequestKey != "" {
			key := strings.TrimSpace(archiveRequestKey)
			var intent ArchiveImport
			if err := tx.Where("request_key = ?", key).First(&intent).Error; err != nil {
				return fmt.Errorf("archive import intent %q is missing; refusing to publish without durable commit evidence: %w", archiveRequestKey, err)
			}
			if intent.ServerID != server.ID || archiveDigest == "" || archiveDigest != intent.ArchiveDigest || archiveUploadID == "" {
				return fmt.Errorf("archive import intent %q does not match the verified archive being published", key)
			}
			result := tx.Model(&ArchiveImport{}).
				Where("request_key = ?", key).
				Update("phase", ArchiveImportCommitted)
			if result.Error != nil {
				return result.Error
			}
			if result.RowsAffected != 1 {
				return fmt.Errorf("archive import intent %q is missing; refusing to publish without durable commit evidence", archiveRequestKey)
			}
			// Persist the replay receipt in the same transaction as the server
			// row. Marker cleanup may fail or run later; a committed replay must
			// still be bound to the archive that was verified.
			completionUploadID := archiveUploadID
			if completionUploadID == intent.ArchiveUploadID {
				completionUploadID = ""
			}
			receipt := tx.Model(&IdempotencyKey{}).
				Where("request_id = ? AND server_id = ?", key, server.ID).
				Updates(map[string]any{
					"archive_digest":               archiveDigest,
					"archive_upload_id":            intent.ArchiveUploadID,
					"archive_completion_upload_id": completionUploadID,
				})
			if receipt.Error != nil {
				return receipt.Error
			}
			if receipt.RowsAffected != 1 {
				return fmt.Errorf("archive replay receipt %q is missing; refusing to publish without durable replay evidence", archiveRequestKey)
			}
		}
		updates := make(map[string]any, 5)
		if gameplay.LevelName != "" {
			updates["level"] = gameplay.LevelName
		}
		if gameplay.Difficulty != "" {
			updates["difficulty"] = gameplay.Difficulty
		}
		if gameplay.GameMode != "" {
			updates["mode"] = gameplay.GameMode
		}
		if gameplay.SyncChunkWrites != nil {
			updates["sync_chunk_writes"] = *gameplay.SyncChunkWrites
		}
		if gameplay.PauseWhenEmptySeconds != nil {
			updates["pause_when_empty_seconds"] = *gameplay.PauseWhenEmptySeconds
		}
		if len(updates) == 0 {
			return nil
		}
		return tx.Model(&ServerConfig{}).Where("server_id = ?", server.ID).Updates(updates).Error
	})
}

// ErrServerNotFound indicates that no server exists with the requested ID.
var ErrServerNotFound = errors.New("server not found")

func (s *Store) GetServer(ctx context.Context, id string) (*Server, error) {
	var server Server
	err := s.db.WithContext(ctx).First(&server, "id = ?", id).Error
	if err != nil {
		if err == gorm.ErrRecordNotFound {
			return nil, ErrServerNotFound
		}
		return nil, err
	}
	return &server, nil
}

// GetServerByContainerID reverse-looks-up the Server that owns the given Docker container ID.
// Used during identity-resolution recovery (MINE-103) to determine whether a re-discovered
// container is already tracked by a different server record before adopting it.
func (s *Store) GetServerByContainerID(ctx context.Context, containerID string) (*Server, error) {
	var server Server
	err := s.db.WithContext(ctx).First(&server, "container_id = ?", containerID).Error
	if err != nil {
		if err == gorm.ErrRecordNotFound {
			return nil, ErrServerNotFound
		}
		return nil, err
	}
	return &server, nil
}

// ServerExists reports whether a server row exists. Unlike GetServer it keeps a
// database failure distinct from absence, so recovery never treats an
// unreadable database as permission to remove data.
func (s *Store) ServerExists(ctx context.Context, id string) (bool, error) {
	var count int64
	if err := s.db.WithContext(ctx).Model(&Server{}).Where("id = ?", id).Count(&count).Error; err != nil {
		return false, err
	}
	return count > 0, nil
}

func (s *Store) ListServers(ctx context.Context) ([]*Server, error) {
	var servers []*Server
	err := s.db.WithContext(ctx).Order("created_at DESC").Find(&servers).Error
	return servers, err
}

func (s *Store) UpdateServer(ctx context.Context, server *Server) error {
	if err := s.db.WithContext(ctx).Save(server).Error; err != nil {
		return err
	}
	// Sync config with updated server settings
	return s.SyncServerConfigWithServer(ctx, server)
}

// UpdateServerContainerID updates only the container_id column for a server,
// avoiding the full-row clobber that UpdateServer's Save performs. This
// prevents a stale in-memory *Server (e.g. held by a background reader) from
// overwriting a ContainerID change made concurrently by another goroutine.
func (s *Store) UpdateServerContainerID(ctx context.Context, id string, containerID string) error {
	return s.db.WithContext(ctx).Model(&Server{}).Where("id = ?", id).Update("container_id", containerID).Error
}

// UpdateServerStatus updates only the status column for a server, avoiding
// the full-row clobber that UpdateServer's Save performs.
func (s *Store) UpdateServerStatus(ctx context.Context, id string, status ServerStatus) error {
	return s.db.WithContext(ctx).Model(&Server{}).Where("id = ?", id).Update("status", status).Error
}

// UpdateServerStatusReason records or clears the display reason for an error
// status. It is a targeted column update like UpdateServerStatus: the
// reconciler never rewrites the whole row.
func (s *Store) UpdateServerStatusReason(ctx context.Context, id string, reason string) error {
	return s.db.WithContext(ctx).Model(&Server{}).Where("id = ?", id).Update("status_reason", reason).Error
}

// UpdateServerFields performs a targeted multi-column update for a server,
// updating only the columns present in fields. This avoids the full-row
// clobber that UpdateServer's Save performs, which is important when the
// caller only has a partial view of the server (e.g. read earlier and
// possibly stale by the time the write happens).
func (s *Store) UpdateServerFields(ctx context.Context, id string, fields map[string]interface{}) error {
	return s.db.WithContext(ctx).Model(&Server{}).Where("id = ?", id).Updates(fields).Error
}

// MoveServerToNode puts a server and its port leases on moved.NodeID and saves
// the container, status and start time of moved with it. It returns the row as
// it is then: every other column keeps what was saved since the caller read it.
//
// A node that was deleted meanwhile is refused with ErrNodeNotFound. The update
// holds that condition and the delete in DeleteNode holds the opposite one, so
// they cannot both succeed. A local alias needs no node row.
func (s *Store) MoveServerToNode(ctx context.Context, moved *Server) (*Server, error) {
	var current *Server
	err := s.Transaction(ctx, func(tx *Store) error {
		row := tx.db.Model(&Server{}).Where("id = ?", moved.ID)
		if !nodestorage.IsLegacyLocalNodeID(moved.NodeID) {
			row = row.Where("EXISTS (SELECT 1 FROM nodes WHERE id = ?)", moved.NodeID)
		}
		res := row.Select("node_id", "container_id", "status", "status_reason", "last_started").Updates(moved)
		if res.Error != nil {
			return res.Error
		}
		var err error
		if current, err = tx.GetServer(ctx, moved.ID); err != nil {
			return err
		}
		if res.RowsAffected == 0 {
			return fmt.Errorf("%w: %s was deleted", ErrNodeNotFound, moved.NodeID)
		}
		if err := tx.MovePortLeases(ctx, moved.ID, moved.NodeID); err != nil {
			return err
		}
		return tx.SyncServerConfigWithServer(ctx, current)
	})
	return current, err
}

func (s *Store) DeleteServer(ctx context.Context, id string) error {
	return s.deleteServer(ctx, id, true)
}

// DeleteServerKeepPorts removes the panel record and leaves the host port
// leases in place. A detached container still binds those ports.
func (s *Store) DeleteServerKeepPorts(ctx context.Context, id string) error {
	return s.deleteServer(ctx, id, false)
}

func (s *Store) deleteServer(ctx context.Context, id string, releasePorts bool) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("server_id = ?", id).Delete(&Mod{}).Error; err != nil {
			return err
		}
		if err := tx.Where("server_id = ?", id).Delete(&ServerConfig{}).Error; err != nil {
			return err
		}
		if releasePorts {
			if err := tx.Where("server_id = ?", id).Delete(&BackendPortLease{}).Error; err != nil {
				return err
			}
		}
		return tx.Delete(&Server{}, "id = ?", id).Error
	})
}

func (s *Store) GetServerByPort(ctx context.Context, port int) (*Server, error) {
	var server Server
	// Only check servers that don't have a proxy hostname (i.e., servers that actually bind to the port)
	err := s.db.WithContext(ctx).Where("port = ? AND (proxy_hostname IS NULL OR proxy_hostname = '')", port).First(&server).Error
	if err != nil {
		if err == gorm.ErrRecordNotFound {
			return nil, nil
		}
		return nil, err
	}
	return &server, nil
}

// ErrServerConfigNotFound indicates that a server has no persisted config row.
var ErrServerConfigNotFound = errors.New("server config not found")

// Server config operations
func (s *Store) GetServerConfig(ctx context.Context, serverID string) (*ServerConfig, error) {
	var config ServerConfig
	err := s.db.WithContext(ctx).Where("server_id = ?", serverID).First(&config).Error
	if err != nil {
		if err == gorm.ErrRecordNotFound {
			return nil, ErrServerConfigNotFound
		}
		return nil, err
	}
	return &config, nil
}

func (s *Store) UpdateServerConfig(ctx context.Context, config *ServerConfig) error {
	return s.db.WithContext(ctx).Save(config).Error
}

// takeServerConfigWriterLock takes SQLite's writer lock before a guard's reads.
// A deferred transaction that reads first and writes later can lose the
// snapshot upgrade to a concurrent commit and fail with SQLITE_BUSY_SNAPSHOT
// ("database is locked"), which busy_timeout does not retry. The UPDATE matches
// the row being saved at most and changes nothing; a zero-row UPDATE still
// starts the write transaction when the legacy server has no config row yet.
func takeServerConfigWriterLock(tx *gorm.DB, serverID string) error {
	return tx.Model(&ServerConfig{}).Where("server_id = ?", serverID).
		UpdateColumn("server_id", gorm.Expr("server_id")).Error
}

// saveServerConfigTx runs the reviewed-mod guard and the save inside the
// caller's transaction. The caller must already hold the writer lock.
func saveServerConfigTx(tx *gorm.DB, config *ServerConfig) error {
	if err := ensureDirectRuntimeSaveAllowed(tx, config); err != nil {
		return err
	}
	return tx.Save(config).Error
}

func (s *Store) SaveServerConfig(ctx context.Context, config *ServerConfig) error {
	if config == nil || config.ServerID == "" {
		return s.db.WithContext(ctx).Save(config).Error
	}
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := takeServerConfigWriterLock(tx, config.ServerID); err != nil {
			return err
		}
		return saveServerConfigTx(tx, config)
	})
}

// SaveSyncedServerConfig updates only the fields propagated by global sync.
// A retained world-bind journal protects both sources of the effective level.
// The ownership check and write share a SQLite transaction so neither can
// commit based on a snapshot invalidated by a concurrent journal acquisition.
// It reports whether a row was updated or an absent default was restored.
func (s *Store) SaveSyncedServerConfig(ctx context.Context, config *ServerConfig, fields []string) (bool, error) {
	wrote := false
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		active, err := hasActiveWorldBind(tx, config.ServerID)
		if err != nil {
			return err
		}
		if active {
			allowed := make([]string, 0, len(fields))
			for _, field := range fields {
				if !worldLevelConfigField(field) {
					allowed = append(allowed, field)
				}
			}
			fields = allowed
		}
		if len(fields) != 0 {
			result := tx.Model(&ServerConfig{}).Where("id = ? AND server_id = ?", config.ID, config.ServerID).
				Select(fields).Updates(config)
			if result.Error != nil || result.RowsAffected != 0 {
				wrote = result.RowsAffected != 0
				return result.Error
			}
		}
		if active {
			return nil
		}
		// A legacy server may not have a config row. Do not create a second
		// row if one appeared between the caller's read and this transaction.
		var existing int64
		err = tx.Model(&ServerConfig{}).Where("server_id = ?", config.ServerID).Count(&existing).Error
		if err != nil || existing != 0 {
			return err
		}
		result := tx.Create(config)
		wrote = result.RowsAffected != 0
		return result.Error
	})
	return err == nil && wrote, err
}

// UpdateServerConfigMemory updates memory settings in ServerConfig
func (s *Store) UpdateServerConfigMemory(ctx context.Context, serverID string, memory int) error {
	if _, err := s.GetServerConfig(ctx, serverID); err != nil {
		return err
	}
	_, err := s.ChangeServerConfig(ctx, serverID, func(config *ServerConfig) error {
		// Update memory and max memory dynamically with headroom (MINE-4)
		alloc := utils.CalculateMemoryAllocation(memory)
		config.MaxMemory = &alloc.MaxMemoryStr
		config.InitMemory = &alloc.InitMemoryStr

		if config.Memory != nil {
			config.Memory = &alloc.MaxMemoryStr
		}
		return nil
	})
	return err
}

// ClearEphemeralConfigFields clears all ephemeral configuration fields
func (s *Store) ClearEphemeralConfigFields(ctx context.Context, serverID string) error {
	config, err := s.GetServerConfig(ctx, serverID)
	if err != nil {
		return err
	}

	// Clear ephemeral fields
	config.CFForceReinstallModloader = nil

	return s.SaveServerConfig(ctx, config)
}

// applyServerFieldsToConfig mirrors the system fields that a server row owns.
// SyncServerConfigWithServer writes them, and the UpdateServer preflight applies
// the same projection to the proposed config so the effective targets it
// compares match what the sync will persist.
func applyServerFieldsToConfig(config *ServerConfig, server *Server) {
	stringPtr := func(s string) *string { return &s }
	intPtr := func(i int) *int { return &i }
	config.Type = stringPtr(NormalizeModLoaderForType(server.ModLoader))
	config.Version = stringPtr(server.MCVersion)
	config.ServerPort = intPtr(server.Port)
	config.MaxPlayers = intPtr(server.MaxPlayers)
}

// SyncServerConfigWithServer updates system fields in ServerConfig based on
// Server settings, and creates the config if there is none. It writes nothing
// when the config already has them. Before it writes it reads both rows again,
// so that it keeps what was saved after the caller read the server.
func (s *Store) SyncServerConfigWithServer(ctx context.Context, server *Server) error {
	config, err := s.GetServerConfig(ctx, server.ID)
	if err != nil && !errors.Is(err, ErrServerConfigNotFound) {
		return err
	}
	if err == nil {
		synced := *config
		applyServerFieldsToConfig(&synced, server)
		if reflect.DeepEqual(*config, synced) {
			return nil
		}
	}
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := takeServerConfigWriterLock(tx, server.ID); err != nil {
			return err
		}
		current, err := (&Store{db: tx}).GetServer(ctx, server.ID)
		if err != nil {
			return err
		}
		return s.syncServerConfigWithServerTx(tx, current)
	})
}

// ChangeServerConfig applies change to the config as it is in the database at
// that point, or to a default config if there is none, and saves the result.
// An error from change is returned as it is, and nothing is saved.
func (s *Store) ChangeServerConfig(ctx context.Context, serverID string, change func(*ServerConfig) error) (*ServerConfig, error) {
	var config *ServerConfig
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := takeServerConfigWriterLock(tx, serverID); err != nil {
			return err
		}
		var err error
		if config, err = serverConfigTx(tx, serverID); err != nil {
			return err
		}
		if config == nil {
			config = createDefaultServerConfig(tx, serverID)
		}
		if err := change(config); err != nil {
			return err
		}
		return saveServerConfigTx(tx, config)
	})
	return config, err
}

func (s *Store) CreateDefaultServerConfig(serverID string) *ServerConfig {
	return createDefaultServerConfig(s.db, serverID)
}

// createDefaultServerConfig builds the default config through db so callers
// already holding a transaction read global settings on that transaction
// instead of waiting for a second pool connection.
func createDefaultServerConfig(db *gorm.DB, serverID string) *ServerConfig {
	boolPtr := func(b bool) *bool { return &b }
	stringPtr := func(s string) *string { return &s }
	intPtr := func(i int) *int { return &i }

	// Each new server gets its own high-entropy RCON password. Older rows with
	// the deterministic CARBONPANEL_* value are detected at startup and can be
	// rotated through normal server configuration; they are never silently
	// rewritten here.
	rconPassword, rconErr := GenerateRCONPassword()
	if rconErr != nil {
		// Fail closed: a blank rcon.password disables RCON in Minecraft.
		// Never persist a predictable fallback as a credential.
		rconPassword = ""
	}

	config := &ServerConfig{
		ID:              serverID + "-config",
		ServerID:        serverID,
		EULA:            stringPtr("TRUE"),
		EnableRCON:      boolPtr(true),
		RCONPassword:    stringPtr(rconPassword),
		RCONPort:        intPtr(25575),
		Version:         stringPtr("LATEST"),
		Type:            stringPtr("VANILLA"),
		Difficulty:      stringPtr("easy"),
		Mode:            stringPtr("survival"),
		MaxPlayers:      intPtr(20),
		SyncChunkWrites: boolPtr(false),
		// MINE-119 sleep baseline: native pause-when-empty (1.21.2+, vanilla
		// default 60) stops ticking idle servers for ~0 CPU with instant wake.
		// Overridable per-server or via global settings (copied below); 0 disables.
		PauseWhenEmptySeconds: intPtr(60),
	}

	// Don't try to get global settings if we're creating the global settings themselves
	if serverID == GlobalSettingsID {
		return config
	}

	// Get global settings and copy non-nil values
	var globalSettings ServerConfig
	err := db.Where("id = ?", GlobalSettingsID).First(&globalSettings).Error
	if err == nil {
		// Use reflection to copy non-nil values from global settings
		globalValue := reflect.ValueOf(&globalSettings).Elem()
		configValue := reflect.ValueOf(config).Elem()
		configType := configValue.Type()

		for i := 0; i < configType.NumField(); i++ {
			field := configType.Field(i)
			// Skip these fields as they're server-specific
			if field.Name == "ID" || field.Name == "ServerID" || field.Name == "UpdatedAt" ||
				field.Name == "Server" || field.Name == "RCONPassword" ||
				field.Name == "Type" || field.Name == "Version" || field.Name == "Memory" ||
				field.Name == "InitMemory" || field.Name == "MaxMemory" || field.Name == "ServerPort" ||
				field.Name == "MaxPlayers" {
				continue
			}

			globalField := globalValue.FieldByName(field.Name)
			if globalField.IsValid() && globalField.Kind() == reflect.Pointer && !globalField.IsNil() {
				configValue.Field(i).Set(globalField)
			}
		}
	}

	return config
}

// Mod operations
func (s *Store) AddMod(ctx context.Context, mod *Mod) error {
	return s.db.WithContext(ctx).Create(mod).Error
}

func (s *Store) GetMod(ctx context.Context, id string) (*Mod, error) {
	var mod Mod
	err := s.db.WithContext(ctx).First(&mod, "id = ?", id).Error
	if err != nil {
		if err == gorm.ErrRecordNotFound {
			return nil, fmt.Errorf("mod not found")
		}
		return nil, err
	}
	return &mod, nil
}

func (s *Store) ListServerMods(ctx context.Context, serverID string) ([]*Mod, error) {
	var mods []*Mod
	err := s.db.WithContext(ctx).Where("server_id = ?", serverID).Order("name").Find(&mods).Error
	return mods, err
}

func (s *Store) UpdateMod(ctx context.Context, mod *Mod) error {
	return s.db.WithContext(ctx).Save(mod).Error
}

func (s *Store) DeleteMod(ctx context.Context, id string) error {
	return s.db.WithContext(ctx).Delete(&Mod{}, "id = ?", id).Error
}

// Indexed Modpack operations
func (s *Store) UpsertIndexedModpack(ctx context.Context, modpack *IndexedModpack) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var existing IndexedModpack
		err := tx.Where("id = ?", modpack.ID).First(&existing).Error
		if err == gorm.ErrRecordNotFound {
			return tx.Create(modpack).Error
		}
		if err != nil {
			return err
		}
		modpack.IndexedAt = existing.IndexedAt
		return tx.Save(modpack).Error
	})
}

func (s *Store) GetIndexedModpack(ctx context.Context, id string) (*IndexedModpack, error) {
	var modpack IndexedModpack
	err := s.db.WithContext(ctx).First(&modpack, "id = ?", id).Error
	if err != nil {
		if err == gorm.ErrRecordNotFound {
			return nil, fmt.Errorf("modpack not found")
		}
		return nil, err
	}
	return &modpack, nil
}

func (s *Store) GetModpackBySlug(ctx context.Context, slug string) (*IndexedModpack, error) {
	var modpack IndexedModpack
	err := s.db.WithContext(ctx).Where("slug = ?", slug).First(&modpack).Error
	if err != nil {
		if err == gorm.ErrRecordNotFound {
			return nil, nil
		}
		return nil, err
	}
	return &modpack, nil
}

func (s *Store) GetModpackByWebsiteURL(ctx context.Context, url string) (*IndexedModpack, error) {
	var modpack IndexedModpack
	err := s.db.WithContext(ctx).Where("website_url = ?", url).First(&modpack).Error
	if err != nil {
		if err == gorm.ErrRecordNotFound {
			return nil, nil
		}
		return nil, err
	}
	return &modpack, nil
}

func (s *Store) SearchIndexedModpacks(ctx context.Context, query string, gameVersion string, modLoader string, indexer string, offset, limit int) ([]*IndexedModpack, int64, error) {
	db := s.db.WithContext(ctx).Model(&IndexedModpack{})

	if query != "" {
		db = db.Where("name LIKE ? OR summary LIKE ?", "%"+query+"%", "%"+query+"%")
	}

	if gameVersion != "" {
		db = db.Where("game_versions LIKE ?", "%"+gameVersion+"%")
	}

	if modLoader != "" {
		db = db.Where("mod_loaders LIKE ?", "%"+modLoader+"%")
	}

	if indexer != "" {
		db = db.Where("indexer = ?", indexer)
	}

	var total int64
	if err := db.Count(&total).Error; err != nil {
		return nil, 0, err
	}

	var modpacks []*IndexedModpack
	err := db.Order("download_count DESC").
		Offset(offset).
		Limit(limit).
		Find(&modpacks).Error

	return modpacks, total, err
}

func (s *Store) ListIndexedModpacks(ctx context.Context, offset, limit int) ([]*IndexedModpack, int64, error) {
	var total int64
	if err := s.db.WithContext(ctx).Model(&IndexedModpack{}).Count(&total).Error; err != nil {
		return nil, 0, err
	}

	var modpacks []*IndexedModpack
	err := s.db.WithContext(ctx).
		Order("download_count DESC").
		Offset(offset).
		Limit(limit).
		Find(&modpacks).Error

	return modpacks, total, err
}

// Indexed Modpack File operations
func (s *Store) UpsertIndexedModpackFile(ctx context.Context, file *IndexedModpackFile) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var existing IndexedModpackFile
		err := tx.Where("id = ?", file.ID).First(&existing).Error
		if err == gorm.ErrRecordNotFound {
			return tx.Create(file).Error
		}
		if err != nil {
			return err
		}
		return tx.Save(file).Error
	})
}

func (s *Store) GetIndexedModpackFiles(ctx context.Context, modpackID string) ([]*IndexedModpackFile, error) {
	var files []*IndexedModpackFile
	err := s.db.WithContext(ctx).
		Where("modpack_id = ?", modpackID).
		Order("file_date DESC").
		Find(&files).Error
	return files, err
}

// Checks if any servers are using the specified modpack
func (s *Store) CheckModpackInUse(ctx context.Context, modpackID string) ([]*Server, error) {
	var servers []*Server
	var configs []*ServerConfig

	// For manual modpacks, the CFSlug is set to "manual-{modpackID}"
	cfSlug := "manual-" + modpackID

	// Find all configs that reference this modpack
	if err := s.db.WithContext(ctx).Where("cf_slug = ?", cfSlug).Find(&configs).Error; err != nil {
		return nil, err
	}

	// Get the associated servers
	if len(configs) > 0 {
		serverIDs := make([]string, 0, len(configs))
		for _, config := range configs {
			serverIDs = append(serverIDs, config.ServerID)
		}
		if err := s.db.WithContext(ctx).Where("id IN ?", serverIDs).Find(&servers).Error; err != nil {
			return nil, err
		}
	}

	return servers, nil
}

// Deletes a modpack and all related records
func (s *Store) DeleteIndexedModpack(ctx context.Context, modpackID string) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// Delete modpack files
		if err := tx.Where("modpack_id = ?", modpackID).Delete(&IndexedModpackFile{}).Error; err != nil {
			return err
		}

		// Delete favorites
		if err := tx.Where("modpack_id = ?", modpackID).Delete(&ModpackFavorite{}).Error; err != nil {
			return err
		}

		// Delete the modpack itself
		return tx.Delete(&IndexedModpack{}, "id = ?", modpackID).Error
	})
}

// Modpack Favorite operations
func (s *Store) AddModpackFavorite(ctx context.Context, modpackID string) error {
	// Idempotent: a second add is a no-op instead of a duplicate row (and,
	// previously, a UNIQUE collision when two adds landed in the same second).
	fav, err := s.IsModpackFavorited(ctx, modpackID)
	if err != nil {
		return err
	}
	if fav {
		return nil
	}
	favorite := &ModpackFavorite{
		ID:        fmt.Sprintf("fav-%s-%s", modpackID, uuid.New().String()[:8]),
		ModpackID: modpackID,
	}
	return s.db.WithContext(ctx).Create(favorite).Error
}

func (s *Store) RemoveModpackFavorite(ctx context.Context, modpackID string) error {
	return s.db.WithContext(ctx).Where("modpack_id = ?", modpackID).Delete(&ModpackFavorite{}).Error
}

func (s *Store) IsModpackFavorited(ctx context.Context, modpackID string) (bool, error) {
	var count int64
	err := s.db.WithContext(ctx).Model(&ModpackFavorite{}).Where("modpack_id = ?", modpackID).Count(&count).Error
	return count > 0, err
}

func (s *Store) ListFavoriteModpacks(ctx context.Context) ([]*IndexedModpack, error) {
	var favorites []*ModpackFavorite
	err := s.db.WithContext(ctx).
		Preload("Modpack").
		Order("created_at DESC").
		Find(&favorites).Error
	if err != nil {
		return nil, err
	}

	modpacks := make([]*IndexedModpack, 0, len(favorites))
	for _, fav := range favorites {
		if fav.Modpack != nil {
			modpacks = append(modpacks, fav.Modpack)
		}
	}

	return modpacks, nil
}

// Global Settings operations (using ServerConfig with a special ID)
const GlobalSettingsID = "global-settings"

func (s *Store) GetGlobalSettings(ctx context.Context) (*ServerConfig, bool, error) {
	var config ServerConfig
	isNew := false
	err := s.db.WithContext(ctx).Where("id = ?", GlobalSettingsID).First(&config).Error
	if err != nil {
		if err == gorm.ErrRecordNotFound {
			// Create EMPTY global settings - no defaults!
			config = ServerConfig{
				ID:       GlobalSettingsID,
				ServerID: GlobalSettingsID,
			}
			if err := s.db.WithContext(ctx).Create(&config).Error; err != nil {
				return nil, isNew, err
			}

			isNew = true
			return &config, isNew, nil
		}
		return nil, isNew, err
	}
	return &config, isNew, nil
}

func (s *Store) UpdateGlobalSettings(ctx context.Context, config *ServerConfig) error {
	config.ID = GlobalSettingsID
	config.ServerID = GlobalSettingsID
	return s.db.WithContext(ctx).Save(config).Error
}

func (s *Store) SeedGlobalSettings() error {
	ctx := context.Background()
	_, isNew, err := s.GetGlobalSettings(ctx)
	if err != nil {
		return err
	}
	if isNew || s.cfg.Minecraft.ResetGlobal {
		gc := s.CreateDefaultServerConfig(GlobalSettingsID)
		if len(s.cfg.Minecraft.GlobalConfig) > 0 {
			mapstructure.WeakDecode(s.cfg.Minecraft.GlobalConfig, gc)
			gc.ID = GlobalSettingsID + "-config"
			gc.ServerID = GlobalSettingsID
		}
		return s.UpdateGlobalSettings(ctx, gc)
	}
	return nil
}

// ProxyConfig operations
func (s *Store) GetProxyConfig(ctx context.Context) (*ProxyConfig, bool, error) {
	var config ProxyConfig
	err := s.db.WithContext(ctx).First(&config).Error
	if err != nil {
		if err == gorm.ErrRecordNotFound {
			// Return default config if none exists
			return &ProxyConfig{
				ID:      "default",
				Enabled: false,
				BaseURL: "",
			}, true, nil
		}
		return nil, false, err
	}
	return &config, false, nil
}

func (s *Store) SaveProxyConfig(ctx context.Context, config *ProxyConfig) error {
	if config.ID == "" {
		config.ID = "default"
	}

	// Use Save to create or update
	return s.db.WithContext(ctx).Save(config).Error
}

// ProxyListener operations
func (s *Store) GetProxyListeners(ctx context.Context) ([]*ProxyListener, error) {
	var listeners []*ProxyListener
	err := s.db.WithContext(ctx).Order("is_default DESC, port ASC").Find(&listeners).Error
	if err != nil {
		return nil, err
	}
	return listeners, nil
}

func (s *Store) GetProxyListener(ctx context.Context, id string) (*ProxyListener, error) {
	var listener ProxyListener
	err := s.db.WithContext(ctx).First(&listener, "id = ?", id).Error
	if err != nil {
		return nil, err
	}
	return &listener, nil
}

func (s *Store) GetProxyListenerByPort(ctx context.Context, port int) (*ProxyListener, error) {
	var listener ProxyListener
	err := s.db.WithContext(ctx).First(&listener, "port = ?", port).Error
	if err != nil {
		return nil, err
	}
	return &listener, nil
}

func (s *Store) CreateProxyListener(ctx context.Context, listener *ProxyListener) error {
	if listener.ID == "" {
		listener.ID = uuid.New().String()
	}
	return s.db.WithContext(ctx).Create(listener).Error
}

func (s *Store) UpdateProxyListener(ctx context.Context, listener *ProxyListener) error {
	return s.db.WithContext(ctx).Save(listener).Error
}

func (s *Store) DeleteProxyListener(ctx context.Context, id string) error {
	// Don't delete if servers are using it
	var count int64
	s.db.Model(&Server{}).Where("proxy_listener_id = ?", id).Count(&count)
	if count > 0 {
		return fmt.Errorf("cannot delete listener: %d servers are using it", count)
	}

	return s.db.WithContext(ctx).Delete(&ProxyListener{}, "id = ?", id).Error
}

// Finds first available port for a proxy listener
func (s *Store) FindAvailableListenerPort(ctx context.Context) (int, error) {
	const startPort = 25565
	const maxPort = 65535

	// Get existing proxy listeners
	listeners, err := s.GetProxyListeners(ctx)
	if err != nil {
		return 0, fmt.Errorf("failed to get proxy listeners: %w", err)
	}

	// Get all servers
	servers, err := s.ListServers(ctx)
	if err != nil {
		return 0, fmt.Errorf("failed to list servers: %w", err)
	}

	// Build set of used ports from listeners and non-proxied servers
	usedPorts := make(map[int]bool)
	for _, l := range listeners {
		usedPorts[l.Port] = true
	}
	for _, srv := range servers {
		if srv.ProxyHostname == "" && srv.Port > 0 {
			usedPorts[srv.Port] = true
		}
	}

	// Find first available port
	for port := startPort; port <= maxPort; port++ {
		if usedPorts[port] {
			continue
		}

		// Check if any non-proxied module is using this port
		// proxyEnabled=false means we're checking for direct host binding
		conflict, err := s.CheckPortAvailability(ctx, port, "tcp", false, "", "")
		if err != nil {
			return 0, fmt.Errorf("failed to check port availability: %w", err)
		}
		if conflict != nil {
			continue
		}

		return port, nil
	}

	return 0, fmt.Errorf("no available ports found starting from %d", startPort)
}

// User operations
func (s *Store) CreateUser(ctx context.Context, user *User) error {
	if user.ID == "" {
		user.ID = uuid.New().String()
	}
	return s.db.WithContext(ctx).Create(user).Error
}

func (s *Store) GetUser(ctx context.Context, id string) (*User, error) {
	var user User
	err := s.db.WithContext(ctx).First(&user, "id = ?", id).Error
	if err != nil {
		if err == gorm.ErrRecordNotFound {
			return nil, fmt.Errorf("user not found")
		}
		return nil, err
	}
	return &user, nil
}

func (s *Store) GetUserByUsernameAndProvider(ctx context.Context, username, provider string) (*User, error) {
	var user User
	err := s.db.WithContext(ctx).First(&user, "username = ? AND auth_provider = ?", username, provider).Error
	if err != nil {
		if err == gorm.ErrRecordNotFound {
			return nil, fmt.Errorf("user not found")
		}
		return nil, err
	}
	return &user, nil
}

func (s *Store) GetUserByOIDCSubject(ctx context.Context, subject string) (*User, error) {
	var user User
	err := s.db.WithContext(ctx).First(&user, "oidc_subject = ?", subject).Error
	if err != nil {
		if err == gorm.ErrRecordNotFound {
			return nil, fmt.Errorf("user not found: %w", err)
		}
		return nil, err
	}
	return &user, nil
}

// GetUserByOIDCIssuerAndSubject resolves the sole valid OIDC identity key.
// A subject is unique only within an issuer, so lookups must always include
// both values. Callers must not fall back to a subject-only lookup.
func (s *Store) GetUserByOIDCIssuerAndSubject(ctx context.Context, issuer, subject string) (*User, error) {
	if issuer == "" || subject == "" {
		return nil, fmt.Errorf("issuer and subject are required")
	}
	var user User
	err := s.db.WithContext(ctx).First(&user, "oidc_issuer = ? AND oidc_subject = ?", issuer, subject).Error
	if err != nil {
		if err == gorm.ErrRecordNotFound {
			return nil, fmt.Errorf("user not found: %w", err)
		}
		return nil, err
	}
	return &user, nil
}

func (s *Store) ListUsers(ctx context.Context) ([]*User, error) {
	var users []*User
	err := s.db.WithContext(ctx).Order("created_at DESC").Find(&users).Error
	return users, err
}

func (s *Store) UpdateUserProfile(ctx context.Context, user *User) error {
	return updateUserFields(s.db.WithContext(ctx), user.ID, map[string]any{
		"username":  user.Username,
		"email":     user.Email,
		"is_active": user.IsActive,
	})
}

func (s *Store) UpdateUserLastLogin(ctx context.Context, userID string, at time.Time) error {
	return updateUserFields(s.db.WithContext(ctx), userID, map[string]any{"last_login": at.UTC()})
}

func (s *Store) UpdateUserPassword(ctx context.Context, userID, hash string) error {
	return updateUserFields(s.db.WithContext(ctx), userID, map[string]any{"password_hash": hash})
}

func updateUserFields(tx *gorm.DB, userID string, fields map[string]any) error {
	result := tx.Model(&User{}).Where("id = ?", userID).Updates(fields)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return gorm.ErrRecordNotFound
	}
	return nil
}

func (s *Store) DeleteUser(ctx context.Context, id string) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("user_id = ?", id).Delete(&Session{}).Error; err != nil {
			return err
		}
		if err := tx.Where("user_id = ?", id).Delete(&APIToken{}).Error; err != nil {
			return err
		}
		if err := tx.Where("user_id = ?", id).Delete(&UserRole{}).Error; err != nil {
			return err
		}
		if err := deleteUserTwoFactorRows(tx, id); err != nil {
			return err
		}
		result := tx.Delete(&User{}, "id = ?", id)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			return gorm.ErrRecordNotFound
		}
		return nil
	})
}

func (s *Store) CountUsers(ctx context.Context) (int64, error) {
	var count int64
	err := s.db.WithContext(ctx).Model(&User{}).Count(&count).Error
	return count, err
}

// Role operations
func (s *Store) SeedSystemRoles() error {
	roles := []Role{
		{ID: "role-admin", Name: "admin", Description: "Full system access", IsSystem: true},
		{ID: "role-user", Name: "user", Description: "Standard user access", IsSystem: true, IsDefault: true},
		{ID: "role-anonymous", Name: "anonymous", Description: "Unauthenticated user access", IsSystem: true},
	}
	for _, role := range roles {
		var existing Role
		if err := s.db.Where("name = ?", role.Name).First(&existing).Error; err == gorm.ErrRecordNotFound {
			if err := s.db.Create(&role).Error; err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Store) CreateRole(ctx context.Context, role *Role) error {
	if role.ID == "" {
		role.ID = uuid.New().String()
	}
	return s.db.WithContext(ctx).Create(role).Error
}

func (s *Store) GetRole(ctx context.Context, id string) (*Role, error) {
	var role Role
	err := s.db.WithContext(ctx).First(&role, "id = ?", id).Error
	if err != nil {
		if err == gorm.ErrRecordNotFound {
			return nil, fmt.Errorf("role not found")
		}
		return nil, err
	}
	return &role, nil
}

func (s *Store) ListRoles(ctx context.Context) ([]*Role, error) {
	var roles []*Role
	err := s.db.WithContext(ctx).Order("is_system DESC, name ASC").Find(&roles).Error
	return roles, err
}

func (s *Store) GetDefaultRoles(ctx context.Context) ([]*Role, error) {
	var roles []*Role
	err := s.db.WithContext(ctx).Where("is_default = ?", true).Find(&roles).Error
	return roles, err
}

func (s *Store) UpdateRole(ctx context.Context, role *Role) error {
	return s.db.WithContext(ctx).Save(role).Error
}

func (s *Store) DeleteRole(ctx context.Context, id string) error {
	var role Role
	if err := s.db.WithContext(ctx).First(&role, "id = ?", id).Error; err != nil {
		return err
	}
	if role.IsSystem {
		return fmt.Errorf("cannot delete system role")
	}
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("role_name = ?", role.Name).Delete(&UserRole{}).Error; err != nil {
			return err
		}
		return tx.Delete(&Role{}, "id = ?", id).Error
	})
}

// UserRole operations
func (s *Store) AssignRole(ctx context.Context, userID, roleName, source string) error {
	if source == "" {
		source = "local"
	}
	_, err := assignUserRole(s.db.WithContext(ctx), userID, roleName, source)
	return err
}

func assignUserRole(tx *gorm.DB, userID, roleName, source string) (bool, error) {
	// SQLite serializes this statement with other writes. Rechecking the
	// exact provenance in the statement also handles grants on older schemas.
	result := tx.Exec(`
		INSERT INTO user_roles (id, user_id, role_name, source, created_at)
		SELECT ?, ?, ?, ?, ?
		WHERE NOT EXISTS (
			SELECT 1 FROM user_roles WHERE user_id = ? AND role_name = ? AND source = ?
		)`, uuid.NewString(), userID, roleName, source, tx.NowFunc(), userID, roleName, source)
	return result.RowsAffected != 0, result.Error
}

func (s *Store) UnassignRole(ctx context.Context, userID, roleName string) error {
	return s.db.WithContext(ctx).
		Where("user_id = ? AND role_name = ? AND source <> ?", userID, roleName, oidcRoleSource).
		Delete(&UserRole{}).Error
}

var ErrLocalAdminGrantForbidden = errors.New("assigning the admin role requires roles/manage_wildcard")

// LocalRoleUpdate describes an explicit replacement of locally owned roles.
// A legacy effective-role list preserves provider-only grants without adopting
// them as new local grants.
type LocalRoleUpdate struct {
	Roles                []string
	LegacyEffectiveNames bool
	AllowAdminGrant      bool
}

func (s *Store) UpdateUserProfileAndRoles(ctx context.Context, userID string, email *string, active *bool, roles *LocalRoleUpdate) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// The profile UPDATE acquires the SQLite writer lock before checking
		// which grants exist and whether a new local admin grant is allowed.
		fields := map[string]any{"updated_at": tx.NowFunc()}
		if email != nil {
			fields["email"] = *email
		}
		if active != nil {
			fields["is_active"] = *active
		}
		if err := updateUserFields(tx, userID, fields); err != nil || roles == nil {
			return err
		}
		return replaceLocalRoleGrants(tx, userID, *roles)
	})
}

func replaceLocalRoleGrants(tx *gorm.DB, userID string, update LocalRoleUpdate) error {
	current, err := getUserRoleNames(tx.Where("user_roles.source <> ?", oidcRoleSource), userID)
	if err != nil {
		return err
	}
	local := make(map[string]bool, len(current))
	for _, role := range current {
		local[role] = true
	}
	providerOnly := map[string]bool{}
	if update.LegacyEffectiveNames {
		provider, err := getUserRoleNames(tx.Where("user_roles.source = ?", oidcRoleSource), userID)
		if err != nil {
			return err
		}
		for _, role := range provider {
			providerOnly[role] = !local[role]
		}
	}
	desired := make([]string, 0, len(update.Roles))
	for _, role := range update.Roles {
		if role == "" || providerOnly[role] {
			continue
		}
		if !local[role] {
			if strings.EqualFold(role, "admin") && !update.AllowAdminGrant {
				return ErrLocalAdminGrantForbidden
			}
			if _, err := assignUserRole(tx, userID, role, "local"); err != nil {
				return err
			}
			local[role] = true
		}
		desired = append(desired, role)
	}
	stale := tx.Where("user_id = ? AND source <> ?", userID, oidcRoleSource)
	if len(desired) > 0 {
		stale = stale.Where("role_name NOT IN ?", desired)
	}
	return stale.Delete(&UserRole{}).Error
}

// SetUserRolesBySource reconciles a user's role grants for exactly one source
// in a single transaction. Grants with any other source (local, admin, manual)
// are never read as "current", deleted, or reattributed. It returns the
// deterministic added/removed role names so callers can emit audit deltas.
//
// OIDC entitlement reconciliation uses this helper rather than the manual
// UnassignRole operation.
func (s *Store) SetUserRolesBySource(ctx context.Context, userID, source string, desired []string) (added, removed []string, err error) {
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		added, removed, err = setUserRolesBySource(tx, userID, source, desired)
		return err
	})
	if err != nil {
		return nil, nil, err
	}
	return added, removed, err
}

func setUserRolesBySource(tx *gorm.DB, userID, source string, desired []string) (added, removed []string, err error) {
	want := make(map[string]struct{}, len(desired))
	var names []string
	for _, name := range desired {
		if _, exists := want[name]; name != "" && !exists {
			want[name] = struct{}{}
			names = append(names, name)
		}
	}
	sort.Strings(names)

	// Delete first so standalone reconciliation acquires SQLite's writer lock
	// before reading or inserting grants. RETURNING reports the actual delta.
	query := tx.Where("user_id = ? AND source = ?", userID, source)
	if len(names) != 0 {
		query = query.Where("role_name NOT IN ?", names)
	}
	var deleted []UserRole
	if err := query.Clauses(clause.Returning{Columns: []clause.Column{{Name: "role_name"}}}).Delete(&deleted).Error; err != nil {
		return nil, nil, err
	}
	seen := make(map[string]struct{}, len(deleted))
	for _, grant := range deleted {
		if _, exists := seen[grant.RoleName]; !exists {
			removed = append(removed, grant.RoleName)
			seen[grant.RoleName] = struct{}{}
		}
	}
	sort.Strings(removed)

	for _, name := range names {
		inserted, err := assignUserRole(tx, userID, name, source)
		if err != nil {
			return nil, nil, err
		}
		if inserted {
			added = append(added, name)
		}
	}
	return added, removed, nil
}

func (s *Store) GetUserRoleNames(ctx context.Context, userID string) ([]string, error) {
	return getUserRoleNames(s.db.WithContext(ctx), userID)
}

func (s *Store) GetUserRoleNamesBySource(ctx context.Context, userID, source string) ([]string, error) {
	return getUserRoleNames(s.db.WithContext(ctx).Where("user_roles.source = ?", source), userID)
}

// GetUserLocalRoleNames includes grants administered outside OIDC.
func (s *Store) GetUserLocalRoleNames(ctx context.Context, userID string) ([]string, error) {
	return getUserRoleNames(s.db.WithContext(ctx).Where("user_roles.source <> ?", oidcRoleSource), userID)
}

func getUserRoleNames(tx *gorm.DB, userID string) ([]string, error) {
	var names []string
	err := tx.Model(&UserRole{}).
		Distinct("user_roles.role_name").
		Joins("LEFT JOIN roles ON roles.name = user_roles.role_name").
		Where("user_roles.user_id = ?", userID).
		Order("roles.is_system DESC, roles.name ASC, user_roles.role_name ASC").
		Pluck("user_roles.role_name", &names).Error
	if err != nil {
		return nil, err
	}
	return names, nil
}

// Session operations
func (s *Store) CreateSession(ctx context.Context, session *Session) error {
	if session.ID == "" {
		session.ID = uuid.New().String()
	}
	return s.db.WithContext(ctx).Create(session).Error
}

func (s *Store) GetSession(ctx context.Context, token string) (*Session, error) {
	var session Session
	err := s.db.WithContext(ctx).Preload("User").Where("token = ?", token).First(&session).Error
	// Compare instants so sessions remain valid across controller time zones.
	if err == gorm.ErrRecordNotFound || (err == nil && !session.ExpiresAt.After(time.Now())) {
		return nil, fmt.Errorf("session not found or expired")
	}
	if err != nil {
		return nil, err
	}
	return &session, nil
}

func (s *Store) DeleteSession(ctx context.Context, token string) error {
	return s.db.WithContext(ctx).Where("token = ?", token).Delete(&Session{}).Error
}

func (s *Store) DeleteUserSessionsByProvider(ctx context.Context, userID, provider string) error {
	return s.db.WithContext(ctx).Where("user_id = ? AND auth_provider = ?", userID, provider).Delete(&Session{}).Error
}

// DeleteUserSessionsExcept removes every stored session for userID, keeping the
// session identified by exceptToken when it is non-empty. Used after a password
// change so other sessions cannot outlive the credential rotation.
func (s *Store) DeleteUserSessionsExcept(ctx context.Context, userID, exceptToken string) error {
	q := s.db.WithContext(ctx).Where("user_id = ?", userID)
	if exceptToken != "" {
		q = q.Where("token <> ?", exceptToken)
	}
	return q.Delete(&Session{}).Error
}

func (s *Store) CleanExpiredSessions(ctx context.Context) error {
	return s.db.WithContext(ctx).
		Where("julianday(expires_at) <= julianday(?)", time.Now().UTC().Format(time.RFC3339Nano)).
		Delete(&Session{}).Error
}

// CleanAllSessions deletes all sessions (used when JWT secret changes).
func (s *Store) CleanAllSessions(ctx context.Context) error {
	return s.db.WithContext(ctx).Where("1 = 1").Delete(&Session{}).Error
}

// ResetAllUsers deletes all sessions, API tokens, user roles, registration
// invites, two-factor secrets and recovery codes, and users.
func (s *Store) ResetAllUsers(ctx context.Context) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("1 = 1").Delete(&Session{}).Error; err != nil {
			return fmt.Errorf("failed to delete sessions: %w", err)
		}
		if err := tx.Where("1 = 1").Delete(&APIToken{}).Error; err != nil {
			return fmt.Errorf("failed to delete api tokens: %w", err)
		}
		if err := tx.Where("1 = 1").Delete(&UserRole{}).Error; err != nil {
			return fmt.Errorf("failed to delete user roles: %w", err)
		}
		if err := tx.Where("1 = 1").Delete(&RegistrationInvite{}).Error; err != nil {
			return fmt.Errorf("failed to delete registration invites: %w", err)
		}
		if err := tx.Where("1 = 1").Delete(&UserRecoveryCode{}).Error; err != nil {
			return fmt.Errorf("failed to delete two-factor recovery codes: %w", err)
		}
		if err := tx.Where("1 = 1").Delete(&UserTOTP{}).Error; err != nil {
			return fmt.Errorf("failed to delete two-factor secrets: %w", err)
		}
		if err := tx.Where("1 = 1").Delete(&User{}).Error; err != nil {
			return fmt.Errorf("failed to delete users: %w", err)
		}
		return nil
	})
}

// APIToken operations
func (s *Store) CreateAPIToken(ctx context.Context, token *APIToken) error {
	if token.ID == "" {
		token.ID = uuid.New().String()
	}
	return s.db.WithContext(ctx).Create(token).Error
}

func (s *Store) GetAPITokenByHash(ctx context.Context, hash string) (*APIToken, error) {
	var token APIToken
	err := s.db.WithContext(ctx).Where("token_hash = ?", hash).First(&token).Error
	if err != nil {
		if err == gorm.ErrRecordNotFound {
			return nil, fmt.Errorf("api token not found")
		}
		return nil, err
	}
	return &token, nil
}

func (s *Store) ListAPITokensByUser(ctx context.Context, userID string) ([]APIToken, error) {
	var tokens []APIToken
	err := s.db.WithContext(ctx).Where("user_id = ? AND (is_module_token = ? OR is_module_token IS NULL)", userID, false).Order("created_at DESC").Find(&tokens).Error
	return tokens, err
}

func (s *Store) DeleteAPIToken(ctx context.Context, id, userID string) error {
	result := s.db.WithContext(ctx).Where("id = ? AND user_id = ?", id, userID).Delete(&APIToken{})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return fmt.Errorf("api token not found")
	}
	return nil
}

func (s *Store) DeleteAPITokenByID(ctx context.Context, id string) error {
	return s.db.WithContext(ctx).Where("id = ?", id).Delete(&APIToken{}).Error
}

func (s *Store) UpdateAPITokenLastUsed(ctx context.Context, id string) error {
	return s.db.WithContext(ctx).Model(&APIToken{}).Where("id = ?", id).Update("last_used_at", time.Now()).Error
}

// RegistrationInvite operations
func (s *Store) CreateRegistrationInvite(ctx context.Context, invite *RegistrationInvite) error {
	if invite.ID == "" {
		invite.ID = uuid.New().String()
	}
	return s.db.WithContext(ctx).Create(invite).Error
}

func (s *Store) GetRegistrationInvite(ctx context.Context, id string) (*RegistrationInvite, error) {
	var invite RegistrationInvite
	err := s.db.WithContext(ctx).First(&invite, "id = ?", id).Error
	if err != nil {
		if err == gorm.ErrRecordNotFound {
			return nil, fmt.Errorf("invite not found")
		}
		return nil, err
	}
	return &invite, nil
}

func (s *Store) GetRegistrationInviteByCode(ctx context.Context, code string) (*RegistrationInvite, error) {
	var invite RegistrationInvite
	err := s.db.WithContext(ctx).First(&invite, "code = ?", code).Error
	if err != nil {
		if err == gorm.ErrRecordNotFound {
			return nil, fmt.Errorf("invite not found")
		}
		return nil, err
	}
	return &invite, nil
}

func (s *Store) ListRegistrationInvites(ctx context.Context) ([]*RegistrationInvite, error) {
	var invites []*RegistrationInvite
	err := s.db.WithContext(ctx).Order("created_at DESC").Find(&invites).Error
	return invites, err
}

func (s *Store) IncrementInviteUseCount(ctx context.Context, id string) error {
	return s.db.WithContext(ctx).Model(&RegistrationInvite{}).Where("id = ?", id).
		Update("use_count", gorm.Expr("use_count + 1")).Error
}

func (s *Store) DeleteRegistrationInvite(ctx context.Context, id string) error {
	result := s.db.WithContext(ctx).Delete(&RegistrationInvite{}, "id = ?", id)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return gorm.ErrRecordNotFound
	}
	return nil
}

// SystemSetting operations

func (s *Store) GetSystemSetting(ctx context.Context, key string) (string, error) {
	var setting SystemSetting
	err := s.db.WithContext(ctx).First(&setting, "key = ?", key).Error
	if err != nil {
		return "", err
	}
	return setting.Value, nil
}

func (s *Store) SetSystemSetting(ctx context.Context, key, value string) error {
	setting := SystemSetting{Key: key, Value: value}
	return s.db.WithContext(ctx).Save(&setting).Error
}

// ScheduledTask operations
func (s *Store) CreateScheduledTask(ctx context.Context, task *ScheduledTask) error {
	if task.ID == "" {
		task.ID = uuid.New().String()
	}
	return s.db.WithContext(ctx).Create(task).Error
}

func (s *Store) GetScheduledTask(ctx context.Context, id string) (*ScheduledTask, error) {
	var task ScheduledTask
	err := s.db.WithContext(ctx).First(&task, "id = ?", id).Error
	if err != nil {
		if err == gorm.ErrRecordNotFound {
			return nil, ErrScheduledTaskNotFound
		}
		return nil, err
	}
	return &task, nil
}

func (s *Store) ListScheduledTasks(ctx context.Context, serverID string) ([]*ScheduledTask, error) {
	var tasks []*ScheduledTask
	query := s.db.WithContext(ctx)
	if serverID != "" {
		query = query.Where("server_id = ?", serverID)
	}
	err := query.Order("created_at DESC").Find(&tasks).Error
	return tasks, err
}

func (s *Store) ListAllScheduledTasks(ctx context.Context) ([]*ScheduledTask, error) {
	var tasks []*ScheduledTask
	err := s.db.WithContext(ctx).Order("next_run ASC NULLS LAST").Find(&tasks).Error
	return tasks, err
}

// ListChildTasks returns enabled chain steps of a parent in step order (MINE-142).
func (s *Store) ListChildTasks(ctx context.Context, parentID string) ([]*ScheduledTask, error) {
	var tasks []*ScheduledTask
	err := s.db.WithContext(ctx).
		Where("parent_task_id = ? AND status = ?", parentID, TaskStatusEnabled).
		Order("step_order ASC, created_at ASC").Find(&tasks).Error
	return tasks, err
}

func (s *Store) ListDueScheduledTasks(ctx context.Context, before time.Time) ([]*ScheduledTask, error) {
	var tasks []*ScheduledTask
	err := s.db.WithContext(ctx).
		Where("status = ? AND next_run IS NOT NULL AND next_run <= ?", TaskStatusEnabled, before).
		Order("next_run ASC").
		Find(&tasks).Error
	return tasks, err
}

// UpdateScheduledTask saves an edit of a task. It leaves restart_owed_since as it
// is: a run writes that by itself, maybe after the caller read the task.
func (s *Store) UpdateScheduledTask(ctx context.Context, task *ScheduledTask) error {
	return s.db.WithContext(ctx).Omit("RestartOwedSince").Save(task).Error
}

// ErrModUpdateScheduleChanged indicates the scheduling state observed by a
// writer was replaced by a schedule edit or status toggle.
var ErrModUpdateScheduleChanged = errors.New("mod update schedule changed")

func matchingTaskSchedule(tx *gorm.DB, task *ScheduledTask) *gorm.DB {
	return tx.Where("task_type = ? AND status = ? AND schedule = ?", task.TaskType, task.Status, task.Schedule).
		Where("COALESCE(cron_expr, '') = ? AND COALESCE(timezone, '') = ?", task.CronExpr, task.Timezone).
		Where("COALESCE(interval_secs, 0) = ? AND run_at IS ?", task.IntervalSecs, task.RunAt)
}

// matchingTaskDefinition fences every mutable policy-definition column written
// by UpdateModUpdatePolicy, so the definition cannot be restored from a stale
// snapshot when a concurrent edit changed any of them. Event triggers are JSON
// text; a legacy NULL matches the serialized nil slice.
func matchingTaskDefinition(tx *gorm.DB, task *ScheduledTask) *gorm.DB {
	eventTriggers := "null"
	if encoded, err := json.Marshal(task.EventTriggers); err == nil {
		eventTriggers = string(encoded)
	}
	return tx.
		Where("server_id = ? AND name = ?", task.ServerID, task.Name).
		Where("COALESCE(description, '') = ?", task.Description).
		Where("COALESCE(event_triggers, 'null') = ?", eventTriggers).
		Where("COALESCE(timeout, 0) = ? AND COALESCE(retry_count, 0) = ? AND COALESCE(retry_delay, 0) = ?", task.Timeout, task.RetryCount, task.RetryDelay).
		Where("COALESCE(require_online, 0) = ? AND COALESCE(failure_notify, 0) = ?", task.RequireOnline, task.FailureNotify).
		Where("parent_task_id IS ?", task.ParentTaskID).
		Where("COALESCE(step_order, 0) = ? AND COALESCE(time_offset_secs, 0) = ? AND COALESCE(continue_on_failure, 0) = ?", task.StepOrder, task.TimeOffsetSecs, task.ContinueOnFailure)
}

// UpdateModUpdatePolicy saves a task definition only while the observed
// schedule, status and full policy definition hold. The definition fence keeps
// a policy edit submitted from a stale snapshot from overwriting a newer one,
// including non-config fields such as retry_delay. Policy-only changes preserve
// scheduler deadlines.
func (s *Store) UpdateModUpdatePolicy(ctx context.Context, previous, task *ScheduledTask, scheduleChanged bool) (bool, error) {
	omit := []string{"ID", "Status", "CreatedAt", "LastRun", "RestartOwedSince"}
	if !scheduleChanged {
		omit = append(omit, "NextRun")
	}
	result := matchingTaskDefinition(matchingTaskSchedule(s.db.WithContext(ctx).Model(task), previous).
		Where("COALESCE(config, '') = ?", previous.Config), previous).
		Select("*").Omit(omit...).Updates(task)
	return result.RowsAffected != 0, result.Error
}

// AdvanceModUpdateSchedule refuses to advance a stale schedule, status,
// policy revision, or deadline. A one-shot claim persists its terminal status
// in the same guarded write. When the scheduled dispatcher supplies an
// execution, it is inserted in the same transaction: either both are durable
// or the slot stays due. SQL IS also matches a task whose observed deadline
// was NULL.
func (s *Store) AdvanceModUpdateSchedule(ctx context.Context, task *ScheduledTask, nextRun *time.Time, lastRun time.Time, persistStatus TaskStatus, execution *TaskExecution) error {
	updates := map[string]any{"next_run": nextRun, "last_run": lastRun}
	if persistStatus != "" {
		updates["status"] = persistStatus
	}
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		result := matchingTaskSchedule(tx.Model(&ScheduledTask{}), task).
			Where("COALESCE(config, '') = ?", task.Config).
			Where("id = ? AND next_run IS ?", task.ID, task.NextRun).
			Updates(updates)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			return ErrModUpdateScheduleChanged
		}
		if execution == nil {
			return nil
		}
		// A failure here rolls the claim back, leaving the task due and the
		// run unclaimed.
		if err := tx.Create(execution).Error; err != nil {
			return fmt.Errorf("record claimed task execution: %w", err)
		}
		return nil
	})
}

// ToggleModUpdateSchedule updates scheduling fields without writing a stale
// policy definition or execution record.
func (s *Store) ToggleModUpdateSchedule(ctx context.Context, previous, task *ScheduledTask) (bool, error) {
	result := matchingTaskSchedule(s.db.WithContext(ctx).Model(&ScheduledTask{}), previous).
		Where("id = ?", task.ID).Updates(map[string]any{"status": task.Status, "next_run": task.NextRun})
	return result.RowsAffected != 0, result.Error
}

// DisableInvalidModUpdateSchedule avoids disabling a replacement schedule
// when calculation from the scheduler's earlier snapshot fails.
func (s *Store) DisableInvalidModUpdateSchedule(ctx context.Context, task *ScheduledTask) error {
	return matchingTaskSchedule(s.db.WithContext(ctx).Model(&ScheduledTask{}), task).
		Where("id = ? AND next_run IS ?", task.ID, task.NextRun).Update("status", TaskStatusDisabled).Error
}

func (s *Store) DeleteScheduledTask(ctx context.Context, id string) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// Delete executions first
		if err := tx.Where("task_id = ?", id).Delete(&TaskExecution{}).Error; err != nil {
			return err
		}
		// Delete task
		return tx.Delete(&ScheduledTask{}, "id = ?", id).Error
	})
}

func (s *Store) UpdateTaskNextRun(ctx context.Context, taskID string, nextRun *time.Time, lastRun *time.Time) error {
	updates := map[string]interface{}{
		"next_run": nextRun,
	}
	if lastRun != nil {
		updates["last_run"] = lastRun
	}
	return s.db.WithContext(ctx).Model(&ScheduledTask{}).Where("id = ?", taskID).Updates(updates).Error
}

// SetTaskRestartOwedSince records when the copy ended whose restart a modpack run of
// the task put off.
func (s *Store) SetTaskRestartOwedSince(ctx context.Context, taskID string, at time.Time) error {
	return s.db.WithContext(ctx).Model(&ScheduledTask{}).Where("id = ?", taskID).Update("restart_owed_since", at).Error
}

// TaskExecution operations
func (s *Store) CreateTaskExecution(ctx context.Context, execution *TaskExecution) error {
	if execution.ID == "" {
		execution.ID = uuid.New().String()
	}
	return s.db.WithContext(ctx).Create(execution).Error
}

func (s *Store) GetTaskExecution(ctx context.Context, id string) (*TaskExecution, error) {
	var execution TaskExecution
	err := s.db.WithContext(ctx).First(&execution, "id = ?", id).Error
	if err != nil {
		if err == gorm.ErrRecordNotFound {
			return nil, fmt.Errorf("task execution not found")
		}
		return nil, err
	}
	return &execution, nil
}

func (s *Store) ListTaskExecutions(ctx context.Context, taskID string, limit int) ([]*TaskExecution, error) {
	var executions []*TaskExecution
	query := s.db.WithContext(ctx).Where("task_id = ?", taskID).Order("started_at DESC")
	if limit > 0 {
		query = query.Limit(limit)
	}
	err := query.Find(&executions).Error
	return executions, err
}

func (s *Store) ListServerTaskExecutions(ctx context.Context, serverID string, limit int) ([]*TaskExecution, error) {
	var executions []*TaskExecution
	query := s.db.WithContext(ctx).Where("server_id = ?", serverID).Order("started_at DESC")
	if limit > 0 {
		query = query.Limit(limit)
	}
	err := query.Find(&executions).Error
	return executions, err
}

func (s *Store) UpdateTaskExecution(ctx context.Context, execution *TaskExecution) error {
	return s.db.WithContext(ctx).Save(execution).Error
}

// UpdateTaskExecutionOutput replaces only the output column. Chain-stop
// bookkeeping must not rewrite a terminal status, error or end time that a
// cancellation or another writer already recorded. It reports whether a row
// was updated.
func (s *Store) UpdateTaskExecutionOutput(ctx context.Context, id, output string) (bool, error) {
	res := s.db.WithContext(ctx).Model(&TaskExecution{}).
		Where("id = ?", id).
		Update("output", output)
	if res.Error != nil {
		return false, res.Error
	}
	return res.RowsAffected == 1, nil
}

// UpdateTaskExecutionIfRunning applies an outcome only while the durable row is
// still running. A cancellation or another writer that already reached a
// terminal state keeps its outcome, so a late worker cannot overwrite it. It
// reports whether the row was updated.
func (s *Store) UpdateTaskExecutionIfRunning(ctx context.Context, execution *TaskExecution) (bool, error) {
	if execution == nil {
		return false, nil
	}
	res := s.db.WithContext(ctx).Model(&TaskExecution{}).
		Where("id = ? AND status = ?", execution.ID, ExecutionStatusRunning).
		Updates(map[string]any{
			"status":    execution.Status,
			"ended_at":  execution.EndedAt,
			"duration":  execution.Duration,
			"output":    execution.Output,
			"error":     execution.Error,
			"retry_num": execution.RetryNum,
		})
	if res.Error != nil {
		return false, res.Error
	}
	return res.RowsAffected == 1, nil
}

func (s *Store) DeleteTaskExecutions(ctx context.Context, taskID string) error {
	return s.db.WithContext(ctx).Where("task_id = ?", taskID).Delete(&TaskExecution{}).Error
}

// HasRunningExecution reports whether an active execution is recorded as running
// in the database for the given task (SCH-5).
func (s *Store) HasRunningExecution(ctx context.Context, taskID string) (bool, error) {
	var count int64
	err := s.db.WithContext(ctx).Model(&TaskExecution{}).
		Where("task_id = ? AND status = ?", taskID, ExecutionStatusRunning).
		Count(&count).Error
	if err != nil {
		return false, err
	}
	return count > 0, nil
}

// HasRunningExecutionForServer reports whether any task execution recorded as
// running belongs to the given server. Callers that stop or replace a server's
// data (such as a backup restore) use it to refuse while scheduled work owns it.
func (s *Store) HasRunningExecutionForServer(ctx context.Context, serverID string) (bool, error) {
	var count int64
	err := s.db.WithContext(ctx).Model(&TaskExecution{}).
		Where("server_id = ? AND status = ?", serverID, ExecutionStatusRunning).
		Count(&count).Error
	if err != nil {
		return false, err
	}
	return count > 0, nil
}

// FailOrphanedTaskExecutions marks all task executions currently recorded in
// the 'running' state as failed with the given reason. This is invoked during
// scheduler startup to resolve executions left dangling by an unexpected daemon
// crash or host reboot.
func (s *Store) FailOrphanedTaskExecutions(ctx context.Context, reason string) (int64, error) {
	now := time.Now()
	res := s.db.WithContext(ctx).Model(&TaskExecution{}).
		Where("status = ?", ExecutionStatusRunning).
		Updates(map[string]any{
			"status":   ExecutionStatusFailed,
			"error":    reason,
			"ended_at": &now,
		})
	return res.RowsAffected, res.Error
}

// Node operations

func (s *Store) CreateNode(ctx context.Context, node *Node) error {
	if node.ID == "" {
		node.ID = uuid.New().String()
	}
	if node.Status == "" {
		node.Status = NodeStatusOffline
	}
	if node.EndpointGeneration == 0 {
		node.EndpointGeneration = 1
	}
	// New nodes are legacy endpoints until an operator opts into a managed
	// agent. Never auto-enroll or infer a transport from a host string.
	if node.Transport == "" {
		node.Transport = NodeTransportLegacy
	}
	if node.EnrollmentState == "" {
		node.EnrollmentState = NodeEnrollmentStateLegacy
	}
	err := s.db.WithContext(ctx).Select("ID", "Name", "Host", "AdvertisedIP", "TLSCACert", "TLSCert", "TLSKey", "TLSEnabled", "TLSSkipVerify", "MaxMemoryMB", "MaxServers", "Enabled", "Status", "IsLocal", "StorageRoot", "ControllerStorageRoot", "EndpointGeneration", "DaemonID", "Transport", "EnrollmentState", "EnrollmentID", "EnrollmentExpiresAt", "ProtocolVersion", "CapabilitiesJSON", "CapabilityOwner", "CredentialGeneration", "KeyFingerprint", "TokenFingerprint", "LastHeartbeat", "CreatedAt", "UpdatedAt").Create(node).Error
	if err != nil {
		return fmt.Errorf("failed to create node: %w", err)
	}
	return nil
}

// ErrNodeNotFound indicates that no node exists with the requested ID.
var ErrNodeNotFound = errors.New("node not found")

// ErrNodeUpdateConflict means a concurrent change replaced the node binding.
var ErrNodeUpdateConflict = errors.New("node changed during update")

func (s *Store) GetNode(ctx context.Context, id string) (*Node, error) {
	var node Node
	err := s.db.WithContext(ctx).First(&node, "id = ?", id).Error
	if err != nil {
		if err == gorm.ErrRecordNotFound {
			return nil, ErrNodeNotFound
		}
		return nil, err
	}
	return &node, nil
}

func (s *Store) ListNodes(ctx context.Context) ([]*Node, error) {
	var nodes []*Node
	err := s.db.WithContext(ctx).Order("is_local DESC, name ASC").Find(&nodes).Error
	return nodes, err
}

// lockNode reads a node for a change, inside a transaction of the caller. The
// UPDATE changes nothing but takes SQLite's writer lock, as
// takeServerConfigWriterLock does, so the row stays as it was read until the
// transaction ends.
func (s *Store) lockNode(ctx context.Context, id string) (*Node, error) {
	err := s.db.WithContext(ctx).Model(&Node{}).Where("id = ?", id).UpdateColumn("id", gorm.Expr("id")).Error
	if err != nil {
		return nil, err
	}
	return s.GetNode(ctx, id)
}

// UpdateNode saves an existing node. Managed-only nodes keep control-plane
// state under the claim, revocation and heartbeat writers.
func (s *Store) UpdateNode(ctx context.Context, node *Node) error {
	if node == nil || node.ID == "" {
		return errors.New("node id is required")
	}
	return s.Transaction(ctx, func(tx *Store) error {
		current, err := tx.lockNode(ctx, node.ID)
		if err != nil {
			return err
		}
		return tx.saveNodeUpdate(ctx, current, node, nil)
	})
}

// EditNode applies the columns changed by an operator settings edit to the
// locked row. The callback must not call Docker or the network.
func (s *Store) EditNode(ctx context.Context, id string, edit func(*Node) ([]string, error)) (*Node, error) {
	var node *Node
	err := s.Transaction(ctx, func(tx *Store) error {
		var err error
		if node, err = tx.lockNode(ctx, id); err != nil {
			return err
		}
		current := *node
		fields, err := edit(node)
		if err != nil {
			return err
		}
		if len(fields) == 0 {
			return nil
		}
		return tx.saveNodeUpdate(ctx, &current, node, fields)
	})
	return node, err
}

// saveNodeUpdate uses the current node read under the transaction's writer lock.
func (s *Store) saveNodeUpdate(ctx context.Context, current, node *Node, fields []string) error {
	managedOnly := strings.HasPrefix(current.Host, NodeAgentEndpointPrefix)
	if managedOnly {
		if !node.CreatedAt.Equal(current.CreatedAt) {
			return ErrNodeUpdateConflict
		}
		if !current.SameEndpoint(node) {
			return ErrManagedNodeEndpointReadOnly
		}
	} else if strings.HasPrefix(node.Host, NodeAgentEndpointPrefix) {
		return ErrManagedNodeEndpointReadOnly
	}
	if !current.SameEndpoint(node) {
		node.EndpointGeneration = current.EndpointGeneration + 1
		if fields != nil {
			fields = append(slices.Clone(fields), "endpoint_generation")
		}
	} else {
		node.EndpointGeneration = current.EndpointGeneration
	}
	row := s.db.WithContext(ctx).Where("id = ?", current.ID)
	if managedOnly {
		settings := []string{"name", "advertised_ip", "max_memory_mb", "max_servers", "enabled", "storage_root", "controller_storage_root"}
		if fields == nil {
			fields = settings
		}
		for _, field := range fields {
			if !slices.Contains(settings, field) {
				return fmt.Errorf("managed node setting is read-only: %s", field)
			}
		}
	}
	var res *gorm.DB
	if fields == nil {
		res = row.Model(&Node{}).Select("*").Updates(node)
	} else {
		// Return the current control-plane state along with the edited settings.
		res = row.Model(node).Clauses(clause.Returning{}).Select(fields).Updates(node)
	}
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return ErrNodeNotFound
	}
	return nil
}

// ErrNodeCheckSuperseded is returned when a node was removed, or got another
// endpoint or daemon, after a check of it had read its row.
var ErrNodeCheckSuperseded = errors.New("the node was removed or changed during the check")

// RecordNodeCheck saves what a check of a node found: its status and, for a
// node that is online, its daemon ID and heartbeat. checked is the row that the
// check read, with the findings filled in. No other column is written, because
// an operator may have changed the node since. The findings are dropped unless
// the row is still there with the endpoint that was checked.
func (s *Store) RecordNodeCheck(ctx context.Context, checked *Node) error {
	row := s.db.WithContext(ctx).Model(&Node{}).
		Where("id = ? AND host = ? AND COALESCE(endpoint_generation, 0) = ?", checked.ID, checked.Host, checked.EndpointGeneration)
	found := map[string]any{"status": checked.Status}
	if checked.Status == NodeStatusOnline {
		// Another check may have accepted a daemon in the meantime.
		row = row.Where("COALESCE(daemon_id, '') IN ('', ?)", checked.DaemonID)
		found["daemon_id"], found["last_heartbeat"] = checked.DaemonID, checked.LastHeartbeat
	}
	res := row.Updates(found)
	if res.Error == nil && res.RowsAffected == 0 {
		return ErrNodeCheckSuperseded
	}
	return res.Error
}

// RecordNodeTimeout saves a node as offline because its daemon did not answer a
// check in time. That is weaker than an answer, so it changes nothing when the
// node got a heartbeat or another endpoint since the check read checked. It also
// leaves a managed node to its agent: the panel may not reach that daemon.
func (s *Store) RecordNodeTimeout(ctx context.Context, checked *Node) error {
	return s.db.WithContext(ctx).Model(&Node{}).
		Where("id = ? AND COALESCE(endpoint_generation, 0) = ? AND last_heartbeat IS ? AND COALESCE(transport, '') <> ?",
			checked.ID, checked.EndpointGeneration, checked.LastHeartbeat, NodeTransportManagedAgent).
		Update("status", NodeStatusOffline).Error
}

func (s *Store) DeleteNode(ctx context.Context, id string) error {
	// One statement decides, so that no server or module can arrive between the
	// check and the delete. The reads below only say why it was refused.
	res := s.db.WithContext(ctx).Where(`id = ? AND COALESCE(is_local, 0) = 0
		AND NOT EXISTS (SELECT 1 FROM servers WHERE node_id = nodes.id)
		AND NOT EXISTS (SELECT 1 FROM modules WHERE node_id = nodes.id)`, id).Delete(&Node{})
	if res.Error != nil || res.RowsAffected > 0 {
		return res.Error
	}

	var node Node
	if err := s.db.WithContext(ctx).First(&node, "id = ?", id).Error; err != nil {
		if err == gorm.ErrRecordNotFound {
			return ErrNodeNotFound
		}
		return err
	}
	if node.IsLocal {
		return fmt.Errorf("cannot delete local node")
	}

	var serverCount int64
	if err := s.db.WithContext(ctx).Model(&Server{}).Where("node_id = ?", id).Count(&serverCount).Error; err != nil {
		return err
	}
	if serverCount > 0 {
		return fmt.Errorf("cannot delete node with %d active servers", serverCount)
	}

	var moduleCount int64
	if err := s.db.WithContext(ctx).Model(&Module{}).Where("node_id = ?", id).Count(&moduleCount).Error; err != nil {
		return err
	}
	if moduleCount > 0 {
		return fmt.Errorf("cannot delete node with %d active modules", moduleCount)
	}

	return errors.New("cannot delete node: it was in use a moment ago, try again")
}

// EnsureDefaultNode is retained for backwards compatibility but no longer
// seeds a phantom "default" node. Fresh installs start with zero nodes and
// operators register Docker daemons explicitly via the Nodes settings UI.
// It returns the existing local node if one is present, and an error
// otherwise so callers surface "no nodes registered" instead of silently
// falling back to a node that does not exist.
func (s *Store) EnsureDefaultNode(ctx context.Context) (*Node, error) {
	var node Node
	err := s.db.WithContext(ctx).First(&node, "id = ?", "default").Error
	if err == nil {
		return &node, nil
	}
	if err != gorm.ErrRecordNotFound {
		return nil, err
	}
	return nil, fmt.Errorf("no default node registered: add a Docker node in Settings before creating servers")
}

func (s *Store) SeedDefaultNode() error {
	// Intentionally a no-op: default-node seeding was removed so no phantom
	// node exists on fresh installs. Existing databases keep their rows.
	return nil
}

func (s *Store) GetNodeStats(ctx context.Context, nodeID string) (allocatedMemMB int64, serverCount int, runningCount int, err error) {
	type serverAgg struct {
		ServerCount  int
		TotalMemory  int64
		RunningCount int
	}
	var agg serverAgg
	err = s.db.WithContext(ctx).Model(&Server{}).
		Select("COUNT(*) as server_count, COALESCE(SUM(memory), 0) as total_memory, COALESCE(SUM(CASE WHEN status = 'running' THEN 1 ELSE 0 END), 0) as running_count").
		Where("node_id = ?", nodeID).
		Scan(&agg).Error
	if err != nil {
		return 0, 0, 0, err
	}
	return agg.TotalMemory, agg.ServerCount, agg.RunningCount, nil
}

// GetNodeRunningMemoryMB returns the sum of memory for all active (running or starting) servers on a node.
func (s *Store) GetNodeRunningMemoryMB(ctx context.Context, nodeID string) (int64, error) {
	var runningMem int64
	err := s.db.WithContext(ctx).Model(&Server{}).
		Select("COALESCE(SUM(memory), 0)").
		Where("node_id = ? AND status IN (?, ?)", nodeID, StatusRunning, StatusStarting).
		Scan(&runningMem).Error
	return runningMem, err
}

func (s *Store) ListNodesWithStats(ctx context.Context) ([]*Node, error) {
	nodes, err := s.ListNodes(ctx)
	if err != nil {
		return nil, err
	}

	for _, node := range nodes {
		mem, count, running, err := s.GetNodeStats(ctx, node.ID)
		if err != nil {
			return nil, err
		}
		node.AllocatedMemoryMB = mem
		node.ServerCount = count
		node.RunningCount = running
	}

	return nodes, nil
}

func (s *Store) ListServersByNode(ctx context.Context, nodeID string) ([]*Server, error) {
	var servers []*Server
	err := s.db.WithContext(ctx).Where("node_id = ?", nodeID).Order("created_at DESC").Find(&servers).Error
	return servers, err
}

func (s *Store) ListModulesByNode(ctx context.Context, nodeID string) ([]*Module, error) {
	var modules []*Module
	err := s.db.WithContext(ctx).Where("node_id = ?", nodeID).Order("created_at DESC").Find(&modules).Error
	return modules, err
}

func (s *Store) CleanOldTaskExecutions(ctx context.Context, olderThan time.Time, keepMinimum int) error {
	// Get all task IDs
	var taskIDs []string
	if err := s.db.WithContext(ctx).Model(&ScheduledTask{}).Pluck("id", &taskIDs).Error; err != nil {
		return err
	}

	for _, taskID := range taskIDs {
		// Count total executions for this task
		var count int64
		if err := s.db.WithContext(ctx).Model(&TaskExecution{}).Where("task_id = ?", taskID).Count(&count).Error; err != nil {
			continue
		}

		// Only delete if we have more than the minimum to keep
		if count > int64(keepMinimum) {
			// Get the IDs of executions we want to keep (the most recent ones)
			var keepIDs []string
			s.db.WithContext(ctx).Model(&TaskExecution{}).
				Where("task_id = ?", taskID).
				Order("started_at DESC").
				Limit(keepMinimum).
				Pluck("id", &keepIDs)

			// Delete old executions that are not in the keep list
			s.db.WithContext(ctx).
				Where("task_id = ? AND started_at < ? AND id NOT IN ?", taskID, olderThan, keepIDs).
				Delete(&TaskExecution{})
		}
	}
	return nil
}

// ModuleTemplate operations
func (s *Store) CreateModuleTemplate(ctx context.Context, template *ModuleTemplate) error {
	if template.ID == "" {
		template.ID = uuid.New().String()
	}
	return s.db.WithContext(ctx).Create(template).Error
}

func (s *Store) GetModuleTemplate(ctx context.Context, id string) (*ModuleTemplate, error) {
	var template ModuleTemplate
	err := s.db.WithContext(ctx).First(&template, "id = ?", id).Error
	if err != nil {
		if err == gorm.ErrRecordNotFound {
			return nil, fmt.Errorf("module template not found")
		}
		return nil, err
	}
	return &template, nil
}

func (s *Store) GetModuleTemplateByName(ctx context.Context, name string) (*ModuleTemplate, error) {
	var template ModuleTemplate
	err := s.db.WithContext(ctx).First(&template, "name = ?", name).Error
	if err != nil {
		if err == gorm.ErrRecordNotFound {
			return nil, fmt.Errorf("module template not found")
		}
		return nil, err
	}
	return &template, nil
}

func (s *Store) ListModuleTemplates(ctx context.Context) ([]*ModuleTemplate, error) {
	var templates []*ModuleTemplate
	err := s.db.WithContext(ctx).Order("type ASC, name ASC").Find(&templates).Error
	return templates, err
}

func (s *Store) ListBuiltinModuleTemplates(ctx context.Context) ([]*ModuleTemplate, error) {
	var templates []*ModuleTemplate
	err := s.db.WithContext(ctx).Where("type = ?", ModuleTemplateTypeBuiltin).Order("name ASC").Find(&templates).Error
	return templates, err
}

func (s *Store) UpdateModuleTemplate(ctx context.Context, template *ModuleTemplate) error {
	return s.db.WithContext(ctx).Save(template).Error
}

func (s *Store) DeleteModuleTemplate(ctx context.Context, id string) error {
	// Check if any modules use this template
	var count int64
	s.db.Model(&Module{}).Where("template_id = ?", id).Count(&count)
	if count > 0 {
		return fmt.Errorf("cannot delete template: %d modules are using it", count)
	}
	return s.db.WithContext(ctx).Delete(&ModuleTemplate{}, "id = ?", id).Error
}

// UpsertModuleTemplate creates or updates a module template by ID
func (s *Store) UpsertModuleTemplate(ctx context.Context, template *ModuleTemplate) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var existing ModuleTemplate
		err := tx.Where("id = ?", template.ID).First(&existing).Error
		if err == gorm.ErrRecordNotFound {
			return tx.Create(template).Error
		}
		if err != nil {
			return err
		}
		// Preserve created_at when updating
		template.CreatedAt = existing.CreatedAt
		// Use Select("*") to force update of all columns including JSON-serialized fields
		return tx.Model(&existing).Select("*").Omit("created_at").Updates(template).Error
	})
}

// Module operations
func (s *Store) CreateModule(ctx context.Context, module *Module) error {
	if module.ID == "" {
		module.ID = uuid.New().String()
	}
	return s.db.WithContext(ctx).Create(module).Error
}

func (s *Store) GetModule(ctx context.Context, id string) (*Module, error) {
	var module Module
	err := s.db.WithContext(ctx).First(&module, "id = ?", id).Error
	if err != nil {
		if err == gorm.ErrRecordNotFound {
			return nil, fmt.Errorf("module not found")
		}
		return nil, err
	}
	return &module, nil
}

func (s *Store) ListModules(ctx context.Context) ([]*Module, error) {
	var modules []*Module
	err := s.db.WithContext(ctx).Order("created_at DESC").Find(&modules).Error
	return modules, err
}

func (s *Store) ListServerModules(ctx context.Context, serverID string) ([]*Module, error) {
	var modules []*Module
	err := s.db.WithContext(ctx).Where("server_id = ?", serverID).Order("name ASC").Find(&modules).Error
	return modules, err
}

func (s *Store) ListModulesByTemplate(ctx context.Context, templateID string) ([]*Module, error) {
	var modules []*Module
	err := s.db.WithContext(ctx).Where("template_id = ?", templateID).Order("created_at DESC").Find(&modules).Error
	return modules, err
}

// UpdateModule preserves the lifecycle fields that have dedicated writers.
// A settings edit may save a row read before a start or seeded install completed.
func (s *Store) UpdateModule(ctx context.Context, module *Module) error {
	return s.db.WithContext(ctx).Omit("PendingStartContainerID", "ManagedBlueMapWebapp").Save(module).Error
}

const (
	BlueMapWebappPending           = "pending-v5.29-jit"
	BlueMapWebappAwaitingContainer = "ready-v5.29-jit"
	BlueMapWebappAwaitingStart     = "start-pending-v5.29-jit"
	BlueMapWebappReady             = "v5.29-jit"
)

func (m *Module) HasSeededBlueMapWebapp() bool {
	switch m.ManagedBlueMapWebapp {
	case BlueMapWebappAwaitingContainer, BlueMapWebappAwaitingStart, BlueMapWebappReady:
		return true
	default:
		return false
	}
}

func BlueMapWebappConfiguredPhase(startImmediately bool) string {
	if startImmediately {
		return BlueMapWebappAwaitingStart
	}
	return BlueMapWebappAwaitingContainer
}

// CompleteManagedBlueMapWebapp advances only the empty-container row for the
// exact server assignment held by the managed installer.
func (s *Store) CompleteManagedBlueMapWebapp(ctx context.Context, id, serverID, nodeID string, startImmediately bool) error {
	result := s.db.WithContext(ctx).Model(&Module{}).
		Where("id = ? AND server_id = ? AND node_id = ? AND template_id = ? AND container_id = ? AND managed_bluemap_webapp = ?",
			id, serverID, nodeID, "builtin-bluemap", "", BlueMapWebappPending).
		Update("managed_bluemap_webapp", BlueMapWebappConfiguredPhase(startImmediately))
	if result.Error == nil && result.RowsAffected != 1 {
		return fmt.Errorf("managed BlueMap install changed before webapp completion")
	}
	return result.Error
}

// RequestManagedBlueMapFirstStart records a newly confirmed start request
// before the stopped-by-request install has acquired any container.
func (s *Store) RequestManagedBlueMapFirstStart(ctx context.Context, id string) error {
	result := s.db.WithContext(ctx).Model(&Module{}).
		Where("id = ? AND container_id = ? AND managed_bluemap_webapp = ?", id, "", BlueMapWebappAwaitingContainer).
		Update("managed_bluemap_webapp", BlueMapWebappAwaitingStart)
	if result.Error == nil && result.RowsAffected != 1 {
		return fmt.Errorf("managed BlueMap install changed before starting")
	}
	return result.Error
}

// UpdateModuleStartState saves only what a lifecycle action decides, so it keeps
// settings saved since the row was read. That includes the container ID, which
// an UpdateModule with an older row may have undone, and the node it is on. The
// caller must hold the server's module lifecycle gate.
func (s *Store) UpdateModuleStartState(ctx context.Context, module *Module) error {
	fields := map[string]any{
		"node_id":                    module.NodeID,
		"container_id":               module.ContainerID,
		"status":                     module.Status,
		"last_started":               module.LastStarted,
		"pending_start_container_id": module.PendingStartContainerID,
	}
	recordManagedBlueMapFirstContainer(fields, module.ContainerID)
	result := s.db.WithContext(ctx).Model(&Module{}).Where("id = ?", module.ID).Updates(fields)
	if result.Error == nil && result.RowsAffected == 0 {
		return gorm.ErrRecordNotFound
	}
	return result.Error
}

// ClearModulePendingStart records that the start of this container is finished.
// It also consumes a seeded BlueMap install's first-start request for this
// running container. Concurrent edits to ordinary settings stay intact.
func (s *Store) ClearModulePendingStart(ctx context.Context, id, containerID string) error {
	return s.db.WithContext(ctx).Model(&Module{}).
		Where("id = ? AND pending_start_container_id = ?", id, containerID).
		Updates(map[string]any{
			"pending_start_container_id": "",
			"managed_bluemap_webapp": gorm.Expr("CASE WHEN managed_bluemap_webapp = ? AND container_id = ? AND status = ? THEN ? ELSE managed_bluemap_webapp END",
				BlueMapWebappAwaitingStart, containerID, ModuleStatusRunning, BlueMapWebappReady),
		}).Error
}

// UpdateModuleContainerID records a discovered container without changing user
// configuration, including advancing seeded BlueMap past its first container.
func (s *Store) UpdateModuleContainerID(ctx context.Context, id string, containerID string) error {
	fields := map[string]any{"container_id": containerID}
	recordManagedBlueMapFirstContainer(fields, containerID)
	return s.db.WithContext(ctx).Model(&Module{}).Where("id = ?", id).Updates(fields).Error
}

// RecordManagedBlueMapFirstContainer records a verified daemon observation as
// one field-only update. A retry cannot overwrite another container or settle
// a changed first-provision request.
func (s *Store) RecordManagedBlueMapFirstContainer(ctx context.Context, id, phase, containerID string, status ModuleStatus) error {
	if containerID == "" || (phase != BlueMapWebappAwaitingContainer && phase != BlueMapWebappAwaitingStart) {
		return fmt.Errorf("managed BlueMap first container requires a matching unfinished install")
	}
	fields := map[string]any{"container_id": containerID, "status": status}
	recordManagedBlueMapFirstContainer(fields, containerID)
	result := s.db.WithContext(ctx).Model(&Module{}).
		Where("id = ? AND COALESCE(container_id, '') = '' AND managed_bluemap_webapp = ? AND template_id = ?",
			id, phase, "builtin-bluemap").Updates(fields)
	if result.Error == nil && result.RowsAffected != 1 {
		return fmt.Errorf("managed BlueMap first container changed during adoption")
	}
	return result.Error
}

// For a stopped-by-request install, its first container settles the install in
// the same write. A pending start instead waits for its start to finish.
func recordManagedBlueMapFirstContainer(fields map[string]any, containerID string) {
	if containerID != "" {
		fields["managed_bluemap_webapp"] = gorm.Expr("CASE WHEN managed_bluemap_webapp = ? THEN ? ELSE managed_bluemap_webapp END",
			BlueMapWebappAwaitingContainer, BlueMapWebappReady)
	}
}

// ClearModuleContainerID records that a container is gone and reports whether it
// did. It leaves a module that has another container by now alone.
func (s *Store) ClearModuleContainerID(ctx context.Context, id, containerID string) (bool, error) {
	result := s.db.WithContext(ctx).Model(&Module{}).Where("id = ? AND container_id = ?", id, containerID).Update("container_id", "")
	return result.RowsAffected > 0, result.Error
}

// UpdateModuleStatus is a targeted column update. Reconciliation must never
// write a whole module row: another subsystem may be writing ContainerID at
// the same time.
func (s *Store) UpdateModuleStatus(ctx context.Context, id string, status ModuleStatus) error {
	return s.db.WithContext(ctx).Model(&Module{}).Where("id = ?", id).Update("status", status).Error
}

// CorrectModuleStatus replaces a stored status that turned out to be wrong,
// unless an action has changed it by now.
func (s *Store) CorrectModuleStatus(ctx context.Context, id string, from, to ModuleStatus) error {
	return s.db.WithContext(ctx).Model(&Module{}).Where("id = ? AND status = ?", id, from).Update("status", to).Error
}

// RecordModuleStatus saves a status observed on a container, unless the module
// has another container by now.
func (s *Store) RecordModuleStatus(ctx context.Context, id, containerID string, status ModuleStatus) error {
	return s.db.WithContext(ctx).Model(&Module{}).Where("id = ? AND container_id = ?", id, containerID).Update("status", status).Error
}

// RecordModuleContainerGone records a module whose container is gone as stopped
// and reports whether it did. It leaves a module that has another container by
// now alone.
func (s *Store) RecordModuleContainerGone(ctx context.Context, id, containerID string) (bool, error) {
	result := s.db.WithContext(ctx).Model(&Module{}).
		Where("id = ? AND COALESCE(container_id, '') = ?", id, containerID).
		Updates(map[string]any{"container_id": "", "status": ModuleStatusStopped})
	return result.RowsAffected > 0, result.Error
}

// SettleModuleWithoutContainer records a module as stopped if it is starting or
// stopping and has no container, and reports whether it did. Nothing else would
// settle these two.
func (s *Store) SettleModuleWithoutContainer(ctx context.Context, id string) (bool, error) {
	result := s.db.WithContext(ctx).Model(&Module{}).
		Where("id = ? AND COALESCE(container_id, '') = '' AND status IN ?", id, []ModuleStatus{ModuleStatusStarting, ModuleStatusStopping}).
		Update("status", ModuleStatusStopped)
	return result.RowsAffected > 0, result.Error
}

// RecordModuleContainerRemoved clears the container ID and saves the status in one
// write, so that nothing reads one without the other. The caller must hold the
// server's module lifecycle gate.
func (s *Store) RecordModuleContainerRemoved(ctx context.Context, id string, status ModuleStatus) error {
	return s.db.WithContext(ctx).Model(&Module{}).Where("id = ?", id).
		Updates(map[string]any{"container_id": "", "status": status}).Error
}

// RecordStalledModuleCreation marks a creation that produced no container as
// failed, unless it has ended by now.
func (s *Store) RecordStalledModuleCreation(ctx context.Context, id string) error {
	return s.db.WithContext(ctx).Model(&Module{}).
		Where("id = ? AND COALESCE(container_id, '') = '' AND status = ?", id, ModuleStatusCreating).
		Update("status", ModuleStatusError).Error
}

// RecordModuleStopped saves that a container was stopped, unless the module has
// another container, or was moved to another node, by now.
func (s *Store) RecordModuleStopped(ctx context.Context, id, containerID string) error {
	return s.db.WithContext(ctx).Model(&Module{}).Where("id = ? AND container_id = ?", id, containerID).Updates(map[string]any{
		"status":                     ModuleStatusStopped,
		"pending_start_container_id": "",
	}).Error
}

// UpdateModuleHostExtensionApproval writes only the persisted host-extension
// approval marker. It never touches live module fields or staged rows, so a
// user grant can be refreshed without accidentally applying a staged change.
func (s *Store) UpdateModuleHostExtensionApproval(ctx context.Context, id, approval string) error {
	return s.db.WithContext(ctx).Model(&Module{}).Where("id = ?", id).
		Update("host_extension_approval", approval).Error
}

// RecordCreatedModuleContainer recovers the result of Docker create after a
// canceled write. Record the ID and stopped state together, and leave a row
// that has already moved beyond creation alone.
func (s *Store) RecordCreatedModuleContainer(ctx context.Context, id, containerID string) error {
	fields := map[string]any{"container_id": containerID, "status": ModuleStatusStopped}
	recordManagedBlueMapFirstContainer(fields, containerID)
	return s.db.WithContext(ctx).Model(&Module{}).
		Where("id = ? AND status = ?", id, ModuleStatusCreating).
		Updates(fields).Error
}

// MoveServerModulesToNode retargets every module on a server after the parent
// migrates. Source sidecar containers are left in place; records follow the
// parent so the reconciler can recreate on the new node without purging data.
func (s *Store) MoveServerModulesToNode(ctx context.Context, serverID, nodeID string) error {
	return s.db.WithContext(ctx).Model(&Module{}).Where("server_id = ?", serverID).Updates(map[string]interface{}{
		"node_id":      nodeID,
		"container_id": "",
		"status":       ModuleStatusStopped,
	}).Error
}

func (s *Store) DeleteModule(ctx context.Context, id string) error {
	return s.db.WithContext(ctx).Delete(&Module{}, "id = ?", id).Error
}

// GetModuleByHostPort finds a module that uses the specified host port
func (s *Store) GetModuleByHostPort(ctx context.Context, port int) (*Module, error) {
	var modules []*Module
	if err := s.db.WithContext(ctx).Find(&modules).Error; err != nil {
		return nil, err
	}

	for _, module := range modules {
		for _, p := range module.Ports {
			if p != nil && int(p.HostPort) == port {
				return module, nil
			}
		}
	}

	return nil, nil
}

// PortConflict represents a port conflict with details
type PortConflict struct {
	Module   *Module
	Port     int
	Protocol string
	Reason   string
}

// CheckPortAvailability checks if a port can be used by a module, considering:
// - Non-proxied ports: exclusive (Docker binds to host)
// - Proxied TCP: can share if different hostname (TCP proxy routes by hostname)
// - Proxied UDP: exclusive (UDP proxy only supports one route per port)
//
// Returns nil if port is available, or a PortConflict if not.
// excludeModuleID allows excluding the current module when updating.
func (s *Store) CheckPortAvailability(ctx context.Context, hostPort int, protocol string, proxyEnabled bool, hostname string, excludeModuleID string) (*PortConflict, error) {
	var modules []*Module
	if err := s.db.WithContext(ctx).Find(&modules).Error; err != nil {
		return nil, err
	}

	for _, module := range modules {
		if module.ID == excludeModuleID {
			continue
		}

		for _, p := range module.Ports {
			if p == nil || int(p.HostPort) != hostPort {
				continue
			}

			existingProtocol := p.Protocol
			if existingProtocol == "" {
				existingProtocol = "tcp"
			}

			// TCP and UDP use separate port spaces
			if existingProtocol != protocol {
				continue
			}

			// Non-proxied ports bind directly to host
			if !proxyEnabled || !p.ProxyEnabled {
				return &PortConflict{
					Module:   module,
					Port:     hostPort,
					Protocol: protocol,
					Reason:   "port is bound directly to host by another module",
				}, nil
			}

			// Proxied UDP: exclusive (no hostname routing)
			if protocol == "udp" {
				return &PortConflict{
					Module:   module,
					Port:     hostPort,
					Protocol: protocol,
					Reason:   "UDP proxy port already in use",
				}, nil
			}

			// Proxied TCP: allows hostname-based routing, no conflict here
		}
	}

	return nil, nil
}

func (s *Store) GetModuleByContainerID(ctx context.Context, containerID string) (*Module, error) {
	var module Module
	err := s.db.WithContext(ctx).Where("container_id = ?", containerID).First(&module).Error
	if err != nil {
		if err == gorm.ErrRecordNotFound {
			return nil, nil
		}
		return nil, err
	}
	return &module, nil
}

func (s *Store) ListAutoStartModules(ctx context.Context) ([]*Module, error) {
	var modules []*Module
	err := s.db.WithContext(ctx).Where("auto_start = ? AND detached = ?", true, false).Find(&modules).Error
	return modules, err
}

func (s *Store) ListModulesFollowingServerLifecycle(ctx context.Context, serverID string) ([]*Module, error) {
	var modules []*Module
	err := s.db.WithContext(ctx).Where("server_id = ? AND follow_server_lifecycle = ?", serverID, true).Find(&modules).Error
	return modules, err
}

// ListEventTriggeredTasks returns all enabled tasks subscribed to the given event for a server.
// EventTriggers is stored as a JSON array, so we filter in Go.
func (s *Store) ListEventTriggeredTasks(ctx context.Context, serverID string, eventType v1.TriggeredEventType) ([]*ScheduledTask, error) {
	var tasks []*ScheduledTask
	err := s.db.WithContext(ctx).
		Where("server_id = ? AND status = ? AND schedule = ?",
			serverID, TaskStatusEnabled, ScheduleTypeEvent).
		Find(&tasks).Error
	if err != nil {
		return nil, err
	}
	matching := make([]*ScheduledTask, 0, len(tasks))
	for _, t := range tasks {
		for _, e := range t.EventTriggers {
			if e == eventType {
				matching = append(matching, t)
				break
			}
		}
	}
	return matching, nil
}

// NormalizeModLoaderForType normalizes modloader string to uppercase TYPE for Minecraft server containers
func NormalizeModLoaderForType(loader ModLoader) string {
	s := strings.TrimPrefix(string(loader), "MOD_LOADER_")
	switch strings.ToLower(s) {
	case "vanilla":
		return "VANILLA"
	case "forge":
		return "FORGE"
	case "fabric":
		return "FABRIC"
	case "quilt":
		return "QUILT"
	case "paper":
		return "PAPER"
	case "folia":
		return "FOLIA"
	case "spigot":
		return "SPIGOT"
	case "bukkit":
		return "BUKKIT"
	case "purpur":
		return "PURPUR"
	case "spongevanilla", "sponge_vanilla":
		return "SPONGEVANILLA"
	case "mohist":
		return "MOHIST"
	case "catserver":
		return "CATSERVER"
	case "arclight":
		return "ARCLIGHT"
	case "auto_curseforge", "curseforge":
		return "AUTO_CURSEFORGE"
	case "modrinth":
		return "MODRINTH"
	case "neoforge":
		return "NEOFORGE"
	case "custom":
		return "CUSTOM"
	case "bedrock":
		return "BEDROCK"
	default:
		return strings.ToUpper(s)
	}
}
