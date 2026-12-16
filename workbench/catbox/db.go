package main

// The store: every structured piece of state lives in one SQLite
// database per directory — catbox.db in the stash data dir, catbox.db
// in the peer config dir. Sealed bodies, blobs, and deposit partials
// stay files in the spool dir; only their metadata moves here.
//
// Transition: openStore imports the legacy JSON files once (gated by
// the 'migrated' key) and leaves them in place, so rolling back to an
// older build restores the pre-migration state. A later release drops
// the JSON paths entirely.

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/tailscale/tailcat"

	_ "modernc.org/sqlite"
)

// errNoRow reports a missing row; callers map it to their old
// file-not-found semantics.
var errNoRow = errors.New("no such row")

// errNoInvite reports a join code that is missing or expired.
var errNoInvite = errors.New("no live invite for that code")

// errNameTaken reports a member name that is already in the roster.
var errNameTaken = errors.New("member name already taken")

// store is one directory's database. The single connection serializes
// in-process access; WAL plus busy_timeout cover other processes
// (the stash-side commands run while serve holds the database open).
type store struct {
	db  *sql.DB
	dir string
}

const schema = `
CREATE TABLE IF NOT EXISTS kv (key TEXT PRIMARY KEY, value TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS members (
	name TEXT PRIMARY KEY,
	key TEXT NOT NULL,
	dial_key TEXT NOT NULL,
	addr TEXT NOT NULL DEFAULT '',
	admin INTEGER NOT NULL DEFAULT 0,
	joined INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS invites (code TEXT PRIMARY KEY, expires INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS deposits (
	id TEXT PRIMARY KEY,
	meta TEXT NOT NULL,
	frm TEXT NOT NULL DEFAULT '',
	sha TEXT NOT NULL DEFAULT '',
	plain INTEGER NOT NULL DEFAULT 0,
	hdr INTEGER NOT NULL DEFAULT 0,
	at INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS deposits_body ON deposits(frm, sha, plain);
CREATE INDEX IF NOT EXISTS deposits_sha ON deposits(sha);
`

// openStore opens dir's database, creates the schema, and runs the
// one-time legacy import when the 'migrated' marker is absent.
func openStore(dir string) (*store, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("mkdir %s: %w", dir, err)
	}

	dsn := "file:" + filepath.Join(dir, "catbox.db") + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_txlock=immediate"

	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("opening %s: %w", dir, err)
	}

	db.SetMaxOpenConns(1)

	if _, err := db.Exec(schema); err != nil {
		_ = db.Close()

		return nil, fmt.Errorf("schema %s: %w", dir, err)
	}

	st := &store{db: db, dir: dir}

	var marker string
	if err := st.loadKV("migrated", &marker); errors.Is(err, errNoRow) {
		if err := st.importLegacy(); err != nil {
			_ = db.Close()

			return nil, legacyError{err}
		}
	} else if err != nil {
		_ = db.Close()

		return nil, err
	}

	return st, nil
}

func (s *store) close() error { return s.db.Close() }

// loadKV unmarshals the JSON blob stored under key into v.
func (s *store) loadKV(key string, v any) error {
	var b string
	if err := s.db.QueryRow("SELECT value FROM kv WHERE key = ?", key).Scan(&b); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return errNoRow
		}

		return fmt.Errorf("loading %s: %w", key, err)
	}

	if err := json.Unmarshal([]byte(b), v); err != nil {
		return fmt.Errorf("parsing %s: %w", key, err)
	}

	return nil
}

func (s *store) saveKV(key string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("marshal %s: %w", key, err)
	}

	_, err = s.db.Exec("INSERT INTO kv (key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value", key, string(b))
	if err != nil {
		return fmt.Errorf("saving %s: %w", key, err)
	}

	return nil
}

func (s *store) deleteKV(key string) error {
	_, err := s.db.Exec("DELETE FROM kv WHERE key = ?", key)

	return err
}

