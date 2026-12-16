// gitea-mirror-sync reconciles a declarative list of git mirrors against a
// running Gitea instance. It creates missing mirrors, updates settings on
// existing ones, and prunes mirrors that are no longer in the config.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"strings"
	"time"

	cli "github.com/urfave/cli/v3"
	"go.yaml.in/yaml/v3"
)

// Config is the YAML document mounted into the reconciler.
type Config struct {
	DefaultOwner          string   `yaml:"defaultOwner"`
	DefaultMirrorInterval string   `yaml:"defaultMirrorInterval"`
	OwnerFromURL          bool     `yaml:"ownerFromURL"`
	Mirrors               []Mirror `yaml:"mirrors"`
}

// Mirror is a single desired mirror entry. Only CloneAddr is required;
// Owner, Name and the rest fall back to Config defaults or are derived
// from the clone URL. Private is tri-state: nil leaves the repo's
// visibility untouched on update (Gitea's default on create).
type Mirror struct {
	Owner          string `yaml:"owner"           json:"owner"`
	Name           string `yaml:"name"            json:"name"`
	CloneAddr      string `yaml:"clone_addr"      json:"clone_addr"`
	MirrorInterval string `yaml:"mirror_interval" json:"mirror_interval,omitempty"`
	Private        *bool  `yaml:"private"          json:"private,omitempty"`
	Wiki           bool   `yaml:"wiki"            json:"wiki"`
}

// repoKey identifies a mirror case-insensitively; Gitea repo lookup is
// case-insensitive while search results use the stored casing.
func repoKey(owner, name string) string {
	return strings.ToLower(owner + "/" + name)
}

// repo is the subset of Gitea's repository response that we use.
type repo struct {
	Name           string `json:"name"`
	Mirror         bool   `json:"mirror"`
	Private        bool   `json:"private"`
	MirrorInterval string `json:"mirror_interval"`
	Owner          struct {
		Name string `json:"login"`
	} `json:"owner"`
}

type client struct {
	baseURL string
	user    string
	pass    string
	http    *http.Client
}

func newClient(baseURL, user, pass string) *client {
	return &client{
		baseURL: strings.TrimRight(baseURL, "/"),
		user:    user,
		pass:    pass,
		http:    &http.Client{Timeout: 30 * time.Second},
	}
}

func (c *client) do(ctx context.Context, method, path string, body any) (*http.Response, error) {
	var r io.Reader

	if body != nil {
		buf, err := json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("marshal body: %w", err)
		}

		r = bytes.NewReader(buf)
	}

	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, r)
	if err != nil {
		return nil, err
	}

	req.SetBasicAuth(c.user, c.pass)

	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	req.Header.Set("Accept", "application/json")

	return c.http.Do(req)
}

// getRepo returns the repo if it exists, nil on 404.
func (c *client) getRepo(ctx context.Context, owner, name string) (result *repo, err error) {
	resp, err := c.do(ctx, http.MethodGet, fmt.Sprintf("/api/v1/repos/%s/%s", owner, name), nil)
	if err != nil {
		return nil, err
	}
	defer func() {
		if cerr := resp.Body.Close(); cerr != nil && err == nil {
			err = cerr
		}
	}()

	switch resp.StatusCode {
	case http.StatusNotFound:
		return nil, nil
	case http.StatusOK:
		var r repo
		if err := json.NewDecoder(resp.Body).Decode(&r); err != nil {
			return nil, fmt.Errorf("decode repo: %w", err)
		}

		return &r, nil
	default:
		return nil, fmt.Errorf("GET repo: %s", bodyText(resp))
	}
}

// migrate creates a new mirror via /repos/migrate.
func (c *client) migrate(ctx context.Context, m Mirror) (err error) {
	payload := map[string]any{
		"clone_addr":      m.CloneAddr,
		"repo_owner":      m.Owner,
		"repo_name":       m.Name,
		"mirror":          true,
		"mirror_interval": m.MirrorInterval,
		"wiki":            m.Wiki,
	}
	if m.Private != nil {
		payload["private"] = *m.Private
	}

	resp, err := c.do(ctx, http.MethodPost, "/api/v1/repos/migrate", payload)
	if err != nil {
		return err
	}
	defer func() {
		if cerr := resp.Body.Close(); cerr != nil && err == nil {
			err = cerr
		}
	}()

	if resp.StatusCode >= 400 {
		return fmt.Errorf("migrate %s/%s: %s", m.Owner, m.Name, bodyText(resp))
	}

	return nil
}

