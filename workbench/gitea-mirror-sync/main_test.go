package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestRepoNameFromURL(t *testing.T) {
	tests := []struct {
		name      string
		cloneAddr string
		expected  string
		wantErr   bool
	}{
		{"https with .git", "https://github.com/cterence/homelab-gitops.git", "homelab-gitops", false},
		{"https without .git", "https://github.com/cterence/homelab-gitops", "homelab-gitops", false},
		{"trailing slash", "https://github.com/cterence/homelab-gitops.git/", "homelab-gitops", false},
		{"ssh url", "ssh://git@github.com/cterence/homelab-gitops.git", "homelab-gitops", false},
		{"bare scp-like shorthand", "git@github.com:cterence/homelab-gitops.git", "", true},
		{"host only", "https://github.com", "", true},
		{"empty", "", "", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := repoNameFromURL(tt.cloneAddr)
			if (err != nil) != tt.wantErr {
				t.Fatalf("repoNameFromURL(%q) error = %v, wantErr %v", tt.cloneAddr, err, tt.wantErr)
			}

			if got != tt.expected {
				t.Errorf("repoNameFromURL(%q) = %q, want %q", tt.cloneAddr, got, tt.expected)
			}
		})
	}
}

func TestRepoOwnerFromURL(t *testing.T) {
	tests := []struct {
		name      string
		cloneAddr string
		expected  string
		wantErr   bool
	}{
		{"https with .git", "https://github.com/cterence/homelab-gitops.git", "cterence", false},
		{"uppercase owner is lowercased", "https://github.com/Sm64pc/sm64ex.git", "sm64pc", false},
		{"trailing slash", "https://github.com/cterence/homelab-gitops.git/", "cterence", false},
		{"ssh url", "ssh://git@github.com/cterence/homelab-gitops.git", "cterence", false},
		{"host only", "https://github.com", "", true},
		{"single path segment", "https://git.example.com/repo.git", "", true},
		{"empty", "", "", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := repoOwnerFromURL(tt.cloneAddr)
			if (err != nil) != tt.wantErr {
				t.Fatalf("repoOwnerFromURL(%q) error = %v, wantErr %v", tt.cloneAddr, err, tt.wantErr)
			}

			if got != tt.expected {
				t.Errorf("repoOwnerFromURL(%q) = %q, want %q", tt.cloneAddr, got, tt.expected)
			}
		})
	}
}

func TestRepoKeyIsCaseInsensitive(t *testing.T) {
	if got, want := repoKey("Terence", "Homelab-Gitops"), "terence/homelab-gitops"; got != want {
		t.Errorf("repoKey = %q, want %q", got, want)
	}
}

func TestLoadConfigPrivateTriState(t *testing.T) {
	dir := t.TempDir()

	tests := []struct {
		name      string
		yaml      string
		wantNil   bool
		wantValue bool
	}{
		{name: "unset private stays nil (unmanaged)", yaml: "defaultOwner: terence\nmirrors:\n  - clone_addr: https://github.com/foo/bar.git\n", wantNil: true},
		{name: "private true", yaml: "defaultOwner: terence\nmirrors:\n  - clone_addr: https://github.com/foo/bar.git\n    private: true\n", wantValue: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			file := filepath.Join(dir, "mirrors.yaml")
			if err := os.WriteFile(file, []byte(tt.yaml), 0o600); err != nil {
				t.Fatal(err)
			}

			cfg, err := loadConfig(file)
			if err != nil {
				t.Fatalf("loadConfig unexpected error: %v", err)
			}

			if len(cfg.Mirrors) != 1 {
				t.Fatalf("loaded %d mirrors, want 1", len(cfg.Mirrors))
			}

			got := cfg.Mirrors[0].Private
			if tt.wantNil {
				if got != nil {
					t.Errorf("Private = %v, want nil (config omission must not flip the repo)", *got)
				}

				return
			}

			if got == nil {
				t.Fatal("Private = nil, want a value")
			}

			if *got != tt.wantValue {
				t.Errorf("Private = %v, want %v", *got, tt.wantValue)
			}
		})
	}
}

func TestLoadConfigDuplicateCaseInsensitive(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "mirrors.yaml")
	yaml := "defaultOwner: terence\nmirrors:\n  - clone_addr: https://github.com/foo/bar.git\n  - clone_addr: https://github.com/Foo/Bar.git\n"

	if err := os.WriteFile(file, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := loadConfig(file); err == nil {
		t.Error("loadConfig expected duplicate error for entries differing only in case")
	}
}

