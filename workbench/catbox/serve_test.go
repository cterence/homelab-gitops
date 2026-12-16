package main

// End-to-end protocol over net.Pipe: join, send, pull. No tailcat, no
// network: serveConn takes the peer key directly.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tailscale/tailcat"
	"tailscale.com/types/key"
)

// mustSHA hashes a file the way the send command does before sealing.
func mustSHA(t *testing.T, path string) string {
	t.Helper()

	sha, err := fileSHA256(path)
	if err != nil {
		t.Fatal(err)
	}

	return sha
}

func testLogger() *slog.Logger {
	return slog.New(slog.NewJSONHandler(io.Discard, nil))
}

func newTestStash(t *testing.T) *stash {
	t.Helper()
	dir := t.TempDir()

	// The stash identity: stash-host commands (admin, remove --data)
	// refuse a dir without one.
	if _, _, err := loadStashIdentity(context.Background(), dir, 1); err != nil {
		t.Fatal(err)
	}

	st0 := openTestStore(t, dir)

	sp, err := openSpool(spoolDir(dir), testLogger(), st0)
	if err != nil {
		t.Fatal(err)
	}

	return &stash{
		dir:   dir,
		log:   testLogger(),
		max:   1 << 30,
		ttl:   24 * time.Hour,
		spool: sp,
		store: st0,
	}
}

// openTestSpool opens a spool at dir with its metadata store in a
// separate temp dir, so tests keep their existing file paths.
// Production wires both under one data dir, like newTestStash does.
func openTestSpool(t *testing.T, dir string) *spool {
	t.Helper()

	sp, err := openSpool(dir, testLogger(), openTestStore(t, t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}

	return sp
}

// dial wires one client session to serveConn over net.Pipe.
func dial(t *testing.T, st *stash, client *peerID) net.Conn {
	t.Helper()

	c, s := net.Pipe()

	go func() {
		defer func() { _ = s.Close() }()

		st.serveConn(s, client.DialKey.Public())
	}()

	return c
}

func testPeerID(name string) *peerID {
	return &peerID{Name: name, Key: key.NewNode(), DialKey: key.NewNode(), StashAddr: "tcunused"}
}

// dialMember wires a session for an already-joined member by its
// roster dial key: tests hold the *peerID only for members they dial as.
func dialMember(t *testing.T, st *stash, k key.NodePublic) net.Conn {
	t.Helper()

	c, s := net.Pipe()

	go func() {
		defer func() { _ = s.Close() }()

		st.serveConn(s, k)
	}()

	return c
}

// testInvite mints a join code from the roster's first member (the
// first join bootstraps as admin); empty when the roster is empty —
// the first join needs no code.
func testInvite(t *testing.T, st *stash) string {
	t.Helper()

	members := st.members()
	if len(members) == 0 {
		return ""
	}

	conn := dialMember(t, st, members[0].DialKey)
	defer func() { _ = conn.Close() }()

	code, err := clientInvite(conn)
	if err != nil {
		t.Fatalf("invite: %v", err)
	}

	return code
}

func TestJoinSendPull(t *testing.T) {
	t.Setenv("HOME", t.TempDir()) // keep the real config dir untouched

	ctx := context.Background()
	st := newTestStash(t)
	laptop := testPeerID("laptop")
	nas := testPeerID("nas")

	for _, id := range []*peerID{laptop, nas} {
		conn := dial(t, st, id)
		if err := joinReq(conn, id, "", testInvite(t, st)); err != nil {
			t.Fatalf("join %s: %v", id.Name, err)
		}

		_ = conn.Close()
	}

	src := filepath.Join(t.TempDir(), "notes.txt")
	if err := os.WriteFile(src, []byte("pick up milk"), 0o600); err != nil {
		t.Fatal(err)
	}

	conn := dial(t, st, laptop)
	if err := clientSend(ctx, conn, laptop, "nas", src, mustSHA(t, src)); err != nil {
		t.Fatalf("send: %v", err)
	}

	_ = conn.Close()

	metas, err := st.spool.items()
	if err != nil {
		t.Fatal(err)
	}

	if len(metas) != 1 || metas[0].Target != "nas" || metas[0].From != "laptop" || metas[0].FileName != "notes.txt" {
		t.Fatalf("spool = %+v", metas)
	}

	if metas[0].SHA == "" {
		t.Fatal("meta missing plaintext SHA")
	}

	inbox := t.TempDir()

	conn = dial(t, st, nas)
	if err := clientInbox(ctx, conn, nil, nas, inbox, nil); err != nil {
		t.Fatalf("inbox: %v", err)
	}

	_ = conn.Close()

	got, err := os.ReadFile(filepath.Join(inbox, "notes.txt"))
	if err != nil {
		t.Fatal(err)
	}

	if !bytes.Equal(got, []byte("pick up milk")) {
		t.Fatalf("content = %q", got)
	}

	metas, err = st.spool.items()
	if err != nil {
		t.Fatal(err)
	}

	if len(metas) != 0 {
		t.Fatalf("spool not emptied: %+v", metas)
	}
}

// TestSharedBodyTwoTargets pins the spool's footprint: the same file
// deposited for two targets parks one shared body, the second
// deposit moves only the sealed header, and the body survives the
// first target's pull until the last one acks.
func TestSharedBodyTwoTargets(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	ctx := context.Background()
	st := newTestStash(t)
	laptop := testPeerID("laptop")
	nas := testPeerID("nas")
	phone := testPeerID("phone")

	for _, id := range []*peerID{laptop, nas, phone} {
		conn := dial(t, st, id)
		if err := joinReq(conn, id, "", testInvite(t, st)); err != nil {
			t.Fatalf("join %s: %v", id.Name, err)
		}

		_ = conn.Close()
	}

	payload := bytes.Repeat([]byte("shared body\n"), 2*chunkSize/12+2)[:2*chunkSize+5]

	src := filepath.Join(t.TempDir(), "photos.tar")
	if err := os.WriteFile(src, payload, 0o600); err != nil {
		t.Fatal(err)
	}

	sha := mustSHA(t, src)

	// First deposit: the full body.
	conn := dial(t, st, laptop)
	if err := clientSend(ctx, conn, laptop, "nas", src, sha); err != nil {
		t.Fatalf("send to nas: %v", err)
	}

	_ = conn.Close()

	bodies := func() int {
		des, err := os.ReadDir(spoolDir(st.dir))
		if err != nil {
			t.Fatal(err)
		}

		n := 0

		for _, de := range des {
			if strings.HasSuffix(de.Name(), ".body") {
				n++
			}
		}

		return n
	}

	if bodies() != 1 {
		t.Fatalf("bodies = %d, want 1", bodies())
	}

	usageAfterFirst, err := st.spool.usage()
	if err != nil {
		t.Fatal(err)
	}

	// Second deposit: only the header may move.
	conn = dial(t, st, laptop)
	if err := writeMsg(conn, msg{Op: opSend, Target: "phone", FileName: "photos.tar", Size: int64(len(payload)), SHA: sha}); err != nil {
		t.Fatal(err)
	}

	m, err := readMsg(conn)
	if err != nil {
		t.Fatal(err)
	}

	if m.Op != opReady || !m.OK || !m.Hdr || m.Have != int64(len(payload)) {
		t.Fatalf("second opReady = %+v, want header-only deposit", m)
	}

	hdr, _, err := sealHeader(laptop.Key, phone.Key.Public(), sha)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := conn.Write(hdr); err != nil {
		t.Fatal(err)
	}

	if err := writeMsg(conn, msg{Op: opSent, SHA: sha}); err != nil {
		t.Fatal(err)
	}

	if m, err = readMsg(conn); err != nil || m.Op != opDone || !m.OK {
		t.Fatalf("second deposit done = %+v err = %v", m, err)
	}

	_ = conn.Close()

	if bodies() != 1 {
		t.Fatalf("second deposit parked another body: %d", bodies())
	}

	usageAfterSecond, err := st.spool.usage()
	if err != nil {
		t.Fatal(err)
	}

	if growth := usageAfterSecond - usageAfterFirst; growth > 4*headerLen {
		t.Fatalf("second deposit grew the spool by %d bytes, want only a header", growth)
	}

	// Both targets hold a pending item over the same body.
	metas, err := st.spool.items()
	if err != nil {
		t.Fatal(err)
	}

	if len(metas) != 2 {
		t.Fatalf("metas = %+v, want one per target", metas)
	}

	// The first pull must not reclaim the shared body.
	inbox := t.TempDir()

	conn = dial(t, st, nas)
	if err := clientInbox(ctx, conn, nil, nas, inbox, nil); err != nil {
		t.Fatalf("nas inbox: %v", err)
	}

	_ = conn.Close()

	if bodies() != 1 {
		t.Fatal("shared body reclaimed while phone's delivery is pending")
	}

	if got, err := os.ReadFile(filepath.Join(inbox, "photos.tar")); err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("nas content = %d bytes err = %v", len(got), err)
	}

	// The last pull reclaims it.
	inbox = t.TempDir()

	conn = dial(t, st, phone)
	if err := clientInbox(ctx, conn, nil, phone, inbox, nil); err != nil {
		t.Fatalf("phone inbox: %v", err)
	}

	_ = conn.Close()

	if got, err := os.ReadFile(filepath.Join(inbox, "photos.tar")); err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("phone content = %d bytes err = %v", len(got), err)
	}

	if metas, _ = st.spool.items(); len(metas) != 0 {
		t.Fatalf("spool not emptied: %+v", metas)
	}

	if bodies() != 0 {
		t.Fatal("shared body leaked after the last delivery")
	}
}

