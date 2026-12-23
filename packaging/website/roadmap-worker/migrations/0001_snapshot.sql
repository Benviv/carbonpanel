-- SPDX-License-Identifier: MPL-2.0
CREATE TABLE roadmap_snapshot (
  id INTEGER PRIMARY KEY CHECK (id = 1),
  not_started INTEGER NOT NULL CHECK (not_started >= 0),
  in_progress INTEGER NOT NULL CHECK (in_progress >= 0),
  done INTEGER NOT NULL CHECK (done >= 0),
  synced_at INTEGER NOT NULL CHECK (synced_at > 0),
  scheduled_at INTEGER NOT NULL CHECK (scheduled_at > 0)
) STRICT;
