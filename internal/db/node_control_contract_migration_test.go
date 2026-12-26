// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package db

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/athNdev/carbon-panel/internal/config"
	"github.com/go-gormigrate/gormigrate/v2"
)

func nodeControlContractMigration(t *testing.T) *gormigrate.Migration {
	t.Helper()
	for _, migration := range migrations() {
		if migration.ID == nodeControlContractMigrationID {
			return migration
		}
	}
	t.Fatalf("migration %s is not registered", nodeControlContractMigrationID)
	return nil
}

// TestNodeControlContractMigrationApplyRollback runs the real migration
// functions against an owned on-disk SQLite database that first holds only the
// previous nodes schema. It proves a forward-only apply, idempotent re-apply,
// legacy backfill and a rollback that removes only the added columns while
// preserving the existing node row.
func TestNodeControlContractMigrationApplyRollback(t *testing.T) {
	path := filepath.Join(t.TempDir(), "node-control-contract.db")
	store, err := NewSQLiteStore(&config.Config{Database: config.DatabaseConfig{
		Path:           path,
		AutoMigrate:    false,
		MaxConnections: 2,
	}})
	if err != nil {
		t.Fatalf("owned store failed: %v", err)
	}
	defer func() { _ = store.Close() }()
	gdb := store.DB()

	if err := gdb.Exec(`CREATE TABLE nodes (
		id text PRIMARY KEY,
		name text NOT NULL,
		host text NOT NULL,
		status text NOT NULL DEFAULT 'offline',
		endpoint_generation integer NOT NULL DEFAULT 1
	)`).Error; err != nil {
		t.Fatalf("previous schema fixture failed: %v", err)
	}
	if err := gdb.Exec(`INSERT INTO nodes (id, name, host) VALUES (?, ?, ?)`,
		"legacy-node", "legacy", "tcp://192.0.2.1:2376").Error; err != nil {
		t.Fatalf("legacy node fixture failed: %v", err)
	}

	migration := nodeControlContractMigration(t)

	if err := migration.Migrate(gdb); err != nil {
		t.Fatalf("apply failed: %v", err)
	}
	for _, column := range nodeControlContractColumns {
		if !gdb.Migrator().HasColumn(&Node{}, column.name) {
			t.Errorf("column %s missing after apply", column.name)
		}
	}
	var transport, state string
	row := gdb.Raw(`SELECT transport, enrollment_state FROM nodes WHERE id = ?`, "legacy-node").Row()
	if err := row.Scan(&transport, &state); err != nil {
		t.Fatalf("backfill read failed: %v", err)
	}
	if transport != NodeTransportLegacy || state != NodeEnrollmentStateLegacy {
		t.Fatalf("existing node was not backfilled to legacy: transport=%q state=%q", transport, state)
	}

	// Re-applying an idempotent migration must not fail on existing columns.
	if err := migration.Migrate(gdb); err != nil {
		t.Fatalf("idempotent re-apply failed: %v", err)
	}

	if err := migration.Rollback(gdb); err != nil {
		t.Fatalf("rollback failed: %v", err)
	}
	for _, column := range nodeControlContractColumns {
		if gdb.Migrator().HasColumn(&Node{}, column.name) {
			t.Errorf("column %s still present after rollback", column.name)
		}
	}
	var count int64
	if err := gdb.Raw(`SELECT count(*) FROM nodes`).Scan(&count).Error; err != nil {
		t.Fatalf("node count after rollback failed: %v", err)
	}
	if count != 1 {
		t.Fatalf("rollback changed node data: got %d nodes, want 1", count)
	}
}

// TestNodeControlContractFreshInstallDefaults proves a normal migration and
// node create leaves new nodes in the legacy, unenrolled state with no
// capability or credential material invented.
func TestNodeControlContractFreshInstallDefaults(t *testing.T) {
	store, err := NewSQLiteStore(&config.Config{Database: config.DatabaseConfig{
		Path:           "file:node_control_contract_fresh?mode=memory&cache=shared",
		AutoMigrate:    true,
		MaxConnections: 3,
	}})
	if err != nil {
		t.Fatalf("owned store failed: %v", err)
	}
	defer func() { _ = store.Close() }()

	node := &Node{Name: "fresh-endpoint", Host: "tcp://192.0.2.2:2376"}
	if err := store.CreateNode(context.Background(), node); err != nil {
		t.Fatalf("CreateNode failed: %v", err)
	}
	if node.Transport != NodeTransportLegacy || node.EnrollmentState != NodeEnrollmentStateLegacy {
		t.Fatalf("fresh node must be legacy and unenrolled: %+v", node)
	}
	if node.ProtocolVersion != 0 || node.CredentialGeneration != 0 || node.CapabilitiesJSON != "" || node.TokenFingerprint != "" || node.KeyFingerprint != "" {
		t.Fatalf("fresh node invented contract metadata: %+v", node)
	}

	stored, err := store.GetNode(context.Background(), node.ID)
	if err != nil {
		t.Fatalf("GetNode failed: %v", err)
	}
	if stored.Transport != NodeTransportLegacy || stored.EnrollmentState != NodeEnrollmentStateLegacy {
		t.Fatalf("stored node is not legacy: %+v", stored)
	}
}