func TestLoadConfigOwnerFromURL(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "mirrors.yaml")
	yaml := `ownerFromURL: true
defaultOwner: terence
mirrors:
  - clone_addr: https://github.com/sm64pc/sm64ex.git
  - clone_addr: https://github.com/cterence/homelab-gitops.git
    owner: explicit
  - clone_addr: https://git.example.com/repo.git
`

	if err := os.WriteFile(file, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := loadConfig(file)
	if err != nil {
		t.Fatalf("loadConfig unexpected error: %v", err)
	}

	want := []string{"sm64pc", "explicit", "terence"} // last entry: no owner segment, falls back to defaultOwner
	for i, w := range want {
		if got := cfg.Mirrors[i].Owner; got != w {
			t.Errorf("mirrors[%d].Owner = %q, want %q", i, got, w)
		}
	}

	yaml = `defaultOwner: terence
mirrors:
  - clone_addr: https://github.com/sm64pc/sm64ex.git
`

	if err := os.WriteFile(file, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err = loadConfig(file)
	if err != nil {
		t.Fatalf("loadConfig unexpected error: %v", err)
	}

	if got := cfg.Mirrors[0].Owner; got != "terence" {
		t.Errorf("ownerFromURL unset keeps defaultOwner, got %q", got)
	}
}

func TestLoadConfigIntervalValidation(t *testing.T) {
	dir := t.TempDir()

	tests := []struct {
		name         string
		yaml         string
		wantInterval string
		wantErr      bool
	}{
		{name: "per-mirror interval must parse as a Go duration", yaml: "defaultOwner: terence\nmirrors:\n  - clone_addr: https://github.com/foo/bar.git\n    mirror_interval: 7d\n", wantErr: true},
		{name: "per-mirror interval 1h30m is valid", yaml: "defaultOwner: terence\nmirrors:\n  - clone_addr: https://github.com/foo/bar.git\n    mirror_interval: 1h30m\n", wantInterval: "1h30m", wantErr: false},
		{name: "default interval must parse as a Go duration", yaml: "defaultOwner: terence\ndefaultMirrorInterval: 7d\nmirrors:\n  - clone_addr: https://github.com/foo/bar.git\n", wantErr: true},
		{name: "default interval 8h is valid and applied", yaml: "defaultOwner: terence\ndefaultMirrorInterval: 8h\nmirrors:\n  - clone_addr: https://github.com/foo/bar.git\n", wantInterval: "8h", wantErr: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			file := filepath.Join(dir, "mirrors.yaml")
			if err := os.WriteFile(file, []byte(tt.yaml), 0o600); err != nil {
				t.Fatal(err)
			}

			cfg, err := loadConfig(file)
			if (err != nil) != tt.wantErr {
				t.Fatalf("loadConfig error = %v, wantErr %v", err, tt.wantErr)
			}

			if tt.wantErr {
				if err != nil && !strings.Contains(err.Error(), "7d") {
					t.Errorf("error should quote the bad interval, got %q", err)
				}

				return
			}

			if got := cfg.Mirrors[0].MirrorInterval; got != tt.wantInterval {
				t.Errorf("mirrors[0].MirrorInterval = %q, want %q", got, tt.wantInterval)
			}
		})
	}
}

func TestEnsureOwner(t *testing.T) {
	tests := []struct {
		name       string
		owner      string
		userFound  bool
		orgFound   bool
		wantCreate bool
	}{
		{"existing user", "terence", true, false, false},
		{"existing org", "sm64pc", false, true, false},
		{"missing owner creates org", "morluto", false, false, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			created := false

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					found := (strings.HasSuffix(r.URL.Path, "/users/"+tt.owner) && tt.userFound) ||
						(strings.HasSuffix(r.URL.Path, "/orgs/"+tt.owner) && tt.orgFound)

					if found {
						w.WriteHeader(http.StatusOK)
					} else {
						w.WriteHeader(http.StatusNotFound)
					}

					return
				}

				if r.Method == http.MethodPost && r.URL.Path == "/api/v1/orgs" {
					var body map[string]any
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Errorf("decode request body: %v", err)
					}

					if body["username"] != tt.owner {
						t.Errorf("create org username = %v, want %q", body["username"], tt.owner)
					}

					created = true

					w.WriteHeader(http.StatusCreated)

					return
				}

				t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			}))
			defer srv.Close()

			c := newClient(srv.URL, "user", "pass")
			if err := c.ensureOwner(context.Background(), tt.owner); err != nil {
				t.Fatalf("ensureOwner unexpected error: %v", err)
			}

			if created != tt.wantCreate {
				t.Errorf("org created = %v, want %v", created, tt.wantCreate)
			}
		})
	}
}