func TestSendUnknownMemberRefreshesRoster(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	ctx := context.Background()
	st := newTestStash(t)
	laptop := testPeerID("laptop")
	nas := testPeerID("nas")

	for _, id := range []*peerID{laptop, nas} {
		conn := dial(t, st, id)
		if err := joinReq(conn, id, "", testInvite(t, st)); err != nil {
			t.Fatalf("join %s: %v", id.Name, err)
		}

		_ = conn.Close()
	}

	// Wipe the laptop's roster cache: the refresh path must find "nas".
	cacheRoster(nil)

	src := filepath.Join(t.TempDir(), "f.txt")
	if err := os.WriteFile(src, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	conn := dial(t, st, laptop)
	if err := clientSend(ctx, conn, laptop, "nas", src, mustSHA(t, src)); err != nil {
		t.Fatalf("send with refresh: %v", err)
	}

	_ = conn.Close()

	if metas, _ := st.spool.items(); len(metas) != 1 {
		t.Fatalf("spool = %+v", metas)
	}
}

func TestSendToUnknownNameFails(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	ctx := context.Background()
	st := newTestStash(t)
	laptop := testPeerID("laptop")

	conn := dial(t, st, laptop)
	if err := joinReq(conn, laptop, "", testInvite(t, st)); err != nil {
		t.Fatal(err)
	}

	_ = conn.Close()

	src := filepath.Join(t.TempDir(), "f.txt")
	if err := os.WriteFile(src, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	conn = dial(t, st, laptop)
	if err := clientSend(ctx, conn, laptop, "ghost", src, mustSHA(t, src)); err == nil {
		t.Fatal("send to unknown member should fail")
	}

	_ = conn.Close()
}

func TestJoinNameTaken(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	st := newTestStash(t)
	first := testPeerID("laptop")
	squatter := testPeerID("laptop")

	conn := dial(t, st, first)
	if err := joinReq(conn, first, "", testInvite(t, st)); err != nil {
		t.Fatal(err)
	}

	_ = conn.Close()

	conn = dial(t, st, squatter)
	if err := joinReq(conn, squatter, "", ""); err == nil {
		t.Fatal("duplicate name should be rejected")
	}

	_ = conn.Close()
}

func TestRejoinUpdatesListenerAddr(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	st := newTestStash(t)
	laptop := testPeerID("laptop")

	conn := dial(t, st, laptop)
	if err := joinReq(conn, laptop, "", testInvite(t, st)); err != nil {
		t.Fatal(err)
	}

	_ = conn.Close()

	// Register a listener address, then clear it on shutdown.
	for _, addr := range []string{"tcregistered", ""} {
		conn = dial(t, st, laptop)
		if err := joinReq(conn, laptop, tailcat.Addr(addr), ""); err != nil {
			t.Fatalf("rejoin with %q: %v", addr, err)
		}

		_ = conn.Close()

		m, ok := memberByName(st.members(), "laptop")
		if !ok || string(m.Addr) != addr {
			t.Fatalf("after rejoin with %q: member = %+v", addr, m)
		}
	}
}

func TestClientStatus(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	st := newTestStash(t)
	laptop := testPeerID("laptop")
	nas := testPeerID("nas")

	for _, id := range []*peerID{laptop, nas} {
		conn := dial(t, st, id)
		if err := joinReq(conn, id, "", testInvite(t, st)); err != nil {
			t.Fatalf("join %s: %v", id.Name, err)
		}

		_ = conn.Close()
	}

	// Register laptop as listening, then check the status output.
	conn := dial(t, st, laptop)
	if err := joinReq(conn, laptop, "tclistening", ""); err != nil {
		t.Fatal(err)
	}

	_ = conn.Close()

	// Park a file for laptop so the waiting line carries a byte count.
	src := filepath.Join(t.TempDir(), "f.txt")
	if err := os.WriteFile(src, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}

	conn = dial(t, st, nas)
	if err := clientSend(context.Background(), conn, nas, "laptop", src, mustSHA(t, src)); err != nil {
		t.Fatal(err)
	}

	_ = conn.Close()

	var out bytes.Buffer

	conn = dial(t, st, laptop)
	if err := clientStatus(conn, &out, laptop); err != nil {
		t.Fatal(err)
	}

	_ = conn.Close()

	got := out.String()
	for _, want := range []string{
		"inbox: 1 waiting (5 B)",
		"  f.txt from nas (5 B), id ",
		", deposited ",
		"members: 2",
		"laptop [admin] [you]",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("status output missing %q:\n%s", want, got)
		}
	}

	membersAt := strings.Index(got, "members: 2")
	laptopAt := strings.Index(got, "laptop [admin] [you]\n")

	nasAt := strings.Index(got, "  nas\n")
	if membersAt < 0 || laptopAt < 0 || nasAt < 0 || (membersAt >= laptopAt || laptopAt >= nasAt) {
		t.Fatalf("members not sorted:\n%s", got)
	}
}

func TestSendToSelfFails(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	ctx := context.Background()
	st := newTestStash(t)
	laptop := testPeerID("laptop")

	conn := dial(t, st, laptop)
	if err := joinReq(conn, laptop, "", testInvite(t, st)); err != nil {
		t.Fatal(err)
	}

	_ = conn.Close()

	src := filepath.Join(t.TempDir(), "f.txt")
	if err := os.WriteFile(src, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Client-side guard: refuses before any network op.
	if err := clientSend(ctx, nil, laptop, "laptop", src, mustSHA(t, src)); err == nil {
		t.Fatal("self-send should fail client-side")
	}

	// Server-side guard: a bare opSend to self is refused.
	conn = dial(t, st, laptop)
	if err := writeMsg(conn, msg{Op: opSend, Target: "laptop", FileName: "f.txt", Size: 1}); err != nil {
		t.Fatal(err)
	}

	m, err := readMsg(conn)
	if err != nil {
		t.Fatal(err)
	}

	_ = conn.Close()

	if m.Op != opReady || m.OK || m.Err == "" {
		t.Fatalf("stash should refuse self-send, got %+v", m)
	}
}

func TestDepositDedup(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	ctx := context.Background()
	st := newTestStash(t)
	laptop := testPeerID("laptop")
	nas := testPeerID("nas")

	for _, id := range []*peerID{laptop, nas} {
		conn := dial(t, st, id)
		if err := joinReq(conn, id, "", testInvite(t, st)); err != nil {
			t.Fatalf("join %s: %v", id.Name, err)
		}

		_ = conn.Close()
	}

	src := filepath.Join(t.TempDir(), "f.txt")
	if err := os.WriteFile(src, []byte("same bytes"), 0o600); err != nil {
		t.Fatal(err)
	}

	for range 3 {
		conn := dial(t, st, laptop)
		if err := clientSend(ctx, conn, laptop, "nas", src, mustSHA(t, src)); err != nil {
			t.Fatalf("send: %v", err)
		}

		_ = conn.Close()
	}

	if metas, _ := st.spool.items(); len(metas) != 1 {
		t.Fatalf("identical deposits should collapse to one spool entry, got %d", len(metas))
	}
}

func TestClientStatusJSON(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	st := newTestStash(t)
	laptop := testPeerID("laptop")
	nas := testPeerID("nas")

	for _, id := range []*peerID{laptop, nas} {
		conn := dial(t, st, id)
		if err := joinReq(conn, id, "", testInvite(t, st)); err != nil {
			t.Fatalf("join %s: %v", id.Name, err)
		}

		_ = conn.Close()
	}

	src := filepath.Join(t.TempDir(), "f.txt")
	if err := os.WriteFile(src, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}

	conn := dial(t, st, nas)
	if err := clientSend(context.Background(), conn, nas, "laptop", src, mustSHA(t, src)); err != nil {
		t.Fatal(err)
	}

	_ = conn.Close()

	var out bytes.Buffer

	conn = dial(t, st, laptop)
	if err := clientStatusJSON(conn, &out, laptop); err != nil {
		t.Fatal(err)
	}

	_ = conn.Close()

	var s struct {
		Name    string `json:"name"`
		Waiting []item `json:"waiting"`
		Members []struct {
			Name string `json:"name"`
		} `json:"members"`
	}
	if err := json.Unmarshal(out.Bytes(), &s); err != nil {
		t.Fatalf("parsing %s: %v", out.String(), err)
	}

	if s.Name != "laptop" {
		t.Fatalf("name = %q", s.Name)
	}

	if len(s.Waiting) != 1 || s.Waiting[0].FileName != "f.txt" || s.Waiting[0].Plain != 5 {
		t.Fatalf("waiting = %+v", s.Waiting)
	}

	if d := time.Since(time.Unix(s.Waiting[0].At, 0)); d < 0 || d > time.Minute {
		t.Fatalf("deposit time = %d (%s off)", s.Waiting[0].At, d)
	}

	if len(s.Members) != 2 || s.Members[0].Name != "laptop" || s.Members[1].Name != "nas" {
		t.Fatalf("members = %+v", s.Members)
	}
}

func TestStatusJSONEmptyWaiting(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	st := newTestStash(t)
	laptop := testPeerID("laptop")

	conn := dial(t, st, laptop)
	if err := joinReq(conn, laptop, "", testInvite(t, st)); err != nil {
		t.Fatal(err)
	}

	_ = conn.Close()

	var out bytes.Buffer

	conn = dial(t, st, laptop)
	if err := clientStatusJSON(conn, &out, laptop); err != nil {
		t.Fatal(err)
	}

	_ = conn.Close()

	got := out.String()
	if strings.Contains(got, "null") {
		t.Fatalf("empty waiting must marshal as [], got: %s", got)
	}

	if !strings.Contains(got, `"waiting":[]`) {
		t.Fatalf("missing empty waiting array: %s", got)
	}
}

func TestPeerNameValidated(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	tests := []struct {
		name    string
		wantErr string
	}{
		{"", "run join with --name"},
		{"My Laptop", "invalid member name"},
		{"laptop", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, _, err := loadPeerID(tt.name, "tcx")
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("valid name rejected: %v", err)
				}

				return
			}

			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want containing %q", err, tt.wantErr)
			}
		})
	}
}

