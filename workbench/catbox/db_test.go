package main

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/tailscale/tailcat"
)

func openTestStore(t *testing.T, dir string) *store {
	t.Helper()

	st, err := openStore(dir)
	if err != nil {
		t.Fatalf("openStore: %v", err)
	}

	t.Cleanup(func() { _ = st.close() })

	return st
}

func TestStoreKVRoundTrip(t *testing.T) {
	st := openTestStore(t, t.TempDir())

	var missing string
	if err := st.loadKV("nope", &missing); !errors.Is(err, errNoRow) {
		t.Fatalf("loadKV missing = %v, want errNoRow", err)
	}

	if err := st.saveKV("identity", map[string]string{"name": "laptop"}); err != nil {
		t.Fatal(err)
	}

	var got map[string]string
	if err := st.loadKV("identity", &got); err != nil {
		t.Fatal(err)
	}

	if got["name"] != "laptop" {
		t.Fatalf("loadKV = %v, want name laptop", got)
	}

	if err := st.deleteKV("identity"); err != nil {
		t.Fatal(err)
	}

	if err := st.loadKV("identity", &got); !errors.Is(err, errNoRow) {
		t.Fatalf("after delete loadKV = %v, want errNoRow", err)
	}
}

func testMember(name string, admin bool) member {
	id := testPeerID(name)

	return member{
		Name:    name,
		Key:     id.Key.Public(),
		DialKey: id.DialKey.Public(),
		Addr:    tailcat.Addr("tcaddr-" + name),
		Admin:   admin,
		Joined:  42,
	}
}

func TestStoreMembersCRUD(t *testing.T) {
	st := openTestStore(t, t.TempDir())

	m := testMember("laptop", true)
	if err := st.addMember(m); err != nil {
		t.Fatal(err)
	}

	if err := st.addMember(m); err == nil {
		t.Fatal("duplicate addMember must fail")
	}

	members, err := st.loadMembers()
	if err != nil {
		t.Fatal(err)
	}

	if len(members) != 1 || members[0].Name != "laptop" || !members[0].Admin || members[0].Joined != 42 || members[0].Addr != "tcaddr-laptop" {
		t.Fatalf("loadMembers = %+v", members)
	}

	if members[0].Key != m.Key || members[0].DialKey != m.DialKey {
		t.Fatalf("key round-trip mismatch: %+v", members[0])
	}

	m.Admin = false
	if err := st.updateMember("laptop", m); err != nil {
		t.Fatal(err)
	}

	members, _ = st.loadMembers()
	if members[0].Admin {
		t.Fatal("updateMember did not persist")
	}

	n, err := st.countMembers()
	if err != nil || n != 1 {
		t.Fatalf("countMembers = %d, %v", n, err)
	}

	if err := st.deleteMember("laptop"); err != nil {
		t.Fatal(err)
	}

	if err := st.deleteMember("laptop"); err == nil {
		t.Fatal("deleting a missing member must fail")
	}

	members, _ = st.loadMembers()
	if len(members) != 0 {
		t.Fatalf("after delete loadMembers = %+v", members)
	}
}

func TestJoinMember(t *testing.T) {
	st := openTestStore(t, t.TempDir())
	now := time.Now()

	// First join bootstraps admin without a code.
	admin, err := st.joinMember(testMember("laptop", false), "")
	if err != nil {
		t.Fatal(err)
	}

	if !admin {
		t.Fatal("first join must bootstrap admin")
	}

	// Second join without a code is refused.
	if _, err := st.joinMember(testMember("nas", false), ""); err == nil {
		t.Fatal("join without invite must fail on a non-empty roster")
	}

	// With a live code it joins and the code is burned.
	iv, err := mintInvite(now)
	if err != nil {
		t.Fatal(err)
	}

	if err := st.addInvite(iv); err != nil {
		t.Fatal(err)
	}

	admin, err = st.joinMember(testMember("nas", false), iv.Code)
	if err != nil {
		t.Fatal(err)
	}

	if admin {
		t.Fatal("second join must not be admin")
	}

	if st.liveInviteCode(iv.Code) {
		t.Fatal("invite must be burned by the join")
	}

	// A burned code cannot be reused.
	if _, err := st.joinMember(testMember("phone", false), iv.Code); err == nil {
		t.Fatal("reusing a burned invite must fail")
	}

	// Duplicate name loses to the PRIMARY KEY even inside the transaction.
	if _, err := st.joinMember(testMember("nas", false), ""); err == nil {
		t.Fatal("duplicate name join must fail")
	}

	members, err := st.loadMembers()
	if err != nil {
		t.Fatal(err)
	}

	if len(members) != 2 {
		t.Fatalf("members = %+v, want 2", members)
	}
}

