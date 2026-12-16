package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestInviteToken: the invite travels as one base64url token; a
// join argument that does not decode is not a token (the caller
// falls back to treating it as a stash address).
func TestInviteToken(t *testing.T) {
	iv := inviteJSON{Code: "cafebabe", Stash: "tcpGFwWCAXS"}

	token, err := encodeInvite(iv)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}

	got, err := parseInviteArg(token)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}

	if got != iv {
		t.Fatalf("roundtrip = %+v, want %+v", got, iv)
	}

	// A stash address is base64url-safe but decodes to garbage that
	// is not JSON: never mistaken for a token.
	addr := "tcpGFwWCAXS-S1N1Y2y0DpHWfUAZbI13E5cLRkx5UqVaDL-5fsFmFrWCBGWhipGRdz2hpK7aRmRTSS94-BEeSAX6cwJyr-s_PQRGFxWCASMcfx6PMu0JwMeiLki-m5EFdek1hhKdesmR9oH28gT2FpGQEv"
	if _, err := parseInviteArg(addr); err == nil {
		t.Fatal("a stash address must not parse as a token")
	}

	for _, bad := range []string{"", "not-a-token!", "!!!"} {
		if _, err := parseInviteArg(bad); err == nil {
			t.Fatalf("%q must not parse as a token", bad)
		}
	}

	// A token missing fields is refused.
	empty, err := encodeInvite(inviteJSON{Code: "x"})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := parseInviteArg(empty); err == nil {
		t.Fatal("a token without a stash must be refused")
	}
}

// TestJoinAdmission pins the whole admission flow: the first member
// bootstraps as admin without a code, later joins need a live
// one-time code an admin minted, and a burned or expired code is
// refused.
func TestJoinAdmission(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	st := newTestStash(t)
	laptop := testPeerID("laptop")
	nas := testPeerID("nas")
	phone := testPeerID("phone")

	// Bootstrap: the first member ever joins free and is admin.
	conn := dial(t, st, laptop)
	if err := joinReq(conn, laptop, "", ""); err != nil {
		t.Fatalf("bootstrap join: %v", err)
	}

	_ = conn.Close()

	m, ok := memberByName(st.members(), "laptop")
	if !ok || !m.Admin {
		t.Fatalf("first member must bootstrap as admin: %+v", st.members())
	}

	// No code: refused.
	conn = dial(t, st, nas)
	if err := joinReq(conn, nas, "", ""); err == nil || !strings.Contains(err.Error(), "invite code") {
		t.Fatalf("codeless join must be refused, got %v", err)
	}

	_ = conn.Close()

	// A wrong or expired code is refused too.
	if err := st.store.addInvite(invite{Code: "expired", Expires: time.Now().Add(-time.Minute).Unix()}); err != nil {
		t.Fatal(err)
	}

	conn = dial(t, st, nas)
	if err := joinReq(conn, nas, "", "expired"); err == nil {
		t.Fatal("an expired code must be refused")
	}

	_ = conn.Close()

	conn = dial(t, st, nas)
	if err := joinReq(conn, nas, "", "wrong"); err == nil {
		t.Fatal("an unknown code must be refused")
	}

	_ = conn.Close()

	// The admin mints; the join rides the code.
	conn = dial(t, st, laptop)

	code, err := clientInvite(conn)
	if err != nil {
		t.Fatalf("invite: %v", err)
	}

	_ = conn.Close()

	if code == "" {
		t.Fatal("invite minted an empty code")
	}

	conn = dial(t, st, nas)
	if err := joinReq(conn, nas, "", code); err != nil {
		t.Fatalf("join with code: %v", err)
	}

	_ = conn.Close()

	// The code is single-use.
	conn = dial(t, st, phone)
	if err := joinReq(conn, phone, "", code); err == nil {
		t.Fatal("a burned code must be refused")
	}

	_ = conn.Close()
}

// TestInviteRequiresAdmin: minting is the admin's call.
func TestInviteRequiresAdmin(t *testing.T) {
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

	conn := dial(t, st, nas)
	defer func() { _ = conn.Close() }()

	if _, err := clientInvite(conn); err == nil || !strings.Contains(err.Error(), "admin") {
		t.Fatalf("non-admin invite must be refused, got %v", err)
	}
}

// TestGrantAdmin: the stash-side grant promotes a member on disk,
// granting an existing admin is a no-op, and the running stash picks
// the edit up on its next message.
func TestGrantAdmin(t *testing.T) {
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

	changed, err := grantAdmin(ctx, st.dir, "nas")
	if err != nil || !changed {
		t.Fatalf("grant = %v, %v; want changed", changed, err)
	}

	// Granting an admin again changes nothing and reports so.
	changed, err = grantAdmin(ctx, st.dir, "nas")
	if err != nil || changed {
		t.Fatalf("re-grant = %v, %v; want a no-op", changed, err)
	}

	if _, err := grantAdmin(ctx, st.dir, "ghost"); err == nil {
		t.Fatal("granting an unknown member must fail")
	}

	// The grant landed in the shared database; nas can now mint.
	conn := dial(t, st, nas)
	defer func() { _ = conn.Close() }()

	if _, err := clientInvite(conn); err != nil {
		t.Fatalf("granted admin cannot invite: %v", err)
	}
}

// TestBootQuarantine: a corrupt database must not brick serve — it is
// moved aside and the boot starts empty. Corrupt legacy JSON files are
// quarantined during the import instead (db_test.go covers those).
func TestBootQuarantine(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	dir := t.TempDir()

	if err := os.WriteFile(filepath.Join(dir, "catbox.db"), []byte("not a database"), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := openStore(dir); err == nil {
		t.Fatal("openStore on a corrupt database must fail")
	}

	if err := quarantineDB(dir); err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(filepath.Join(dir, "catbox.db.corrupt")); err != nil {
		t.Fatalf("corrupt database not quarantined: %v", err)
	}

	// The retry opens a fresh, empty database.
	st, err := openStore(dir)
	if err != nil {
		t.Fatalf("openStore after quarantine: %v", err)
	}

	members, err := st.loadMembers()
	if err != nil || len(members) != 0 {
		t.Fatalf("after quarantine members = %+v, %v; want empty", members, err)
	}

	_ = st.close()
}

// TestStashDirGuard: stash-host commands refuse a directory that is
// not a stash data dir — a peer's config dir holds a peer identity row
// and a roster cache, and editing them would report success while
// changing nothing.
func TestStashDirGuard(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	ctx := context.Background()

	// A plausible peer config dir: a peer identity row and a roster cache.
	dir := t.TempDir()
	st := openTestStore(t, dir)

	if err := st.saveKV("identity", testPeerID("laptop")); err != nil {
		t.Fatal(err)
	}

	if err := st.replaceMembers([]member{{Name: "nas"}}); err != nil {
		t.Fatal(err)
	}

	_ = st.close()

	if _, err := grantAdmin(ctx, dir, "nas"); err == nil || !strings.Contains(err.Error(), "not a stash data dir") {
		t.Fatalf("grant on a peer config dir = %v; want refusal", err)
	}

	if err := removeMemberLocal(ctx, dir, "nas", testLogger()); err == nil || !strings.Contains(err.Error(), "not a stash data dir") {
		t.Fatalf("remove on a peer config dir = %v; want refusal", err)
	}

	// The cache must be untouched.
	st2 := openTestStore(t, dir)

	kept, err := st2.loadMembers()
	if err != nil || len(kept) != 1 {
		t.Fatalf("refused commands must not touch the cache: %v %+v", err, kept)
	}
}
