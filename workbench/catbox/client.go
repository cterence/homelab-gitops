package main

// Peer operations: one-shot tailcat client connections. No listener,
// no resident process: dial, do one op, exit.

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/tailscale/tailcat"
	"tailscale.com/ipn/ipnstate"
	"tailscale.com/types/key"
)

// lockPeer serializes one-shot client commands. tailcat's server
// acks a second meow from the same peer key instead of refusing it,
// and the two tunnels then flap the WireGuard endpoint between
// themselves, starving both transfers — so concurrent commands on
// this machine take turns. The lock is an flock: the kernel
// releases it when the holder dies, so a crashed command can never
// jam the next one. No queue: waiters poll, roughly in arrival
// order, which is all a single-human tool needs.
func lockPeer(ctx context.Context) (release func(), err error) {
	dir := peerConfigDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("creating config dir: %w", err)
	}

	f, err := os.OpenFile(filepath.Join(dir, "client.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("opening lock file: %w", err)
	}

	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()

	var logged bool

	for {
		if err := ctx.Err(); err != nil {
			_ = f.Close()

			return nil, err // a canceled command never runs
		}

		if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err == nil {
			return func() { _ = f.Close() }, nil
		}

		// Waiting must say so: a silent stall looks like a hang.
		if !logged {
			fmt.Fprintln(os.Stderr, "another catbox command is running, waiting")

			logged = true
		}

		select {
		case <-ctx.Done():
			_ = f.Close()

			return nil, ctx.Err() // a canceled command never runs
		case <-tick.C:
		}
	}
}

// clientConn opens a tailcat tunnel to the stash and dials the
// protocol port. Close both when done.
func clientConn(ctx context.Context, id *peerID) (net.Conn, *tailcat.Client, error) {
	c := &tailcat.Client{Server: resolvedStash(ctx, id.StashAddr), Key: id.DialKey, Logf: func(string, ...any) {}}

	conn, err := c.DialTCPPort(ctx, catboxPort)
	if err != nil {
		_ = c.Close()

		// Not a cancel: maybe stale relay details — drop the cache so
		// the next command re-resolves them from the raw address.
		if ctx.Err() == nil {
			unresolveStash()
		}

		return nil, nil, fmt.Errorf("connecting to stash: %w", err)
	}

	// A blocked write ignores the context: closing the conn is the
	// only thing that unblocks it, so Ctrl-C must close the conn.
	// These processes are one-shot: the watcher lives until they exit.
	go func() {
		<-ctx.Done()

		_ = conn.Close()
	}()

	return conn, c, nil
}

// joinReq joins the mesh (idempotent) and caches the roster. addr is
// this peer's listener address, empty when not listening. code is the
// one-time invite, required whenever the roster is non-empty.
func joinReq(rwc io.ReadWriter, id *peerID, addr tailcat.Addr, code string) error {
	pub, err := id.Key.Public().MarshalText()
	if err != nil {
		return err
	}

	if err := writeMsg(rwc, msg{Op: opJoin, Name: id.Name, Key: string(pub), Addr: string(addr), Code: code}); err != nil {
		return err
	}

	m, err := readMsg(rwc)
	if err != nil {
		return err
	}

	if m.Op != opJoined || !m.OK {
		return fmt.Errorf("join rejected: %s", m.Err)
	}

	_ = saveRoster(rosterPath(peerConfigDir()), m.Members) // cache only

	return nil
}

// clientPending fetches the stash's answer to opPending: the
// requester's waiting items and the roster.
func clientPending(rwc io.ReadWriter) (msg, error) {
	if err := writeMsg(rwc, msg{Op: opPending}); err != nil {
		return msg{}, err
	}

	m, err := readMsg(rwc)
	if err != nil {
		return msg{}, err
	}

	if m.Op != opItems || !m.OK {
		return msg{}, fmt.Errorf("status: %s", m.Err)
	}

	return m, nil
}