func TestUpdateRepoPrivatePayload(t *testing.T) {
	tests := []struct {
		name       string
		private    *bool
		wantInBody bool
		wantValue  bool
	}{
		{name: "nil private omits the key so Gitea keeps its current setting", private: nil, wantInBody: false},
		{name: "explicit true is sent", private: &[]bool{true}[0], wantInBody: true, wantValue: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var gotBody map[string]any

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPatch {
					t.Errorf("method = %s, want PATCH", r.Method)
				}

				if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
					t.Errorf("decode request body: %v", err)
				}

				w.WriteHeader(http.StatusOK)
			}))
			defer srv.Close()

			c := newClient(srv.URL, "user", "pass")
			m := Mirror{Owner: "terence", Name: "foo", MirrorInterval: "8h", Private: tt.private}

			if err := c.updateRepo(context.Background(), m); err != nil {
				t.Fatalf("updateRepo unexpected error: %v", err)
			}

			_, inBody := gotBody["private"]
			if inBody != tt.wantInBody {
				t.Errorf("payload private present = %v, want %v", inBody, tt.wantInBody)
			}

			if tt.wantInBody && gotBody["private"] != tt.wantValue {
				t.Errorf("payload private = %v, want %v", gotBody["private"], tt.wantValue)
			}
		})
	}
}

// fakeRepo is one repo in the fake Gitea state.
type fakeRepo struct {
	owner    string
	name     string
	mirror   bool
	private  bool
	interval string
}

func (f fakeRepo) api() repo {
	var r repo

	r.Name = f.name
	r.Mirror = f.mirror
	r.Private = f.private
	r.MirrorInterval = f.interval
	r.Owner.Name = f.owner

	return r
}

func (f fakeRepo) key() string {
	return f.owner + "/" + f.name
}

// fakeGitea implements enough of the Gitea API for reconcile.
type fakeGitea struct {
	srv   *httptest.Server
	state map[string]fakeRepo
}

func newFakeGitea(t *testing.T, start []fakeRepo) *fakeGitea {
	t.Helper()

	g := &fakeGitea{state: map[string]fakeRepo{}}
	for _, r := range start {
		g.state[r.key()] = r
	}

	g.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rest := strings.TrimPrefix(r.URL.Path, "/api/v1/")

		switch parts := strings.Split(rest, "/"); {
		case r.Method == http.MethodGet && len(parts) == 2 && parts[0] == "repos" && parts[1] == "search":
			owner := r.URL.Query().Get("owner")

			var data []repo

			for _, fr := range g.state {
				if fr.owner == owner {
					data = append(data, fr.api())
				}
			}

			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(struct {
				Data []repo `json:"data"`
			}{Data: data})

		case r.Method == http.MethodPost && len(parts) == 2 && parts[0] == "repos" && parts[1] == "migrate":
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode migrate body: %v", err)
			}

			if body["mirror"] != true {
				t.Errorf("migrate body mirror = %v, want true", body["mirror"])
			}

			fr := fakeRepo{
				owner:    body["repo_owner"].(string),
				name:     body["repo_name"].(string),
				mirror:   true,
				interval: body["mirror_interval"].(string),
			}
			if priv, ok := body["private"].(bool); ok {
				fr.private = priv
			}

			g.state[fr.key()] = fr

			w.WriteHeader(http.StatusCreated)

		case len(parts) == 3 && parts[0] == "repos":
			owner, name := parts[1], parts[2]
			key := owner + "/" + name

			fr, exists := g.state[key]

			switch r.Method {
			case http.MethodGet:
				if !exists {
					w.WriteHeader(http.StatusNotFound)
					return
				}

				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(fr.api())

			case http.MethodPatch:
				if !exists {
					t.Errorf("patch of missing repo %s", key)
					w.WriteHeader(http.StatusNotFound)

					return
				}

				var body map[string]any
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Errorf("decode patch body: %v", err)
				}

				if priv, ok := body["private"].(bool); ok {
					fr.private = priv
				}

				if iv, ok := body["mirror_interval"].(string); ok {
					fr.interval = iv
				}

				g.state[key] = fr

				w.WriteHeader(http.StatusOK)

			case http.MethodDelete:
				delete(g.state, key)
				w.WriteHeader(http.StatusNoContent)

			default:
				t.Errorf("unexpected method: %s %s", r.Method, r.URL.Path)
			}

		case r.Method == http.MethodGet && len(parts) == 2 && parts[0] == "users":
			w.WriteHeader(http.StatusOK)

		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))

	return g
}