// ensureOwner checks that owner exists as a Gitea user or org so migrate can
// target it; creates an org when it matches neither.
func (c *client) ensureOwner(ctx context.Context, owner string) (err error) {
	for _, endpoint := range []string{"users", "orgs"} {
		resp, err := c.do(ctx, http.MethodGet, fmt.Sprintf("/api/v1/%s/%s", endpoint, owner), nil)
		if err != nil {
			return err
		}

		code := resp.StatusCode
		_ = resp.Body.Close()

		if code == http.StatusOK {
			return nil
		}

		if code != http.StatusNotFound {
			return fmt.Errorf("checking owner %s: %s", owner, resp.Status)
		}
	}

	resp, err := c.do(ctx, http.MethodPost, "/api/v1/orgs", map[string]any{"username": owner})
	if err != nil {
		return err
	}
	defer func() {
		if cerr := resp.Body.Close(); cerr != nil && err == nil {
			err = cerr
		}
	}()

	if resp.StatusCode >= 400 {
		return fmt.Errorf("create org %s: %s", owner, bodyText(resp))
	}

	fmt.Printf("created org %s\n", owner)

	return nil
}

// needsUpdate reports whether an existing mirror's settings drift from the
// config. loadConfig always sets MirrorInterval, so it is always enforced.
// Patching an unchanged mirror_interval is not free: Gitea reschedules
// the next pull from now, so a cron shorter than the interval would postpone
// every sync instead of letting it run.
func needsUpdate(m Mirror, r *repo) bool {
	if m.Private != nil && *m.Private != r.Private {
		return true
	}

	return !sameInterval(r.MirrorInterval, m.MirrorInterval)
}

// sameInterval compares Gitea's duration form ("8h0m0s") with the config's
// ("8h"). An unparsable pair counts as different so the patch renormalises it.
func sameInterval(current, desired string) bool {
	cur, err := time.ParseDuration(current)
	if err != nil {
		return false
	}

	des, err := time.ParseDuration(desired)
	if err != nil {
		return false
	}

	return cur == des
}

// updateRepo patches mirror_interval / private on an existing mirror.
// Private is only sent when the config sets it, so an omitted key can no
// longer flip a private repo to public.
func (c *client) updateRepo(ctx context.Context, m Mirror) (err error) {
	payload := map[string]any{
		"mirror_interval": m.MirrorInterval,
	}
	if m.Private != nil {
		payload["private"] = *m.Private
	}

	resp, err := c.do(ctx, http.MethodPatch, fmt.Sprintf("/api/v1/repos/%s/%s", m.Owner, m.Name), payload)
	if err != nil {
		return err
	}
	defer func() {
		if cerr := resp.Body.Close(); cerr != nil && err == nil {
			err = cerr
		}
	}()

	if resp.StatusCode >= 400 {
		return fmt.Errorf("patch %s/%s: %s", m.Owner, m.Name, bodyText(resp))
	}

	return nil
}