// memberRow scans one members row.
func scanMember(row interface{ Scan(...any) error }) (member, error) {
	var (
		m                       member
		keyText, dialText, addr string
		admin                   int
	)

	err := row.Scan(&m.Name, &keyText, &dialText, &addr, &admin, &m.Joined)
	if err != nil {
		return m, err
	}

	if m.Key, err = parseNodeKey(keyText); err != nil {
		return m, fmt.Errorf("parsing member key: %w", err)
	}

	if m.DialKey, err = parseNodeKey(dialText); err != nil {
		return m, fmt.Errorf("parsing member dial key: %w", err)
	}

	m.Addr = tailcat.Addr(addr)
	m.Admin = admin != 0

	return m, nil
}

func memberArgs(m member) ([]any, error) {
	k, err := m.Key.MarshalText()
	if err != nil {
		return nil, fmt.Errorf("marshaling member key: %w", err)
	}

	d, err := m.DialKey.MarshalText()
	if err != nil {
		return nil, fmt.Errorf("marshaling member dial key: %w", err)
	}

	admin := 0
	if m.Admin {
		admin = 1
	}

	return []any{m.Name, string(k), string(d), string(m.Addr), admin, m.Joined}, nil
}

// loadMembers returns the roster in insertion order.
func (s *store) loadMembers() ([]member, error) {
	rows, err := s.db.Query("SELECT name, key, dial_key, addr, admin, joined FROM members ORDER BY rowid")
	if err != nil {
		return nil, fmt.Errorf("loading members: %w", err)
	}

	defer func() { _ = rows.Close() }()

	var members []member

	for rows.Next() {
		m, err := scanMember(rows)
		if err != nil {
			return nil, err
		}

		members = append(members, m)
	}

	return members, rows.Err()
}

func (s *store) addMember(m member) error {
	args, err := memberArgs(m)
	if err != nil {
		return err
	}

	_, err = s.db.Exec("INSERT INTO members (name, key, dial_key, addr, admin, joined) VALUES (?, ?, ?, ?, ?, ?)", args...)

	return err
}

// updateMember rewrites the row named from, allowing a rename.
func (s *store) updateMember(from string, m member) error {
	args, err := memberArgs(m)
	if err != nil {
		return err
	}

	_, err = s.db.Exec("UPDATE members SET name = ?, key = ?, dial_key = ?, addr = ?, admin = ?, joined = ? WHERE name = ?", append(args, from)...)

	return err
}

// renameMember updates the member row and retargets all deposit
// records from oldName to newName in one transaction. A failure at
// any point rolls back everything, so a rename never leaves deliveries
// pointing at the old name.
func (s *store) renameMember(from string, m member) error {
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("begin rename: %w", err)
	}

	defer func() { _ = tx.Rollback() }()

	args, err := memberArgs(m)
	if err != nil {
		return err
	}

	if _, err := tx.Exec("UPDATE members SET name = ?, key = ?, dial_key = ?, addr = ?, admin = ?, joined = ? WHERE name = ?", append(args, from)...); err != nil {
		return fmt.Errorf("updating member: %w", err)
	}

	// Retarget all deposits from the old name to the new name. The
	// target is inside the meta JSON blob, so we must read, modify,
	// and write each row.
	rows, err := tx.Query("SELECT id, meta FROM deposits")
	if err != nil {
		return fmt.Errorf("listing deposits: %w", err)
	}

	type depositUpdate struct {
		id   string
		meta string
	}

	var updates []depositUpdate

	for rows.Next() {
		var id, meta string
		if err := rows.Scan(&id, &meta); err != nil {
			_ = rows.Close()

			return fmt.Errorf("scanning deposit: %w", err)
		}

		var sm spoolMeta
		if err := json.Unmarshal([]byte(meta), &sm); err != nil {
			continue // corrupt row: leave it for items() to reclaim
		}

		if sm.Target != from {
			continue
		}

		sm.Target = m.Name

		b, err := json.Marshal(sm)
		if err != nil {
			_ = rows.Close()

			return fmt.Errorf("marshaling deposit %s: %w", id, err)
		}

		updates = append(updates, depositUpdate{id: id, meta: string(b)})
	}

	_ = rows.Close()

	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterating deposits: %w", err)
	}

	for _, u := range updates {
		if _, err := tx.Exec("UPDATE deposits SET meta = ? WHERE id = ?", u.meta, u.id); err != nil {
			return fmt.Errorf("retargeting deposit %s: %w", u.id, err)
		}
	}

	return tx.Commit()
}