func (g *fakeGitea) sorted() []fakeRepo {
	var out []fakeRepo
	for _, fr := range g.state {
		out = append(out, fr)
	}

	slices.SortFunc(out, func(a, b fakeRepo) int {
		return strings.Compare(a.key(), b.key())
	})

	return out
}

func TestReconcile(t *testing.T) {
	tests := []struct {
		name  string
		yaml  string
		start []fakeRepo
		want  []fakeRepo
	}{
		{
			name: "extra mirror is pruned",
			yaml: "mirrors:\n  - owner: terence\n    name: keep\n    clone_addr: https://github.com/foo/keep.git\n",
			start: []fakeRepo{
				{owner: "terence", name: "keep", mirror: true, interval: "8h0m0s"},
				{owner: "terence", name: "extra", mirror: true, interval: "8h0m0s"},
			},
			want: []fakeRepo{
				{owner: "terence", name: "keep", mirror: true, interval: "8h0m0s"},
			},
		},
		{
			name: "non-mirror repo is kept",
			yaml: "mirrors:\n  - owner: terence\n    name: keep\n    clone_addr: https://github.com/foo/keep.git\n",
			start: []fakeRepo{
				{owner: "terence", name: "keep", mirror: true, interval: "8h0m0s"},
				{owner: "terence", name: "native", mirror: false, private: true},
			},
			want: []fakeRepo{
				{owner: "terence", name: "keep", mirror: true, interval: "8h0m0s"},
				{owner: "terence", name: "native", mirror: false, private: true},
			},
		},
		{
			name: "missing mirror is created",
			yaml: "mirrors:\n  - owner: terence\n    name: new\n    clone_addr: https://github.com/foo/new.git\n    mirror_interval: 1h\n    private: true\n",
			start: []fakeRepo{
				{owner: "terence", name: "other", mirror: true, interval: "1h"},
			},
			want: []fakeRepo{
				{owner: "terence", name: "new", mirror: true, private: true, interval: "1h"},
			},
		},
		{
			name: "drifted mirror interval is patched",
			yaml: "mirrors:\n  - owner: terence\n    name: drift\n    clone_addr: https://github.com/foo/drift.git\n    mirror_interval: 30m\n",
			start: []fakeRepo{
				{owner: "terence", name: "drift", mirror: true, interval: "8h0m0s"},
			},
			want: []fakeRepo{
				{owner: "terence", name: "drift", mirror: true, interval: "30m"},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := newFakeGitea(t, tt.start)
			defer g.srv.Close()

			file := filepath.Join(t.TempDir(), "mirrors.yaml")
			if err := os.WriteFile(file, []byte(tt.yaml), 0o600); err != nil {
				t.Fatal(err)
			}

			opts := options{mirrors: file, prune: true, giteaURL: g.srv.URL, user: "user", pass: "pass"}
			if err := reconcile(context.Background(), opts); err != nil {
				t.Fatalf("reconcile unexpected error: %v", err)
			}

			if got, want := g.sorted(), tt.want; !slices.EqualFunc(got, want, func(a, b fakeRepo) bool {
				return a == b
			}) {
				t.Errorf("final repos = %v, want %v", got, want)
			}
		})
	}
}

func TestNeedsUpdate(t *testing.T) {
	yes, no := true, false

	tests := []struct {
		name string
		m    Mirror
		r    *repo
		want bool
	}{
		{name: "same interval in different forms needs no patch", m: Mirror{MirrorInterval: "8h"}, r: &repo{MirrorInterval: "8h0m0s"}, want: false},
		{name: "different interval is patched", m: Mirror{MirrorInterval: "1h"}, r: &repo{MirrorInterval: "8h0m0s"}, want: true},
		{name: "private drift is patched", m: Mirror{MirrorInterval: "8h", Private: &yes}, r: &repo{MirrorInterval: "8h0m0s"}, want: true},
		{name: "matching private needs no patch", m: Mirror{MirrorInterval: "8h", Private: &no}, r: &repo{MirrorInterval: "8h0m0s"}, want: false},
		{name: "unparsable current interval is renormalised", m: Mirror{MirrorInterval: "8h"}, r: &repo{MirrorInterval: "unknown"}, want: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := needsUpdate(tt.m, tt.r); got != tt.want {
				t.Errorf("needsUpdate() = %v, want %v", got, tt.want)
			}
		})
	}
}