func TestNonMemberCannotSend(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	st := newTestStash(t)
	stranger := testPeerID("stranger")

	conn := dial(t, st, stranger)
	defer func() { _ = conn.Close() }()

	if err := writeMsg(conn, msg{Op: opPending}); err != nil {
		t.Fatal(err)
	}

	m, err := readMsg(conn)
	if err != nil {
		t.Fatal(err)
	}

	if m.Err == "" {
		t.Fatalf("non-member should be refused, got %+v", m)
	}
}

// TestResolveDismiss: dismiss takes an id or a file name — an id
// always wins, a name must be unique among the requester's own
// waiting items, and the resolution never sees anyone else's.
func TestResolveDismiss(t *testing.T) {
	items := []item{
		{ID: "aaa", FileName: "notes.md", From: "zenfone"},
		{ID: "bbb", FileName: "notes.md", From: "macbook"},
		{ID: "ccc", FileName: "unique.bin", From: "nas"},
	}

	tests := []struct {
		name    string
		arg     string
		wantID  string
		wantErr string
	}{
		{"id wins over same-named file", "bbb", "bbb", ""},
		{"unique file name", "unique.bin", "ccc", ""},
		{"ambiguous file name", "notes.md", "", "ambiguous"},
		{"neither id nor name", "nope.bin", "", "no waiting"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			id, err := resolveDismiss(items, tt.arg)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("resolveDismiss(%q) error = %v, want it to say %q", tt.arg, err, tt.wantErr)
				}

				return
			}

			if err != nil {
				t.Fatalf("resolveDismiss(%q): %v", tt.arg, err)
			}

			if id != tt.wantID {
				t.Fatalf("resolveDismiss(%q) = %q, want %q", tt.arg, id, tt.wantID)
			}
		})
	}
}

// TestJoinRefusedWhenRosterSaveFails: reporting a successful join
// while the roster write failed would brick the member at the next
// stash restart — the join must be refused instead.
func TestJoinRefusedWhenRosterSaveFails(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	st := newTestStash(t)

	// query_only refuses every roster write: the join must be refused.
	if _, err := st.store.db.Exec("PRAGMA query_only = ON"); err != nil {
		t.Fatal(err)
	}

	laptop := testPeerID("laptop")

	conn := dial(t, st, laptop)
	defer func() { _ = conn.Close() }()

	err := joinReq(conn, laptop, "", testInvite(t, st))
	if err == nil || !strings.Contains(err.Error(), "roster") {
		t.Fatalf("join must be refused when the roster save fails, got %v", err)
	}

	// The refused join must leave the in-memory roster alone too.
	if _, ok := memberByName(st.members(), "laptop"); ok {
		t.Fatal("laptop joined in memory despite the failed roster save")
	}
}

// A rename whose roster save fails must not retarget parked files:
// the roster on disk keeps the old name, so a premature retarget
// orphans the delivery.
func TestRenameRefusedWhenRosterSaveFails(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	st := newTestStash(t)
	laptop := testPeerID("laptop")
	nas := testPeerID("nas")

	for _, id := range []*peerID{laptop, nas} {
		conn := dial(t, st, id)
		if err := joinReq(conn, id, "", testInvite(t, st)); err != nil {
			t.Fatalf("join %s: %v", id.Name, err)
		}

		_ = conn.Close()
	}

	src := filepath.Join(t.TempDir(), "parked.txt")
	if err := os.WriteFile(src, []byte("parked"), 0o600); err != nil {
		t.Fatal(err)
	}

	conn := dial(t, st, laptop)
	if err := clientSend(context.Background(), conn, laptop, "nas", src, mustSHA(t, src)); err != nil {
		t.Fatalf("send: %v", err)
	}

	_ = conn.Close()

	// query_only refuses the rename's roster write.
	if _, err := st.store.db.Exec("PRAGMA query_only = ON"); err != nil {
		t.Fatal(err)
	}

	nas.Name = "nas2"

	conn = dial(t, st, nas)
	defer func() { _ = conn.Close() }()

	if err := joinReq(conn, nas, "", ""); err == nil || !strings.Contains(err.Error(), "roster") {
		t.Fatalf("rename join must be refused when the roster save fails, got %v", err)
	}

	metas, err := st.spool.items()
	if err != nil {
		t.Fatal(err)
	}

	if len(metas) != 1 || metas[0].Target != "nas" {
		t.Fatalf("parked file must keep its target when the rename fails: %+v", metas)
	}

	// The refused rename must leave the in-memory roster alone too.
	if _, ok := memberByName(st.members(), "nas2"); ok {
		t.Fatal("rename landed in memory despite the failed roster save")
	}

	if _, ok := memberByName(st.members(), "nas"); !ok {
		t.Fatal("nas lost from memory when the rename's roster save failed")
	}
}

// A removal whose roster save fails must be refused: the client must
// not believe a member is gone who reappears after a stash restart.
func TestRemoveRefusedWhenRosterSaveFails(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	st := newTestStash(t)
	laptop := testPeerID("laptop")
	nas := testPeerID("nas")

	for _, id := range []*peerID{laptop, nas} {
		conn := dial(t, st, id)
		if err := joinReq(conn, id, "", testInvite(t, st)); err != nil {
			t.Fatalf("join %s: %v", id.Name, err)
		}

		_ = conn.Close()
	}

	// query_only refuses the remove's roster write.
	if _, err := st.store.db.Exec("PRAGMA query_only = ON"); err != nil {
		t.Fatal(err)
	}

	conn := dial(t, st, laptop)
	defer func() { _ = conn.Close() }()

	if err := clientRemove(conn, "nas"); err == nil || !strings.Contains(err.Error(), "roster") {
		t.Fatalf("remove must be refused when the roster save fails, got %v", err)
	}

	// The refused remove must leave the in-memory roster alone too:
	// a half-applied one locks the member out until restart.
	if _, ok := memberByName(st.members(), "nas"); !ok {
		t.Fatal("nas removed from memory despite the failed roster save")
	}
}

// patchMeta must report load and save failures: the SHA patch and the
// rename retarget ride it, and a silent loss disables the receiver's
// integrity check or orphans the delivery. query_only injects the save
// failure: loads still succeed, writes are refused.
func TestPatchMetaReportsFailure(t *testing.T) {
	st := newTestStash(t)

	m := spoolMeta{ID: "deadbee0", FileName: "f", Target: "nas"}
	if err := st.store.saveDeposit(m); err != nil {
		t.Fatal(err)
	}

	if _, err := st.store.db.Exec("PRAGMA query_only = ON"); err != nil {
		t.Fatal(err)
	}

	if err := st.patchMeta(m.ID, func(sm *spoolMeta) { sm.FileName = "g" }); err == nil {
		t.Fatal("patchMeta must report a failed save")
	}

	if _, err := st.store.db.Exec("PRAGMA query_only = OFF"); err != nil {
		t.Fatal(err)
	}

	if err := st.store.deleteDeposit(m.ID); err != nil {
		t.Fatal(err)
	}

	if err := st.patchMeta(m.ID, func(sm *spoolMeta) { sm.FileName = "g" }); err == nil {
		t.Fatal("patchMeta must report a failed load")
	}
}

func TestDismissDestinedFile(t *testing.T) {
	t.Setenv("HOME", t.TempDir()) // keep the real config dir untouched

	st := newTestStash(t)
	laptop := testPeerID("laptop")
	nas := testPeerID("nas")

	for _, id := range []*peerID{laptop, nas} {
		conn := dial(t, st, id)
		if err := joinReq(conn, id, "", testInvite(t, st)); err != nil {
			t.Fatalf("join %s: %v", id.Name, err)
		}

		_ = conn.Close()
	}

	src := filepath.Join(t.TempDir(), "spam.txt")
	if err := os.WriteFile(src, []byte("spam"), 0o600); err != nil {
		t.Fatal(err)
	}

	conn := dial(t, st, laptop)
	if err := clientSend(context.Background(), conn, laptop, "nas", src, mustSHA(t, src)); err != nil {
		t.Fatalf("send: %v", err)
	}

	_ = conn.Close()

	metas, err := st.spool.items()
	if err != nil {
		t.Fatal(err)
	}

	if len(metas) != 1 {
		t.Fatalf("spool = %+v", metas)
	}

	conn = dial(t, st, nas)
	if err := clientDismiss(conn, metas[0].ID); err != nil {
		t.Fatalf("dismiss: %v", err)
	}

	_ = conn.Close()

	metas, err = st.spool.items()
	if err != nil {
		t.Fatal(err)
	}

	if len(metas) != 0 {
		t.Fatalf("spool not emptied: %+v", metas)
	}
}

