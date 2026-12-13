CREATE TABLE IF NOT EXISTS settings (
  key   TEXT PRIMARY KEY,
  value TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS lists (
  id            INTEGER PRIMARY KEY AUTOINCREMENT,
  name          TEXT NOT NULL,
  source        TEXT NOT NULL,           -- koito | lastfm | jellyfin
  top_n         INTEGER NOT NULL DEFAULT 20,
  pool_size     INTEGER NOT NULL DEFAULT 100,
  status        TEXT NOT NULL DEFAULT 'pooling', -- pooling | active | done
  stable_streak INTEGER NOT NULL DEFAULT 0,
  last_top      TEXT NOT NULL DEFAULT '',
  created_at    TEXT NOT NULL DEFAULT (datetime('now'))
);

CREATE TABLE IF NOT EXISTS songs (
  id           INTEGER PRIMARY KEY AUTOINCREMENT,
  list_id      INTEGER NOT NULL REFERENCES lists(id) ON DELETE CASCADE,
  jf_id        TEXT NOT NULL,
  jf_album_id  TEXT NOT NULL DEFAULT '',
  title        TEXT NOT NULL,
  artist       TEXT NOT NULL,
  album        TEXT NOT NULL,
  year         INTEGER NOT NULL DEFAULT 0,
  art_tag      TEXT NOT NULL DEFAULT '',
  track_number INTEGER NOT NULL DEFAULT 0,  -- Jellyfin order in its disc; 0 = unknown
  disc_number  INTEGER NOT NULL DEFAULT 0,
  duration_ms  INTEGER NOT NULL DEFAULT 0,
  play_count   INTEGER NOT NULL DEFAULT 0,
  rating       REAL NOT NULL DEFAULT 1500,
  matches      INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS matches (
  id         INTEGER PRIMARY KEY AUTOINCREMENT,
  list_id    INTEGER NOT NULL REFERENCES lists(id) ON DELETE CASCADE,
  left_id    INTEGER NOT NULL,
  right_id   INTEGER NOT NULL,
  winner     INTEGER NOT NULL, -- song id, 0 = tie
  created_at TEXT NOT NULL DEFAULT (datetime('now'))
);

CREATE TABLE IF NOT EXISTS unmatched (
  id      INTEGER PRIMARY KEY AUTOINCREMENT,
  list_id INTEGER NOT NULL REFERENCES lists(id) ON DELETE CASCADE,
  title   TEXT NOT NULL,
  artist  TEXT NOT NULL,
  album         TEXT NOT NULL DEFAULT '',      -- only when the chart source knows it
  reason        TEXT NOT NULL DEFAULT '',      -- "duplicate" when the item is already pooled
  matched_title  TEXT NOT NULL DEFAULT '',      -- duplicate rows: the pooled item
  matched_artist TEXT NOT NULL DEFAULT '',
  matched_album  TEXT NOT NULL DEFAULT ''
);

-- A chart entry the user matched by hand, so the next pull resolves it the
-- same way instead of asking again. Keyed on the chart text, not a list.
CREATE TABLE IF NOT EXISTS mappings (
  title     TEXT NOT NULL,
  artist    TEXT NOT NULL,
  jf_id     TEXT NOT NULL,
  saved_at  TEXT NOT NULL DEFAULT (datetime('now')),
  PRIMARY KEY (title, artist)
);

-- Every song read runs two counts against matches and one list filter, so
-- without these the cost of showing a pool is songs x matches.
CREATE INDEX IF NOT EXISTS songs_list ON songs(list_id);
CREATE INDEX IF NOT EXISTS matches_list_winner ON matches(list_id, winner);
