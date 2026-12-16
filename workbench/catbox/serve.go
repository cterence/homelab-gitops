package main

// The stash: one tailcat listener, the roster authority, the spool.
// Join is admission-controlled: the first member bootstraps as admin,
// every join after that must present a one-time invite code an admin
// minted (catbox invite).

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/tailscale/tailcat"
	"tailscale.com/types/key"
)

// catboxPort is the single tailcat TCP port the protocol speaks on.
const catboxPort = 2690

type stash struct {
	dir string
	srv *tailcat.Server
	log *slog.Logger
	max int64
	ttl time.Duration

	mu       sync.Mutex
	admitted int64         // deposit bytes admitted but unfinished: concurrent deposits share the cap
	depSeq   atomic.Uint64 // deposit arrival order: claim eviction follows it, not scheduling
	spool    *spool
	store    *store
}

// legacyError marks a failure caused by a pre-migration JSON file,
// not by the database itself: runServe must not quarantine a healthy
// database because a legacy file was corrupt.
type legacyError struct{ error }

// isCorruptionError reports whether err indicates SQLite database
// corruption, as opposed to a temporary storage error (disk full,
// permission denied, I/O error). Only corruption justifies
// quarantining the database; temporary errors must stop startup so
// the original database and queued files are preserved.
func isCorruptionError(err error) bool {
	msg := err.Error()

	return strings.Contains(msg, "malformed") ||
		strings.Contains(msg, "not a database") ||
		strings.Contains(msg, "corrupt") ||
		strings.Contains(msg, "SQLITE_CORRUPT") ||
		strings.Contains(msg, "SQLITE_NOTADB")
}

// quarantineDB moves the database files aside so a corrupt database
// cannot brick the stash: serve restarts empty and members rejoin.
func quarantineDB(dir string) error {
	for _, suffix := range []string{"", "-wal", "-shm"} {
		path := filepath.Join(dir, "catbox.db"+suffix)
		if err := os.Rename(path, path+".corrupt"); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("quarantining %s: %w", path, err)
		}
	}

	return nil
}

func runServe(ctx context.Context, log *slog.Logger, dataDir string, region int64, max int64, ttl time.Duration, healthAddr string) error {
	st0, err := openStore(dataDir)
	if err != nil {
		var leg legacyError
		if errors.As(err, &leg) {
			return err
		}

		if !isCorruptionError(err) {
			return fmt.Errorf("opening store (not quarantining: not a corruption error): %w", err)
		}

		if qerr := quarantineDB(dataDir); qerr != nil {
			return err
		}

		log.Warn("database quarantined; starting empty", "err", err)

		st0, err = openStore(dataDir)
		if err != nil {
			return err
		}
	}

	defer func() { _ = st0.close() }()

	id, created, err := loadStashIdentity(ctx, dataDir, region)
	if err != nil {
		return err
	}

	if created {
		log.Info("identity created", "dir", dataDir)
	}

	sp, err := openSpool(spoolDir(dataDir), log, st0)
	if err != nil {
		return err
	}

	st := &stash{
		dir:   dataDir,
		log:   log,
		max:   max,
		ttl:   ttl,
		spool: sp,
		store: st0,
	}

	st.srv = &tailcat.Server{
		Key:          id.Private,
		PresharedKey: id.Public.PresharedKey,
		RegionID:     id.Public.RegionID,
		Logf:         func(format string, args ...any) { log.Debug(fmt.Sprintf(format, args...)) },
		OnTCP:        st.onTCP,
	}
	if err := st.srv.Start(); err != nil {
		return fmt.Errorf("starting tailcat: %w", err)
	}

	defer func() { _ = st.srv.Close() }()

	n, err := st0.countMembers()
	if err != nil {
		return err
	}

	log.Info("listening", "port", catboxPort, "members", n) // no address: it's a capability

	health := startHealth(log, healthAddr, st)

	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		_ = health.Shutdown(shutdownCtx)
	}()

	if err := st.spool.sweep(st.ttl); err != nil {
		log.Warn("spool sweep failed", "err", err)
	}

	sweepPartials(spoolDir(dataDir)) // interrupted deposits: their sender gave up after the TTL

	if err := st.sweepInvites(); err != nil {
		log.Warn("invite sweep failed", "err", err)
	}

	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			if err := st.spool.sweep(st.ttl); err != nil {
				log.Warn("spool sweep failed", "err", err)
			}

			sweepPartials(spoolDir(dataDir))

			if err := st.sweepInvites(); err != nil {
				log.Warn("invite sweep failed", "err", err)
			}
		}
	}
}

