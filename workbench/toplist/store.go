package main

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"strings"

	_ "modernc.org/sqlite"
)

//go:embed schema.sql
var schema string

// ErrNotFound is returned when a list or song id does not exist.
var ErrNotFound = errors.New("not found")

// ErrConflict is returned when a write would change a finished list.
var ErrConflict = errors.New("list is finished")

// ErrInvalidWinner is returned when a match names a winner outside the pair.
var ErrInvalidWinner = errors.New("winner is not one of the matched songs")

// ErrNotConnected is returned when Jellyfin has no stored token yet.
var ErrNotConnected = errors.New("jellyfin is not connected")

type Store struct {
	db *sql.DB
}

type List struct {
	ID           int64
	Name         string
	Source       string
	TopN         int
	PoolSize     int
	Status       string
	StableStreak int
	LastTop      string
	SongCount    int
	MatchCount   int
}

type Song struct {
	ID           int64
	ListID       int64
	JfID         string
	JfAlbumID    string
	Title        string
	Artist       string
	Album        string
	Year         int
	ArtTag       string
	TrackNumber  int
	DiscNumber   int
	DurationMS   int64
	PlayCount    int64
	Rating       float64
	Matches      int
	Wins, Losses int
}

type MatchRow struct {
	ID                        int64
	ListID                    int64
	LeftID, RightID, WinnerID int64
}

type Unmatched struct {
	ID     int64
	ListID int64
	Title  string
	Artist string
	Album  string
	// Reason is "duplicate" for a chart entry that resolved to an item the pool
	// already holds; empty means Jellyfin held nothing for it.
	Reason string
	// The Matched fields hold the pooled item, set on duplicate rows only.
	MatchedTitle  string
	MatchedArtist string
	MatchedAlbum  string
}

// SetUnmatched replaces the stored unmatched-tracks report for a list. Every
// miss is kept, because the count has to agree with the pull's own report and
// the album is what tells two same-titled rows apart.
func (s *Store) SetUnmatched(ctx context.Context, listID int64, tracks []TopTrack) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `DELETE FROM unmatched WHERE list_id = ?`, listID); err != nil {
		return err
	}

	for _, t := range tracks {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO unmatched (list_id, title, artist, album, reason, matched_title, matched_artist, matched_album)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			listID, t.Title, t.Artist, t.Album, t.Reason, t.MatchedTitle, t.MatchedArtist, t.MatchedAlbum); err != nil {
			return err
		}
	}

	return tx.Commit()
}

