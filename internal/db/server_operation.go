package db

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Server operation phases. Terminal phases release the per-server active lock.
const (
	ServerOperationPrepared  = "prepared"
	ServerOperationExecuting = "executing"
	ServerOperationComplete  = "complete"
	ServerOperationFailed    = "failed"
	ServerOperationRecovered = "recovered"
)

// ServerOperationRetention is how long a finished lifecycle journal row is kept.
const ServerOperationRetention = 30 * 24 * time.Hour

// ErrActiveOperation is returned when a server already has an operation row
// that still owns its lock. Callers must not mutate that world.
var ErrActiveOperation = errors.New("server already has an active operation")

// ErrServerOperationConflict means a request key already names different intent.
var ErrServerOperationConflict = errors.New("idempotency key conflicts with existing operation identity or payload")

// RestoreInterruptedNote is the recovery note prefix that distinguishes an
// interrupted restore from one that can still be running.
const RestoreInterruptedNote = "restore was interrupted; confirm the world before starting the server."

// ErrRestoreNotInterrupted prevents releasing a restore that may still be running.
var ErrRestoreNotInterrupted = errors.New("restore has not been marked interrupted by startup recovery")

// ServerOperation retains uncertain external effects across controller restarts.
// ActiveServer is released only by an explicit successful finalization or recovery.
type ServerOperation struct {
	ID         string `gorm:"primaryKey"`
	ServerID   string `gorm:"uniqueIndex:server_operation_request"`
	RequestKey string `gorm:"uniqueIndex:server_operation_request"`
	NodeID     string
	// EndpointGeneration is the node endpoint this operation was bound to.
	EndpointGeneration int64
	// DaemonID is the Docker daemon id accepted for that endpoint at the time
	// the operation was recorded. Empty when the node had not been observed yet.
	DaemonID     string
	ContainerID  string
	Kind         string
	PayloadHash  string
	Phase        string
	LastError    string
	ActiveServer *string `gorm:"uniqueIndex"`
	CreatedAt    time.Time
	UpdatedAt    time.Time
}

// IsInterruptedRestore reports an active restore that startup has held for operator review.
func (op *ServerOperation) IsInterruptedRestore() bool {
	return op.ActiveServer != nil && op.Kind == "restore" && strings.HasPrefix(op.LastError, RestoreInterruptedNote)
}

func (s *Store) BeginServerOperation(ctx context.Context, serverID, nodeID, containerID, key, kind, digest string) (*ServerOperation, bool, error) {
	if serverID == "" || key == "" || digest == "" {
		return nil, false, errors.New("operation requires server, request key and payload digest")
	}
	var op ServerOperation
	reused := false
	// Only a request that is not in the journal at this read takes the writer
	// lock. One that is there takes no lock, so it does not wait for a writer.
	var recorded int64
	if err := s.db.WithContext(ctx).Model(&ServerOperation{}).
		Where("server_id = ? AND request_key = ?", serverID, key).Count(&recorded).Error; err != nil {
		return &op, false, err
	}
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if recorded == 0 {
			if err := takeServerOperationWriterLock(tx, serverID, key); err != nil {
				return err
			}
		}
		lookupErr := tx.Where("server_id = ? AND request_key = ?", serverID, key).First(&op).Error
		binding, bindErr := lookupNodeBinding(tx, nodeID)
		if bindErr != nil {
			return bindErr
		}
		if lookupErr == nil {
			if op.PayloadHash != digest || op.Kind != kind || op.NodeID != nodeID || op.ContainerID != containerID || op.EndpointGeneration != binding.generation || daemonIdentityConflicts(op.DaemonID, binding.daemonID) {
				return ErrServerOperationConflict
			}
			reused = true
			return nil
		}
		if !errors.Is(lookupErr, gorm.ErrRecordNotFound) {
			return lookupErr
		}
		op = ServerOperation{ID: uuid.NewString(), ServerID: serverID, NodeID: nodeID, ContainerID: containerID, EndpointGeneration: binding.generation, DaemonID: binding.daemonID, RequestKey: key, Kind: kind, PayloadHash: digest, Phase: ServerOperationPrepared, ActiveServer: &serverID}
		if err := tx.Create(&op).Error; err != nil {
			if strings.Contains(err.Error(), "active_server") {
				return ErrActiveOperation
			}
			return err
		}
		return nil
	})
	return &op, reused, err
}