// sweepInvites prunes expired codes.
func (st *stash) sweepInvites() error {
	return st.store.pruneInvitesDB(time.Now().Unix())
}

func spoolDir(dataDir string) string { return dataDir + "/spool" }

// onTCP answers only the protocol port.
func (st *stash) onTCP(port uint16) func(net.Conn) {
	if port != catboxPort {
		return nil
	}

	return st.handleConn
}

func (st *stash) handleConn(conn net.Conn) {
	defer func() { _ = conn.Close() }()

	peer, ok := st.srv.PeerKey(conn.RemoteAddr())
	if !ok {
		return // no authenticated peer key, nothing to say
	}

	// Initial deadline only: progress ticks keep extending it while
	// bytes flow, so it caps inactivity, not transfer size.
	_ = conn.SetDeadline(time.Now().Add(idleTimeout))
	st.serveConn(conn, peer)
}

// serveConn runs protocol ops on one connection until it closes; split
// from handleConn so tests can drive it over a pipe.
func (st *stash) serveConn(rwc io.ReadWriteCloser, peer key.NodePublic) {
	for {
		m, err := readMsg(rwc)
		if err != nil {
			return
		}

		me, isMember := st.lookupMember(peer)
		switch {
		case m.Op == opJoin:
			st.opJoin(rwc, peer, me, isMember, m)
		case !isMember:
			_ = writeMsg(rwc, msg{Op: opDone, Err: "not a member; run catbox join"})

			return
		case m.Op == opSend:
			st.opSend(rwc, me, m)
		case m.Op == opPending:
			st.opPending(rwc, me)
		case m.Op == opFetch:
			st.opFetch(rwc, me, m)
		case m.Op == opDismiss:
			st.opDismiss(rwc, me, m)
		case m.Op == opRemove:
			st.opRemove(rwc, me, m)
		case m.Op == opInvite:
			st.opInvite(rwc, me)
		default:
			_ = writeMsg(rwc, msg{Op: opDone, Err: "unknown op " + m.Op})
		}
	}
}

// ensureStashDir refuses directories that are not a stash data dir:
// a peer's config dir also holds an identity row, but it is a peer
// key — editing it would report success while changing nothing. The
// stash is identified by its identity, the tailcat key serve creates
// on first boot; a peer identity does not parse as one (its fields do
// not map, so it unmarshals to the zero key). The check catches
// accidents, not adversaries: anyone able to write the dir can edit
// the roster by hand and no in-binary check can prevent that.
func ensureStashDir(ctx context.Context, dataDir string) error {
	refuse := func() error {
		return fmt.Errorf("%s is not a stash data dir: stash commands run where serve runs, on its --data dir", dataDir)
	}

	// Read-only gate first: a wrong dir must not gain a database
	// file. A legacy stash dir still has its identity.json instead.
	if _, err := os.Stat(filepath.Join(dataDir, "catbox.db")); err != nil {
		if _, lerr := os.Stat(filepath.Join(dataDir, "identity.json")); lerr != nil {
			return refuse()
		}
	}

	st, err := openStore(dataDir)
	if err != nil {
		return refuse()
	}

	defer func() { _ = st.close() }()

	id := new(tailcat.PrivateKey)
	if err := st.loadKV("identity", id); err != nil || id.Private.IsZero() {
		return refuse()
	}

	return nil
}