func (s *Store) UnmatchedFor(ctx context.Context, listID int64) ([]Unmatched, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, title, artist, album, reason, matched_title, matched_artist, matched_album
		 FROM unmatched WHERE list_id = ? ORDER BY id`, listID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var out []Unmatched

	for rows.Next() {
		var u Unmatched
		if err := rows.Scan(&u.ID, &u.Title, &u.Artist, &u.Album, &u.Reason,
			&u.MatchedTitle, &u.MatchedArtist, &u.MatchedAlbum); err != nil {
			return nil, err
		}

		out = append(out, u)
	}

	return out, rows.Err()
}

// DismissUnmatched drops one unmatched row by id. Matching on a title would
// take every row that shares it.
func (s *Store) DismissUnmatched(ctx context.Context, listID, id int64) error {
	res, err := s.db.ExecContext(ctx,
		`DELETE FROM unmatched WHERE id = ? AND list_id = ?`, id, listID)
	if err != nil {
		return err
	}

	n, err := res.RowsAffected()
	if err != nil {
		return err
	}

	if n == 0 {
		return ErrNotFound
	}

	return nil
}

// migrations change objects schema.sql already created, one version at a time.
// SQLite's user_version records how far a database got, so every statement here
// runs exactly once, in process, with no external migration job or tool.
var migrations = [][]string{
	{
		`ALTER TABLE songs ADD COLUMN jf_album_id TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE songs ADD COLUMN track_number INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE songs ADD COLUMN disc_number INTEGER NOT NULL DEFAULT 0`,
	},
	{
		`ALTER TABLE unmatched ADD COLUMN album TEXT NOT NULL DEFAULT ''`,
	},
	{
		`ALTER TABLE unmatched ADD COLUMN reason TEXT NOT NULL DEFAULT ''`,
	},
	{
		`ALTER TABLE unmatched ADD COLUMN matched TEXT NOT NULL DEFAULT ''`,
	},
	{
		// the joined display line became the three fields the UI lays out
		`ALTER TABLE unmatched ADD COLUMN matched_title TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE unmatched ADD COLUMN matched_artist TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE unmatched ADD COLUMN matched_album TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE unmatched DROP COLUMN matched`,
	},
}

func openStore(path string) (*Store, error) {
	dsn := "file:" + path + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)"

	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("opening %s: %w", path, err)
	}

	if err := migrate(context.Background(), db); err != nil {
		_ = db.Close()

		return nil, fmt.Errorf("migrating %s: %w", path, err)
	}

	return &Store{db: db}, nil
}

func migrate(ctx context.Context, db *sql.DB) error {
	// schema.sql only names the current shape, so replaying it is free and a
	// fresh database needs no version bookkeeping to start
	if _, err := db.ExecContext(ctx, schema); err != nil {
		return err
	}

	var version int
	if err := db.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&version); err != nil {
		return err
	}

	for i := version; i < len(migrations); i++ {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}

		for _, stmt := range migrations[i] {
			// a database older than user_version tracking already has these
			if _, err := tx.ExecContext(ctx, stmt); err != nil &&
				!strings.Contains(err.Error(), "duplicate column name") {
				_ = tx.Rollback()

				return err
			}
		}

		if _, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", i+1)); err != nil {
			_ = tx.Rollback()

			return err
		}

		if err := tx.Commit(); err != nil {
			return err
		}
	}

	return nil
}

func (s *Store) Setting(ctx context.Context, key string) (string, error) {
	var v string

	err := s.db.QueryRowContext(ctx, `SELECT value FROM settings WHERE key = ?`, key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}

	return v, err
}

func (s *Store) SetSetting(ctx context.Context, key, val string) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO settings (key, value) VALUES (?, ?)
		 ON CONFLICT(key) DO UPDATE SET value = excluded.value`, key, val)

	return err
}

// DeleteSettings removes the given setting rows, reconnecting nothing.
func (s *Store) DeleteSettings(ctx context.Context, keys []string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	for _, k := range keys {
		if _, err := tx.ExecContext(ctx, `DELETE FROM settings WHERE key = ?`, k); err != nil {
			return err
		}
	}

	return tx.Commit()
}

func (s *Store) Settings(ctx context.Context) (map[string]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT key, value FROM settings`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	m := map[string]string{}

	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return nil, err
		}

		m[k] = v
	}

	return m, rows.Err()
}

const listCols = `l.id, l.name, l.source, l.top_n, l.pool_size, l.status, l.stable_streak, l.last_top,
	(SELECT COUNT(*) FROM songs s WHERE s.list_id = l.id),
	(SELECT COUNT(*) FROM matches m WHERE m.list_id = l.id)`

func scanList(row interface{ Scan(...any) error }) (List, error) {
	var l List

	err := row.Scan(&l.ID, &l.Name, &l.Source, &l.TopN, &l.PoolSize, &l.Status,
		&l.StableStreak, &l.LastTop, &l.SongCount, &l.MatchCount)

	return l, err
}

func (s *Store) Lists(ctx context.Context) ([]List, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+listCols+` FROM lists l ORDER BY l.id DESC`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var out []List

	for rows.Next() {
		l, err := scanList(rows)
		if err != nil {
			return nil, err
		}

		out = append(out, l)
	}

	return out, rows.Err()
}

func (s *Store) List(ctx context.Context, id int64) (*List, error) {
	l, err := scanList(s.db.QueryRowContext(ctx,
		`SELECT `+listCols+` FROM lists l WHERE l.id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}

	if err != nil {
		return nil, err
	}

	return &l, nil
}

func (s *Store) CreateList(ctx context.Context, l *List) (int64, error) {
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO lists (name, source, top_n, pool_size) VALUES (?, ?, ?, ?)`,
		l.Name, l.Source, l.TopN, l.PoolSize)
	if err != nil {
		return 0, err
	}

	return res.LastInsertId()
}

// DeleteList drops a list; the schema cascades to its songs, matches and
// unmatched rows.
func (s *Store) DeleteList(ctx context.Context, id int64) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM lists WHERE id = ?`, id)
	if err != nil {
		return err
	}

	n, err := res.RowsAffected()
	if err != nil {
		return err
	}

	if n == 0 {
		return ErrNotFound
	}

	return nil
}