func TestStoreInvites(t *testing.T) {
	st := openTestStore(t, t.TempDir())
	now := time.Now()

	live, _ := mintInvite(now)
	expired := invite{Code: "deadbeef", Expires: now.Add(-time.Hour).Unix()}

	for _, iv := range []invite{live, expired} {
		if err := st.addInvite(iv); err != nil {
			t.Fatal(err)
		}
	}

	invites, err := st.loadInvites()
	if err != nil {
		t.Fatal(err)
	}

	if len(invites) != 2 {
		t.Fatalf("loadInvites = %+v, want 2", invites)
	}

	if err := st.pruneInvitesDB(now.Unix()); err != nil {
		t.Fatal(err)
	}

	invites, _ = st.loadInvites()
	if len(invites) != 1 || invites[0].Code != live.Code {
		t.Fatalf("after prune = %+v, want only the live code", invites)
	}

	if err := st.burnInvite(live.Code); err != nil {
		t.Fatal(err)
	}

	invites, _ = st.loadInvites()
	if len(invites) != 0 {
		t.Fatalf("after burn = %+v", invites)
	}
}

// TestOpenStoreRemovesLegacyFiles pins the cleanup: a directory with
// the 'migrated' marker loses its leftover JSON files on open; a
// directory without the marker never migrated, so its files — the
// only copy of its state — are left alone.
func TestOpenStoreRemovesLegacyFiles(t *testing.T) {
	writeLegacy := func(t *testing.T, dir string) {
		t.Helper()

		for _, name := range []string{"identity.json", "roster.json", "invites.json", "stash-resolved.json"} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte("{}"), 0o600); err != nil {
				t.Fatal(err)
			}
		}

		spoolDir := filepath.Join(dir, "spool")
		if err := os.MkdirAll(spoolDir, 0o700); err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(filepath.Join(spoolDir, "deadbee0deadbee0.json"), []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
		// Non-JSON spool files (bodies, blobs, partials) must survive.
		if err := os.WriteFile(filepath.Join(spoolDir, "b-laptop-abc-4.body"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("migrated dir loses the files", func(t *testing.T) {
		dir := t.TempDir()
		writeLegacy(t, dir)

		st := openTestStore(t, dir)
		if err := st.saveKV("migrated", "1"); err != nil {
			t.Fatal(err)
		}

		_ = st.close()

		st2 := openTestStore(t, dir)
		defer func() { _ = st2.close() }()

		for _, name := range []string{"identity.json", "roster.json", "invites.json", "stash-resolved.json"} {
			if _, err := os.Stat(filepath.Join(dir, name)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("legacy %s survived cleanup: %v", name, err)
			}
		}

		if _, err := os.Stat(filepath.Join(dir, "spool", "deadbee0deadbee0.json")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("legacy sidecar survived cleanup: %v", err)
		}

		if _, err := os.Stat(filepath.Join(dir, "spool", "b-laptop-abc-4.body")); err != nil {
			t.Fatalf("body file must survive cleanup: %v", err)
		}
	})

	t.Run("unmigrated dir keeps the files", func(t *testing.T) {
		dir := t.TempDir()
		writeLegacy(t, dir)

		st := openTestStore(t, dir)
		defer func() { _ = st.close() }()

		for _, name := range []string{"identity.json", "roster.json", "invites.json", "stash-resolved.json"} {
			if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
				t.Fatalf("legacy %s removed without a marker: %v", name, err)
			}
		}
	})
}
