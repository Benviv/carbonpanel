-- SPDX-License-Identifier: MPL-2.0
CREATE TABLE roadmap_dashboard (
  id INTEGER PRIMARY KEY CHECK (id = 1),
  epics TEXT NOT NULL CHECK (json_valid(epics)),
  completion TEXT NOT NULL CHECK (json_valid(completion)),
  synced_at INTEGER NOT NULL,
  scheduled_at INTEGER NOT NULL
) STRICT;