// clientStatus prints the roster and this peer's pending items, straight
// from the stash, to out.
func clientStatus(rwc io.ReadWriter, out io.Writer, id *peerID) error {
	m, err := clientPending(rwc)
	if err != nil {
		return err
	}

	_ = saveRoster(rosterPath(peerConfigDir()), m.Members) // cache only

	var waitBytes int64

	for _, it := range m.Items {
		waitBytes += it.Plain
	}

	_, _ = fmt.Fprintf(out, "inbox: %d waiting (%s)\n", len(m.Items), humanBytes(waitBytes))

	for _, it := range m.Items {
		_, _ = fmt.Fprintf(out, "  %s from %s (%s), id %s, deposited %s\n", it.FileName, it.From, humanBytes(it.Plain), it.ID, time.Unix(it.At, 0).Format("2 Jan 15:04"))
	}

	_, _ = fmt.Fprintf(out, "members: %d\n", len(m.Members))

	slices.SortFunc(m.Members, func(a, b member) int {
		return strings.Compare(a.Name, b.Name)
	})

	for _, mem := range m.Members {
		marker := ""

		if mem.Admin {
			marker += " [admin]"
		}

		if mem.Name == id.Name {
			marker += " [you]"
		}

		_, _ = fmt.Fprintf(out, "  %s%s\n", mem.Name, marker)
	}

	return nil
}

func peerConfigDir() string {
	dir, err := peerDir()
	if err != nil {
		return "catbox"
	}

	return dir
}

// refreshRoster asks the stash for the roster via a pending query.
func refreshRoster(rwc io.ReadWriter) ([]member, error) {
	m, err := clientPending(rwc)
	if err != nil {
		return nil, err
	}

	return m.Members, nil
}

// pathOf reads a peer's current network path out of a tailcat server
// status: the direct endpoint, or the DERP relay.
func pathOf(st *ipnstate.Status, peer key.NodePublic) string {
	if st == nil {
		return ""
	}

	if ps := st.Peer[peer]; ps != nil {
		if ps.CurAddr != "" {
			return "direct " + ps.CurAddr
		}

		if ps.Relay != "" {
			return "DERP relay " + ps.Relay
		}
	}

	return ""
}

// discoPath reports the network path a client's tunnel is using: one
// bounded disco ping. Empty when it cannot answer in time — the report
// must never fail the transfer.
func discoPath(ctx context.Context, c *tailcat.Client) string {
	pctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	r, err := c.DiscoPing(pctx)
	if err != nil {
		return ""
	}

	if r.Endpoint != "" {
		return "direct " + r.Endpoint
	}

	if r.DERPRegionID != 0 {
		return fmt.Sprintf("DERP relay (region %d)", r.DERPRegionID)
	}

	return ""
}

// pathSuffix formats the path report for a transfer output line.
func pathSuffix(p string) string {
	if p == "" {
		return ", path: unknown" // the report must never fail the transfer, but must never hide either
	}

	return ", path: " + p
}

// resumedSuffix formats the resume offset for a transfer output line.
func resumedSuffix(offset int64) string {
	if offset <= 0 {
		return ""
	}

	return ", resumed from " + humanBytes(offset)
}

// stashConn dials a fresh stash connection on the shared engine.
// Ctrl-C must close the conn to unblock a stuck write.
func stashConn(ctx context.Context, id *peerID) (io.ReadWriteCloser, error) {
	conn, err := tunnelClient(resolvedStash(ctx, id.StashAddr), id.DialKey).DialTCPPort(ctx, catboxPort)
	if err != nil {
		// Not a cancel: maybe stale relay details — drop the cache so
		// the next command re-resolves them from the raw address.
		if ctx.Err() == nil {
			unresolveStash()
		}

		return nil, fmt.Errorf("connecting to stash: %w", err)
	}

	go func() {
		<-ctx.Done()

		_ = conn.Close()
	}()

	return conn, nil
}

// resumeOffset validates a receiver-advertised resume point: only a
// chunk-aligned prefix of a smaller file can be trusted.
func resumeOffset(have, size int64) int64 {
	if have < 0 || have%chunkSize != 0 || have >= size {
		return 0
	}

	return have
}

