// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package activity

import (
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	storage "github.com/athNdev/carbon-panel/internal/db"
)

// Event names written by the audit trail (MINE-141, SEC-3).
const (
	EventAuthLogin                 = "auth.login"
	EventAuthLoginFailed           = "auth.login_failed"
	EventAuthDenied                = "auth.denied"
	EventAuthRecoveryUsed          = "auth.recovery_used"
	EventAuthTokenRevoked          = "auth.token_revoked"
	EventAuthLogout                = "auth.logout"
	EventServerStart               = "server.start"
	EventServerStop                = "server.stop"
	EventServerRestart             = "server.restart"
	EventServerPause               = "server.pause"
	EventServerDeepSleep           = "server.deep_sleep"
	EventServerCreate              = "server.create"
	EventServerUpdate              = "server.update"
	EventServerImage               = "server.image"
	EventServerDelete              = "server.delete"
	EventServerExport              = "server.export"
	EventServerPrivilegedOverrides = "server.privileged_overrides"
	EventServerOperationResolve    = "server.operation.resolve"
	// EventBackupRestoreInterrupted records how an interrupted backup restore
	// was marked failed during startup recovery or operator resolution.
	EventBackupRestoreInterrupted = storage.EventBackupRestoreInterrupted
	// EventBackupRestore records a restore that replaced the server's data.
	// EventBackupRestoreRefused records a restore refused before any stop or
	// data mutation; properties carry the backup id and a stable reason.
	EventBackupRestore        = "backup.restore"
	EventBackupRestoreRefused = "backup.restore.refused"
	EventModInstall           = "mod.install"
	EventModUpdate            = "mod.update"
	EventModRemove            = "mod.remove"

	// Scheduled task definition and manual execution control (OSS-507).
	// Subject type is "task" for definition changes and "task_execution" for
	// manual trigger/cancel rows; ServerID carries the owning server.
	EventTaskCreate  = "task.create"
	EventTaskUpdate  = "task.update"
	EventTaskDelete  = "task.delete"
	EventTaskToggle  = "task.toggle"
	EventTaskTrigger = "task.trigger"
	EventTaskCancel  = "task.cancel"

	// These events describe committed changes to the live config row during a
	// due batch. A revert restores the prior values and makes the item retryable.
	EventStagedConfigApply  = "staged_config.apply"
	EventStagedConfigRevert = "staged_config.revert"

	// EventServerCommand records one attempted console command, including a
	// failed send. Properties carry only the command verb (bounded to 64
	// bytes), the original command's byte length, the silent flag and the
	// send outcome; arguments are never stored.
	EventServerCommand = "server.command"

	// Player management actions (OSS-345). Each typed moderation action, its
	// undo and each bulk job carries a request id linking it to the player
	// action journal. Subject type is "player" and subject id is the opaque
	// pl_* identity key. ServerID carries the action's scope independently.
	EventPlayerKick            = "player.kick"
	EventPlayerBan             = "player.ban"
	EventPlayerPardon          = "player.pardon"
	EventPlayerOp              = "player.op"
	EventPlayerDeop            = "player.deop"
	EventPlayerWhitelistAdd    = "player.whitelist.add"
	EventPlayerWhitelistRemove = "player.whitelist.remove"
	EventPlayerBulk            = "player.bulk"
	EventPlayerUndo            = "player.undo"
	EventPlayerSkinRefresh     = "player.skin.refresh"

	// World Library bind and unbind operations (OSS-362). Subject type is
	// "server" and subject id is the owning server. RequestID is the
	// journaled operation key so retries and crash recovery emit exactly one
	// event per operation.
	EventWorldBind   = "world.bind"
	EventWorldUnbind = "world.unbind"

	// Administrative identity and node mutations (OSS-358). Each row records
	// only stable identity and change-shape properties; passwords, API-token
	// plaintext, invite codes/PINs, TLS material and endpoint credentials are
	// never copied into properties.
	EventNodeCreate            = "node.create"
	EventNodeUpdate            = "node.update"
	EventNodeDelete            = "node.delete"
	EventNodeTLSClear          = "node.tls_credentials_clear"
	EventUserCreate            = "user.create"
	EventUserUpdate            = "user.update"
	EventUserDelete            = "user.delete"
	EventRoleCreate            = "role.create"
	EventRoleUpdate            = "role.update"
	EventRoleDelete            = "role.delete"
	EventRolePermissionsUpdate = "role.permissions_update"
	EventRoleAssign            = "role.assign"
	EventRoleUnassign          = "role.unassign"
	EventAuthSettingsUpdate    = "auth.settings_update"
	EventInviteCreate          = "auth.invite.create"
	EventInviteDelete          = "auth.invite.delete"
	EventAPITokenCreate        = "auth.api_token.create"

	// Subuser grant changes (OSS-358). Subject type is "server" and subject
	// and server id are the server whose grant changed. Properties carry the
	// target user id and, for a set, the granted permissions.
	EventSubuserSet    = "subuser.set"
	EventSubuserRemove = "subuser.remove"

	// EventModuleHostExtensionProvisionDenied records a refused background
	// provision/recreate of a module with the named host-extension profile.
	// Properties carry module, template, server and a stable reason; the
	// actor is intentionally empty because system paths never impersonate a
	// user.
	EventModuleHostExtensionProvisionDenied = "module.host_extension.provision_denied"

	// Two-factor sign-in changes. Subject type is "user" and subject id the
	// account whose second factor changed. Secrets, authenticator codes and
	// recovery codes are never copied into properties. A two-factor sign-in
	// itself is recorded as EventAuthLogin or EventAuthLoginFailed with a
	// "factor" property.
	EventTwoFactorEnable                  = "auth.two_factor.enable"
	EventTwoFactorDisable                 = "auth.two_factor.disable"
	EventTwoFactorRecoveryCodesRegenerate = "auth.two_factor.recovery_codes_regenerate"
	// EventUserTwoFactorReset records an administrator removing another
	// user's second factor.
	EventUserTwoFactorReset = "user.two_factor_reset"
)