// removeMemberLocal is the stash-side remove: delete the member's row
// and sweep their parked items. The running stash sees the edit on its
// next message — the database is the shared source of truth.
func removeMemberLocal(ctx context.Context, dataDir, name string, log *slog.Logger) error {
	if err := ensureStashDir(ctx, dataDir); err != nil {
		return err
	}

	st, err := openStore(dataDir)
	if err != nil {
		return err
	}

	defer func() { _ = st.close() }()

	if err := st.deleteMember(name); errors.Is(err, errNoRow) {
		return fmt.Errorf("unknown member %s", name)
	} else if err != nil {
		return fmt.Errorf("removing member: %w", err)
	}

	sp, err := openSpool(spoolDir(dataDir), log, st)
	if err != nil {
		return fmt.Errorf("opening spool: %w", err)
	}

	metas, err := sp.items()
	if err != nil {
		return fmt.Errorf("listing spool: %w", err)
	}

	for _, meta := range metas {
		if meta.Target != name {
			continue
		}

		if err := sp.delete(meta.ID); err != nil {
			log.Warn("remove delete failed", "id", meta.ID, "err", err)
		}
	}

	return nil
}

// grantAdmin is the stash-side admin grant: promote the member's row.
// The running stash sees the edit on its next message. Break-glass for
// meshes that predate admins, and the recovery path for an admin-less
// roster. It reports whether the roster changed: granting an existing
// admin is a no-op.
func grantAdmin(ctx context.Context, dataDir, name string) (bool, error) {
	if err := ensureStashDir(ctx, dataDir); err != nil {
		return false, err
	}

	st, err := openStore(dataDir)
	if err != nil {
		return false, err
	}

	defer func() { _ = st.close() }()

	roster, err := st.loadMembers()
	if err != nil {
		return false, fmt.Errorf("loading roster: %w", err)
	}

	for i := range roster {
		if roster[i].Name != name {
			continue
		}

		if roster[i].Admin {
			return false, nil // already an admin
		}

		roster[i].Admin = true

		if err := st.updateMember(name, roster[i]); err != nil {
			return false, fmt.Errorf("saving roster: %w", err)
		}

		return true, nil
	}

	return false, fmt.Errorf("unknown member %s", name)
}

func (st *stash) lookupMember(k key.NodePublic) (m member, ok bool) {
	members, err := st.store.loadMembers()
	if err != nil {
		st.log.Warn("loading roster", "err", err)

		return member{}, false
	}

	return memberByDialKey(members, k)
}

func (st *stash) members() []member {
	members, err := st.store.loadMembers()
	if err != nil {
		st.log.Warn("loading roster", "err", err)

		return nil
	}

	return members
}