// livePath polls the tunnel's network path in the background — one
// bounded disco ping every few seconds, off the data path — so
// progress lines can show it, including its relay-to-direct upgrade
// mid-transfer. stop ends the poller; the getter returns the last
// answer, "" before the first one lands.
func livePath(ctx context.Context, c *tailcat.Client) (get func() string, stop func()) {
	var (
		mu sync.Mutex
		p  string
	)

	pctx, cancel := context.WithCancel(ctx)

	go func() {
		defer cancel()

		poll := func() {
			if s := discoPath(pctx, c); s != "" {
				mu.Lock()
				p = s
				mu.Unlock()
			}
		}

		poll() // the first answer before the first tick

		tick := time.NewTicker(5 * time.Second)
		defer tick.Stop()

		for {
			select {
			case <-pctx.Done():
				return
			case <-tick.C:
				poll()
			}
		}
	}()

	return func() string {
		mu.Lock()
		defer mu.Unlock()

		return p
	}, cancel
}

// clientSend seals file to target: directly when the target is
// listening, else deposited at the stash. Direct is tried first with
// a short timeout; the stash is always the fallback. An interrupted
// deposit resumes at the chunk boundary the stash advertises.
// shaHex is the file's pre-computed SHA: it keys the deterministic
// file secret and the receiver's resume partial.
func clientSend(ctx context.Context, rwc io.ReadWriteCloser, id *peerID, targetName, path, shaHex string) error {
	if targetName == id.Name {
		return errors.New("can't send to yourself")
	}

	info, err := os.Stat(path)
	if err != nil {
		return err
	}

	f, err := os.Open(path)
	if err != nil {
		return err
	}

	defer func() { _ = f.Close() }()

	// Conns this send dialed itself are closed on return; a
	// caller-provided rwc stays the caller's to close.
	var dialed []io.ReadWriteCloser

	defer func() {
		for _, c := range dialed {
			_ = c.Close()
		}
	}()

	dialStash := func() (io.ReadWriteCloser, error) {
		c, err := stashConn(ctx, id)
		if err != nil {
			return nil, err
		}

		dialed = append(dialed, c)

		return c, nil
	}

	// The cached roster first: a listening target is served without
	// the stash, whose 3s dial timeout doubles as the staleness
	// check on the cached address.
	cached, _ := loadRoster(rosterPath(peerConfigDir()))
	target, cachedOK := memberByName(cached, targetName)

	tried := ""
	directTried := false

	if cachedOK && target.Addr != "" {
		tried = string(target.Addr)

		resumed, dpath, derr := tryDirect(ctx, id, target, f, info, path, shaHex)
		if derr == nil {
			fmt.Printf("sent %s to %s directly (%s%s%s)\n", filepath.Base(path), targetName, humanBytes(info.Size()), resumedSuffix(resumed), pathSuffix(dpath))

			return nil
		} else if ctx.Err() != nil {
			return ctx.Err() // Ctrl-C: the raw error is just the closed conn
		}

		directTried = true

		fmt.Fprintf(os.Stderr, "direct send failed (%v), depositing at the stash\n", derr)
	}

	// The stash is the authority: required for unknown targets,
	// fresh listener addresses, and deposits.
	if rwc == nil {
		var err error

		if rwc, err = dialStash(); err != nil {
			return fmt.Errorf("target unreachable and the stash is down: %w", err)
		}

		directTried = false // a fresh conn: nothing burned its deadline yet
	}

	roster, err := refreshRoster(rwc)
	if err != nil {
		return err
	}

	_ = saveRoster(rosterPath(peerConfigDir()), roster) // cache only

	target, ok := memberByName(roster, targetName)
	if !ok {
		return fmt.Errorf("no member named %q", targetName)
	}

	// A fresh address after the cached one failed: one more direct
	// attempt before the deposit.
	if target.Addr != "" && string(target.Addr) != tried {
		resumed, dpath, derr := tryDirect(ctx, id, target, f, info, path, shaHex)
		if derr == nil {
			fmt.Printf("sent %s to %s directly (%s%s%s)\n", filepath.Base(path), targetName, humanBytes(info.Size()), resumedSuffix(resumed), pathSuffix(dpath))

			return nil
		} else if ctx.Err() != nil {
			return ctx.Err() // Ctrl-C: the raw error is just the closed conn
		}

		directTried = true

		fmt.Fprintf(os.Stderr, "direct send failed (%v), depositing at the stash\n", derr)
	}

	// The direct attempt burned rwc's idle deadline, so try to redial
	// on the warm engine — through stashConn, whose watcher keeps
	// Ctrl-C able to abort the deposit. A failed redial still
	// deposits on the old conn.
	if directTried {
		if fresh, ferr := stashConn(ctx, id); ferr == nil {
			dialed = append(dialed, fresh)
			_ = rwc.Close()

			rwc = fresh
		}
	}

	if err := writeMsg(rwc, msg{Op: opSend, Target: targetName, FileName: filepath.Base(path), Size: info.Size(), SHA: shaHex}); err != nil {
		return err
	}

	m, err := readMsg(rwc)
	if err != nil {
		return err
	}

	if m.Op != opReady || !m.OK {
		return fmt.Errorf("stash refused: %s", m.Err)
	}

	if len(m.Members) > 0 {
		_ = saveRoster(rosterPath(peerConfigDir()), m.Members) // cache only
	}

	// Have as big as the file: the stash already parks this content.
	// Hdr means the shared body is parked for another target — only
	// this target's sealed header is missing; without it the item is
	// already parked for this very target and nothing moves.
	if info.Size() > 0 && m.Have >= info.Size() {
		hdrOnly := m.Hdr

		if hdrOnly {
			hdr, _, err := sealHeader(id.Key, target.Key, shaHex)
			if err != nil {
				return err
			}

			if _, err := rwc.Write(hdr); err != nil {
				return err
			}
		}

		if err := writeMsg(rwc, msg{Op: opSent, SHA: shaHex}); err != nil {
			return err
		}

		if m, err = readMsg(rwc); err != nil {
			return err
		}

		if m.Op != opDone || !m.OK {
			return fmt.Errorf("deposit failed: %s", m.Err)
		}

		note := "already parked"
		if hdrOnly {
			note = "body already parked, sent header"
		}

		fmt.Printf("sent %s to %s via stash (%s, sha256 %s)\n", filepath.Base(path), targetName, note, shaHex[:12])

		return nil
	}

	// The stash may hold an interrupted deposit's partial: resume at
	// its chunk boundary like the direct path.
	resumed := resumeOffset(m.Have, info.Size())

	if _, err := f.Seek(resumed, io.SeekStart); err != nil {
		return err
	}

	fmt.Fprintf(os.Stderr, "depositing %s at the stash%s...\n", humanBytes(info.Size()-resumed), resumedSuffix(resumed))

	pathFn, stopPath := livePath(ctx, stashTunnel(ctx, id))
	defer stopPath()

	src := &progressReader{r: f, total: info.Size(), offset: resumed, label: "depositing", every: time.Second, path: pathFn}

	plainSize, err := sealStream(id.Key, target.Key, rwc, src, shaHex, resumed)
	src.close() // a failed write never reaches EOF: the line must not linger

	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err() // Ctrl-C: the raw error is just the closed conn
		}

		return err
	}

	if plainSize != info.Size() {
		return fmt.Errorf("sealed %d bytes but file is %d", plainSize, info.Size())
	}

	if err := writeMsg(rwc, msg{Op: opSent, SHA: shaHex}); err != nil {
		return err
	}

	m, err = readMsg(rwc)
	if err != nil {
		return err
	}

	if m.Op != opDone || !m.OK {
		return fmt.Errorf("deposit failed: %s", m.Err)
	}

	// The poller watched this transfer's actual path; only a silent
	// poller pays for the blocking disco ping.
	p := pathFn()
	if p == "" {
		p = discoPath(ctx, stashTunnel(ctx, id))
	}

	fmt.Printf("sent %s to %s via stash (%s, sha256 %s%s%s)\n", filepath.Base(path), targetName, humanBytes(info.Size()), shaHex[:12], resumedSuffix(resumed), pathSuffix(p))

	return nil
}