func (s *Store) Songs(ctx context.Context, listID int64) ([]Song, error) {
	return s.querySongs(ctx, `WHERE list_id = ? ORDER BY id`, listID)
}

func (s *Store) Ranking(ctx context.Context, listID int64) ([]Song, error) {
	return s.querySongs(ctx,
		`WHERE list_id = ? ORDER BY rating DESC, matches DESC, id`, listID)
}

func (s *Store) Song(ctx context.Context, id int64) (*Song, error) {
	songs, err := s.querySongs(ctx, `WHERE id = ?`, id)
	if err != nil {
		return nil, err
	}

	if len(songs) != 1 {
		return nil, ErrNotFound
	}

	return &songs[0], nil
}

func (s *Store) querySongs(ctx context.Context, where string, args ...any) ([]Song, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, list_id, jf_id, jf_album_id, title, artist, album, year, art_tag,
			track_number, disc_number,
			duration_ms, play_count, rating, matches,
			(SELECT COUNT(*) FROM matches m
				WHERE m.list_id = songs.list_id AND m.winner = songs.id) AS wins,
			(SELECT COUNT(*) FROM matches m
				WHERE m.list_id = songs.list_id AND m.winner <> 0
				AND m.winner <> songs.id
				AND (m.left_id = songs.id OR m.right_id = songs.id)) AS losses
		 FROM songs `+where, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var out []Song

	for rows.Next() {
		var g Song
		if err := rows.Scan(&g.ID, &g.ListID, &g.JfID, &g.JfAlbumID, &g.Title, &g.Artist, &g.Album,
			&g.Year, &g.ArtTag, &g.TrackNumber, &g.DiscNumber,
			&g.DurationMS, &g.PlayCount, &g.Rating, &g.Matches,
			&g.Wins, &g.Losses); err != nil {
			return nil, err
		}

		out = append(out, g)
	}

	return out, rows.Err()
}

// ErrPoolFrozen reports that the list status changed between the API
// handler's check and the ReplacePool write: voting started while the
// refresh was fetching tracks from Jellyfin.
var ErrPoolFrozen = errors.New("pool is frozen; reset the ranking to edit it")

// ReplacePool swaps a list's songs for a fresh pool and resets its session.
// The status check happens inside the transaction: the API handler checks
// before the slow Jellyfin fetch, but voting may start during that fetch.
// Checking again here prevents a stale refresh from erasing accepted votes.
func (s *Store) ReplacePool(ctx context.Context, listID int64, songs []Song) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	var status string
	if err := tx.QueryRowContext(ctx, `SELECT status FROM lists WHERE id = ?`, listID).Scan(&status); err != nil {
		return err
	}

	if status != "pooling" {
		return ErrPoolFrozen
	}

	if _, err := tx.ExecContext(ctx, `DELETE FROM matches WHERE list_id = ?`, listID); err != nil {
		return err
	}

	if _, err := tx.ExecContext(ctx, `DELETE FROM songs WHERE list_id = ?`, listID); err != nil {
		return err
	}

	if _, err := tx.ExecContext(ctx,
		`UPDATE lists SET status = 'pooling', stable_streak = 0, last_top = '' WHERE id = ?`,
		listID); err != nil {
		return err
	}

	for i := range songs {
		songs[i].ListID = listID
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO songs (list_id, jf_id, jf_album_id, title, artist, album, year, art_tag,
				track_number, disc_number, duration_ms, play_count, rating, matches)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1500, 0)`,
			listID, songs[i].JfID, songs[i].JfAlbumID, songs[i].Title, songs[i].Artist, songs[i].Album,
			songs[i].Year, songs[i].ArtTag, songs[i].TrackNumber, songs[i].DiscNumber,
			songs[i].DurationMS, songs[i].PlayCount); err != nil {
			return err
		}
	}

	return tx.Commit()
}