func nodeEnrollmentIDUniqueIndexMigration(t *testing.T) *gormigrate.Migration {
	t.Helper()
	for _, migration := range migrations() {
		if migration.ID == nodeEnrollmentIDUniqueIndexMigrationID {
			return migration
		}
	}
	t.Fatalf("migration %s is not registered", nodeEnrollmentIDUniqueIndexMigrationID)
	return nil
}

func TestNodeEnrollmentIDUniqueIndexMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "node-enrollment-unique.db")
	store, err := NewSQLiteStore(&config.Config{Database: config.DatabaseConfig{
		Path:           path,
		AutoMigrate:    false,
		MaxConnections: 2,
	}})
	if err != nil {
		t.Fatalf("owned store failed: %v", err)
	}
	defer func() { _ = store.Close() }()
	gdb := store.DB()

	if err := gdb.Exec(`CREATE TABLE nodes (
		id text PRIMARY KEY,
		enrollment_id text NOT NULL DEFAULT ''
	)`).Error; err != nil {
		t.Fatalf("nodes fixture failed: %v", err)
	}
	if err := gdb.Exec(`INSERT INTO nodes (id, enrollment_id) VALUES
		('legacy-1', ''),
		('legacy-2', ''),
		('enrolled-1', 'enr-1')`).Error; err != nil {
		t.Fatalf("seed rows failed: %v", err)
	}

	migration := nodeEnrollmentIDUniqueIndexMigration(t)
	if err := migration.Migrate(gdb); err != nil {
		t.Fatalf("apply failed: %v", err)
	}
	// Idempotent re-apply succeeds.
	if err := migration.Migrate(gdb); err != nil {
		t.Fatalf("idempotent re-apply failed: %v", err)
	}

	// Multiple empty enrollment_id rows remain allowed.
	if err := gdb.Exec(`INSERT INTO nodes (id, enrollment_id) VALUES ('legacy-3', '')`).Error; err != nil {
		t.Fatalf("third empty enrollment_id failed: %v", err)
	}
	// Duplicate non-empty enrollment_id is rejected by the partial unique index.
	err = gdb.Exec(`INSERT INTO nodes (id, enrollment_id) VALUES ('dup-1', 'enr-1')`).Error
	if err == nil || !isNodeEnrollmentIDUniqueViolation(err) {
		t.Fatalf("duplicate non-empty insert error = %v, want node enrollment_id unique violation", err)
	}

	if err := migration.Rollback(gdb); err != nil {
		t.Fatalf("rollback failed: %v", err)
	}
	var idxCount int64
	if err := gdb.Raw(`SELECT count(*) FROM sqlite_master WHERE type = 'index' AND name = ?`, nodeEnrollmentIDUniqueIndexName).Scan(&idxCount).Error; err != nil {
		t.Fatalf("index check failed: %v", err)
	}
	if idxCount != 0 {
		t.Fatalf("index %s still present after rollback", nodeEnrollmentIDUniqueIndexName)
	}
	var rowCount int64
	if err := gdb.Raw(`SELECT count(*) FROM nodes`).Scan(&rowCount).Error; err != nil {
		t.Fatalf("row count failed: %v", err)
	}
	if rowCount != 4 {
		t.Fatalf("rollback altered node rows: got %d, want 4", rowCount)
	}
	if err := gdb.Exec(`INSERT INTO nodes (id, enrollment_id) VALUES ('dup-after-rollback', 'enr-1')`).Error; err != nil {
		t.Fatalf("insert after rollback failed: %v", err)
	}
}

func TestNodeEnrollmentIDUniqueIndexMigrationFailsOnDuplicates(t *testing.T) {
	path := filepath.Join(t.TempDir(), "node-enrollment-dups.db")
	store, err := NewSQLiteStore(&config.Config{Database: config.DatabaseConfig{
		Path:           path,
		AutoMigrate:    false,
		MaxConnections: 2,
	}})
	if err != nil {
		t.Fatalf("owned store failed: %v", err)
	}
	defer func() { _ = store.Close() }()
	gdb := store.DB()

	if err := gdb.Exec(`CREATE TABLE nodes (
		id text PRIMARY KEY,
		enrollment_id text NOT NULL DEFAULT ''
	)`).Error; err != nil {
		t.Fatalf("nodes fixture failed: %v", err)
	}
	if err := gdb.Exec(`INSERT INTO nodes (id, enrollment_id) VALUES
		('node-b', 'enr-conflict'),
		('node-a', 'enr-conflict'),
		('legacy-1', ''),
		('legacy-2', '')`).Error; err != nil {
		t.Fatalf("seed rows failed: %v", err)
	}

	migration := nodeEnrollmentIDUniqueIndexMigration(t)
	err = migration.Migrate(gdb)
	if err == nil {
		t.Fatal("expected migration to fail closed on duplicate non-empty enrollment_id rows")
	}
	for _, want := range []string{"enr-conflict", "node-a", "node-b"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("migration error %q missing %q", err.Error(), want)
		}
	}
	var idxCount int64
	if err := gdb.Raw(`SELECT count(*) FROM sqlite_master WHERE type = 'index' AND name = ?`, nodeEnrollmentIDUniqueIndexName).Scan(&idxCount).Error; err != nil {
		t.Fatalf("index check failed: %v", err)
	}
	if idxCount != 0 {
		t.Fatalf("failed migration created index %s", nodeEnrollmentIDUniqueIndexName)
	}
}