func TestDismissOnlyOwnItems(t *testing.T) {
	t.Setenv("HOME", t.TempDir()) // keep the real config dir untouched

	st := newTestStash(t)
	laptop := testPeerID("laptop")
	nas := testPeerID("nas")

	for _, id := range []*peerID{laptop, nas} {
		conn := dial(t, st, id)
		if err := joinReq(conn, id, "", testInvite(t, st)); err != nil {
			t.Fatalf("join %s: %v", id.Name, err)
		}

		_ = conn.Close()
	}

	src := filepath.Join(t.TempDir(), "spam.txt")
	if err := os.WriteFile(src, []byte("spam"), 0o600); err != nil {
		t.Fatal(err)
	}

	conn := dial(t, st, laptop)
	if err := clientSend(context.Background(), conn, laptop, "nas", src, mustSHA(t, src)); err != nil {
		t.Fatalf("send: %v", err)
	}

	_ = conn.Close()

	metas, err := st.spool.items()
	if err != nil {
		t.Fatal(err)
	}

	// The sender is not the recipient: the item is not theirs to drop.
	conn = dial(t, st, laptop)
	if err := clientDismiss(conn, metas[0].ID); err == nil {
		t.Fatal("dismiss by non-target should fail")
	}

	_ = conn.Close()

	metas, err = st.spool.items()
	if err != nil {
		t.Fatal(err)
	}

	if len(metas) != 1 {
		t.Fatalf("someone else's dismiss deleted the item: %+v", metas)
	}
}

func TestRenameRetargetsSpool(t *testing.T) {
	t.Setenv("HOME", t.TempDir()) // keep the real config dir untouched

	st := newTestStash(t)
	laptop := testPeerID("laptop")
	nas := testPeerID("nas")

	for _, id := range []*peerID{laptop, nas} {
		conn := dial(t, st, id)
		if err := joinReq(conn, id, "", testInvite(t, st)); err != nil {
			t.Fatalf("join %s: %v", id.Name, err)
		}

		_ = conn.Close()
	}

	// Park a file for nas before renaming it.
	src := filepath.Join(t.TempDir(), "park.txt")
	if err := os.WriteFile(src, []byte("parked"), 0o600); err != nil {
		t.Fatal(err)
	}

	conn := dial(t, st, laptop)
	if err := clientSend(context.Background(), conn, laptop, "nas", src, mustSHA(t, src)); err != nil {
		t.Fatalf("send: %v", err)
	}

	_ = conn.Close()

	// Rename: same dial key, new name.
	nas.Name = "nas2"

	conn = dial(t, st, nas)
	if err := joinReq(conn, nas, "", ""); err != nil {
		t.Fatalf("rename: %v", err)
	}

	_ = conn.Close()

	// The old name is gone from the roster.
	conn = dial(t, st, laptop)
	if err := clientSend(context.Background(), conn, laptop, "nas", src, mustSHA(t, src)); err == nil {
		t.Fatal("send to the old name should fail")
	}

	_ = conn.Close()

	// The parked file followed the rename.
	inbox := t.TempDir()

	conn = dial(t, st, nas)
	if err := clientInbox(context.Background(), conn, nil, nas, inbox, nil); err != nil {
		t.Fatalf("inbox: %v", err)
	}

	_ = conn.Close()

	got, err := os.ReadFile(filepath.Join(inbox, "park.txt"))
	if err != nil || string(got) != "parked" {
		t.Fatalf("spool not retargeted by rename: %v %q", err, got)
	}
}

func TestRenameToTakenName(t *testing.T) {
	t.Setenv("HOME", t.TempDir()) // keep the real config dir untouched

	st := newTestStash(t)
	laptop := testPeerID("laptop")
	nas := testPeerID("nas")

	for _, id := range []*peerID{laptop, nas} {
		conn := dial(t, st, id)
		if err := joinReq(conn, id, "", testInvite(t, st)); err != nil {
			t.Fatalf("join %s: %v", id.Name, err)
		}

		_ = conn.Close()
	}

	// nas may not steal laptop's name.
	nas.Name = "laptop"

	conn := dial(t, st, nas)
	if err := joinReq(conn, nas, "", ""); err == nil {
		t.Fatal("rename to a taken name should fail")
	}

	_ = conn.Close()

	// nas is still nas.
	if _, ok := memberByName(st.members(), "nas"); !ok {
		t.Fatal("failed rename dropped the member")
	}
}

// TestDepositResumesAfterInterruption pins the sender-side resume: an
// interrupted deposit keeps a partial at the stash, the retry is
// advertised its chunk boundary, and the resumed deposit's frames line
// up with the kept prefix.
func TestDepositResumesAfterInterruption(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	ctx := context.Background()
	st := newTestStash(t)
	laptop := testPeerID("laptop")
	nas := testPeerID("nas")

	for _, id := range []*peerID{laptop, nas} {
		conn := dial(t, st, id)
		if err := joinReq(conn, id, "", testInvite(t, st)); err != nil {
			t.Fatalf("join %s: %v", id.Name, err)
		}

		_ = conn.Close()
	}

	payload := bytes.Repeat([]byte("catbox deposit resume\n"), 200000/22+1)[:200000]

	src := filepath.Join(t.TempDir(), "big.bin")
	if err := os.WriteFile(src, payload, 0o600); err != nil {
		t.Fatal(err)
	}

	sha := mustSHA(t, src)

	// First attempt: the deposit dies mid-stream after two whole
	// chunks, torn tail and all.
	var sealed bytes.Buffer
	if _, err := sealStream(laptop.Key, nas.Key.Public(), &sealed, bytes.NewReader(payload), sha, 0); err != nil {
		t.Fatal(err)
	}

	conn := dial(t, st, laptop)
	if err := writeMsg(conn, msg{Op: opSend, Target: "nas", FileName: "big.bin", Size: int64(len(payload)), SHA: sha}); err != nil {
		t.Fatal(err)
	}

	m, err := readMsg(conn)
	if err != nil {
		t.Fatal(err)
	}

	if m.Op != opReady || !m.OK {
		t.Fatalf("first opReady = %+v", m)
	}

	if _, err := conn.Write(sealed.Bytes()[:headerLen+2*chunkFrameLen+10]); err != nil {
		t.Fatal(err)
	}

	_ = conn.Close() // mid-deposit disconnect

	// The retry must stat a finished partial: the old deposit flushes
	// and releases its admission asynchronously after the close.
	waitAdmission(t, st)

	if metas, _ := st.spool.items(); len(metas) != 0 {
		t.Fatalf("interrupted deposit must not appear as a spool entry: %+v", metas)
	}

	// Retry: the stash advertises the partial's chunk boundary, the
	// torn tail dropped.
	conn = dial(t, st, laptop)
	if err := writeMsg(conn, msg{Op: opSend, Target: "nas", FileName: "big.bin", Size: int64(len(payload)), SHA: sha}); err != nil {
		t.Fatal(err)
	}

	m, err = readMsg(conn)
	if err != nil {
		t.Fatal(err)
	}

	_ = conn.Close() // abandoned again; the partial must survive

	if m.Op != opReady || !m.OK {
		t.Fatalf("retry opReady = %+v", m)
	}

	if m.Have != 2*chunkSize {
		t.Fatalf("retry opReady Have = %d, want %d", m.Have, 2*chunkSize)
	}

	// The retry conn's admission releases asynchronously too: wait it
	// out before the resumed send checks the shared budget.
	waitAdmission(t, st)

	// Third attempt through the real client: it resumes and completes.
	conn = dial(t, st, laptop)
	if err := clientSend(ctx, conn, laptop, "nas", src, sha); err != nil {
		t.Fatalf("resumed send: %v", err)
	}

	_ = conn.Close()

	// The pull delivers the whole file: frames from both attempts must
	// decrypt as one stream.
	inbox := t.TempDir()

	conn = dial(t, st, nas)
	if err := clientInbox(ctx, conn, nil, nas, inbox, nil); err != nil {
		t.Fatalf("inbox: %v", err)
	}

	_ = conn.Close()

	got, err := os.ReadFile(filepath.Join(inbox, "big.bin"))
	if err != nil {
		t.Fatal(err)
	}

	if !bytes.Equal(got, payload) {
		t.Fatalf("resumed deposit delivered %d bytes, want %d", len(got), len(payload))
	}

	if metas, _ := st.spool.items(); len(metas) != 0 {
		t.Fatalf("spool not emptied after ack: %+v", metas)
	}
}

// waitAdmission blocks until no deposit holds admitted bytes: a conn's
// admission releases asynchronously once its read fails on close.
func waitAdmission(t *testing.T, st *stash) {
	t.Helper()

	deadline := time.Now().Add(2 * time.Second)

	for {
		st.mu.Lock()
		admitted := st.admitted
		st.mu.Unlock()

		if admitted == 0 {
			return
		}

		if time.Now().After(deadline) {
			t.Fatalf("deposit still holds %d admitted bytes", admitted)
		}

		time.Sleep(time.Millisecond)
	}
}