// takeServerOperationWriterLock takes SQLite's writer lock before a new
// operation's lookup. A deferred transaction that reads first and inserts
// later fails with "database is locked" when another connection writes in
// between, and busy_timeout does not make it wait. The UPDATE changes nothing.
// It matches no row, or the row of this request when the same request was
// recorded since the caller looked; with no row it still starts the write
// transaction.
func takeServerOperationWriterLock(tx *gorm.DB, serverID, key string) error {
	return tx.Model(&ServerOperation{}).Where("server_id = ? AND request_key = ?", serverID, key).
		UpdateColumn("request_key", gorm.Expr("request_key")).Error
}

type nodeBinding struct {
	generation int64
	daemonID   string
}

func lookupNodeBinding(tx *gorm.DB, nodeID string) (nodeBinding, error) {
	if strings.TrimSpace(nodeID) == "" {
		return nodeBinding{}, nil
	}
	var node Node
	err := tx.Where("id = ?", nodeID).First(&node).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nodeBinding{}, nil
	}
	if err != nil {
		return nodeBinding{}, err
	}
	return nodeBinding{generation: node.EndpointGeneration, daemonID: node.DaemonID}, nil
}

func daemonIdentityConflicts(recorded, current string) bool {
	return recorded != "" && current != "" && recorded != current
}

// NoteActiveServerOperation records the next action on a lock that must stay
// held. It does not change the phase or release ActiveServer.
func (s *Store) NoteActiveServerOperation(ctx context.Context, id, detail string) error {
	r := s.db.WithContext(ctx).Model(&ServerOperation{}).
		Where("id = ? AND active_server IS NOT NULL", id).
		Updates(map[string]any{"last_error": detail, "updated_at": time.Now().UTC()})
	if r.Error != nil {
		return r.Error
	}
	if r.RowsAffected != 1 {
		return fmt.Errorf("operation %s is no longer active", id)
	}
	return nil
}

func (s *Store) AdvanceServerOperation(ctx context.Context, id, from, to, detail string) error {
	return advanceServerOperation(s.db.WithContext(ctx), id, from, to, detail)
}

func advanceServerOperation(db *gorm.DB, id, from, to, detail string) error {
	updates := map[string]any{"phase": to, "last_error": detail, "updated_at": time.Now().UTC()}
	if to == ServerOperationComplete || to == ServerOperationRecovered || to == ServerOperationFailed {
		updates["active_server"] = nil
	}
	r := db.Model(&ServerOperation{}).Where("id = ? AND phase = ? AND active_server IS NOT NULL", id, from).Updates(updates)
	if r.Error != nil {
		return r.Error
	}
	if r.RowsAffected != 1 {
		return fmt.Errorf("operation %s phase changed; reconcile before retry", id)
	}
	return nil
}

// ServerBinding is the node a server used, and that node's endpoint, when a
// container observation was accepted. With an endpoint generation of zero only
// the node is compared. An empty daemon ID was not known, and is not compared.
type ServerBinding struct {
	NodeID             string
	EndpointGeneration int64
	DaemonID           string
}

// RecoverServerOperation releases an operation on the strength of a container
// observation, only while the server still has the binding the observation was
// accepted for. The binding is compared in the update itself, so no node edit
// can fall between the comparison and the release.
func (s *Store) RecoverServerOperation(ctx context.Context, id, from, detail string, binding ServerBinding) error {
	r := s.boundOperation(ctx, id, from, binding).Updates(map[string]any{"phase": ServerOperationRecovered, "active_server": nil, "last_error": detail, "updated_at": time.Now().UTC()})
	if r.Error != nil {
		return r.Error
	}
	if r.RowsAffected != 1 {
		return fmt.Errorf("operation %s was not released: its phase or its server's node binding changed", id)
	}
	return nil
}