func (s *store) deleteMember(name string) error {
	res, err := s.db.Exec("DELETE FROM members WHERE name = ?", name)
	if err != nil {
		return err
	}

	n, err := res.RowsAffected()
	if err != nil {
		return err
	}

	if n == 0 {
		return errNoRow
	}

	return nil
}

func (s *store) countMembers() (int, error) {
	var n int

	err := s.db.QueryRow("SELECT COUNT(*) FROM members").Scan(&n)

	return n, err
}

// replaceMembers swaps the whole roster in one transaction: the peer's
// cache mirrors whatever the stash last said.
func (s *store) replaceMembers(members []member) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}

	defer func() { _ = tx.Rollback() }()

	if _, err := tx.Exec("DELETE FROM members"); err != nil {
		return err
	}

	for _, m := range members {
		args, err := memberArgs(m)
		if err != nil {
			return err
		}

		if _, err := tx.Exec("INSERT INTO members (name, key, dial_key, addr, admin, joined) VALUES (?, ?, ?, ?, ?, ?)", args...); err != nil {
			return err
		}
	}

	return tx.Commit()
}

// liveInviteCode reports whether code matches an unexpired invite.
func (s *store) liveInviteCode(code string) bool {
	if code == "" {
		return false
	}

	var expires int64

	err := s.db.QueryRow("SELECT expires FROM invites WHERE code = ?", code).Scan(&expires)

	return err == nil && expires > time.Now().Unix()
}

// joinMember admits one member in a single immediate transaction: the
// empty-roster admin bootstrap, the invite check, the insert, and the
// invite burn are atomic against other processes, so the old in-process
// roster mutex and its read-modify-save-swap dance are gone.
func (s *store) joinMember(m member, code string) (bool, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return false, fmt.Errorf("begin join: %w", err)
	}

	defer func() { _ = tx.Rollback() }()

	var count int
	if err := tx.QueryRow("SELECT COUNT(*) FROM members").Scan(&count); err != nil {
		return false, err
	}

	admin := count == 0

	if !admin {
		var expires int64

		err := tx.QueryRow("SELECT expires FROM invites WHERE code = ?", code).Scan(&expires)
		if errors.Is(err, sql.ErrNoRows) || err == nil && expires <= time.Now().Unix() {
			return false, errNoInvite
		}

		if err != nil {
			return false, err
		}
	}

	var taken int
	if err := tx.QueryRow("SELECT 1 FROM members WHERE name = ?", m.Name).Scan(&taken); err == nil {
		return false, errNameTaken
	}

	args, err := memberArgs(m)
	if err != nil {
		return false, err
	}

	args[4] = 0
	if admin {
		args[4] = 1
	}

	if _, err := tx.Exec("INSERT INTO members (name, key, dial_key, addr, admin, joined) VALUES (?, ?, ?, ?, ?, ?)", args...); err != nil {
		return false, err
	}

	if !admin {
		if _, err := tx.Exec("DELETE FROM invites WHERE code = ?", code); err != nil {
			return false, err
		}
	}

	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("committing join: %w", err)
	}

	return admin, nil
}

func (s *store) loadInvites() ([]invite, error) {
	rows, err := s.db.Query("SELECT code, expires FROM invites ORDER BY rowid")
	if err != nil {
		return nil, fmt.Errorf("loading invites: %w", err)
	}

	defer func() { _ = rows.Close() }()

	var invites []invite

	for rows.Next() {
		var iv invite
		if err := rows.Scan(&iv.Code, &iv.Expires); err != nil {
			return nil, err
		}

		invites = append(invites, iv)
	}

	return invites, rows.Err()
}