// TestDepositResumesNearCap pins the cap accounting: a resumed
// deposit's partial is already inside usage, so only the missing
// bytes count — a near-cap retry is not refused for space it holds.
func TestDepositResumesNearCap(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	ctx := context.Background()
	st := newTestStash(t)
	laptop := testPeerID("laptop")
	nas := testPeerID("nas")

	// Room for the two-chunk partial plus the missing bytes, but not
	// for the whole file counted again.
	st.max = int64(headerLen+2*chunkFrameLen+10) + 100000

	for _, id := range []*peerID{laptop, nas} {
		conn := dial(t, st, id)
		if err := joinReq(conn, id, "", testInvite(t, st)); err != nil {
			t.Fatalf("join %s: %v", id.Name, err)
		}

		_ = conn.Close()
	}

	payload := bytes.Repeat([]byte("catbox near cap\n"), 200000/16+1)[:200000]

	src := filepath.Join(t.TempDir(), "big.bin")
	if err := os.WriteFile(src, payload, 0o600); err != nil {
		t.Fatal(err)
	}

	sha := mustSHA(t, src)

	var sealed bytes.Buffer
	if _, err := sealStream(laptop.Key, nas.Key.Public(), &sealed, bytes.NewReader(payload), sha, 0); err != nil {
		t.Fatal(err)
	}

	// First attempt dies mid-stream after two whole chunks.
	conn := dial(t, st, laptop)
	if err := writeMsg(conn, msg{Op: opSend, Target: "nas", FileName: "big.bin", Size: int64(len(payload)), SHA: sha}); err != nil {
		t.Fatal(err)
	}

	m, err := readMsg(conn)
	if err != nil {
		t.Fatal(err)
	}

	if m.Op != opReady || !m.OK {
		t.Fatalf("first opReady = %+v", m)
	}

	if _, err := conn.Write(sealed.Bytes()[:headerLen+2*chunkFrameLen+10]); err != nil {
		t.Fatal(err)
	}

	_ = conn.Close() // mid-deposit disconnect: the partial survives

	// The abandoned deposit releases its admission asynchronously (its
	// read fails on the closed conn): wait it out before the retry,
	// which must be admitted against the released budget.
	waitAdmission(t, st)

	// Retry under the tightened cap: must be admitted with resume.
	conn = dial(t, st, laptop)
	if err := writeMsg(conn, msg{Op: opSend, Target: "nas", FileName: "big.bin", Size: int64(len(payload)), SHA: sha}); err != nil {
		t.Fatal(err)
	}

	m, err = readMsg(conn)
	if err != nil {
		t.Fatal(err)
	}

	_ = conn.Close()

	if m.Op != opReady || !m.OK || m.Have != 2*chunkSize {
		t.Fatalf("retry opReady = %+v, want OK with Have=%d", m, 2*chunkSize)
	}

	// The retry conn's admission releases asynchronously too: wait it
	// out before the resumed send checks the shared budget.
	waitAdmission(t, st)

	// The resumed deposit completes within the remaining budget.
	conn = dial(t, st, laptop)
	if err := clientSend(ctx, conn, laptop, "nas", src, sha); err != nil {
		t.Fatalf("resumed send: %v", err)
	}

	_ = conn.Close()

	inbox := t.TempDir()

	conn = dial(t, st, nas)
	if err := clientInbox(ctx, conn, nil, nas, inbox, nil); err != nil {
		t.Fatalf("inbox: %v", err)
	}

	_ = conn.Close()

	got, err := os.ReadFile(filepath.Join(inbox, "big.bin"))
	if err != nil {
		t.Fatal(err)
	}

	if !bytes.Equal(got, payload) {
		t.Fatalf("near-cap resumed deposit delivered %d bytes, want %d", len(got), len(payload))
	}
}

// The pull announces each file before the bytes, like the direct
// path: the app's live row names the file in flight.
func TestPullAnnouncesFile(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	ctx := context.Background()
	st := newTestStash(t)
	laptop := testPeerID("laptop")
	nas := testPeerID("nas")

	for _, id := range []*peerID{laptop, nas} {
		conn := dial(t, st, id)
		if err := joinReq(conn, id, "", testInvite(t, st)); err != nil {
			t.Fatalf("join %s: %v", id.Name, err)
		}

		_ = conn.Close()
	}

	src := filepath.Join(t.TempDir(), "hello.txt")
	if err := os.WriteFile(src, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}

	sha := mustSHA(t, src)

	conn := dial(t, st, laptop)
	if err := clientSend(ctx, conn, laptop, "nas", src, sha); err != nil {
		t.Fatalf("send: %v", err)
	}

	_ = conn.Close()

	capR, capW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}

	old := os.Stderr
	os.Stderr = capW

	inbox := t.TempDir()

	conn = dial(t, st, nas)
	if err := clientInbox(ctx, conn, nil, nas, inbox, nil); err != nil {
		t.Fatalf("inbox: %v", err)
	}

	_ = conn.Close()

	os.Stderr = old
	_ = capW.Close()

	out, err := io.ReadAll(capR)
	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(string(out), "receiving hello.txt from laptop") {
		t.Fatalf("announce = %q", out)
	}
}

// An imperative cancel — Ctrl-C, the app's cancel button — must not
// leave a partial behind: the pull dies by ctx, its partial with it.
func TestPullCancelSweepsPartial(t *testing.T) {
	nas := testPeerID("nas")
	dir := t.TempDir()
	it := item{ID: "x", FileName: "f.bin", From: "laptop", SHA: strings.Repeat("a", 64), Plain: 4096, Size: 5000}

	c, s := net.Pipe()

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // imperative from the first byte

	go func() {
		defer func() { _ = s.Close() }()

		if m, err := readMsg(s); err != nil || m.Op != opFetch {
			return
		}

		_ = writeMsg(s, msg{Op: opFile, OK: true, FileName: it.FileName, From: it.From, Size: 100, Have: 0})
	}()

	if err := clientFetch(ctx, c, nil, nas, it, dir); err == nil {
		t.Fatal("canceled fetch: want error")
	}

	_ = c.Close()

	if _, err := os.Stat(partialPath(dir, it.SHA, it.Plain)); !os.IsNotExist(err) {
		t.Fatalf("canceled pull left its partial: %v", err)
	}
}

// TestPullSelectedItems pins the id-filtered pull: recv with ids
// delivers only those items, the rest stay parked, and an unknown id
// is an error.
// TestPullResolvesNameAtRename: the pull picks its destination name
// only at the rename, not before the bytes — a file landing in the
// inbox mid-transfer must never be overwritten by the received one.
func TestPullResolvesNameAtRename(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	nas := testPeerID("nas")
	laptop := testPeerID("laptop")

	src := filepath.Join(t.TempDir(), "plain.bin")

	plain := bytes.Repeat([]byte("x"), 150_000)
	if err := os.WriteFile(src, plain, 0o600); err != nil {
		t.Fatal(err)
	}

	shaHex := mustSHA(t, src)

	var sealed bytes.Buffer
	if _, err := sealStream(laptop.Key, nas.Key.Public(), &sealed, bytes.NewReader(plain), shaHex, 0); err != nil {
		t.Fatal(err)
	}

	it := item{ID: "x", FileName: "f.txt", From: "laptop", SHA: shaHex, Plain: int64(len(plain)), Size: int64(sealed.Len())}
	dir := t.TempDir()

	// The pace makes the pull last ~300ms: enough window to drop a
	// same-named file into the inbox while it runs.
	defer func(p time.Duration) { transferPace = p }(transferPace)

	transferPace = 100 * time.Millisecond

	c, s := net.Pipe()

	go func() {
		defer func() { _ = s.Close() }()

		if m, err := readMsg(s); err != nil || m.Op != opFetch {
			return
		}

		if err := writeMsg(s, msg{Op: opFile, OK: true, FileName: it.FileName, From: it.From, SHA: shaHex, Size: it.Size, Have: 0}); err != nil {
			return
		}

		if _, err := io.Copy(s, &sealed); err != nil {
			return
		}

		if m, err := readMsg(s); err != nil || m.Op != opAck {
			return
		}

		_ = writeMsg(s, msg{Op: opAcked, OK: true})
	}()

	go func() {
		time.Sleep(150 * time.Millisecond)

		if err := os.WriteFile(filepath.Join(dir, "f.txt"), []byte("sentinel"), 0o600); err != nil {
			t.Error(err)
		}
	}()

	if err := clientFetch(context.Background(), c, nil, nas, it, dir); err != nil {
		t.Fatalf("pull: %v", err)
	}

	_ = c.Close()

	if b, err := os.ReadFile(filepath.Join(dir, "f.txt")); err != nil || string(b) != "sentinel" {
		t.Fatalf("mid-transfer file must survive: content = %q, err = %v", b, err)
	}

	if b, err := os.ReadFile(filepath.Join(dir, "f(1).txt")); err != nil || !bytes.Equal(b, plain) {
		t.Fatalf("received file must land on f(1).txt, err = %v", err)
	}
}

func TestPullSelectedItems(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	ctx := context.Background()
	st := newTestStash(t)
	laptop := testPeerID("laptop")
	nas := testPeerID("nas")

	for _, id := range []*peerID{laptop, nas} {
		conn := dial(t, st, id)
		if err := joinReq(conn, id, "", testInvite(t, st)); err != nil {
			t.Fatalf("join %s: %v", id.Name, err)
		}

		_ = conn.Close()
	}

	type parked struct {
		id   string
		path string
	}

	var want []parked

	for _, name := range []string{"one.txt", "two.txt"} {
		src := filepath.Join(t.TempDir(), name)
		if err := os.WriteFile(src, []byte(name), 0o600); err != nil {
			t.Fatal(err)
		}

		conn := dial(t, st, laptop)
		if err := clientSend(ctx, conn, laptop, "nas", src, mustSHA(t, src)); err != nil {
			t.Fatalf("send %s: %v", name, err)
		}

		_ = conn.Close()

		metas, err := st.spool.items()
		if err != nil {
			t.Fatal(err)
		}

		// Same-second deposits tie in the spool order: match by name.
		var id string

		for _, m := range metas {
			if m.FileName == name {
				id = m.ID
			}
		}

		if id == "" {
			t.Fatalf("%s never parked: %+v", name, metas)
		}

		want = append(want, parked{id: id, path: src})
	}

	inbox := t.TempDir()

	// Pull only the second item.
	conn := dial(t, st, nas)
	if err := clientInbox(ctx, conn, nil, nas, inbox, []string{want[1].id}); err != nil {
		t.Fatalf("selective pull: %v", err)
	}

	_ = conn.Close()

	if _, err := os.Stat(filepath.Join(inbox, "two.txt")); err != nil {
		t.Fatalf("selected item not delivered: %v", err)
	}

	if _, err := os.Stat(filepath.Join(inbox, "one.txt")); !os.IsNotExist(err) {
		t.Fatalf("unselected item must stay parked: %v", err)
	}

	// An unknown id is an error, not a silent skip.
	conn = dial(t, st, nas)
	if err := clientInbox(ctx, conn, nil, nas, inbox, []string{"bogus"}); err == nil || !strings.Contains(err.Error(), "no such pending item") {
		t.Fatalf("unknown id err = %v, want no such pending item", err)
	}

	_ = conn.Close()

	// Everything else still delivers when no ids are given.
	conn = dial(t, st, nas)
	if err := clientInbox(ctx, conn, nil, nas, inbox, nil); err != nil {
		t.Fatalf("pull all: %v", err)
	}

	_ = conn.Close()

	if _, err := os.Stat(filepath.Join(inbox, "one.txt")); err != nil {
		t.Fatalf("remaining item not delivered: %v", err)
	}

	if metas, _ := st.spool.items(); len(metas) != 0 {
		t.Fatalf("spool not emptied: %+v", metas)
	}
}