// CheckServerOperationBinding returns an error unless the operation is still
// active in phase and its server still has the binding. Recovery that writes
// before it releases calls it first, so that it does not write on the strength
// of an observation that no longer counts.
func (s *Store) CheckServerOperationBinding(ctx context.Context, id, phase string, binding ServerBinding) error {
	var count int64
	if err := s.boundOperation(ctx, id, phase, binding).Count(&count).Error; err != nil {
		return err
	}
	if count != 1 {
		return fmt.Errorf("operation %s was left alone: its phase or its server's node binding changed", id)
	}
	return nil
}

// HoldServerOperation returns an error unless the operation is still active in
// phase. Called first in a transaction it is a write, so nothing else can release
// the operation, or add work for its server, until that transaction ends.
func (s *Store) HoldServerOperation(ctx context.Context, id, phase string) error {
	r := s.db.WithContext(ctx).Model(&ServerOperation{}).
		Where("id = ? AND phase = ? AND active_server IS NOT NULL", id, phase).
		UpdateColumn("phase", phase)
	if r.Error != nil {
		return r.Error
	}
	if r.RowsAffected != 1 {
		return fmt.Errorf("operation %s is no longer active in phase %s", id, phase)
	}
	return nil
}

// boundOperation selects one active operation while its server has the binding.
func (s *Store) boundOperation(ctx context.Context, id, phase string, binding ServerBinding) *gorm.DB {
	q := s.db.WithContext(ctx).Model(&ServerOperation{}).
		Where("id = ? AND phase = ? AND active_server IS NOT NULL", id, phase).
		Where("EXISTS (SELECT 1 FROM servers WHERE servers.id = server_operations.server_id AND COALESCE(servers.node_id, '') = ?)", binding.NodeID)
	if binding.EndpointGeneration != 0 {
		q = q.Where("EXISTS (SELECT 1 FROM nodes WHERE nodes.id = ? AND nodes.endpoint_generation = ? AND (? = '' OR COALESCE(nodes.daemon_id, '') IN ('', ?)))",
			binding.NodeID, binding.EndpointGeneration, binding.DaemonID, binding.DaemonID)
	}
	return q
}

// HasCompletedServerOperationForRequest reports whether any journaled step for
// this server already completed under requestID. A step key is
// requestID + ":" + kind, so matching the reconstructed key covers every step
// kind, including a kind introduced after the request completed.
func (s *Store) HasCompletedServerOperationForRequest(ctx context.Context, serverID, requestID string) (bool, error) {
	requestID = strings.TrimSpace(requestID)
	if serverID == "" || requestID == "" {
		return false, nil
	}
	var count int64
	err := s.db.WithContext(ctx).Model(&ServerOperation{}).
		Where("server_id = ? AND phase = ? AND request_key = ? || ':' || kind",
			serverID, ServerOperationComplete, requestID).
		Count(&count).Error
	if err != nil {
		return false, err
	}
	return count > 0, nil
}

// ListActiveServerOperations returns every operation that still owns a server lock.
// Startup recovery observes the container state for each one before any retry is
// allowed, instead of treating an interrupted mutation as if it never happened.
func (s *Store) ListActiveServerOperations(ctx context.Context) ([]ServerOperation, error) {
	var ops []ServerOperation
	err := s.db.WithContext(ctx).Where("active_server IS NOT NULL").Order("created_at asc").Find(&ops).Error
	return ops, err
}

// ErrServerOperationActive indicates the server is still owned by an active
// lifecycle operation. Journal read failures return a different error so callers
// can distinguish "owned" from "unknown".
var ErrServerOperationActive = errors.New("server operation requires completion or recovery")