func (st *stash) opJoin(rwc io.ReadWriteCloser, peer key.NodePublic, cur member, isMember bool, m msg) {
	if isMember {
		// Re-join refreshes the identity key and listener address; a
		// different name is a rename. The wire key is taken without
		// proof the joiner holds its private half: harmless, because
		// the dial key binds this entry to the device itself, and a
		// wrong key only breaks that member's own sealed files.
		newName := cur.Name

		if m.Name != "" && m.Name != cur.Name {
			if !validName(m.Name) {
				_ = writeMsg(rwc, msg{Op: opJoined, Err: "name must be a lowercase slug"})

				return
			}

			if _, taken := memberByName(st.members(), m.Name); taken {
				_ = writeMsg(rwc, msg{Op: opJoined, Err: "name already taken"})

				return
			}

			newName = m.Name
		}

		if ident, kerr := parseNodeKey(m.Key); kerr == nil {
			members, lerr := st.store.loadMembers()
			if lerr != nil {
				st.log.Error("loading roster", "err", lerr)

				_ = writeMsg(rwc, msg{Op: opJoined, Err: "saving the roster failed; join again"})

				return
			}

			for i := range members {
				if members[i].Name != cur.Name {
					continue
				}

				members[i].Name = newName
				members[i].Key = ident
				members[i].Addr = tailcat.Addr(m.Addr)

				var uerr error
				if newName != cur.Name {
					uerr = st.store.renameMember(cur.Name, members[i])
				} else {
					uerr = st.store.updateMember(cur.Name, members[i])
				}

				if uerr != nil {
					st.log.Error("saving roster", "err", uerr)

					_ = writeMsg(rwc, msg{Op: opJoined, Err: "saving the roster failed; join again"})

					return // the rename and retarget are atomic: nothing changed
				}
			}
		}

		if newName != cur.Name {
			st.log.Info("member renamed", "from", cur.Name, "to", newName)
		}

		_ = writeMsg(rwc, msg{Op: opJoined, OK: true, Members: st.members()})

		return
	}

	if !validName(m.Name) {
		_ = writeMsg(rwc, msg{Op: opJoined, Err: "name must be a lowercase slug"})

		return
	}

	if _, dup := memberByName(st.members(), m.Name); dup {
		_ = writeMsg(rwc, msg{Op: opJoined, Err: "name already taken"})

		return
	}

	ident, err := parseNodeKey(m.Key)
	if err != nil {
		_ = writeMsg(rwc, msg{Op: opJoined, Err: "join requires the identity public key"})

		return
	}

	// Admission: an empty roster bootstraps its admin — the first
	// member ever joins without a code. Every join after that must
	// present a live one-time invite an admin minted. joinMember runs
	// the count, the invite check, the insert, and the burn in one
	// immediate transaction: two concurrent first joins cannot both
	// bootstrap, and a failed join never consumes the code.
	admin, err := st.store.joinMember(member{Name: m.Name, Key: ident, DialKey: peer, Addr: tailcat.Addr(m.Addr), Joined: time.Now().Unix()}, m.Code)
	if errors.Is(err, errNoInvite) {
		_ = writeMsg(rwc, msg{Op: opJoined, Err: "join requires an invite code; ask an admin to run catbox invite"})

		return
	}

	if errors.Is(err, errNameTaken) {
		_ = writeMsg(rwc, msg{Op: opJoined, Err: "name already taken"})

		return
	}

	if err != nil {
		st.log.Error("saving roster", "err", err)

		_ = writeMsg(rwc, msg{Op: opJoined, Err: "saving the roster failed; join again"})

		return
	}

	st.log.Info("member joined", "name", m.Name, "admin", admin, "listening", m.Addr != "")

	_ = writeMsg(rwc, msg{Op: opJoined, OK: true, Members: st.members()})
}

// addInvite records a freshly minted code.
func (st *stash) addInvite(iv invite) {
	if err := st.store.addInvite(iv); err != nil {
		st.log.Error("saving invites", "err", err)
	}
}

// opInvite mints a one-time join code; admins only.
func (st *stash) opInvite(rwc io.ReadWriteCloser, me member) {
	if !me.Admin {
		_ = writeMsg(rwc, msg{Op: opInvited, Err: "only an admin can invite"})

		return
	}

	iv, err := mintInvite(time.Now())
	if err != nil {
		_ = writeMsg(rwc, msg{Op: opInvited, Err: err.Error()})

		return
	}

	st.addInvite(iv)
	st.log.Info("invite minted", "by", me.Name)

	_ = writeMsg(rwc, msg{Op: opInvited, OK: true, Code: iv.Code})
}