// AddSong adds one song unless the Jellyfin item is already pooled. The check
// and the insert are one statement, so two taps in the same instant cannot
// pool the same item twice.
func (s *Store) AddSong(ctx context.Context, g *Song) (int64, error) {
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO songs (list_id, jf_id, jf_album_id, title, artist, album, year, art_tag,
			track_number, disc_number, duration_ms, play_count, rating, matches)
		 SELECT ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1500, 0
		 WHERE NOT EXISTS (SELECT 1 FROM songs WHERE list_id = ? AND jf_id = ?)`,
		g.ListID, g.JfID, g.JfAlbumID, g.Title, g.Artist, g.Album, g.Year, g.ArtTag,
		g.TrackNumber, g.DiscNumber, g.DurationMS, g.PlayCount, g.ListID, g.JfID)
	if err != nil {
		return 0, err
	}

	n, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}

	if n > 0 {
		return res.LastInsertId()
	}

	var existing int64
	if err := s.db.QueryRowContext(ctx,
		`SELECT id FROM songs WHERE list_id = ? AND jf_id = ?`, g.ListID, g.JfID).Scan(&existing); err != nil {
		return 0, err
	}

	return existing, nil
}

// RematchSong points an existing pool song at another Jellyfin item. The
// rating, the match count and the played matches stay untouched: only the
// media behind the song changes.
func (s *Store) RematchSong(ctx context.Context, listID, songID int64, g *Song) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE songs SET jf_id = ?, jf_album_id = ?, title = ?, artist = ?, album = ?,
			year = ?, art_tag = ?, track_number = ?, disc_number = ?, duration_ms = ?
		 WHERE id = ? AND list_id = ?`,
		g.JfID, g.JfAlbumID, g.Title, g.Artist, g.Album, g.Year, g.ArtTag,
		g.TrackNumber, g.DiscNumber, g.DurationMS, songID, listID)
	if err != nil {
		return err
	}

	n, err := res.RowsAffected()
	if err != nil {
		return err
	}

	if n == 0 {
		return ErrNotFound
	}

	return nil
}