// tunnelClients keeps one tailcat client per address for the run: a
// fresh client redoes the DERP handshake, and re-handshaking the same
// key right after the previous session's close misses the 3s dial
// deadline (multi-file sends). Process exit tears it down.
var tunnelClients sync.Map

func tunnelClient(addr tailcat.Addr, dialKey key.NodePrivate) *tailcat.Client {
	c, _ := tunnelClients.LoadOrStore(string(addr), &tailcat.Client{Server: addr, Key: dialKey, Logf: func(string, ...any) {}})
	return c.(*tailcat.Client)
}

// stashTunnel is the tunnel client for stash-path reports, resolving
// the relay details like the dial paths do.
func stashTunnel(ctx context.Context, id *peerID) *tailcat.Client {
	return tunnelClient(resolvedStash(ctx, id.StashAddr), id.DialKey)
}

// tryDirect sends straight to the target's listener, once. Direct is
// best effort: a miss falls back to the stash immediately, and the
// next send resumes from the listener's partial. It returns the
// resume offset and network path of the transfer.
func tryDirect(ctx context.Context, id *peerID, target member, f *os.File, info os.FileInfo, path, shaHex string) (int64, string, error) {
	fmt.Fprintf(os.Stderr, "dialing %s directly...\n", target.Name)

	return directSend(ctx, tunnelClient(target.Addr, id.DialKey), directDial, id, target, f, info, path, shaHex)
}