func (st *stash) opSend(rwc io.ReadWriteCloser, me member, m msg) {
	seq := st.depSeq.Add(1)

	// A negative or oversized claimed size breaks the cap math and
	// can overflow it: refuse before it is admitted anywhere.
	if m.Size < 0 || m.Size > st.max {
		_ = writeMsg(rwc, msg{Op: opReady, Err: "size out of range"})

		return
	}

	if !validSHA(m.SHA) {
		_ = writeMsg(rwc, msg{Op: opReady, Err: "sha must be empty or 64 lowercase hex chars"})

		return
	}

	if m.Target == me.Name {
		_ = writeMsg(rwc, msg{Op: opReady, Err: "can't send to yourself"})

		return
	}

	target, ok := memberByName(st.members(), m.Target)
	if !ok {
		_ = writeMsg(rwc, msg{Op: opReady, Err: "unknown target " + m.Target, Members: st.members()})

		return
	}

	usage, err := st.spool.usage()
	if err != nil {
		_ = writeMsg(rwc, msg{Op: opReady, Err: "spool unavailable"})

		return
	}

	have := st.spool.resumeHave(me.Name, m.SHA, m.Size)

	// An identical item is already parked for this target: the
	// deposit is idempotent — no bytes needed.
	if st.parkedFor(target.Name, m.SHA) {
		have = m.Size
	}

	// The sender's body is parked from another target's deposit:
	// only this target's header is missing.
	hdrOnly := have < m.Size && st.spool.bodyParked(me.Name, m.SHA, m.Size)
	if hdrOnly {
		have = m.Size
	}

	// A resumed deposit's partial is already inside usage: only the
	// missing bytes count against the cap. Admitted-unfinished bytes
	// count too, so concurrent deposits each see the shared budget
	// instead of the whole remaining space.

	// Before refusing: evict stale deposit partials, oldest first —
	// never a partial being written or this deposit's own resume point.
	keep := ""
	if m.SHA != "" {
		keep = spoolPartialPath(st.spool.dir, me.Name, m.SHA, m.Size)
	}

	// Subtraction, never addition: usage+admitted+m.Size can overflow
	// int64 and flip negative, admitting the deposit.
	st.mu.Lock()
	over := (m.Size - have) - (st.max - usage - st.admitted)
	st.mu.Unlock()

	if over > 0 {
		if reclaimed := st.spool.evictPartials(over, keep); reclaimed >= over {
			st.log.Info("evicted stale deposit partials", "bytes", reclaimed)

			if usage, err = st.spool.usage(); err != nil {
				_ = writeMsg(rwc, msg{Op: opReady, Err: "spool unavailable"})

				return
			}
		}
	}

	st.mu.Lock()

	if m.Size-have > st.max-usage-st.admitted {
		st.mu.Unlock()

		_ = writeMsg(rwc, msg{Op: opReady, Err: "spool full"})

		return
	}

	st.admitted += m.Size - have
	budget := st.max - usage - st.admitted + (m.Size - have)
	st.mu.Unlock()

	defer func() {
		st.mu.Lock()
		st.admitted -= m.Size - have
		st.mu.Unlock()
	}()

	if err := writeMsg(rwc, msg{Op: opReady, OK: true, Members: st.members(), Have: have, Hdr: hdrOnly}); err != nil {
		return
	}

	if have > 0 && have == m.Size && !hdrOnly {
		if done, err := readMsg(rwc); err != nil || done.Op != opSent {
			return
		}

		_ = writeMsg(rwc, msg{Op: opDone, OK: true})

		return
	}

	meta := spoolMeta{FileName: m.FileName, From: me.Name, Target: target.Name, Plain: m.Size, SHA: m.SHA}

	if hdrOnly {
		if c, ok := rwc.(net.Conn); ok {
			_ = c.SetDeadline(time.Now().Add(idleTimeout)) // the header is all that is left to move
		}

		am, aerr := st.spool.attach(rwc, meta)
		if aerr != nil {
			st.log.Warn("deposit failed", "err", aerr)

			_ = writeMsg(rwc, msg{Op: opDone, Err: "deposit failed: " + aerr.Error()})

			return
		}

		// The hold attach took lasts until the sidecar is persisted:
		// a concurrent delete must not reclaim the shared body first.
		defer st.spool.releaseAttach(meta)

		done, err := readMsg(rwc)
		if err != nil || done.Op != opSent {
			return // the header was not a header: nothing is persisted
		}

		if validSHA(done.SHA) {
			am.SHA = done.SHA
		}

		if err := st.store.saveDeposit(am); err != nil {
			st.log.Warn("deposit failed", "err", err)

			_ = writeMsg(rwc, msg{Op: opDone, Err: "deposit failed: " + err.Error()})

			return
		}

		st.log.Info("deposited", "id", am.ID, "target", target.Name, "bytes", headerLen)
		st.dedup(target.Name, me.Name, am.SHA, am.ID)

		_ = writeMsg(rwc, msg{Op: opDone, OK: true})

		return
	}

	src := &progressReader{r: rwc, total: m.Size, label: "relayed", every: time.Second, w: io.Discard, onTick: func(int64) {
		// Sliding deadline: bytes flowing extend the hour, so big
		// deposits are bounded by inactivity, not total time.
		if c, ok := rwc.(net.Conn); ok {
			_ = c.SetDeadline(time.Now().Add(idleTimeout))
		}
	}}

	// The claimed size admitted the deposit; the transfer itself is bounded
	// by the remaining budget, so a lying sender cannot fill the disk.
	// Newest deposit wins by arrival, not claim order: a retry evicts
	// a stalled attempt's conn, an abandoned attempt evicts nothing.
	st.spool.claim(me.Name, m.SHA, m.Size, seq, rwc)
	meta, err = st.spool.put(src, meta, budget, have)
	st.spool.release(me.Name, m.SHA, m.Size, rwc)
	src.close() // sealed streams self-terminate: no EOF reaches the reader

	if err != nil {
		st.log.Warn("deposit failed", "err", err)

		// The sender is mid-readMsg: without a reply it blocks until
		// the conn deadline.
		_ = writeMsg(rwc, msg{Op: opDone, Err: "deposit failed: " + err.Error()})

		return
	}
	// The sender's done message carries the plaintext SHA for the receiver.
	done, err := readMsg(rwc)
	if err != nil || done.Op != opSent {
		return
	}

	// The sender's done message carries the plaintext SHA for the
	// receiver. A malformed one never reaches the sidecar: pulls key
	// partials by it, so a lying SHA must not be recorded.
	st.log.Info("deposited", "id", meta.ID, "target", target.Name, "bytes", meta.Size)

	if validSHA(done.SHA) {
		if done.SHA != meta.SHA {
			if err := st.patchMeta(meta.ID, func(sm *spoolMeta) { sm.SHA = done.SHA }); err != nil {
				// An unrecorded SHA disables the receiver's integrity
				// check: fail the deposit; a retry is idempotent.
				st.log.Warn("recording delivery sha failed", "id", meta.ID, "err", err)

				_ = writeMsg(rwc, msg{Op: opDone, Err: "recording the delivery failed; send again"})

				return
			}
		}

		st.dedup(target.Name, me.Name, done.SHA, meta.ID)
	}

	_ = writeMsg(rwc, msg{Op: opDone, OK: true})
}