// TestPullSkipsBusyPartial pins the pull side of the single-writer
// rule: a partial locked by a direct receive makes the pull skip that
// item without failing the run, and it delivers once freed.
func TestPullSkipsBusyPartial(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	ctx := context.Background()
	st := newTestStash(t)
	laptop := testPeerID("laptop")
	nas := testPeerID("nas")

	for _, id := range []*peerID{laptop, nas} {
		conn := dial(t, st, id)
		if err := joinReq(conn, id, "", testInvite(t, st)); err != nil {
			t.Fatalf("join %s: %v", id.Name, err)
		}

		_ = conn.Close()
	}

	src := filepath.Join(t.TempDir(), "busy.txt")
	if err := os.WriteFile(src, []byte("busy bytes"), 0o600); err != nil {
		t.Fatal(err)
	}

	sha := mustSHA(t, src)

	conn := dial(t, st, laptop)
	if err := clientSend(ctx, conn, laptop, "nas", src, sha); err != nil {
		t.Fatalf("send: %v", err)
	}

	_ = conn.Close()

	inbox := t.TempDir()

	release, err := lockPartial(inbox, sha, int64(len("busy bytes")))
	if err != nil {
		t.Fatalf("lock: %v", err)
	}

	conn = dial(t, st, nas)
	if err := clientInbox(ctx, conn, nil, nas, inbox, nil); err != nil {
		t.Fatalf("a busy partial must be skipped, not failed: %v", err)
	}

	_ = conn.Close()

	if metas, _ := st.spool.items(); len(metas) != 1 {
		t.Fatalf("skipped item must stay parked: %+v", metas)
	}

	release()

	conn = dial(t, st, nas)
	if err := clientInbox(ctx, conn, nil, nas, inbox, nil); err != nil {
		t.Fatalf("inbox after release: %v", err)
	}

	_ = conn.Close()

	got, err := os.ReadFile(filepath.Join(inbox, "busy.txt"))
	if err != nil || string(got) != "busy bytes" {
		t.Fatalf("deliver after release: %v %q", err, got)
	}

	if metas, _ := st.spool.items(); len(metas) != 0 {
		t.Fatalf("spool not emptied: %+v", metas)
	}
}

// TestDepositIdempotent pins the retried-deposit short-circuit: when
// an identical file is already parked for the target, the stash
// answers Have=Size, the sender sends no bytes, and the spool keeps
// exactly one entry.
func TestDepositIdempotent(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	ctx := context.Background()
	st := newTestStash(t)
	laptop := testPeerID("laptop")
	nas := testPeerID("nas")

	for _, id := range []*peerID{laptop, nas} {
		conn := dial(t, st, id)
		if err := joinReq(conn, id, "", testInvite(t, st)); err != nil {
			t.Fatalf("join %s: %v", id.Name, err)
		}

		_ = conn.Close()
	}

	src := filepath.Join(t.TempDir(), "f.txt")
	if err := os.WriteFile(src, []byte("same bytes"), 0o600); err != nil {
		t.Fatal(err)
	}

	sha := mustSHA(t, src)

	// First send parks the file.
	conn := dial(t, st, laptop)
	if err := clientSend(ctx, conn, laptop, "nas", src, sha); err != nil {
		t.Fatalf("send: %v", err)
	}

	_ = conn.Close()

	// A retried opSend is told the file is already parked.
	conn = dial(t, st, laptop)
	if err := writeMsg(conn, msg{Op: opSend, Target: "nas", FileName: "f.txt", Size: 10, SHA: sha}); err != nil {
		t.Fatal(err)
	}

	m, err := readMsg(conn)
	if err != nil {
		t.Fatal(err)
	}

	if m.Op != opReady || !m.OK || m.Have != 10 {
		t.Fatalf("retry opReady = %+v, want Have = full size", m)
	}

	if err := writeMsg(conn, msg{Op: opSent, SHA: sha}); err != nil {
		t.Fatal(err)
	}

	if m, err = readMsg(conn); err != nil || m.Op != opDone || !m.OK {
		t.Fatalf("retry done = %+v, err %v", m, err)
	}

	_ = conn.Close()

	// The real client takes the short path too, and the spool still
	// holds exactly one entry.
	conn = dial(t, st, laptop)
	if err := clientSend(ctx, conn, laptop, "nas", src, sha); err != nil {
		t.Fatalf("idempotent resend: %v", err)
	}

	_ = conn.Close()

	metas, err := st.spool.items()
	if err != nil {
		t.Fatal(err)
	}

	if len(metas) != 1 {
		t.Fatalf("idempotent deposit duplicated the item: %+v", metas)
	}
}

// TestSendCachedRosterFirst: a cached listening address is dialed
// before the stash is contacted at all — and once both the target
// and the stash are unreachable, the send fails without a deposit.
func TestSendCachedRosterFirst(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	ctx := context.Background()
	st := newTestStash(t)
	laptop := testPeerID("laptop")
	nas := testPeerID("nas")

	for _, id := range []*peerID{laptop, nas} {
		conn := dial(t, st, id)
		if err := joinReq(conn, id, "", testInvite(t, st)); err != nil {
			t.Fatalf("join %s: %v", id.Name, err)
		}

		_ = conn.Close()
	}

	// nas "listens" on a bogus address; both the stash roster and
	// the shared cache carry it.
	conn := dial(t, st, nas)
	if err := joinReq(conn, nas, "tcbogus", ""); err != nil {
		t.Fatalf("listener rejoin: %v", err)
	}

	_ = conn.Close()

	src := filepath.Join(t.TempDir(), "f.txt")
	if err := os.WriteFile(src, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Watch stderr: the direct attempt must run before the stash is
	// ever dialed.
	capR, capW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}

	old := os.Stderr
	os.Stderr = capW

	// rwc nil and an undialable stash address: the cache-first
	// direct attempt, then the send dies on the stash dial.
	err = clientSend(ctx, nil, laptop, "nas", src, mustSHA(t, src))

	os.Stderr = old
	_ = capW.Close()

	out, rerr := io.ReadAll(capR)
	if rerr != nil {
		t.Fatal(rerr)
	}

	if err == nil || !strings.Contains(err.Error(), "stash") {
		t.Fatalf("send must fail on the stash dial, got %v", err)
	}

	if !strings.Contains(string(out), "dialing nas directly") {
		t.Fatalf("the cached address must be dialed first, stderr:\n%s", out)
	}
}

// TestDirectSingleAttempt: a dead listener gets exactly one direct
// dial, then the send deposits at the stash — direct is best effort,
// the send must not crawl redials before the fallback.
func TestDirectSingleAttempt(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	// Shrink the dial so the one miss is milliseconds.
	defer func(d time.Duration) { directDial = d }(directDial)

	directDial = 10 * time.Millisecond

	st := newTestStash(t)
	laptop := testPeerID("laptop")
	nas := testPeerID("nas")

	for _, id := range []*peerID{laptop, nas} {
		conn := dial(t, st, id)
		if err := joinReq(conn, id, "", testInvite(t, st)); err != nil {
			t.Fatalf("join %s: %v", id.Name, err)
		}

		_ = conn.Close()
	}

	// nas "listens" on a bogus address no dial can reach.
	conn := dial(t, st, nas)
	if err := joinReq(conn, nas, "tcbogus", ""); err != nil {
		t.Fatalf("listener rejoin: %v", err)
	}

	_ = conn.Close()

	src := filepath.Join(t.TempDir(), "f.txt")
	if err := os.WriteFile(src, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	// The sender's live stash session: the deposit lands on it once
	// direct gives up.
	conn = dial(t, st, laptop)

	capR, capW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}

	old := os.Stderr
	os.Stderr = capW

	err = clientSend(context.Background(), conn, laptop, "nas", src, mustSHA(t, src))

	os.Stderr = old
	_ = capW.Close()

	out, rerr := io.ReadAll(capR)
	if rerr != nil {
		t.Fatal(rerr)
	}

	if err != nil {
		t.Fatalf("the deposit at the stash must complete the send, got %v", err)
	}

	if n := strings.Count(string(out), "retrying..."); n != 0 {
		t.Fatalf("a dead listener must not be redialed, saw %d\nstderr:\n%s", n, out)
	}

	if !strings.Contains(string(out), "depositing at the stash") {
		t.Fatalf("the stash fallback must run, stderr:\n%s", out)
	}
}

