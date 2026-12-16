package main

import (
	"encoding/json"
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

// TestOpenStoreMigrates pins the one-time legacy import: JSON files land
// in the DB, the marker stops re-import, and the files stay in place.
func TestOpenStoreMigrates(t *testing.T) {
	dir := t.TempDir()

	id := testPeerID("laptop")
	if err := saveJSON(filepath.Join(dir, "identity.json"), id); err != nil {
		t.Fatal(err)
	}

	members := []member{testMember("laptop", true)}
	if err := saveJSON(filepath.Join(dir, "roster.json"), members); err != nil {
		t.Fatal(err)
	}

	iv, _ := mintInvite(time.Now())
	if err := saveJSON(filepath.Join(dir, "invites.json"), []invite{iv}); err != nil {
		t.Fatal(err)
	}

	if err := saveJSON(filepath.Join(dir, "stash-resolved.json"), stashAddrCache{Raw: "tcraw", Resolved: "tcresolved"}); err != nil {
		t.Fatal(err)
	}

	spoolDir := filepath.Join(dir, "spool")
	if err := os.MkdirAll(spoolDir, 0o700); err != nil {
		t.Fatal(err)
	}

	meta := spoolMeta{ID: "deadbee0deadbee0", FileName: "f.txt", From: "laptop", Target: "nas", Plain: 4, Size: 100, At: 7}
	if err := saveJSON(filepath.Join(spoolDir, meta.ID+".json"), meta); err != nil {
		t.Fatal(err)
	}

	st := openTestStore(t, dir)

	var gotID peerID
	if err := st.loadKV("identity", &gotID); err != nil {
		t.Fatalf("identity not imported: %v", err)
	}

	if gotID.Name != "laptop" {
		t.Fatalf("imported identity = %+v", gotID)
	}

	gotMembers, err := st.loadMembers()
	if err != nil || len(gotMembers) != 1 || gotMembers[0].Name != "laptop" {
		t.Fatalf("imported members = %+v, %v", gotMembers, err)
	}

	invites, err := st.loadInvites()
	if err != nil || len(invites) != 1 || invites[0].Code != iv.Code {
		t.Fatalf("imported invites = %+v, %v", invites, err)
	}

	var cache stashAddrCache
	if err := st.loadKV("stash-resolved", &cache); err != nil || cache.Resolved != "tcresolved" {
		t.Fatalf("imported stash-resolved = %+v, %v", cache, err)
	}

	rows, err := st.depositRows()
	if err != nil || len(rows) != 1 {
		t.Fatalf("imported deposits = %+v, %v", rows, err)
	}

	var imported spoolMeta
	if err := json.Unmarshal([]byte(rows[0].meta), &imported); err != nil || imported.ID != meta.ID {
		t.Fatalf("imported deposit = %+v, %v", imported, err)
	}

	// Legacy files stay in place: rollback reads the pre-migration state.
	for _, name := range []string{"identity.json", "roster.json", "invites.json", "stash-resolved.json"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Fatalf("legacy %s must survive migration: %v", name, err)
		}
	}

	// Reopening must not duplicate or clobber: the marker gates the import.
	if err := st.close(); err != nil {
		t.Fatal(err)
	}

	if err := saveJSON(filepath.Join(dir, "roster.json"), []member{testMember("ghost", false)}); err != nil {
		t.Fatal(err)
	}

	st2 := openTestStore(t, dir)

	gotMembers, _ = st2.loadMembers()
	if len(gotMembers) != 1 || gotMembers[0].Name != "laptop" {
		t.Fatalf("re-import clobbered the DB: %+v", gotMembers)
	}
}

// TestOpenStoreQuarantinesCorruptRoster: a corrupt legacy roster is moved
// aside and the import continues, like bootRoster always did.
func TestOpenStoreQuarantinesCorruptRoster(t *testing.T) {
	dir := t.TempDir()

	if err := os.WriteFile(filepath.Join(dir, "roster.json"), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}

	st := openTestStore(t, dir)

	members, err := st.loadMembers()
	if err != nil {
		t.Fatal(err)
	}

	if len(members) != 0 {
		t.Fatalf("corrupt roster must import as empty, got %+v", members)
	}

	if _, err := os.Stat(filepath.Join(dir, "roster.json.corrupt")); err != nil {
		t.Fatalf("corrupt roster not quarantined: %v", err)
	}
}