// parkedFor reports whether an identical sealed file is already
// spooled for the target: a retried deposit needs no bytes.
func (st *stash) parkedFor(target, sha string) bool {
	if sha == "" {
		return false
	}

	metas, err := st.spool.itemsBySHA(sha)
	if err != nil {
		return false
	}

	for _, sm := range metas {
		if sm.Target == target && sm.SHA == sha {
			return true
		}
	}

	return false
}

// dedup deletes the sender's older spool entries with the same
// target and content hash: identical deposits collapse to one file.
// Only the sender's own entries collapse — the SHA is sender-claimed,
// so matching another member's entry would delete their delivery on
// a lie.
func (st *stash) dedup(target, from, sha, keep string) {
	if sha == "" {
		return
	}

	metas, err := st.spool.itemsBySHA(sha)
	if err != nil {
		return
	}

	for _, sm := range metas {
		if sm.ID != keep && sm.Target == target && sm.From == from && sm.SHA == sha {
			if err := st.spool.delete(sm.ID); err != nil {
				st.log.Warn("dedup delete failed", "id", sm.ID, "err", err)
			} else {
				st.log.Info("deduped identical deposit", "id", sm.ID, "target", target)
			}
		}
	}
}

// patchMeta rewrites one deposit's meta.
func (st *stash) patchMeta(id string, f func(*spoolMeta)) error {
	sm, err := st.store.loadDeposit(id)
	if err != nil {
		return fmt.Errorf("loading meta %s: %w", id, err)
	}

	f(&sm)

	return st.store.saveDeposit(sm)
}