func (s *Store) RemoveSong(ctx context.Context, listID, songID int64) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM songs WHERE id = ? AND list_id = ?`, songID, listID)

	return err
}

func (s *Store) FinishList(ctx context.Context, listID int64) error {
	_, err := s.db.ExecContext(ctx, `UPDATE lists SET status = 'done' WHERE id = ?`, listID)

	return err
}

// ResetRanking wipes a list's matches and ratings but keeps its pool.
func (s *Store) ResetRanking(ctx context.Context, listID int64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `DELETE FROM matches WHERE list_id = ?`, listID); err != nil {
		return err
	}

	if _, err := tx.ExecContext(ctx,
		`UPDATE songs SET rating = 1500, matches = 0 WHERE list_id = ?`, listID); err != nil {
		return err
	}

	if _, err := tx.ExecContext(ctx,
		`UPDATE lists SET status = 'pooling', stable_streak = 0, last_top = '' WHERE id = ?`,
		listID); err != nil {
		return err
	}

	return tx.Commit()
}

// RecordMatch stores one result, updates ratings and the stability streak,
// and flips pooling lists to active.
func (s *Store) RecordMatch(ctx context.Context, listID, leftID, rightID, winnerID int64) (*List, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	left, err := s.txSong(ctx, tx, leftID)
	if err != nil {
		return nil, fmt.Errorf("left song: %w", err)
	}

	right, err := s.txSong(ctx, tx, rightID)
	if err != nil {
		return nil, fmt.Errorf("right song: %w", err)
	}

	if left.ListID != listID || right.ListID != listID || leftID == rightID {
		return nil, ErrNotFound
	}

	if winnerID != 0 && winnerID != leftID && winnerID != rightID {
		return nil, ErrInvalidWinner
	}

	l, err := s.txList(ctx, tx, listID)
	if err != nil {
		return nil, err
	}

	if l.Status == "done" {
		return nil, ErrConflict
	}

	applyElo(&left, &right, winnerID)

	for _, g := range []Song{left, right} {
		if _, err := tx.ExecContext(ctx,
			`UPDATE songs SET rating = ?, matches = ? WHERE id = ?`, g.Rating, g.Matches, g.ID); err != nil {
			return nil, err
		}
	}

	if _, err := tx.ExecContext(ctx,
		`INSERT INTO matches (list_id, left_id, right_id, winner) VALUES (?, ?, ?, ?)`,
		listID, leftID, rightID, winnerID); err != nil {
		return nil, err
	}

	// re-read so the returned counts include this match
	l, err = s.txList(ctx, tx, listID)
	if err != nil {
		return nil, err
	}

	songs, err := s.txSongs(ctx, tx, listID)
	if err != nil {
		return nil, err
	}

	top := topSignature(songs, l.TopN)

	streak := 0
	if l.Status == "active" && l.LastTop == top {
		streak = l.StableStreak + 1
	}

	if l.Status == "pooling" {
		l.Status = "active"
	}

	// a stable streak ends a list, but so does a fully-played pool: the
	// streak alone can reset forever on single upsets
	if streak >= stableLimit || minMatches(songs) >= minMatchesCap {
		l.Status = "done"
	}

	l.LastTop = top
	l.StableStreak = streak

	if _, err := tx.ExecContext(ctx,
		`UPDATE lists SET status = ?, stable_streak = ?, last_top = ? WHERE id = ?`,
		l.Status, l.StableStreak, l.LastTop, listID); err != nil {
		return nil, err
	}

	return l, tx.Commit()
}

func (s *Store) txSong(ctx context.Context, tx *sql.Tx, id int64) (Song, error) {
	var g Song

	err := tx.QueryRowContext(ctx,
		`SELECT id, list_id, jf_id, jf_album_id, title, artist, album, year, art_tag,
			track_number, disc_number, duration_ms, play_count, rating, matches
		 FROM songs WHERE id = ?`, id).
		Scan(&g.ID, &g.ListID, &g.JfID, &g.JfAlbumID, &g.Title, &g.Artist, &g.Album,
			&g.Year, &g.ArtTag, &g.TrackNumber, &g.DiscNumber,
			&g.DurationMS, &g.PlayCount, &g.Rating, &g.Matches)
	if errors.Is(err, sql.ErrNoRows) {
		return g, ErrNotFound
	}

	return g, err
}

func (s *Store) txSongs(ctx context.Context, tx *sql.Tx, listID int64) ([]Song, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT id, list_id, jf_id, jf_album_id, title, artist, album, year, art_tag,
			track_number, disc_number, duration_ms, play_count, rating, matches
		 FROM songs WHERE list_id = ?`, listID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var out []Song

	for rows.Next() {
		var g Song
		if err := rows.Scan(&g.ID, &g.ListID, &g.JfID, &g.JfAlbumID, &g.Title, &g.Artist, &g.Album,
			&g.Year, &g.ArtTag, &g.TrackNumber, &g.DiscNumber,
			&g.DurationMS, &g.PlayCount, &g.Rating, &g.Matches); err != nil {
			return nil, err
		}

		out = append(out, g)
	}

	return out, rows.Err()
}

