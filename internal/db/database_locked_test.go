// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// codedError is an error of some other source that reports a number.
type codedError struct {
	code int
	text string
}

func (e codedError) Error() string { return e.text }
func (e codedError) Code() int     { return e.code }

// IsDatabaseLocked is true for both kinds of "database is locked" that the
// SQLite driver produces between connections, wrapped or joined, and false for
// the other errors below. The driver's errors come from a database file with a
// write-ahead log and no busy timeout, so each lock is reported at once and
// nothing waits.
func TestIsDatabaseLockedReportsOnlyTheDriversLock(t *testing.T) {
	ctx := context.Background()
	dsn := filepath.Join(t.TempDir(), "locks.db") + "?_pragma=busy_timeout(0)&_pragma=journal_mode(WAL)"
	db, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	conn := func() *sql.Conn {
		c, err := db.Conn(ctx)
		require.NoError(t, err)
		t.Cleanup(func() { _ = c.Close() })
		return c
	}
	exec := func(c *sql.Conn, statement string) error {
		_, err := c.ExecContext(ctx, statement)
		return err
	}
	first, second := conn(), conn()
	require.NoError(t, exec(first, "CREATE TABLE item (id INTEGER PRIMARY KEY, name TEXT)"))
	require.NoError(t, exec(first, "INSERT INTO item (id, name) VALUES (1, 'one')"))

	// A second writer while the first holds the write lock: SQLITE_BUSY.
	require.NoError(t, exec(first, "BEGIN IMMEDIATE"))
	busy := exec(second, "BEGIN IMMEDIATE")
	require.NoError(t, exec(first, "ROLLBACK"))
	require.ErrorContains(t, busy, "database is locked (5)")

	// A write in a transaction whose read is older than another commit:
	// SQLITE_BUSY_SNAPSHOT, which a busy timeout does not retry.
	require.NoError(t, exec(second, "BEGIN"))
	var name string
	require.NoError(t, second.QueryRowContext(ctx, "SELECT name FROM item WHERE id = 1").Scan(&name))
	require.NoError(t, exec(first, "UPDATE item SET name = 'two' WHERE id = 1"))
	staleSnapshot := exec(second, "UPDATE item SET name = 'three' WHERE id = 1")
	require.NoError(t, exec(second, "ROLLBACK"))
	require.ErrorContains(t, staleSnapshot, "database is locked (517)")

	constraint := exec(first, "INSERT INTO item (id, name) VALUES (1, 'again')")
	require.ErrorContains(t, constraint, "constraint failed")

	assert.True(t, IsDatabaseLocked(busy))
	assert.True(t, IsDatabaseLocked(staleSnapshot))
	assert.True(t, IsDatabaseLocked(fmt.Errorf("stage config: %w", busy)))
	assert.True(t, IsDatabaseLocked(errors.Join(ErrUpdateBatchConflict, staleSnapshot)))
	assert.False(t, IsDatabaseLocked(constraint), "a constraint failure of the driver is not a lock")
	assert.False(t, IsDatabaseLocked(errors.New("database is locked (5) (SQLITE_BUSY)")), "the same words from another source are not the driver's lock")
	assert.False(t, IsDatabaseLocked(codedError{code: 5, text: "upstream refused the request"}), "the number alone is not the driver's lock")
	assert.False(t, IsDatabaseLocked(codedError{code: 6, text: "database is locked"}), "another result code is not a lock, whatever its text")
	assert.False(t, IsDatabaseLocked(codedError{code: 5, text: "upstream said: database is locked"}), "the driver's text starts with the words")
	assert.False(t, IsDatabaseLocked(ErrUpdateBatchConflict))
	assert.False(t, IsDatabaseLocked(nil))
}
