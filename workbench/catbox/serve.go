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
	"slices"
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

	mu        sync.Mutex
	roster    []member
	rosterMod time.Time // roster.json mtime at last load: external edits reload
	invites   []invite
	admitted  int64         // deposit bytes admitted but unfinished: concurrent deposits share the cap
	depSeq    atomic.Uint64 // deposit arrival order: claim eviction follows it, not scheduling
	spool     *spool

	// rosterMu serializes roster read-modify-save-swap sequences
	// (join, remove, reload): two concurrent joins must not
	// overwrite each other or both bootstrap as admin.
	rosterMu sync.Mutex
}

// bootRoster loads the stash's roster at serve boot: a corrupt file
// is quarantined (<path>.corrupt) and serve starts empty — a
// truncated write must not brick the stash. Members rejoin with
// invites; the first rejoin bootstraps as admin again.
func bootRoster(path string, log *slog.Logger) ([]member, error) {
	roster, err := loadRoster(path)
	if err == nil {
		return roster, nil
	}

	if rerr := os.Rename(path, path+".corrupt"); rerr != nil {
		return nil, fmt.Errorf("quarantining corrupt roster: %w", rerr)
	}

	log.Warn("corrupt roster quarantined; starting empty", "err", err)

	return nil, nil
}

// bootInvites is loadRoster's twin for the invite store: corrupt codes
// are quarantined and dropped rather than stopping the boot.
func bootInvites(path string, log *slog.Logger) ([]invite, error) {
	invites, err := loadInvites(path)
	if err == nil {
		return invites, nil
	}

	if rerr := os.Rename(path, path+".corrupt"); rerr != nil {
		return nil, fmt.Errorf("quarantining corrupt invites: %w", rerr)
	}

	log.Warn("corrupt invites quarantined; starting empty", "err", err)

	return nil, nil
}