// Entry is a single audit record.
type Entry struct {
	ActorID    string
	ActorName  string
	IP         string
	Event      string
	SubjectTyp string
	SubjectID  string
	ServerID   string
	Properties string
	RequestID  string
}

// Log appends one audit record and returns any write error. Best-effort callers
// can log and continue. Transactional callers return the error to abort the commit.
func Log(db *gorm.DB, e Entry) error {
	return db.Create(&storage.ActivityLog{
		ID:         uuid.New().String(),
		ActorID:    e.ActorID,
		ActorName:  e.ActorName,
		IP:         e.IP,
		Event:      e.Event,
		SubjectTyp: e.SubjectTyp,
		SubjectID:  e.SubjectID,
		ServerID:   e.ServerID,
		Properties: e.Properties,
		RequestID:  e.RequestID,
	}).Error
}

// LogOnce appends an audit record only when no record with the same request
// id, event and subject already exists. A non-empty request id is required to
// make the operation-owned event idempotent across retries and crash recovery.
func LogOnce(db *gorm.DB, e Entry) error {
	if e.RequestID == "" {
		return Log(db, e)
	}
	var count int64
	if err := db.Model(&storage.ActivityLog{}).
		Where("request_id = ? AND event = ? AND subject_id = ?", e.RequestID, e.Event, e.SubjectID).
		Limit(1).
		Count(&count).Error; err != nil {
		return err
	}
	if count > 0 {
		return nil
	}
	return Log(db, e)
}

// Prune deletes records older than olderThan, always keeping at least
// minKeep newest rows. Returns rows deleted.
func Prune(db *gorm.DB, olderThan time.Time, minKeep int) (int64, error) {
	var keepIDs []string
	if err := db.Model(&storage.ActivityLog{}).
		Order("created_at DESC").
		Limit(minKeep).
		Pluck("id", &keepIDs).Error; err != nil {
		return 0, err
	}
	res := db.Where("created_at < ?", olderThan)
	if len(keepIDs) > 0 {
		res = res.Where("id NOT IN ?", keepIDs)
	}
	res = res.Delete(&storage.ActivityLog{})
	return res.RowsAffected, res.Error
}

// List returns newest-first records filtered by server, actor and time. Two
// records can share a timestamp, so rowid, which follows the order of the
// inserts, decides between them. The id is random and says nothing about order.
func List(db *gorm.DB, serverID, actor string, since time.Time, limit int) ([]storage.ActivityLog, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	q := db.Model(&storage.ActivityLog{}).Order("created_at DESC, rowid DESC").Limit(limit)
	if serverID != "" {
		q = q.Where(`(server_id = ? OR
			((server_id IS NULL OR server_id = '') AND subject_type = ? AND subject_id = ?))`,
			serverID, "server", serverID)
	}
	if actor != "" {
		q = q.Where("actor_id = ? OR actor_name = ?", actor, actor)
	}
	if !since.IsZero() {
		q = q.Where("created_at >= ?", since)
	}
	var out []storage.ActivityLog
	return out, q.Find(&out).Error
}