func (s *Store) txList(ctx context.Context, tx *sql.Tx, listID int64) (*List, error) {
	l, err := scanList(tx.QueryRowContext(ctx,
		`SELECT `+listCols+` FROM lists l WHERE l.id = ?`, listID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}

	if err != nil {
		return nil, err
	}

	return &l, nil
}

// UndoLast drops the most recent match and replays the rest from scratch.
// It returns the dropped match's songs so the UI can show that pair again.
func (s *Store) UndoLast(ctx context.Context, listID int64) (Song, Song, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Song{}, Song{}, err
	}
	defer func() { _ = tx.Rollback() }()

	var lastID, lastLeft, lastRight int64

	err = tx.QueryRowContext(ctx,
		`SELECT id, left_id, right_id FROM matches WHERE list_id = ? ORDER BY id DESC LIMIT 1`,
		listID).Scan(&lastID, &lastLeft, &lastRight)
	if errors.Is(err, sql.ErrNoRows) {
		return Song{}, Song{}, ErrNotFound
	}

	if err != nil {
		return Song{}, Song{}, err
	}

	if _, err := tx.ExecContext(ctx, `DELETE FROM matches WHERE id = ?`, lastID); err != nil {
		return Song{}, Song{}, err
	}

	if _, err := tx.ExecContext(ctx,
		`UPDATE songs SET rating = 1500, matches = 0 WHERE list_id = ?`, listID); err != nil {
		return Song{}, Song{}, err
	}

	rows, err := tx.QueryContext(ctx,
		`SELECT left_id, right_id, winner FROM matches WHERE list_id = ? ORDER BY id`, listID)
	if err != nil {
		return Song{}, Song{}, err
	}

	type result struct{ left, right, winner int64 }

	var replay []result

	for rows.Next() {
		var r result
		if err := rows.Scan(&r.left, &r.right, &r.winner); err != nil {
			_ = rows.Close()

			return Song{}, Song{}, err
		}

		replay = append(replay, r)
	}

	_ = rows.Close()

	if err := rows.Err(); err != nil {
		return Song{}, Song{}, err
	}

	byID := map[int64]*Song{}
	for _, r := range replay {
		left, okL := byID[r.left]
		if !okL {
			left = &Song{ID: r.left, Rating: startRating}
			byID[r.left] = left
		}

		right, okR := byID[r.right]
		if !okR {
			right = &Song{ID: r.right, Rating: startRating}
			byID[r.right] = right
		}

		applyElo(left, right, r.winner)
	}

	for _, g := range byID {
		if _, err := tx.ExecContext(ctx,
			`UPDATE songs SET rating = ?, matches = ? WHERE id = ?`, g.Rating, g.Matches, g.ID); err != nil {
			return Song{}, Song{}, err
		}
	}

	// back to pooling when the undo removed the last match, so the pool
	// unfreezes for editing again
	status := "active"
	if len(replay) == 0 {
		status = "pooling"
	}

	if _, err := tx.ExecContext(ctx,
		`UPDATE lists SET status = ?, stable_streak = 0, last_top = '' WHERE id = ?`,
		status, listID); err != nil {
		return Song{}, Song{}, err
	}

	droppedLeft, err := s.txSong(ctx, tx, lastLeft)
	if err != nil {
		return Song{}, Song{}, err
	}

	droppedRight, err := s.txSong(ctx, tx, lastRight)
	if err != nil {
		return Song{}, Song{}, err
	}

	return droppedLeft, droppedRight, tx.Commit()
}

func (s *Store) Close() error {
	return s.db.Close()
}

// Mapping returns the Jellyfin item the user pinned to a chart entry.
func (s *Store) Mapping(ctx context.Context, title, artist string) (string, error) {
	var jfID string

	err := s.db.QueryRowContext(ctx,
		`SELECT jf_id FROM mappings WHERE title = ? AND artist = ?`, title, artist).Scan(&jfID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}

	return jfID, err
}

// SetMapping records a hand match so the next pull replays it. A later match
// for the same chart entry overwrites the earlier one.
func (s *Store) SetMapping(ctx context.Context, title, artist, jfID string) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO mappings (title, artist, jf_id) VALUES (?, ?, ?)
		 ON CONFLICT (title, artist) DO UPDATE SET jf_id = excluded.jf_id,
			saved_at = datetime('now')`,
		title, artist, jfID)

	return err
}

// DeleteMapping drops a pin whose Jellyfin item no longer resolves.
// DeleteMapping drops a pin; ErrNotFound when there was none.
func (s *Store) DeleteMapping(ctx context.Context, title, artist string) error {
	res, err := s.db.ExecContext(ctx,
		`DELETE FROM mappings WHERE title = ? AND artist = ?`, title, artist)
	if err != nil {
		return err
	}

	n, err := res.RowsAffected()
	if err != nil {
		return err
	}

	if n == 0 {
		return ErrNotFound
	}

	return nil
}

// MappingRow is one pin, for the settings screen that manages them.
type MappingRow struct {
	Title  string
	Artist string
	JfID   string

	MatchedTitle  string
	MatchedArtist string
	MatchedAlbum  string
}

func (s *Store) Mappings(ctx context.Context) ([]MappingRow, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT title, artist, jf_id FROM mappings ORDER BY saved_at`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var out []MappingRow

	for rows.Next() {
		var m MappingRow
		if err := rows.Scan(&m.Title, &m.Artist, &m.JfID); err != nil {
			return nil, err
		}

		out = append(out, m)
	}

	return out, rows.Err()
}