func runServe(ctx context.Context, log *slog.Logger, dataDir string, region int64, max int64, ttl time.Duration, healthAddr string) error {
	id, created, err := loadStashIdentity(ctx, dataDir, region)
	if err != nil {
		return err
	}

	if created {
		log.Info("identity created", "dir", dataDir)
	}

	roster, err := bootRoster(rosterPath(dataDir), log)
	if err != nil {
		return err
	}

	invites, err := bootInvites(invitePath(dataDir), log)
	if err != nil {
		return err
	}

	sp, err := openSpool(spoolDir(dataDir), log)
	if err != nil {
		return err
	}

	st := &stash{
		dir:     dataDir,
		log:     log,
		max:     max,
		ttl:     ttl,
		roster:  roster,
		invites: invites,
		spool:   sp,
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

	log.Info("listening", "port", catboxPort, "members", len(st.roster)) // no address: it's a capability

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

// sweepInvites prunes expired codes and persists the rest.
func (st *stash) sweepInvites() error {
	st.mu.Lock()
	st.invites = pruneInvites(st.invites, time.Now().Unix())
	invites := append([]invite(nil), st.invites...)
	st.mu.Unlock()

	return saveInvites(invitePath(st.dir), invites)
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

		st.reloadRoster()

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

// reloadRoster picks up an out-of-band roster edit (the stash-side
// remove): when roster.json moved, the file is the source of truth.
func (st *stash) reloadRoster() {
	st.rosterMu.Lock()
	defer st.rosterMu.Unlock()

	fi, err := os.Stat(rosterPath(st.dir))
	if err != nil {
		return
	}

	st.mu.Lock()
	stale := fi.ModTime().After(st.rosterMod)
	st.mu.Unlock()

	if !stale {
		return
	}

	roster, err := loadRoster(rosterPath(st.dir))
	if err != nil {
		return // unreadable edit: keep serving the roster we have
	}

	st.mu.Lock()
	st.roster = roster
	st.rosterMod = fi.ModTime()
	st.mu.Unlock()
}

// swapRoster saves members to disk and, only on success, swaps them
// into memory — with rosterMod advanced so the next message skips the
// reload. Callers hold rosterMu.
func (st *stash) swapRoster(members []member) error {
	if err := saveRoster(rosterPath(st.dir), members); err != nil {
		return err
	}

	mod := time.Time{}
	if fi, err := os.Stat(rosterPath(st.dir)); err == nil {
		mod = fi.ModTime()
	}

	st.mu.Lock()
	st.roster = members
	st.rosterMod = mod
	st.mu.Unlock()

	return nil
}

// ensureStashDir refuses directories that are not a stash data dir:
// a peer's config dir also holds a roster.json, but it is a cache —
// editing it would report success while changing nothing. The stash
// is identified by its identity, the tailcat key serve creates on
// first boot; a peer identity does not parse as one (its fields do
// not map, so it unmarshals to the zero key). The check catches
// accidents, not adversaries: anyone able to write the dir can edit
// the roster by hand and no in-binary check can prevent that.
func ensureStashDir(ctx context.Context, dataDir string) error {
	id, _, err := loadStashIdentity(ctx, dataDir, -1)
	if err != nil || id.Private.IsZero() {
		return fmt.Errorf("%s is not a stash data dir: stash commands run where serve runs, on its --data dir", dataDir)
	}

	return nil
}

// removeMemberLocal is the stash-side remove: rewrite the roster on
// disk and sweep the member's parked items. The running stash picks
// the edit up on its next message (reloadRoster).
func removeMemberLocal(ctx context.Context, dataDir, name string, log *slog.Logger) error {
	if err := ensureStashDir(ctx, dataDir); err != nil {
		return err
	}

	roster, err := loadRoster(rosterPath(dataDir))
	if err != nil {
		return fmt.Errorf("loading roster: %w", err)
	}

	kept, ok := removeMember(roster, name)
	if !ok {
		return fmt.Errorf("unknown member %s", name)
	}

	if err := saveRoster(rosterPath(dataDir), kept); err != nil {
		return fmt.Errorf("saving roster: %w", err)
	}

	sp, err := openSpool(spoolDir(dataDir), log)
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

// grantAdmin is the stash-side admin grant: rewrite the roster with
// the member promoted. The running stash picks the edit up on its
// next message (reloadRoster). Break-glass for meshes that predate
// admins, and the recovery path for an admin-less roster. It reports
// whether the roster changed: granting an existing admin is a no-op.
func grantAdmin(ctx context.Context, dataDir, name string) (bool, error) {
	if err := ensureStashDir(ctx, dataDir); err != nil {
		return false, err
	}

	roster, err := loadRoster(rosterPath(dataDir))
	if err != nil {
		return false, fmt.Errorf("loading roster: %w", err)
	}

	found := false

	for i := range roster {
		if roster[i].Name != name {
			continue
		}

		if roster[i].Admin {
			return false, nil // already an admin
		}

		roster[i].Admin = true
		found = true
	}

	if !found {
		return false, fmt.Errorf("unknown member %s", name)
	}

	if err := saveRoster(rosterPath(dataDir), roster); err != nil {
		return false, fmt.Errorf("saving roster: %w", err)
	}

	return true, nil
}

func (st *stash) lookupMember(k key.NodePublic) (m member, ok bool) {
	st.mu.Lock()
	defer st.mu.Unlock()

	m, ok = memberByDialKey(st.roster, k)

	return m, ok
}

func (st *stash) members() []member {
	st.mu.Lock()
	defer st.mu.Unlock()

	return append([]member(nil), st.roster...)
}

func (st *stash) opJoin(rwc io.ReadWriteCloser, peer key.NodePublic, cur member, isMember bool, m msg) {
	// The whole join is one roster read-modify-save-swap: concurrent
	// joins serialize instead of overwriting each other.
	st.rosterMu.Lock()
	defer st.rosterMu.Unlock()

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
			st.mu.Lock()
			members := append([]member(nil), st.roster...)
			st.mu.Unlock()

			for i := range members {
				if members[i].Name == cur.Name {
					members[i].Name = newName
					members[i].Key = ident
					members[i].Addr = tailcat.Addr(m.Addr)
				}
			}

			// Save before the swap: a failed save leaves memory
			// holding what disk holds.
			if err := st.swapRoster(members); err != nil {
				st.log.Error("saving roster", "err", err)

				_ = writeMsg(rwc, msg{Op: opJoined, Err: "saving the roster failed; join again"})

				return // no retarget: the disk roster keeps the old name
			}
		}

		if newName != cur.Name {
			st.retargetSpool(cur.Name, newName)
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
	// present a live one-time invite an admin minted. The invite is
	// burned only after the roster is saved: a failed save must not
	// consume the member's only code. rosterMu keeps the empty-roster
	// check and the append one sequence, so two concurrent first
	// joins cannot both bootstrap as admin.
	st.mu.Lock()
	admin := len(st.roster) == 0
	st.mu.Unlock()

	if !admin && !st.liveInvite(m.Code) {
		_ = writeMsg(rwc, msg{Op: opJoined, Err: "join requires an invite code; ask an admin to run catbox invite"})

		return
	}

	st.mu.Lock()
	members := append(append([]member(nil), st.roster...), member{Name: m.Name, Key: ident, DialKey: peer, Addr: tailcat.Addr(m.Addr), Admin: admin, Joined: time.Now().Unix()})
	st.mu.Unlock()

	if err := st.swapRoster(members); err != nil {
		st.log.Error("saving roster", "err", err)

		_ = writeMsg(rwc, msg{Op: opJoined, Err: "saving the roster failed; join again"})

		return
	}

	if !admin {
		st.burnInvite(m.Code) // single use, now that the join is durable
	}

	st.log.Info("member joined", "name", m.Name, "admin", admin, "listening", m.Addr != "")

	_ = writeMsg(rwc, msg{Op: opJoined, OK: true, Members: members})
}

// addInvite records a freshly minted code and persists the set.
func (st *stash) addInvite(iv invite) {
	st.mu.Lock()
	st.invites = append(st.invites, iv)
	invites := append([]invite(nil), st.invites...)
	st.mu.Unlock()

	if err := saveInvites(invitePath(st.dir), invites); err != nil {
		st.log.Error("saving invites", "err", err)
	}
}

// liveInvite reports whether code matches an unexpired invite, without
// consuming it. Callers hold rosterMu.
func (st *stash) liveInvite(code string) bool {
	if code == "" {
		return false
	}

	st.mu.Lock()
	defer st.mu.Unlock()

	for _, iv := range st.invites {
		if iv.Code == code && iv.Expires > time.Now().Unix() {
			return true
		}
	}

	return false
}

// burnInvite removes a join code and persists the rest: single use.
func (st *stash) burnInvite(code string) {
	st.mu.Lock()

	for i, iv := range st.invites {
		if iv.Code == code && iv.Expires > time.Now().Unix() {
			st.invites = slices.Delete(st.invites, i, i+1)
			invites := append([]invite(nil), st.invites...)
			st.mu.Unlock()

			if err := saveInvites(invitePath(st.dir), invites); err != nil {
				st.log.Error("saving invites", "err", err)
			}

			return
		}
	}

	st.mu.Unlock()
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

		if err := saveJSON(st.spool.metaPath(am.ID), am); err != nil {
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

	metas, err := st.spool.items()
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

// retargetSpool repoints parked files from one member name to the
// other, so a rename never orphans them.
func (st *stash) retargetSpool(oldName, newName string) {
	metas, err := st.spool.items()
	if err != nil {
		st.log.Error("spool scan for rename", "err", err)

		return
	}

	for _, sm := range metas {
		if sm.Target == oldName {
			if err := st.patchMeta(sm.ID, func(m *spoolMeta) { m.Target = newName }); err != nil {
				st.log.Error("retargeting spool entry", "id", sm.ID, "err", err)
			}
		}
	}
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

	metas, err := st.spool.items()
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

// patchMeta rewrites one sidecar field.
func (st *stash) patchMeta(id string, f func(*spoolMeta)) error {
	path := st.spool.metaPath(id)

	sm := spoolMeta{}
	if err := loadJSON(path, &sm); err != nil {
		return fmt.Errorf("loading meta %s: %w", id, err)
	}

	f(&sm)

	return saveJSON(path, sm)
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
	st.rosterMu.Lock()
	defer st.rosterMu.Unlock()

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

	kept, ok := removeMember(st.members(), target)
	if !ok {
		_ = writeMsg(rwc, msg{Op: opAcked, Err: "unknown member " + target})

		return
	}

	if err := st.swapRoster(kept); err != nil {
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