// directSend dials the target's listener and hands it the sealed
// file, resuming from the listener's advertised chunk boundary. It
// returns the offset it resumed from and the network path the
// transfer used. dialTimeout bounds the dial and, for a fresh client,
// its first meow handshake.
func directSend(ctx context.Context, c *tailcat.Client, dialTimeout time.Duration, id *peerID, target member, f *os.File, info os.FileInfo, path, shaHex string) (int64, string, error) {
	// A live listener answers its handshake in well under a second;
	// anything longer is a stale roster address — fail fast and let
	// the caller fall back to the stash.
	dialCtx, cancel := context.WithTimeout(ctx, dialTimeout)
	defer cancel()

	conn, err := c.DialTCPPort(dialCtx, catboxPort)
	if err != nil {
		return 0, "", err
	}

	defer func() { _ = conn.Close() }()

	// Like clientConn: Ctrl-C closes the conn to unblock a stuck
	// write — on the parent ctx, not the 3s dial timeout.
	go func() {
		<-ctx.Done()

		_ = conn.Close()
	}()

	pathFn, stopPath := livePath(ctx, c)
	defer stopPath()

	_ = conn.SetDeadline(time.Now().Add(directStall))

	if err := writeMsg(conn, msg{Op: opSend, Target: target.Name, From: id.Name, FileName: filepath.Base(path), Size: info.Size(), SHA: shaHex}); err != nil {
		return 0, "", err
	}

	m, err := readMsg(conn)
	if err != nil {
		return 0, "", err
	}

	if m.Op != opReady || !m.OK {
		if m.Err == busyRefusal {
			return 0, "", fmt.Errorf("target refused: %w", errPartialBusy)
		}

		return 0, "", fmt.Errorf("target refused: %s", m.Err)
	}

	// The listener's partial decides where the stream continues; only
	// a chunk-aligned prefix of a smaller file can be trusted. The
	// seek is unconditional: a later attempt re-enters with the file
	// at an arbitrary offset.
	resumed := resumeOffset(m.Have, info.Size())

	if _, err := f.Seek(resumed, io.SeekStart); err != nil {
		return 0, "", err
	}

	src := &progressReader{r: f, total: info.Size(), offset: resumed, label: "sending", every: time.Second, path: pathFn, onTick: func(int64) {
		_ = conn.SetDeadline(time.Now().Add(directStall)) // sliding: inactivity cap, not total
	}}

	plainSize, err := sealStream(id.Key, target.Key, conn, src, shaHex, resumed)
	src.close() // a failed write never reaches EOF: the line must not linger

	if err != nil {
		if ctx.Err() != nil {
			return 0, "", ctx.Err() // Ctrl-C: the raw error is just the closed conn
		}

		return 0, "", err
	}

	if plainSize != info.Size() {
		return 0, "", fmt.Errorf("sealed %d bytes but file is %d", plainSize, info.Size())
	}

	if err := writeMsg(conn, msg{Op: opSent, SHA: shaHex}); err != nil {
		return 0, "", err
	}

	m, err = readMsg(conn)
	if err != nil {
		return 0, "", err
	}

	if m.Op != opDone || !m.OK {
		return 0, "", fmt.Errorf("direct send failed: %s", m.Err)
	}

	return resumed, pathFn(), nil
}