func (s *store) addInvite(iv invite) error {
	_, err := s.db.Exec("INSERT INTO invites (code, expires) VALUES (?, ?)", iv.Code, iv.Expires)

	return err
}

func (s *store) burnInvite(code string) error {
	_, err := s.db.Exec("DELETE FROM invites WHERE code = ?", code)

	return err
}

// pruneInvitesDB drops expired codes.
func (s *store) pruneInvitesDB(now int64) error {
	_, err := s.db.Exec("DELETE FROM invites WHERE expires <= ?", now)

	return err
}

// depositRow is one deposits row: the id and the raw meta blob. The
// spool unmarshals them itself so a corrupt row can be reclaimed
// instead of failing the whole listing.
type depositRow struct {
	id   string
	meta string
}

// depositRows returns all deposit rows, oldest first.
func (s *store) depositRows() ([]depositRow, error) {
	rows, err := s.db.Query("SELECT id, meta FROM deposits ORDER BY at, rowid")
	if err != nil {
		return nil, fmt.Errorf("loading deposits: %w", err)
	}

	defer func() { _ = rows.Close() }()

	var out []depositRow

	for rows.Next() {
		var r depositRow
		if err := rows.Scan(&r.id, &r.meta); err != nil {
			return nil, err
		}

		out = append(out, r)
	}

	return out, rows.Err()
}

// depositRowsBySHA returns only deposit rows whose content hash
// matches sha, oldest first. Used by dedup and parkedFor so a
// duplicate check does not decode every row in the queue.
func (s *store) depositRowsBySHA(sha string) ([]depositRow, error) {
	rows, err := s.db.Query("SELECT id, meta FROM deposits WHERE sha = ? ORDER BY at, rowid", sha)
	if err != nil {
		return nil, fmt.Errorf("loading deposits by sha: %w", err)
	}

	defer func() { _ = rows.Close() }()

	var out []depositRow

	for rows.Next() {
		var r depositRow
		if err := rows.Scan(&r.id, &r.meta); err != nil {
			return nil, err
		}

		out = append(out, r)
	}

	return out, rows.Err()
}

func (s *store) loadDeposit(id string) (spoolMeta, error) {
	var b string
	if err := s.db.QueryRow("SELECT meta FROM deposits WHERE id = ?", id).Scan(&b); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return spoolMeta{}, errNoRow
		}

		return spoolMeta{}, err
	}

	m := spoolMeta{}
	if err := json.Unmarshal([]byte(b), &m); err != nil {
		return m, fmt.Errorf("parsing deposit %s: %w", id, err)
	}

	return m, nil
}

// saveDeposit writes the meta blob and its query columns.
func (s *store) saveDeposit(m spoolMeta) error {
	b, err := json.Marshal(m)
	if err != nil {
		return fmt.Errorf("marshal deposit %s: %w", m.ID, err)
	}

	hdr := 0
	if m.Header != nil {
		hdr = 1
	}

	_, err = s.db.Exec(`INSERT INTO deposits (id, meta, frm, sha, plain, hdr, at) VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET meta = excluded.meta, frm = excluded.frm, sha = excluded.sha,
		plain = excluded.plain, hdr = excluded.hdr, at = excluded.at`,
		m.ID, string(b), m.From, m.SHA, m.Plain, hdr, m.At)

	return err
}

func (s *store) deleteDeposit(id string) error {
	_, err := s.db.Exec("DELETE FROM deposits WHERE id = ?", id)

	return err
}

// depositBodyInUse reports whether a parked deposit still references
// the shared body identified by its full content key.
func (s *store) depositBodyInUse(frm, sha string, plain int64) (bool, error) {
	var one int

	err := s.db.QueryRow("SELECT 1 FROM deposits WHERE hdr = 1 AND frm = ? AND sha = ? AND plain = ? LIMIT 1", frm, sha, plain).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}

	return err == nil, err
}