func (s *Store) AssertNoServerOperation(ctx context.Context, serverID string) error {
	var op ServerOperation
	err := s.db.WithContext(ctx).Where("active_server = ?", serverID).First(&op).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	return fmt.Errorf("server operation %s (%s, phase %s): %w", op.ID, op.Kind, op.Phase, ErrServerOperationActive)
}

// WorldViewOperationState takes one journal snapshot for a map scope. Any
// active server operation prevents reads. After a restore attempt releases
// the lock, its ID distinguishes the world even when the level name remains
// the same. A failure or recovery can also follow a completed data swap.
func (s *Store) WorldViewOperationState(ctx context.Context, serverID string) (restoreID string, busy bool, err error) {
	var op ServerOperation
	err = s.db.WithContext(ctx).Select("id", "active_server").
		Where("active_server = ? OR (server_id = ? AND kind = ?)", serverID, serverID, "restore").
		Order("active_server IS NOT NULL DESC, created_at DESC, id DESC").Take(&op).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	if op.ActiveServer != nil {
		return "", true, nil
	}
	return op.ID, false, nil
}

// GetServerOperation returns one journal row by id.
func (s *Store) GetServerOperation(ctx context.Context, id string) (*ServerOperation, error) {
	return getServerOperation(s.db.WithContext(ctx), id)
}

func getServerOperation(db *gorm.DB, id string) (*ServerOperation, error) {
	var op ServerOperation
	err := db.Where("id = ?", id).First(&op).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, fmt.Errorf("operation %s not found", id)
	}
	if err != nil {
		return nil, err
	}
	return &op, nil
}

// ListServerOperations returns the journal, oldest first, including finished rows.
func (s *Store) ListServerOperations(ctx context.Context) ([]ServerOperation, error) {
	var ops []ServerOperation
	err := s.db.WithContext(ctx).Order("created_at asc").Find(&ops).Error
	return ops, err
}

// ListRecentServerOperations returns the journal newest first, optionally
// restricted to one server. An empty serverID lists every server and a limit of
// zero returns the whole (retention-bounded) table. Diagnostics always want the
// newest rows first, which is the opposite of the recovery path's oldest-first
// scan, so the two listings stay separate.
func (s *Store) ListRecentServerOperations(ctx context.Context, serverID string, limit int) ([]ServerOperation, error) {
	q := s.db.WithContext(ctx).Order("created_at desc")
	if serverID != "" {
		q = q.Where("server_id = ?", serverID)
	}
	if limit > 0 {
		q = q.Limit(limit)
	}
	var ops []ServerOperation
	err := q.Find(&ops).Error
	return ops, err
}

// ResolveServerOperation releases an active lifecycle lock without touching Docker.
// For an interrupted restore, settling its server's restoring backups is
// part of the same transaction. An already-released operation is left unchanged.
func (s *Store) ResolveServerOperation(ctx context.Context, id, note string) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return errors.New("operation id is required")
	}
	note = strings.TrimSpace(note)
	if note == "" {
		note = "operator released the lifecycle lock without changing containers"
	}
	if len(note) > 500 {
		note = note[:500]
	}
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		op, err := getServerOperation(tx, id)
		if err != nil || op.ActiveServer == nil {
			return err
		}
		if op.Kind == "restore" && !op.IsInterruptedRestore() {
			return ErrRestoreNotInterrupted
		}
		if err := advanceServerOperation(tx, op.ID, op.Phase, ServerOperationRecovered, note); err != nil {
			return err
		}
		if op.Kind == "restore" {
			return settleResolvedRestores(tx, op.ServerID, op.ID)
		}
		return nil
	})
}

// PruneServerOperations deletes finished journal rows last updated before olderThan.
// Rows that still hold a server lock are kept.
func (s *Store) PruneServerOperations(ctx context.Context, olderThan time.Time) (int64, error) {
	res := s.db.WithContext(ctx).Where("active_server IS NULL AND updated_at < ?", olderThan).Delete(&ServerOperation{})
	if res.Error != nil {
		return 0, res.Error
	}
	return res.RowsAffected, nil
}