func (st *stash) opPending(rwc io.ReadWriteCloser, me member) {
	metas, err := st.spool.items()
	if err != nil {
		_ = writeMsg(rwc, msg{Op: opItems, Err: "spool unavailable"})

		return
	}

	var items []item

	for _, sm := range metas {
		if sm.Target != me.Name {
			continue
		}

		items = append(items, item{ID: sm.ID, FileName: sm.FileName, SHA: sm.SHA, From: sm.From, Plain: sm.Plain, Size: sm.Size, At: sm.At})
	}

	_ = writeMsg(rwc, msg{Op: opItems, OK: true, Items: items, Members: st.members()})
}

func (st *stash) opFetch(rwc io.ReadWriteCloser, me member, m msg) {
	meta, blob, err := st.spool.open(m.ID)
	if err != nil || meta.Target != me.Name {
		_ = writeMsg(rwc, msg{Op: opFile, Err: "no such item"})

		return
	}

	defer func() { _ = blob.Close() }()

	// Resume: only a chunk-aligned prefix of a smaller file can be
	// trusted; anything else starts the stream over.
	have := m.Have
	if have < 0 || have%chunkSize != 0 || have >= meta.Plain || meta.SHA == "" {
		have = 0
	}

	if err := writeMsg(rwc, msg{Op: opFile, OK: true, FileName: meta.FileName, SHA: meta.SHA, From: meta.From, Size: meta.Size, Have: have}); err != nil {
		return
	}

	// A resumed stream still opens with the header, then continues at
	// the receiver's chunk boundary.
	if meta.Header != nil {
		if _, err := rwc.Write(meta.Header); err != nil {
			return
		}

		if have > 0 {
			if _, err := blob.Seek(bodyOffset(have/chunkSize), io.SeekStart); err != nil {
				st.log.Warn("resume seek failed", "id", m.ID, "err", err)

				return
			}
		}
	} else if have > 0 {
		hdr := make([]byte, headerLen)
		if _, err := io.ReadFull(io.NewSectionReader(blob, 0, headerLen), hdr); err != nil {
			st.log.Warn("resume header read failed", "id", m.ID, "err", err)

			return
		}

		if _, err := rwc.Write(hdr); err != nil {
			return
		}

		if _, err := blob.Seek(sealedOffset(have/chunkSize), io.SeekStart); err != nil {
			st.log.Warn("resume seek failed", "id", m.ID, "err", err)

			return
		}
	}

	src := &progressReader{r: blob, total: meta.Size, label: "relayed", every: time.Second, w: io.Discard, onTick: func(int64) {
		if c, ok := rwc.(net.Conn); ok {
			_ = c.SetDeadline(time.Now().Add(idleTimeout)) // sliding, like the deposit
		}
	}}

	if _, err := io.Copy(rwc, src); err != nil {
		st.log.Warn("serving blob failed", "id", m.ID, "err", err)
		return
	}

	src.close() // sealed streams self-terminate: no EOF reaches the reader

	ack, err := readMsg(rwc)
	if err != nil || ack.Op != opAck || ack.ID != m.ID {
		return
	}
	// The blob is sealed end-to-end: the stash cannot verify content,
	// so the receiver's post-decrypt SHA check is the delivery proof.
	if err := st.spool.delete(m.ID); err != nil {
		st.log.Warn("delete after ack failed", "id", m.ID, "err", err)
	}

	st.log.Info("delivered", "id", m.ID, "to", me.Name)

	_ = writeMsg(rwc, msg{Op: opAcked, OK: true})
}