// importLegacy copies the pre-SQLite JSON files into the database once.
// Files stay in place; the 'migrated' marker gates the import, and
// INSERT OR IGNORE keeps a re-run from clobbering newer rows.
func (s *store) importLegacy() error {
	if err := s.importIdentity(); err != nil {
		return err
	}

	if err := s.importRoster(); err != nil {
		return err
	}

	if err := s.importInvites(); err != nil {
		return err
	}

	if err := s.importResolved(); err != nil {
		return err
	}

	if err := s.importSidecars(); err != nil {
		return err
	}

	return s.saveKV("migrated", "1")
}

// importIdentity copies identity.json verbatim: syntax-valid JSON only,
// so a corrupt file fails the open exactly like the old parse did.
// Type mismatches surface at load time, as they always did.
func (s *store) importIdentity() error {
	b, err := os.ReadFile(filepath.Join(s.dir, "identity.json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}

	if err != nil {
		return fmt.Errorf("reading legacy identity: %w", err)
	}

	if !json.Valid(b) {
		return errors.New("parsing legacy identity.json: invalid JSON")
	}

	_, err = s.db.Exec("INSERT OR IGNORE INTO kv (key, value) VALUES ('identity', ?)", string(b))

	return err
}

func (s *store) importRoster() error {
	path := filepath.Join(s.dir, "roster.json")

	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}

	if err != nil {
		return fmt.Errorf("reading legacy roster: %w", err)
	}

	var members []member
	if err := json.Unmarshal(b, &members); err != nil {
		// Same quarantine bootRoster always did.
		if rerr := os.Rename(path, path+".corrupt"); rerr != nil {
			return fmt.Errorf("quarantining corrupt roster: %w", rerr)
		}

		return nil
	}

	for _, m := range members {
		args, err := memberArgs(m)
		if err != nil {
			return err
		}

		if _, err := s.db.Exec("INSERT OR IGNORE INTO members (name, key, dial_key, addr, admin, joined) VALUES (?, ?, ?, ?, ?, ?)", args...); err != nil {
			return err
		}
	}

	return nil
}

func (s *store) importInvites() error {
	path := filepath.Join(s.dir, "invites.json")

	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}

	if err != nil {
		return fmt.Errorf("reading legacy invites: %w", err)
	}

	var invites []invite
	if err := json.Unmarshal(b, &invites); err != nil {
		if rerr := os.Rename(path, path+".corrupt"); rerr != nil {
			return fmt.Errorf("quarantining corrupt invites: %w", rerr)
		}

		return nil
	}

	for _, iv := range invites {
		if _, err := s.db.Exec("INSERT OR IGNORE INTO invites (code, expires) VALUES (?, ?)", iv.Code, iv.Expires); err != nil {
			return err
		}
	}

	return nil
}

func (s *store) importResolved() error {
	b, err := os.ReadFile(filepath.Join(s.dir, "stash-resolved.json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}

	if err != nil {
		return fmt.Errorf("reading legacy stash-resolved: %w", err)
	}

	if !json.Valid(b) {
		return nil // the old code ignored an unparseable cache
	}

	_, err = s.db.Exec("INSERT OR IGNORE INTO kv (key, value) VALUES ('stash-resolved', ?)", string(b))

	return err
}

// importSidecars copies spool sidecar metas into the deposits table. A
// corrupt sidecar is reclaimed with its blob, like items() always did.
func (s *store) importSidecars() error {
	dir := filepath.Join(s.dir, "spool")

	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}

	if err != nil {
		return fmt.Errorf("reading legacy spool: %w", err)
	}

	for _, e := range entries {
		if filepath.Ext(e.Name()) != ".json" {
			continue
		}

		id := strings.TrimSuffix(e.Name(), ".json")
		path := filepath.Join(dir, e.Name())

		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}

		m := spoolMeta{}
		if err := json.Unmarshal(b, &m); err != nil {
			_ = os.Remove(path)
			_ = os.Remove(filepath.Join(dir, id+".blob"))

			continue
		}

		if err := s.saveDeposit(m); err != nil {
			return err
		}
	}

	return nil
}