// TestOpRemove: over the wire, self-removal is anyone's; removing
// another member is admin-only, and the admin's remove sweeps the
// target's parked items.
func TestOpRemove(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	ctx := context.Background()
	st := newTestStash(t)
	laptop := testPeerID("laptop") // first join: the bootstrap admin
	nas := testPeerID("nas")

	for _, id := range []*peerID{laptop, nas} {
		conn := dial(t, st, id)
		if err := joinReq(conn, id, "", testInvite(t, st)); err != nil {
			t.Fatalf("join %s: %v", id.Name, err)
		}

		_ = conn.Close()
	}

	src := filepath.Join(t.TempDir(), "f.txt")
	if err := os.WriteFile(src, []byte("for nas"), 0o600); err != nil {
		t.Fatal(err)
	}

	conn := dial(t, st, laptop)
	if err := clientSend(ctx, conn, laptop, "nas", src, mustSHA(t, src)); err != nil {
		t.Fatalf("send to nas: %v", err)
	}

	_ = conn.Close()

	// nas is a plain member: removing laptop is not nas's call.
	nasConn := dial(t, st, nas)
	if err := clientRemove(nasConn, "laptop"); err == nil {
		t.Fatal("a non-admin removed another member")
	}

	_ = nasConn.Close()

	if metas, _ := st.spool.items(); len(metas) != 1 || metas[0].Target != "nas" {
		t.Fatalf("non-admin remove touched the spool: %+v", metas)
	}

	if _, ok := memberByName(st.members(), "laptop"); !ok {
		t.Fatalf("non-admin remove dropped laptop: %+v", st.members())
	}

	// The admin removes nas: roster and spool both swept.
	conn = dial(t, st, laptop)
	if err := clientRemove(conn, "nas"); err != nil {
		t.Fatalf("admin remove: %v", err)
	}

	_ = conn.Close()

	if _, ok := memberByName(st.members(), "nas"); ok {
		t.Fatalf("nas still in roster: %+v", st.members())
	}

	if metas, _ := st.spool.items(); len(metas) != 0 {
		t.Fatalf("admin remove left parked items: %+v", metas)
	}
}

// TestRemoveMemberLocal: the stash-side remove rewrites the roster on
// disk and sweeps the member's parked items.
func TestRemoveMemberLocal(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	dir := t.TempDir()
	laptop, nas := testPeerID("laptop"), testPeerID("nas")

	// The stash identity: the stash-side commands refuse a dir
	// without one.
	if _, _, err := loadStashIdentity(context.Background(), dir, 1); err != nil {
		t.Fatal(err)
	}

	members := []member{
		{Name: "laptop", Key: laptop.Key.Public(), DialKey: laptop.DialKey.Public(), Joined: 1},
		{Name: "nas", Key: nas.Key.Public(), DialKey: nas.DialKey.Public(), Joined: 2},
	}

	// Store and spool share the data dir, like runServe wires them:
	// removeMemberLocal must see the deposits this spool writes.
	st0 := openTestStore(t, dir)
	if err := st0.replaceMembers(members); err != nil {
		t.Fatal(err)
	}

	sp, err := openSpool(spoolDir(dir), testLogger(), st0)
	if err != nil {
		t.Fatal(err)
	}

	var sealed bytes.Buffer
	if _, err := sealStream(laptop.Key, nas.Key.Public(), &sealed, strings.NewReader("x"), shaHexOf([]byte("x")), 0); err != nil {
		t.Fatal(err)
	}

	for _, target := range []string{"nas", "laptop"} {
		if _, err := sp.put(bytes.NewReader(sealed.Bytes()), spoolMeta{ID: newID(), FileName: "f", SHA: shaHexOf([]byte("x")), From: "laptop", Target: target, Plain: 1, Size: int64(sealed.Len()), At: 1}, 1<<20, 0); err != nil {
			t.Fatal(err)
		}
	}

	if err := removeMemberLocal(context.Background(), dir, "nas", testLogger()); err != nil {
		t.Fatalf("remove: %v", err)
	}

	// A fresh connection proves the out-of-band remove landed.
	st1 := openTestStore(t, dir)

	kept, err := st1.loadMembers()
	if err != nil {
		t.Fatal(err)
	}

	if len(kept) != 1 || kept[0].Name != "laptop" {
		t.Fatalf("roster = %+v", kept)
	}

	metas, err := sp.items()
	if err != nil {
		t.Fatal(err)
	}

	if len(metas) != 1 || metas[0].Target != "laptop" {
		t.Fatalf("parked items = %+v", metas)
	}

	if err := removeMemberLocal(context.Background(), dir, "ghost", testLogger()); err == nil {
		t.Fatal("removing an unknown member should fail")
	}
}

// TestStashSeesExternalRosterEdit: a roster edited out of band (the
// stash-side remove, another process) takes effect without restarting
// serve — every message reads the shared database.
func TestStashSeesExternalRosterEdit(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	st := newTestStash(t)
	laptop := testPeerID("laptop")
	nas := testPeerID("nas")

	for _, id := range []*peerID{laptop, nas} {
		conn := dial(t, st, id)
		if err := joinReq(conn, id, "", testInvite(t, st)); err != nil {
			t.Fatalf("join %s: %v", id.Name, err)
		}

		_ = conn.Close()
	}

	// The out-of-band edit: a second connection removes nas.
	ext := openTestStore(t, st.dir)
	if err := ext.replaceMembers([]member{{Name: "laptop", Key: laptop.Key.Public(), DialKey: laptop.DialKey.Public(), Joined: 1}}); err != nil {
		t.Fatal(err)
	}

	_ = ext.close()

	conn := dial(t, st, nas)
	if err := writeMsg(conn, msg{Op: opPending}); err != nil {
		t.Fatal(err)
	}

	m, err := readMsg(conn)
	if err != nil {
		t.Fatal(err)
	}

	if m.OK || m.Err != "not a member; run catbox join" {
		t.Fatalf("external edit not picked up: %+v", m)
	}
}

// TestOpRemoveSelf: an empty target removes the requester — reset's
// leave. The dial key binds it: only the member itself can reset it.
func TestOpRemoveSelf(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	st := newTestStash(t)
	laptop := testPeerID("laptop")
	nas := testPeerID("nas")

	for _, id := range []*peerID{laptop, nas} {
		conn := dial(t, st, id)
		if err := joinReq(conn, id, "", testInvite(t, st)); err != nil {
			t.Fatalf("join %s: %v", id.Name, err)
		}

		_ = conn.Close()
	}

	conn := dial(t, st, laptop)
	if err := clientRemove(conn, ""); err != nil {
		t.Fatalf("self remove: %v", err)
	}

	_ = conn.Close()

	for _, m := range st.members() {
		if m.Name == "laptop" {
			t.Fatalf("laptop still in roster: %+v", st.members())
		}
	}

	laptopConn := dial(t, st, laptop)
	if err := writeMsg(laptopConn, msg{Op: opPending}); err != nil {
		t.Fatal(err)
	}

	m, err := readMsg(laptopConn)
	if err != nil {
		t.Fatal(err)
	}

	if m.OK || m.Err != "not a member; run catbox join" {
		t.Fatalf("reset member still served: %+v", m)
	}
}

// TestSendBadSHARefused pins the wire boundary: a malformed SHA must
// be refused with an error reply, never sliced into a partial name or
// joined into a path.
func TestSendBadSHARefused(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	st := newTestStash(t)
	laptop := testPeerID("laptop")
	nas := testPeerID("nas")

	for _, id := range []*peerID{laptop, nas} {
		conn := dial(t, st, id)
		if err := joinReq(conn, id, "", testInvite(t, st)); err != nil {
			t.Fatalf("join %s: %v", id.Name, err)
		}

		_ = conn.Close()
	}

	for _, sha := range []string{"abc", strings.Repeat("A", 64), strings.Repeat("a/", 32)} {
		conn := dial(t, st, laptop)
		if err := writeMsg(conn, msg{Op: opSend, Target: "nas", FileName: "f.txt", Size: 5, SHA: sha}); err != nil {
			t.Fatal(err)
		}

		m, err := readMsg(conn)
		_ = conn.Close()

		if err != nil {
			t.Fatal(err)
		}

		if m.Op != opReady || m.OK || m.Err == "" {
			t.Fatalf("malformed SHA %q must be refused, got %+v", sha, m)
		}
	}
}

// TestDedupScopedToSender pins that dedup only collapses the sender's
// own duplicate deposits: another member's identical parked file for
// the same target survives.
func TestDedupScopedToSender(t *testing.T) {
	st := newTestStash(t)
	sha := strings.Repeat("ab", 32)

	ids := []string{"aaaaaaaaaaaaaa01", "aaaaaaaaaaaaaa02"} // newID-shaped: 16 hex chars

	for i, from := range []string{"laptop", "phone"} {
		m := spoolMeta{ID: ids[i], FileName: "f.txt", From: from, Target: "nas", Plain: 5, Size: 40, SHA: sha, At: 1}
		if err := st.store.saveDeposit(m); err != nil {
			t.Fatal(err)
		}
	}

	st.dedup("nas", "phone", sha, strings.Repeat("cd", 8))

	metas, err := st.spool.items()
	if err != nil {
		t.Fatal(err)
	}

	if len(metas) != 1 || metas[0].From != "laptop" {
		t.Fatalf("dedup deleted another member's parked file: %+v", metas)
	}
}