// clientDismiss refuses delivery of one pending item: the stash
// deletes it without ever transferring the bytes.
// resolveDismiss maps a dismiss argument to one waiting item's id:
// an id match wins, a file name must be unique among the requester's
// own items — ambiguous or unknown names refuse. Only the requester's
// items are ever considered, and the stash re-validates ownership.
func resolveDismiss(items []item, arg string) (string, error) {
	for _, it := range items {
		if it.ID == arg {
			return arg, nil
		}
	}

	id := ""

	for _, it := range items {
		if it.FileName != arg {
			continue
		}

		if id != "" {
			return "", fmt.Errorf("%w: %q is ambiguous: waiting from several senders; dismiss by id (see catbox status)", errNotFound, arg)
		}

		id = it.ID
	}

	if id == "" {
		return "", fmt.Errorf("%w: no waiting file with id or name %q", errNotFound, arg)
	}

	return id, nil
}

func clientDismiss(rwc io.ReadWriter, id string) error {
	if err := writeMsg(rwc, msg{Op: opDismiss, ID: id}); err != nil {
		return err
	}

	m, err := readMsg(rwc)
	if err != nil {
		return err
	}

	if m.Op != opAcked || !m.OK {
		return fmt.Errorf("dismiss: %s", m.Err)
	}

	return nil
}

// clientInvite mints a one-time join code from the stash; the
// requester must be an admin.
func clientInvite(rwc io.ReadWriter) (string, error) {
	if err := writeMsg(rwc, msg{Op: opInvite}); err != nil {
		return "", err
	}

	m, err := readMsg(rwc)
	if err != nil {
		return "", err
	}

	if m.Op != opInvited || !m.OK {
		return "", fmt.Errorf("invite: %s", m.Err)
	}

	return m.Code, nil
}

// clientRemove leaves the mesh (empty name: the requester, bound to
// its dial key) or, for admins, drops the named member.
func clientRemove(rwc io.ReadWriter, name string) error {
	if err := writeMsg(rwc, msg{Op: opRemove, Target: name}); err != nil {
		return err
	}

	m, err := readMsg(rwc)
	if err != nil {
		return err
	}

	if m.Op != opAcked || !m.OK {
		return fmt.Errorf("remove: %s", m.Err)
	}

	return nil
}

// clientInbox pulls what the stash holds for this peer into dir: the
// named ids only, or everything when ids is empty. cl, when non-nil,
// lets each pull report its network path.
func clientInbox(ctx context.Context, rwc io.ReadWriteCloser, cl *tailcat.Client, id *peerID, dir string, ids []string) error {
	m, err := clientPending(rwc)
	if err != nil {
		return err
	}

	if len(m.Members) > 0 {
		_ = saveRoster(rosterPath(peerConfigDir()), m.Members) // cache only
	}

	if len(m.Items) == 0 {
		fmt.Fprintln(os.Stderr, "inbox empty")

		return nil
	}

	// The pull set: the named ids, or everything.
	pull := m.Items

	if len(ids) > 0 {
		want := make(map[string]bool, len(ids))
		for _, id := range ids {
			want[id] = true
		}

		got := make(map[string]bool, len(m.Items))
		pull = pull[:0]

		for _, it := range m.Items {
			if want[it.ID] {
				pull = append(pull, it)
			}

			got[it.ID] = true
		}

		var missing []string

		for _, id := range ids {
			if !got[id] {
				missing = append(missing, id)
			}
		}

		if len(missing) > 0 {
			return fmt.Errorf("%w: no such pending item: %s", errNotFound, strings.Join(missing, ", "))
		}
	}

	var pullBytes int64

	for _, it := range pull {
		pullBytes += it.Plain
	}

	fmt.Fprintf(os.Stderr, "pulling %d files (%s)...\n", len(pull), humanBytes(pullBytes))

	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}

	for _, it := range pull {
		if err := clientFetch(ctx, rwc, cl, id, it, dir); err != nil {
			if errors.Is(err, errPartialBusy) {
				fmt.Fprintf(os.Stderr, "skipped %s (already receiving)\n", it.FileName)

				continue // a direct receive holds it: leave it parked
			}

			return err
		}
	}

	return nil
}