// searchPage fetches a single page of repos from the search API.
func (c *client) searchPage(ctx context.Context, owner string, page int) (repos []repo, hasMore bool, err error) {
	path := fmt.Sprintf("/api/v1/repos/search?owner=%s&limit=50&page=%d", url.QueryEscape(owner), page)

	resp, err := c.do(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, false, err
	}
	defer func() {
		if cerr := resp.Body.Close(); cerr != nil && err == nil {
			err = cerr
		}
	}()

	if resp.StatusCode >= 400 {
		return nil, false, fmt.Errorf("search repos for %s: %s", owner, resp.Status)
	}

	var pageResp struct {
		Data []repo `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&pageResp); err != nil {
		return nil, false, fmt.Errorf("decode search: %w", err)
	}

	return pageResp.Data, len(pageResp.Data) >= 50, nil
}

// listRepos returns all repos owned by owner that the token can see.
func (c *client) listRepos(ctx context.Context, owner string) ([]repo, error) {
	var out []repo

	page := 1
	for {
		repos, hasMore, err := c.searchPage(ctx, owner, page)
		if err != nil {
			return nil, err
		}

		out = append(out, repos...)

		if !hasMore {
			break
		}

		page++
	}

	// /repos/search returns matches across all owners when owner filter is
	// applied loosely; filter client-side to be safe.
	var filtered []repo

	for _, r := range out {
		if strings.EqualFold(r.Owner.Name, owner) {
			filtered = append(filtered, r)
		}
	}

	return filtered, nil
}

func (c *client) deleteRepo(ctx context.Context, owner, name string) (err error) {
	resp, err := c.do(ctx, http.MethodDelete, fmt.Sprintf("/api/v1/repos/%s/%s", owner, name), nil)
	if err != nil {
		return err
	}
	defer func() {
		if cerr := resp.Body.Close(); cerr != nil && err == nil {
			err = cerr
		}
	}()

	if resp.StatusCode >= 400 && resp.StatusCode != http.StatusNotFound {
		return fmt.Errorf("delete %s/%s: %s", owner, name, bodyText(resp))
	}

	return nil
}

func bodyText(resp *http.Response) string {
	b, _ := io.ReadAll(resp.Body)
	return resp.Status + ": " + string(b)
}

// repoNameFromURL derives a mirror name from a clone URL by taking the last
// path segment and stripping a trailing ".git". For example
// "https://github.com/cterence/homelab-gitops.git" -> "homelab-gitops".
func repoNameFromURL(cloneAddr string) (string, error) {
	u, err := url.Parse(cloneAddr)
	if err != nil {
		return "", fmt.Errorf("parse clone_addr %q: %w", cloneAddr, err)
	}

	name := strings.TrimSuffix(path.Base(u.Path), ".git")
	if name == "" || name == "." || name == "/" || name == ".git" {
		return "", fmt.Errorf("could not derive repo name from %q", cloneAddr)
	}

	return name, nil
}

// repoOwnerFromURL derives a mirror owner from the clone URL's owner path
// segment, lowercased because Gitea org names disallow uppercase. For
// example "https://github.com/Sm64pc/sm64ex.git" -> "sm64pc".
func repoOwnerFromURL(cloneAddr string) (string, error) {
	u, err := url.Parse(cloneAddr)
	if err != nil {
		return "", fmt.Errorf("parse clone_addr %q: %w", cloneAddr, err)
	}

	owner := strings.ToLower(strings.TrimPrefix(path.Dir(strings.TrimSuffix(u.Path, "/")), "/"))
	if owner == "" || owner == "." || owner == ".." || owner == ".git" {
		return "", fmt.Errorf("could not derive owner from %q", cloneAddr)
	}

	return owner, nil
}

func loadConfig(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}

	var cfg Config
	if err := yaml.Unmarshal(b, &cfg); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}

	if cfg.DefaultMirrorInterval == "" {
		cfg.DefaultMirrorInterval = "8h"
	}

	if _, err := time.ParseDuration(cfg.DefaultMirrorInterval); err != nil {
		return nil, fmt.Errorf("invalid defaultMirrorInterval %q: %w", cfg.DefaultMirrorInterval, err)
	}

	seen := map[string]bool{}

	for i := range cfg.Mirrors {
		m := &cfg.Mirrors[i]
		if m.CloneAddr == "" {
			return nil, fmt.Errorf("entry %d: clone_addr is required", i)
		}

		if m.Name == "" {
			name, err := repoNameFromURL(m.CloneAddr)
			if err != nil {
				return nil, fmt.Errorf("entry %d: %w", i, err)
			}

			m.Name = name
		}

		if m.Owner == "" {
			if cfg.OwnerFromURL {
				owner, err := repoOwnerFromURL(m.CloneAddr)
				if err == nil {
					m.Owner = owner
				}
			}

			if m.Owner == "" {
				if cfg.DefaultOwner == "" {
					return nil, fmt.Errorf("entry %d: owner is required (set defaultOwner or owner)", i)
				}

				m.Owner = cfg.DefaultOwner
			}
		}

		if m.MirrorInterval != "" {
			if _, err := time.ParseDuration(m.MirrorInterval); err != nil {
				return nil, fmt.Errorf("entry %d: invalid mirror_interval %q: %w", i, m.MirrorInterval, err)
			}
		} else {
			m.MirrorInterval = cfg.DefaultMirrorInterval
		}

		key := repoKey(m.Owner, m.Name)
		if seen[key] {
			return nil, fmt.Errorf("duplicate mirror %s", key)
		}

		seen[key] = true
	}

	return &cfg, nil
}

type options struct {
	mirrors  string
	dryRun   bool
	prune    bool
	giteaURL string
	user     string
	pass     string
}

func main() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	if err := run(ctx, os.Args); err != nil {
		fmt.Fprintf(os.Stderr, "gitea-mirror-sync: %v\n", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	var opts options

	cmd := &cli.Command{
		Name:  "gitea-mirror-sync",
		Usage: "reconcile Gitea mirror repos from a mirrors file",
		Flags: []cli.Flag{
			&cli.StringFlag{Name: "mirrors", Value: "/etc/mirrors/mirrors.yaml", Destination: &opts.mirrors, Usage: "path to the mirrors config file"},
			&cli.BoolFlag{Name: "dry-run", Sources: cli.NewValueSourceChain(cli.EnvVar("DRY_RUN")), Destination: &opts.dryRun, Usage: "log planned changes only, create or delete nothing"},
			&cli.BoolFlag{Name: "prune", Value: true, Sources: cli.NewValueSourceChain(cli.EnvVar("PRUNE")), Destination: &opts.prune, Usage: "delete Gitea repos that are no longer mirrored"},
			&cli.StringFlag{Name: "gitea-url", Sources: cli.NewValueSourceChain(cli.EnvVar("GITEA_URL")), Destination: &opts.giteaURL, Usage: "Gitea API base URL"},
			&cli.StringFlag{Name: "user", Sources: cli.NewValueSourceChain(cli.EnvVar("GITEA_USER")), Destination: &opts.user, Usage: "Gitea API user"},
			&cli.StringFlag{Name: "pass", Sources: cli.NewValueSourceChain(cli.EnvVar("GITEA_PASS")), Destination: &opts.pass, Usage: "Gitea API password"},
		},
		Action: func(ctx context.Context, _ *cli.Command) error {
			return reconcile(ctx, opts)
		},
	}

	return cmd.Run(ctx, args)
}

// reconcile is the command body: everything after flag parsing.
func reconcile(ctx context.Context, opts options) error {
	cfg, err := loadConfig(opts.mirrors)
	if err != nil {
		return err
	}

	fmt.Printf("loaded %d mirror(s) from %s\n", len(cfg.Mirrors), opts.mirrors)

	c := newClient(opts.giteaURL, opts.user, opts.pass)

	// Reconcile desired state.
	desired := map[string]bool{}

	for _, m := range cfg.Mirrors {
		key := repoKey(m.Owner, m.Name)
		desired[key] = true

		r, err := c.getRepo(ctx, m.Owner, m.Name)
		if err != nil {
			return fmt.Errorf("checking %s: %w", key, err)
		}

		switch {
		case r == nil:
			fmt.Printf("create mirror %s <- %s\n", key, m.CloneAddr)

			if !opts.dryRun {
				if err := c.ensureOwner(ctx, m.Owner); err != nil {
					return err
				}

				if err := c.migrate(ctx, m); err != nil {
					return err
				}
			}
		case !r.Mirror:
			// A name conflict must stop the reconcile before the prune
			// phase: continuing would delete the old mirror while its
			// replacement was never created.
			return fmt.Errorf("%s exists but is not a mirror; refusing to convert it", key)
		default:
			if !needsUpdate(m, r) {
				continue
			}

			fmt.Printf("update mirror %s (mirror_interval=%s private=%v)\n", key, m.MirrorInterval, m.Private)

			if !opts.dryRun {
				if err := c.updateRepo(ctx, m); err != nil {
					return err
				}
			}
		}
	}

	// Prune mirrors in any managed owner that are no longer desired.
	if !opts.prune {
		fmt.Println("prune disabled; skipping cleanup")
		return nil
	}

	owners := map[string]bool{}
	for _, m := range cfg.Mirrors {
		owners[m.Owner] = true
	}

	for owner := range owners {
		repos, err := c.listRepos(ctx, owner)
		if err != nil {
			return fmt.Errorf("listing repos for %s: %w", owner, err)
		}

		for _, r := range repos {
			key := repoKey(r.Owner.Name, r.Name)
			if !r.Mirror {
				continue // never touch non-mirror repos
			}

			if desired[key] {
				continue
			}

			fmt.Printf("prune mirror %s\n", key)

			if !opts.dryRun {
				if err := c.deleteRepo(ctx, r.Owner.Name, r.Name); err != nil {
					return err
				}
			}
		}
	}

	return nil
}
