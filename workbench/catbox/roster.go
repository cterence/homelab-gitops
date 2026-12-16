package main

// Roster: the stash is the single writer of the member list; peers
// overwrite their cache from every stash response.

import (
	"tailscale.com/types/key"
)

// cachedRoster reads the peer's roster cache from its database.
// Missing or unreadable means empty: the stash stays the source of
// truth, and the cache only saves a dial.
func cachedRoster() []member {
	dir, err := peerDir()
	if err != nil {
		return nil
	}

	st, err := openStore(dir)
	if err != nil {
		return nil
	}

	defer func() { _ = st.close() }()

	members, err := st.loadMembers()
	if err != nil {
		return nil
	}

	return members
}

// cacheRoster writes the peer's roster cache, best-effort.
func cacheRoster(members []member) {
	dir, err := peerDir()
	if err != nil {
		return
	}

	st, err := openStore(dir)
	if err != nil {
		return
	}

	defer func() { _ = st.close() }()

	_ = st.replaceMembers(members)
}

func memberByName(members []member, name string) (member, bool) {
	for _, m := range members {
		if m.Name == name {
			return m, true
		}
	}

	return member{}, false
}

// memberByDialKey finds the member a connection belongs to; the dial
// key is what the stash sees via PeerKey.
func memberByDialKey(members []member, k key.NodePublic) (member, bool) {
	for _, m := range members {
		if m.DialKey == k {
			return m, true
		}
	}

	return member{}, false
}

// memberByIdentityKey finds a member by their identity key, which is
// what sealed-file headers carry.
func memberByIdentityKey(members []member, k key.NodePublic) (member, bool) {
	for _, m := range members {
		if m.Key == k {
			return m, true
		}
	}

	return member{}, false
}

// parseNodeKey parses a node public key's text form.
func parseNodeKey(s string) (key.NodePublic, error) {
	var k key.NodePublic
	if err := k.UnmarshalText([]byte(s)); err != nil {
		return key.NodePublic{}, err
	}

	return k, nil
}

// validName reports whether name is a lowercase slug.
func validName(name string) bool {
	if len(name) == 0 || len(name) > 32 || name[0] == '-' {
		return false
	}

	for _, c := range name {
		if c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' {
			continue
		}

		return false
	}

	return true
}