// clientFetch pulls, verifies, and acknowledges one item. cl, when
// non-nil, reports the pull's network path. An interrupted pull keeps
// its partial (content-keyed by it.SHA): the next attempt resumes at
// its chunk boundary.
func clientFetch(ctx context.Context, rwc io.ReadWriteCloser, cl *tailcat.Client, id *peerID, it item, dir string) error {
	// One receiver per partial: a direct receive already writing this
	// exact content would interleave with ours into corruption.
	release, err := lockPartial(dir, it.SHA, it.Plain)
	if errors.Is(err, errPartialBusy) {
		return fmt.Errorf("%s: %w", it.FileName, errPartialBusy)
	}

	defer release()

	f, h, have, resumable, err := partialFor(dir, it.SHA, it.Plain)
	if err != nil {
		return err
	}

	// A resumable partial survives a failed attempt; a corrupt one
	// (SHA mismatch) and a plain temp do not.
	cleanup := !resumable
	done := false

	defer func() {
		_ = f.Close()

		if !done && cleanup {
			_ = os.Remove(f.Name())
		}
	}()

	if err := writeMsg(rwc, msg{Op: opFetch, ID: it.ID, Have: have}); err != nil {
		return err
	}

	m, err := readMsg(rwc)
	if err != nil {
		return err
	}

	if m.Op != opFile || !m.OK {
		return fmt.Errorf("fetch %s: %s", it.ID, m.Err)
	}

	// The SHA is this pull's only integrity check: a stash that strips
	// it must not be able to hand over unverified bytes.
	if m.SHA == "" {
		cleanup = true

		return fmt.Errorf("%s: the stash omitted the file hash", m.FileName)
	}

	// The stash arbitrates the resume: a rejected Have means the
	// partial cannot be trusted (or no longer matches) — start over.
	offered := have
	have = m.Have

	if offered > 0 && have == 0 {
		if err := f.Truncate(0); err != nil {
			return err
		}

		h.Reset()
	}

	// Announce like the direct path: the app's live row names the
	// file in flight — the one thing the ticks never say.
	fmt.Fprintf(os.Stderr, "receiving %s from %s (%s%s)\n", m.FileName, m.From, humanBytes(it.Plain), resumedSuffix(have))

	// A live path for the progress lines when the pull knows its
	// client (tests pass nil).
	var pathFn func() string

	if cl != nil {
		var stopPath func()

		pathFn, stopPath = livePath(ctx, cl)
		defer stopPath()
	}

	src := &progressReader{r: io.LimitReader(rwc, m.Size), total: it.Plain, offset: have, label: "received", every: time.Second, path: pathFn}

	// The stream ends at its terminator; no size bound needed here.
	w := bufio.NewWriterSize(f, 256<<10)
	sender, plainSize, sha, err := openStream(id.Key, src, w, have, h)
	src.close() // sealed streams self-terminate: no EOF reaches the reader

	// Buffered plaintext must land before the close check means anything.
	if err == nil {
		if ferr := w.Flush(); ferr != nil {
			err = fmt.Errorf("writing the received file: %w", ferr)
		}
	}

	// A failed close means plaintext may be missing: never deliver it.
	if cerr := f.Close(); err == nil && cerr != nil {
		err = fmt.Errorf("closing the received file: %w", cerr)
	}

	if err != nil {
		// An imperative cancel (Ctrl-C, the app's kill) leaves no
		// partial behind; a network death keeps it for the resume.
		if ctx.Err() != nil {
			cleanup = true
		}

		return err
	}

	// The sealed header pins the true sender: when the cached roster
	// knows the claimed sender, the keys must match — a lying stash
	// cannot rename one member's stream onto another.
	if roster, rerr := loadRoster(rosterPath(peerConfigDir())); rerr == nil {
		if mem, ok := memberByName(roster, m.From); ok && mem.Key != sender {
			cleanup = true

			return fmt.Errorf("%s: the sender key does not match the roster entry for %s", m.FileName, m.From)
		}
	}

	if m.SHA != "" && sha != m.SHA {
		cleanup = true // the partial's prefix is corrupt: failed for good

		return fmt.Errorf("%s: sha mismatch (got %s, want %s)", m.FileName, sha, m.SHA)
	}

	// The destination resolves now, not before the bytes: a file that
	// landed in the inbox mid-transfer must not be overwritten.
	dst := uniquePath(dir, m.FileName)

	if err := os.Rename(f.Name(), dst); err != nil {
		return err
	}

	done = true

	if err := writeMsg(rwc, msg{Op: opAck, ID: it.ID}); err != nil {
		return err
	}

	ack, err := readMsg(rwc)
	if err != nil {
		return err
	}

	if ack.Op != opAcked || !ack.OK {
		return fmt.Errorf("ack %s: %s", it.ID, ack.Err)
	}

	p := ""
	if cl != nil {
		p = pathFn()

		if p == "" {
			p = discoPath(ctx, cl)
		}
	}

	fmt.Printf("got %s from %s (%s%s%s)\n", filepath.Base(dst), m.From, humanBytes(plainSize), resumedSuffix(have), pathSuffix(p))

	return nil
}