// TestSpoolCapCountsAdmitted pins the cap guard: bytes admitted to
// unfinished deposits count against the cap for concurrent deposits,
// and a finished deposit releases its admission.
func TestSpoolCapCountsAdmitted(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	ctx := context.Background()
	st := newTestStash(t)
	laptop := testPeerID("laptop")
	nas := testPeerID("nas")

	for _, id := range []*peerID{laptop, nas} {
		conn := dial(t, st, id)
		if err := joinReq(conn, id, "", testInvite(t, st)); err != nil {
			t.Fatalf("join %s: %v", id.Name, err)
		}

		_ = conn.Close()
	}

	st.max = 500

	// An in-flight deposit holds the whole budget: a second deposit
	// must be refused even though usage() still reports zero.
	st.mu.Lock()
	st.admitted = 500
	st.mu.Unlock()

	conn := dial(t, st, laptop)
	if err := writeMsg(conn, msg{Op: opSend, Target: "nas", FileName: "f.txt", Size: 100, SHA: strings.Repeat("a", 64)}); err != nil {
		t.Fatal(err)
	}

	m, err := readMsg(conn)
	_ = conn.Close()

	if err != nil {
		t.Fatal(err)
	}

	if m.Op != opReady || m.OK || m.Err != "spool full" {
		t.Fatalf("deposit must be refused against admitted bytes, got %+v", m)
	}

	// A finished deposit releases its admission.
	st.mu.Lock()
	st.admitted = 0
	st.mu.Unlock()

	src := filepath.Join(t.TempDir(), "f.txt")
	if err := os.WriteFile(src, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}

	conn = dial(t, st, laptop)
	if err := clientSend(ctx, conn, laptop, "nas", src, mustSHA(t, src)); err != nil {
		t.Fatalf("send: %v", err)
	}

	_ = conn.Close()

	// The handler releases its admission after replying: poll for it.
	deadline := time.Now().Add(2 * time.Second)

	for {
		st.mu.Lock()
		admitted := st.admitted
		st.mu.Unlock()

		if admitted == 0 {
			break
		}

		if time.Now().After(deadline) {
			t.Fatalf("admitted = %d after a finished deposit, want 0", admitted)
		}

		time.Sleep(time.Millisecond)
	}
}

func TestMetrics(t *testing.T) {
	st := newTestStash(t)
	if err := st.store.replaceMembers([]member{{Name: "alice"}, {Name: "bob"}}); err != nil {
		t.Fatal(err)
	}

	m := spoolMeta{
		ID: newID(), FileName: "f.bin", SHA: "abc", From: "alice", Target: "bob",
		Plain: 10, Size: 10, At: time.Now().Unix(), Header: []byte("hdr"),
	}
	if err := st.store.saveDeposit(m); err != nil {
		t.Fatal(err)
	}

	b, err := st.metrics()
	if err != nil {
		t.Fatal(err)
	}

	out := string(b)
	for _, want := range []struct {
		name, line string
	}{
		{"items", "catbox_spool_items 1"},
		{"bytes", "catbox_spool_bytes "},
		{"cap", "catbox_spool_cap_bytes 1073741824"},
		{"members", "catbox_members 2"},
		{"type", "# TYPE catbox_spool_bytes gauge"},
	} {
		if !strings.Contains(out, want.line) {
			t.Errorf("%s: metrics output missing %q:\n%s", want.name, want.line, out)
		}
	}

	if used, err := st.spool.usage(); err == nil && used > 0 {
		if !strings.Contains(out, fmt.Sprintf("catbox_spool_bytes %d", used)) {
			t.Errorf("bytes gauge does not match usage():\n%s", out)
		}
	}
}

// A negative or overflowing claimed size must never reach the cap
// math: the first makes admitted negative, the second overflows it.
func TestOpSendRejectsBadSize(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	st := newTestStash(t)
	laptop := testPeerID("laptop")
	nas := testPeerID("nas")

	for _, id := range []*peerID{laptop, nas} {
		conn := dial(t, st, id)
		if err := joinReq(conn, id, "", testInvite(t, st)); err != nil {
			t.Fatalf("join %s: %v", id.Name, err)
		}

		_ = conn.Close()
	}

	for _, size := range []int64{-1, math.MaxInt64} {
		conn := dial(t, st, laptop)

		if err := writeMsg(conn, msg{Op: opSend, Target: "nas", FileName: "x", Size: size, SHA: shaHexOf([]byte("x"))}); err != nil {
			t.Fatal(err)
		}

		m, err := readMsg(conn)
		_ = conn.Close()

		if err != nil {
			t.Fatal(err)
		}

		if m.Op != opReady || m.OK || m.Err != "size out of range" {
			t.Fatalf("size %d: got %+v, want a size refusal", size, m)
		}

		// The refused deposit holds no admitted bytes.
		st.mu.Lock()
		admitted := st.admitted
		st.mu.Unlock()

		if admitted != 0 {
			t.Fatalf("size %d left %d admitted bytes", size, admitted)
		}
	}
}

// Wire IDs name files on disk: a traversal-shaped id must be refused
// without reading outside the spool dir.
func TestFetchDismissRejectMalformedID(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	st := newTestStash(t)
	laptop := testPeerID("laptop")
	nas := testPeerID("nas")

	for _, id := range []*peerID{laptop, nas} {
		conn := dial(t, st, id)
		if err := joinReq(conn, id, "", testInvite(t, st)); err != nil {
			t.Fatalf("join %s: %v", id.Name, err)
		}

		_ = conn.Close()
	}

	for _, id := range []string{"../roster", "aaaaaaaaaaaaaaaa", "..", ""} {
		for _, op := range []string{opFetch, opDismiss} {
			conn := dial(t, st, nas)

			if err := writeMsg(conn, msg{Op: op, ID: id}); err != nil {
				t.Fatal(err)
			}

			m, err := readMsg(conn)
			_ = conn.Close()

			if err != nil {
				t.Fatal(err)
			}

			if m.OK || m.Err == "" {
				t.Fatalf("%s with id %q: got %+v, want a refusal", op, id, m)
			}
		}
	}
}

// Concurrent joins, sends, and roster reloads must not race, lose a
// join, or admit two bootstrap admins. Run under -race.
func TestConcurrentServe(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	ctx := context.Background()
	st := newTestStash(t)
	laptop := testPeerID("laptop")
	nas := testPeerID("nas")

	for _, id := range []*peerID{laptop, nas} {
		conn := dial(t, st, id)
		if err := joinReq(conn, id, "", testInvite(t, st)); err != nil {
			t.Fatalf("join %s: %v", id.Name, err)
		}

		_ = conn.Close()
	}

	// One invite per joining member, minted up front.
	names := []string{"phone", "tablet", "desk", "pi"}

	codes := make([]string, len(names))
	for i := range names {
		codes[i] = testInvite(t, st)
	}

	var wg sync.WaitGroup

	for i, name := range names {
		wg.Add(1)

		go func(name, code string) {
			defer wg.Done()

			id := testPeerID(name)

			conn := dial(t, st, id)
			defer func() { _ = conn.Close() }()

			if err := joinReq(conn, id, "", code); err != nil {
				t.Errorf("join %s: %v", name, err)
			}
		}(name, codes[i])
	}

	src := filepath.Join(t.TempDir(), "f.txt")
	if err := os.WriteFile(src, []byte("race"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Two different files: concurrent deposits of the same content
	// are the retry-evict case, where the newest closes the oldest.
	other := filepath.Join(t.TempDir(), "g.txt")
	if err := os.WriteFile(other, []byte("other"), 0o600); err != nil {
		t.Fatal(err)
	}

	for _, f := range []string{src, other} {
		path := f

		wg.Add(1)

		go func() {
			defer wg.Done()

			conn := dial(t, st, laptop)
			defer func() { _ = conn.Close() }()

			if err := clientSend(ctx, conn, laptop, "nas", path, mustSHA(t, path)); err != nil {
				t.Errorf("send: %v", err)
			}
		}()
	}

	for range 4 {
		wg.Add(1)

		go func() {
			defer wg.Done()

			_ = st.members()
		}()
	}

	wg.Wait()

	members := st.members()

	if len(members) != len(names)+2 {
		t.Fatalf("concurrent joins lost members: %+v", members)
	}

	admins := 0

	for _, m := range members {
		if m.Admin {
			admins++
		}
	}

	if admins != 1 {
		t.Fatalf("concurrent joins admitted %d admins, want 1", admins)
	}
}

// A stash that renames one member's stream onto another must fail
// the pull: the sealed header's sender key is checked against the
// roster entry for the claimed sender.
func TestPullRejectsSpoofedSender(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	nas := testPeerID("nas")
	laptop := testPeerID("laptop")
	imposter := key.NewNode()

	// The roster cache names "laptop" with a different key than the
	// one that sealed the stream.
	cacheRoster([]member{{Name: "laptop", Key: imposter.Public(), DialKey: imposter.Public()}})

	plain := []byte("spoofed bytes")

	var sealed bytes.Buffer
	if _, err := sealStream(laptop.Key, nas.Key.Public(), &sealed, bytes.NewReader(plain), shaHexOf(plain), 0); err != nil {
		t.Fatal(err)
	}

	it := item{ID: "x", FileName: "f.bin", From: "laptop", SHA: shaHexOf(plain), Plain: int64(len(plain)), Size: int64(sealed.Len())}
	dir := t.TempDir()

	c, s := net.Pipe()

	go func() {
		defer func() { _ = s.Close() }()

		if m, err := readMsg(s); err != nil || m.Op != opFetch {
			return
		}

		if err := writeMsg(s, msg{Op: opFile, OK: true, FileName: it.FileName, From: it.From, SHA: it.SHA, Size: it.Size, Have: 0}); err != nil {
			return
		}

		_, _ = io.Copy(s, &sealed)
	}()

	err := clientFetch(context.Background(), c, nil, nas, it, dir)
	_ = c.Close()

	if err == nil || !strings.Contains(err.Error(), "does not match the roster entry") {
		t.Fatalf("spoofed sender: err = %v, want a sender key mismatch", err)
	}

	if _, serr := os.Stat(filepath.Join(dir, it.FileName)); !os.IsNotExist(serr) {
		t.Fatalf("spoofed delivery must not land: %v", serr)
	}
}