// opDismiss deletes one of the requester's own pending items without
// delivering it: the receiver's call, never the sender's.
func (st *stash) opDismiss(rwc io.ReadWriteCloser, me member, m msg) {
	meta, blob, err := st.spool.open(m.ID)
	if err != nil || meta.Target != me.Name {
		_ = writeMsg(rwc, msg{Op: opAcked, Err: "no such item"})

		return
	}

	_ = blob.Close()

	if err := st.spool.delete(m.ID); err != nil {
		st.log.Warn("dismiss delete failed", "id", m.ID, "err", err)
		_ = writeMsg(rwc, msg{Op: opAcked, Err: err.Error()})

		return
	}

	st.log.Info("dismissed", "id", m.ID, "file", meta.FileName, "from", meta.From, "target", me.Name)

	_ = writeMsg(rwc, msg{Op: opAcked, OK: true})
}

// opRemove is self-removal (reset's leave) plus admin removal of
// another member; the dial key binds the requester, and their parked
// items go with them. An admin-less mesh (the last admin resets) is
// recovered by catbox admin --data DIR on the stash.
func (st *stash) opRemove(rwc io.ReadWriteCloser, me member, m msg) {
	target := me.Name

	if m.Target != "" && m.Target != me.Name {
		if !me.Admin {
			_ = writeMsg(rwc, msg{Op: opAcked, Err: "only an admin can remove another member"})

			return
		}

		if _, ok := memberByName(st.members(), m.Target); !ok {
			_ = writeMsg(rwc, msg{Op: opAcked, Err: "unknown member " + m.Target})

			return
		}

		target = m.Target
	}

	if _, ok := memberByName(st.members(), target); !ok {
		_ = writeMsg(rwc, msg{Op: opAcked, Err: "unknown member " + target})

		return
	}

	if err := st.store.deleteMember(target); err != nil {
		st.log.Error("saving roster", "err", err)

		_ = writeMsg(rwc, msg{Op: opAcked, Err: "saving the roster failed; remove again"})

		return // the removal is not durable: don't sweep the member's files
	}

	if metas, err := st.spool.items(); err == nil {
		for _, meta := range metas {
			if meta.Target != target {
				continue
			}

			if err := st.spool.delete(meta.ID); err != nil {
				st.log.Warn("remove delete failed", "id", meta.ID, "err", err)
			}
		}
	}

	st.log.Info("member removed", "name", target, "by", me.Name)

	_ = writeMsg(rwc, msg{Op: opAcked, OK: true, Members: st.members()})
}

// metrics renders the stash's gauges in Prometheus text format: how
// full the spool is against its cap, what waits in it, and the mesh
// size. Only members is in-memory state; the spool is read from disk.
func (st *stash) metrics() ([]byte, error) {
	metas, err := st.spool.items()
	if err != nil {
		return nil, fmt.Errorf("reading spool: %w", err)
	}

	used, err := st.spool.usage()
	if err != nil {
		return nil, fmt.Errorf("spool usage: %w", err)
	}

	var b strings.Builder
	for _, g := range []struct {
		name, help string
		v          int64
	}{
		{"catbox_spool_items", "Deliveries parked in the spool.", int64(len(metas))},
		{"catbox_spool_bytes", "Sealed bytes parked in the spool, sidecars and partials included.", used},
		{"catbox_spool_cap_bytes", "The spool's byte cap.", st.max},
		{"catbox_members", "Members in the roster.", int64(len(st.members()))},
	} {
		fmt.Fprintf(&b, "# HELP %s %s\n# TYPE %s gauge\n%s %d\n", g.name, g.help, g.name, g.name, g.v)
	}

	return []byte(b.String()), nil
}

// startHealth serves /healthz for probes and /metrics for Prometheus.
func startHealth(log *slog.Logger, addr string, st *stash) *http.Server {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	mux.HandleFunc("/metrics", func(w http.ResponseWriter, _ *http.Request) {
		b, err := st.metrics()
		if err != nil {
			log.Warn("metrics scrape failed", "err", err)
			http.Error(w, "metrics unavailable", http.StatusInternalServerError)

			return
		}

		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		_, _ = w.Write(b)
	})

	srv := &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() {
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Error("health server failed", "err", err)
		}
	}()

	return srv
}