// statusJSON is the machine-readable answer to status --json.
type statusJSON struct {
	Name    string   `json:"name"`
	Waiting []item   `json:"waiting"`
	Members []member `json:"members"`
}

// clientStatusJSON writes the stash's answer as one JSON object.
func clientStatusJSON(rwc io.ReadWriter, out io.Writer, id *peerID) error {
	m, err := clientPending(rwc)
	if err != nil {
		return err
	}

	_ = saveRoster(rosterPath(peerConfigDir()), m.Members) // cache only

	slices.SortFunc(m.Members, func(a, b member) int {
		return strings.Compare(a.Name, b.Name)
	})

	// Never emit JSON null: the phone app reads these as arrays.
	waiting := m.Items

	if waiting == nil {
		waiting = []item{}
	}

	members := m.Members

	if members == nil {
		members = []member{}
	}

	enc := json.NewEncoder(out)

	return enc.Encode(statusJSON{Name: id.Name, Waiting: waiting, Members: members})
}

// uniquePath returns dir/name, or dir/base(N).ext when it already
// exists, so received files never overwrite each other. The name is
// wire-controlled: base() keeps it inside dir.
func uniquePath(dir, name string) string {
	name = filepath.Base(name)

	dst := filepath.Join(dir, name)
	if _, err := os.Stat(dst); err != nil {
		return dst
	}

	ext := filepath.Ext(name)
	base := strings.TrimSuffix(name, ext)

	for i := 1; ; i++ {
		dst = filepath.Join(dir, fmt.Sprintf("%s(%d)%s", base, i, ext))
		if _, err := os.Stat(dst); err != nil {
			return dst
		}
	}
}

// downloadDir is the default inbox: the OS downloads dir + /catbox.
func downloadDir() (string, error) {
	if xdg := os.Getenv("XDG_DOWNLOAD_DIR"); xdg != "" {
		return filepath.Join(xdg, "catbox"), nil
	}

	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}

	return filepath.Join(home, "Downloads", "catbox"), nil
}

func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}

	v := float64(n)
	for _, s := range []string{"KiB", "MiB", "GiB", "TiB"} {
		v /= unit
		if v < unit {
			return fmt.Sprintf("%.1f %s", v, s)
		}
	}

	return fmt.Sprintf("%.1f PiB", v)
}
