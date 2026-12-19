package main

import (
	"context"
	"crypto/subtle"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"
)

type server struct {
	store    *Store
	hc       *http.Client
	token    string
	jfURL    string // --jellyfin-url, wins over the saved one
	koitoURL string // --koito-url, wins over the saved one
	limiter  loginLimiter
}

// maxLoginFailures is the number of failed logins allowed per client per minute.
const maxLoginFailures = 10

// poolWorkers bounds the concurrent Jellyfin lookups of one pool pull.
const poolWorkers = 8

// maxPoolPull caps how many chart tracks one pull asks the stats source for.
const maxPoolPull = 500

// settingsGroups maps a disconnect target to the stored keys it clears.
var settingsGroups = map[string][]string{
	"jellyfin": {"jellyfin_url", "jellyfin_token", "jellyfin_user_id", "jellyfin_user_name"},
	"koito":    {"koito_url", "koito_key"},
	"lastfm":   {"lastfm_user", "lastfm_key"},
}

func (s *server) routes() *http.ServeMux {
	api := http.NewServeMux()

	api.HandleFunc("GET /me", s.handleMe)
	api.HandleFunc("GET /settings", s.handleGetSettings)
	api.HandleFunc("GET /mappings", s.handleMappings)
	api.HandleFunc("DELETE /mappings", s.handleDeleteMapping)
	api.HandleFunc("POST /settings", s.handleSaveSettings)
	api.HandleFunc("DELETE /settings/{key}", s.handleDeleteSettings)
	api.HandleFunc("POST /jellyfin/login", s.handleJellyfinLogin)
	api.HandleFunc("POST /jellyfin/quickconnect", s.handleQuickConnectStart)
	api.HandleFunc("POST /jellyfin/quickconnect/connect", s.handleQuickConnectPoll)
	api.HandleFunc("GET /jellyfin/search", s.handleJellyfinSearch)
	api.HandleFunc("GET /lists", s.handleGetLists)
	api.HandleFunc("POST /lists", s.handleCreateList)
	api.HandleFunc("DELETE /lists/{id}", s.handleDeleteList)
	api.HandleFunc("GET /lists/{id}/songs", s.handleGetSongs)
	api.HandleFunc("POST /lists/{id}/songs", s.handleAddSong)
	api.HandleFunc("DELETE /lists/{id}/songs/{sid}", s.handleRemoveSong)
	api.HandleFunc("PUT /lists/{id}/songs/{sid}", s.handleRematchSong)
	api.HandleFunc("POST /lists/{id}/pool", s.handleBuildPool)
	api.HandleFunc("GET /lists/{id}/unmatched", s.handleUnmatched)
	api.HandleFunc("DELETE /lists/{id}/unmatched/{uid}", s.handleDismissUnmatched)
	api.HandleFunc("GET /lists/{id}/match", s.handleNextMatch)
	api.HandleFunc("POST /lists/{id}/match", s.handleRecordMatch)
	api.HandleFunc("POST /lists/{id}/undo", s.handleUndo)
	api.HandleFunc("POST /lists/{id}/reset", s.handleReset)
	api.HandleFunc("POST /lists/{id}/finish", s.handleFinish)
	api.HandleFunc("GET /lists/{id}/export.csv", s.handleExport)
	api.HandleFunc("GET /audio/{sid}", s.handleAudio)
	api.HandleFunc("GET /art/{sid}", s.handleArt)

	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("POST /api/login", s.handleLogin)
	mux.HandleFunc("POST /api/logout", s.handleLogout)
	mux.Handle("/api/", http.StripPrefix("/api", s.auth(api)))

	return mux
}

// loginLimiter caps failed logins per client so the single token cannot be
// brute forced from inside the tailnet.
type loginLimiter struct {
	mu       sync.Mutex
	failures map[string]int
	window   time.Time
}

func (l *loginLimiter) allow(ip string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.rotate()

	return l.failures[ip] < maxLoginFailures
}

func (l *loginLimiter) fail(ip string) {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.rotate()

	if l.failures == nil {
		l.failures = map[string]int{}
	}

	l.failures[ip]++
}

// rotate starts a fresh window once the current one is spent. Callers hold mu.
func (l *loginLimiter) rotate() {
	if time.Since(l.window) > time.Minute {
		l.failures = map[string]int{}
		l.window = time.Now()
	}
}

func (s *server) auth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := r.Cookie("toplist_token")
		if err != nil || subtle.ConstantTimeCompare([]byte(c.Value), []byte(s.token)) != 1 {
			writeError(w, http.StatusUnauthorized, "unauthorized")

			return
		}

		next.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)

	if err := json.NewEncoder(w).Encode(v); err != nil {
		slog.Error("encoding response", "err", err)
	}
}

func writeError(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

// listOrFail loads a list, writing the HTTP error when it does not exist.
func (s *server) listOrFail(w http.ResponseWriter, r *http.Request, id int64) (*List, bool) {
	l, err := s.store.List(r.Context(), id)
	if errors.Is(err, ErrNotFound) {
		writeError(w, http.StatusNotFound, "list not found")

		return nil, false
	}

	if err != nil {
		writeError(w, http.StatusInternalServerError, "reading list")

		return nil, false
	}

	return l, true
}

func readJSON(r *http.Request, v any) error {
	defer func() { _ = r.Body.Close() }()

	return json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(v)
}

func pathID(r *http.Request, name string) (int64, error) {
	id, err := strconv.ParseInt(r.PathValue(name), 10, 64)
	if err != nil || id < 1 {
		return 0, errors.New("bad id")
	}

	return id, nil
}

func listOut(l List) map[string]any {
	return map[string]any{
		"id": l.ID, "name": l.Name, "source": l.Source,
		"top_n": l.TopN, "pool_size": l.PoolSize, "status": l.Status,
		"stable_streak": l.StableStreak, "stable_limit": stableLimit,
		"songs": l.SongCount, "matches": l.MatchCount,
	}
}

func songOut(g Song) map[string]any {
	return map[string]any{
		"id": g.ID, "title": g.Title, "artist": g.Artist, "album": g.Album,
		"year": g.Year, "duration_ms": g.DurationMS, "play_count": g.PlayCount,
		"track": g.TrackNumber, "disc": g.DiscNumber,
		"rating": g.Rating, "matches": g.Matches, "wins": g.Wins, "losses": g.Losses,
		"art": "/api/art/" + strconv.FormatInt(g.ID, 10),
	}
}

func (s *server) handleLogin(w http.ResponseWriter, r *http.Request) {
	ip := clientIP(r)
	if !s.limiter.allow(ip) {
		writeError(w, http.StatusTooManyRequests, "too many attempts, wait a minute")

		return
	}

	var body struct{ Token string }
	if err := readJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "bad request")

		return
	}

	if subtle.ConstantTimeCompare([]byte(body.Token), []byte(s.token)) != 1 {
		s.limiter.fail(ip)
		writeError(w, http.StatusUnauthorized, "wrong token")

		return
	}

	http.SetCookie(w, &http.Cookie{
		Name: "toplist_token", Value: s.token, Path: "/",
		MaxAge: 31536000, HttpOnly: true, Secure: isTLS(r), SameSite: http.SameSiteLaxMode,
	})
	w.WriteHeader(http.StatusNoContent)
}

// handleLogout expires the session cookie. The cookie is HttpOnly, so only the
// server can clear it.
func (s *server) handleLogout(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name: "toplist_token", Value: "", Path: "/",
		MaxAge: -1, HttpOnly: true, Secure: isTLS(r), SameSite: http.SameSiteLaxMode,
	})
	w.WriteHeader(http.StatusNoContent)
}

// isTLS reports whether the browser reached us over https, directly or
// through the ingress.
func isTLS(r *http.Request) bool {
	return r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https"
}

func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}

	return host
}

// contentDisposition builds an attachment header that survives quotes and
// non-ASCII names: an ASCII fallback plus the RFC 5987 form.
func contentDisposition(name string) string {
	fallback := strings.Map(func(r rune) rune {
		if r < 0x20 || r > 0x7e || r == '"' || r == '\\' {
			return '_'
		}

		return r
	}, name)

	return `attachment; filename="` + fallback + `"; filename*=UTF-8''` + url.PathEscape(name)
}

func (s *server) handleMe(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) handleGetSettings(w http.ResponseWriter, r *http.Request) {
	m, err := s.store.Settings(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "reading settings")

		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"jellyfin": map[string]any{
			"url":    configureURL(s.jfURL, m["jellyfin_url"]),
			"user":   m["jellyfin_user_name"],
			"locked": s.jfURL != "",
		},
		"koito": map[string]any{
			"url":     configureURL(s.koitoURL, m["koito_url"]),
			"key_set": m["koito_key"] != "",
			"locked":  s.koitoURL != "",
		},
		"lastfm": map[string]any{"user": m["lastfm_user"], "key_set": m["lastfm_key"] != ""},
	})
}

func (s *server) handleSaveSettings(w http.ResponseWriter, r *http.Request) {
	var body struct {
		KoitoURL   string `json:"koito_url"`
		KoitoKey   string `json:"koito_key"`
		LastfmUser string `json:"lastfm_user"`
		LastfmKey  string `json:"lastfm_key"`
	}
	if err := readJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "bad request")

		return
	}

	ctx := r.Context()
	if body.KoitoURL != "" {
		if err := s.store.SetSetting(ctx, "koito_url", strings.TrimSuffix(body.KoitoURL, "/")); err != nil {
			writeError(w, http.StatusInternalServerError, "saving koito url")

			return
		}
	}

	if body.KoitoKey != "" {
		if err := s.store.SetSetting(ctx, "koito_key", body.KoitoKey); err != nil {
			writeError(w, http.StatusInternalServerError, "saving koito key")

			return
		}
	}

	if body.LastfmUser != "" {
		if err := s.store.SetSetting(ctx, "lastfm_user", body.LastfmUser); err != nil {
			writeError(w, http.StatusInternalServerError, "saving lastfm user")

			return
		}
	}

	if body.LastfmKey != "" {
		if err := s.store.SetSetting(ctx, "lastfm_key", body.LastfmKey); err != nil {
			writeError(w, http.StatusInternalServerError, "saving lastfm key")

			return
		}
	}

	w.WriteHeader(http.StatusNoContent)
}

func (s *server) handleDeleteSettings(w http.ResponseWriter, r *http.Request) {
	keys, ok := settingsGroups[r.PathValue("key")]
	if !ok {
		writeError(w, http.StatusBadRequest, "unknown settings group")

		return
	}

	if err := s.store.DeleteSettings(r.Context(), keys); err != nil {
		writeError(w, http.StatusInternalServerError, "clearing settings")

		return
	}

	w.WriteHeader(http.StatusNoContent)
}

func (s *server) handleJellyfinLogin(w http.ResponseWriter, r *http.Request) {
	var body struct{ URL, Username, Password string }
	if err := readJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "bad request")

		return
	}

	body.URL = configureURL(s.jfURL, strings.TrimSuffix(body.URL, "/"))

	jf := &jfClient{base: body.URL, hc: s.hc}

	token, userID, userName, err := jf.login(r.Context(), body.URL, body.Username, body.Password)
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())

		return
	}

	if err := s.saveJellyfin(r.Context(), body.URL, token, userID, userName); err != nil {
		writeError(w, http.StatusInternalServerError, "saving jellyfin settings")

		return
	}

	writeJSON(w, http.StatusOK, map[string]string{"user": userName})
}

// saveJellyfin stores what a login produced: the token and who it belongs to.
// The password is never kept.
func (s *server) saveJellyfin(ctx context.Context, url, token, userID, userName string) error {
	for k, v := range map[string]string{
		"jellyfin_url": url, "jellyfin_token": token,
		"jellyfin_user_id": userID, "jellyfin_user_name": userName,
	} {
		if err := s.store.SetSetting(ctx, k, v); err != nil {
			return err
		}
	}

	return nil
}

// handleQuickConnectStart returns the code the user types into Jellyfin, so
// the password never reaches this server.
func (s *server) handleQuickConnectStart(w http.ResponseWriter, r *http.Request) {
	var body struct{ URL string }
	if err := readJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "bad request")

		return
	}

	body.URL = configureURL(s.jfURL, strings.TrimSuffix(body.URL, "/"))
	if body.URL == "" {
		writeError(w, http.StatusBadRequest, "server url is required")

		return
	}

	code, secret, err := (&jfClient{base: body.URL, hc: s.hc}).quickConnectStart(r.Context())
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())

		return
	}

	writeJSON(w, http.StatusOK, map[string]string{"code": code, "secret": secret})
}

// handleQuickConnectPoll answers 202 until the code is approved, then logs in.
func (s *server) handleQuickConnectPoll(w http.ResponseWriter, r *http.Request) {
	var body struct{ URL, Secret string }
	if err := readJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "bad request")

		return
	}

	body.URL = configureURL(s.jfURL, strings.TrimSuffix(body.URL, "/"))

	jf := &jfClient{base: body.URL, hc: s.hc}

	approved, err := jf.quickConnectApproved(r.Context(), body.Secret)
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())

		return
	}

	if !approved {
		writeJSON(w, http.StatusAccepted, map[string]any{"approved": false})

		return
	}

	token, userID, userName, err := jf.quickConnectLogin(r.Context(), body.Secret)
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())

		return
	}

	if err := s.saveJellyfin(r.Context(), body.URL, token, userID, userName); err != nil {
		writeError(w, http.StatusInternalServerError, "saving jellyfin settings")

		return
	}

	writeJSON(w, http.StatusOK, map[string]any{"approved": true, "user": userName})
}

func (s *server) handleJellyfinSearch(w http.ResponseWriter, r *http.Request) {
	jf, err := s.jellyfin(r.Context())
	if err != nil {
		writeError(w, http.StatusPreconditionFailed, err.Error())

		return
	}

	items, err := jf.searchTracks(r.Context(), r.URL.Query().Get("q"))
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())

		return
	}

	out := make([]map[string]any, 0, len(items))
	for _, i := range items {
		g := songFromItem(&i)
		// untitled tracks of one album are only told apart by their position,
		// so a picker needs the track and disc number
		out = append(out, map[string]any{
			"jf_id": g.JfID, "title": g.Title, "artist": g.Artist,
			"album": g.Album, "year": g.Year, "duration_ms": g.DurationMS,
			"track": g.TrackNumber, "disc": g.DiscNumber,
		})
	}

	writeJSON(w, http.StatusOK, out)
}

func (s *server) handleGetLists(w http.ResponseWriter, r *http.Request) {
	lists, err := s.store.Lists(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "reading lists")

		return
	}

	out := make([]map[string]any, len(lists))
	for i, l := range lists {
		out[i] = listOut(l)
	}

	writeJSON(w, http.StatusOK, out)
}

func (s *server) handleCreateList(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name     string `json:"name"`
		Source   string `json:"source"`
		TopN     int    `json:"top_n"`
		PoolSize int    `json:"pool_size"`
	}
	if err := readJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "bad request")

		return
	}

	switch body.Source {
	case "koito", "lastfm", "jellyfin":
	default:
		writeError(w, http.StatusBadRequest, "source must be koito, lastfm or jellyfin")

		return
	}

	if body.Name == "" {
		writeError(w, http.StatusBadRequest, "name is required")

		return
	}

	if body.TopN < 1 {
		body.TopN = 20
	}

	if body.PoolSize == 0 {
		body.PoolSize = 100
	}

	// any size the stats sources can serve; presets are only a UI convenience
	if body.PoolSize < 2 || body.PoolSize > 500 {
		writeError(w, http.StatusBadRequest, "pool size must be between 2 and 500")

		return
	}

	// the top N has to stay inside the pool: past it, "top N stopped changing"
	// covers every song and the list can only settle on the match cap
	if body.TopN > body.PoolSize {
		body.TopN = body.PoolSize
	}

	id, err := s.store.CreateList(r.Context(), &List{
		Name: body.Name, Source: body.Source, TopN: body.TopN, PoolSize: body.PoolSize,
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "creating list")

		return
	}

	writeJSON(w, http.StatusCreated, map[string]any{"id": id})
}

func (s *server) handleDeleteList(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad list id")

		return
	}

	if err := s.store.DeleteList(r.Context(), id); err != nil {
		if errors.Is(err, ErrNotFound) {
			writeError(w, http.StatusNotFound, "list not found")

			return
		}

		writeError(w, http.StatusInternalServerError, "deleting list")

		return
	}

	w.WriteHeader(http.StatusNoContent)
}

func (s *server) handleGetSongs(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad list id")

		return
	}

	if _, ok := s.listOrFail(w, r, id); !ok {
		return
	}

	songs, err := s.store.Songs(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "reading songs")

		return
	}

	out := make([]map[string]any, len(songs))
	for i, g := range songs {
		out[i] = songOut(g)
	}

	writeJSON(w, http.StatusOK, out)
}

func (s *server) handleAddSong(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad list id")

		return
	}

	var body struct {
		JfID string `json:"jf_id"`
		// a hand match names the chart entry it resolves, so the next pull
		// replays it instead of asking again
		Title  string `json:"title"`
		Artist string `json:"artist"`
	}
	if err := readJSON(r, &body); err != nil || body.JfID == "" {
		writeError(w, http.StatusBadRequest, "bad request")

		return
	}

	l, ok := s.listOrFail(w, r, id)
	if !ok {
		return
	}

	if l.Status != "pooling" {
		writeError(w, http.StatusConflict, "pool is frozen; reset the ranking to edit it")

		return
	}

	jf, err := s.jellyfin(r.Context())
	if err != nil {
		writeError(w, http.StatusPreconditionFailed, err.Error())

		return
	}

	item, err := jf.item(r.Context(), body.JfID)
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())

		return
	}

	g := songFromItem(item)
	g.ListID = id

	songID, err := s.store.AddSong(r.Context(), &g)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "adding song")

		return
	}

	if body.Title != "" {
		if err := s.store.SetMapping(r.Context(), body.Title, body.Artist, body.JfID); err != nil {
			writeError(w, http.StatusInternalServerError, "saving the match")

			return
		}
	}

	writeJSON(w, http.StatusCreated, map[string]any{"id": songID})
}

func (s *server) handleRemoveSong(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad list id")

		return
	}

	sid, err := pathID(r, "sid")
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad song id")

		return
	}

	l, ok := s.listOrFail(w, r, id)
	if !ok {
		return
	}

	if l.Status != "pooling" {
		writeError(w, http.StatusConflict, "pool is frozen; reset the ranking to edit it")

		return
	}

	if err := s.store.RemoveSong(r.Context(), id, sid); err != nil {
		writeError(w, http.StatusInternalServerError, "removing song")

		return
	}

	w.WriteHeader(http.StatusNoContent)
}

// handleRematchSong points a pooled song at another Jellyfin item. Only the
// media pointer moves: the rating and the played matches stay as they are.
func (s *server) handleRematchSong(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad list id")

		return
	}

	sid, err := pathID(r, "sid")
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad song id")

		return
	}

	var body struct {
		JfID string `json:"jf_id"`
	}
	if err := readJSON(r, &body); err != nil || body.JfID == "" {
		writeError(w, http.StatusBadRequest, "bad request")

		return
	}

	if _, ok := s.listOrFail(w, r, id); !ok {
		return
	}

	jf, err := s.jellyfin(r.Context())
	if err != nil {
		writeError(w, http.StatusPreconditionFailed, err.Error())

		return
	}

	item, err := jf.item(r.Context(), body.JfID)
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())

		return
	}

	g := songFromItem(item)
	g.ListID = id

	if err := s.store.RematchSong(r.Context(), id, sid, &g); err != nil {
		if errors.Is(err, ErrNotFound) {
			writeError(w, http.StatusNotFound, "song not found")

			return
		}

		writeError(w, http.StatusInternalServerError, "rematching song")

		return
	}

	w.WriteHeader(http.StatusNoContent)
}

func (s *server) topTracks(ctx context.Context, source string, limit int) ([]TopTrack, error) {
	m, err := s.store.Settings(ctx)
	if err != nil {
		return nil, err
	}

	switch source {
	case "koito":
		base := configureURL(s.koitoURL, m["koito_url"])
		if base == "" || m["koito_key"] == "" {
			return nil, errors.New("koito is not configured")
		}

		return topKoito(ctx, s.hc, base, m["koito_key"], limit)
	case "lastfm":
		if m["lastfm_user"] == "" || m["lastfm_key"] == "" {
			return nil, errors.New("last.fm is not configured")
		}

		return topLastfm(ctx, s.hc, m["lastfm_key"], m["lastfm_user"], limit)
	default:
		jf, err := s.jellyfin(ctx)
		if err != nil {
			return nil, err
		}

		return topJellyfin(ctx, jf, limit)
	}
}

func (s *server) handleBuildPool(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad list id")

		return
	}

	l, ok := s.listOrFail(w, r, id)
	if !ok {
		return
	}

	// the pool freezes once ranking starts and stays frozen once done:
	// editing it would invalidate the matches already played
	if l.Status != "pooling" {
		writeError(w, http.StatusConflict, "pool is frozen; reset the ranking to edit it")

		return
	}

	jf, err := s.jellyfin(r.Context())
	if err != nil {
		writeError(w, http.StatusPreconditionFailed, err.Error())

		return
	}

	// fill pulls extra chart tracks so the pool still reaches pool_size when
	// some of them are missing from Jellyfin; without it the pull takes the
	// chart as-is and reports what it could not match.
	var body struct {
		Fill bool `json:"fill"`
	}

	if err := readJSON(r, &body); err != nil && !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, "bad request")

		return
	}

	want := l.PoolSize
	if body.Fill {
		want = min(2*l.PoolSize, maxPoolPull)
	}

	tracks, err := s.topTracks(r.Context(), l.Source, want)
	if err != nil {
		writeError(w, http.StatusPreconditionFailed, err.Error())

		return
	}

	if len(tracks) == 0 {
		writeError(w, http.StatusUnprocessableEntity, "stats source returned no tracks")

		return
	}

	// one Jellyfin search per track: bounded parallelism turns a 100-song pull
	// from minutes into seconds
	type matched struct {
		song *Song
		miss *TopTrack
		from *TopTrack
	}

	found := make([]matched, len(tracks))

	grp, gctx := errgroup.WithContext(r.Context())
	grp.SetLimit(poolWorkers)

	for i, t := range tracks {
		grp.Go(func() error {
			// An explicit user pin always wins, whatever the source.
			item, err := s.pinnedItem(gctx, jf, t)
			if err != nil {
				return fmt.Errorf("resolving pinned match: %w", err)
			}

			if item == nil && t.JfID != "" {
				// The source is Jellyfin itself: fetch the item by its
				// ID instead of searching by text. Two tracks named the
				// same on one album resolve to the same recording when
				// searched by text.
				item, err = jf.item(gctx, t.JfID)
				if errors.Is(err, ErrNotFound) {
					item = nil
				} else if err != nil {
					return fmt.Errorf("fetching jellyfin item %s: %w", t.JfID, err)
				}
			}

			if item == nil && t.JfID == "" {
				item, err = matchTrack(gctx, jf, t)
				if err != nil {
					return fmt.Errorf("searching jellyfin: %w", err)
				}
			}

			if item == nil {
				found[i].miss = &t

				return nil
			}

			s := songFromItem(item)
			if t.Plays > 0 {
				s.PlayCount = int64(t.Plays)
			}

			found[i].song = &s
			found[i].from = &t

			return nil
		})
	}

	if err := grp.Wait(); err != nil {
		writeError(w, http.StatusBadGateway, err.Error())

		return
	}

	var songs []Song

	skipped := 0

	var missed []TopTrack

	// one pool row per Jellyfin item: a chart that lists the same recording
	// twice, or two spellings the matcher resolves to one item, would otherwise
	// put a song against itself in a match
	seen := make(map[string]bool, len(found))

	duplicate := 0

	for _, m := range found {
		// a filling pull stops reading the chart once the pool is full, so the
		// unmatched report only lists what stood between the chart top and it
		if body.Fill && len(songs) >= l.PoolSize {
			break
		}

		if m.miss != nil {
			skipped++

			missed = append(missed, *m.miss)

			continue
		}

		if seen[m.song.JfID] {
			duplicate++

			// reported, not dropped: the chart may mean another recording of it
			if m.from != nil {
				dup := *m.from
				dup.Reason = "duplicate"
				dup.MatchedTitle, dup.MatchedArtist, dup.MatchedAlbum =
					m.song.Title, m.song.Artist, m.song.Album
				missed = append(missed, dup)
			}

			continue
		}

		seen[m.song.JfID] = true

		songs = append(songs, *m.song)
	}

	if len(songs) < 2 {
		writeError(w, http.StatusUnprocessableEntity, "matched fewer than 2 songs in jellyfin")

		return
	}

	if err := s.store.ReplacePool(r.Context(), id, songs); err != nil {
		if errors.Is(err, ErrPoolFrozen) {
			writeError(w, http.StatusConflict, err.Error())

			return
		}

		writeError(w, http.StatusInternalServerError, "saving pool")

		return
	}

	// the unmatched report persists with the pool until the next pull
	if err := s.store.SetUnmatched(r.Context(), id, missed); err != nil {
		writeError(w, http.StatusInternalServerError, "saving unmatched report")

		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"added": len(songs), "skipped": skipped, "duplicate": duplicate,
	})
}

// pinnedItem returns the Jellyfin item the user matched by hand for this chart
// entry, or nil when there is no pin or the item is gone.
func (s *server) pinnedItem(ctx context.Context, jf *jfClient, t TopTrack) (*jfItem, error) {
	jfID, err := s.store.Mapping(ctx, t.Title, t.Artist)
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}

	if err != nil {
		return nil, err
	}

	item, err := jf.item(ctx, jfID)
	if errors.Is(err, ErrNotFound) {
		// the user replaced or removed the item: the pin would keep missing
		if err := s.store.DeleteMapping(ctx, t.Title, t.Artist); err != nil && !errors.Is(err, ErrNotFound) {
			return nil, err
		}

		return nil, nil
	}

	if err != nil {
		return nil, err
	}

	// a pin is keyed on chart text, which other entries can share; it only
	// counts while the item still looks like a match for this entry
	if matchScore(*item, t) < 3 {
		if err := s.store.DeleteMapping(ctx, t.Title, t.Artist); err != nil && !errors.Is(err, ErrNotFound) {
			return nil, err
		}

		return nil, nil
	}

	return item, nil
}

func (s *server) handleUnmatched(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad list id")

		return
	}

	if _, ok := s.listOrFail(w, r, id); !ok {
		return
	}

	rows, err := s.store.UnmatchedFor(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "reading unmatched")

		return
	}

	out := make([]map[string]any, len(rows))
	for i, u := range rows {
		out[i] = map[string]any{
			"id": u.ID, "title": u.Title, "artist": u.Artist, "album": u.Album,
			"reason":        u.Reason,
			"matched_title": u.MatchedTitle, "matched_artist": u.MatchedArtist,
			"matched_album": u.MatchedAlbum,
		}
	}

	writeJSON(w, http.StatusOK, out)
}

func (s *server) handleDismissUnmatched(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad list id")

		return
	}

	uid, err := pathID(r, "uid")
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad unmatched id")

		return
	}

	if err := s.store.DismissUnmatched(r.Context(), id, uid); err != nil {
		if errors.Is(err, ErrNotFound) {
			writeError(w, http.StatusNotFound, "unmatched track not found")

			return
		}

		writeError(w, http.StatusInternalServerError, "dismissing unmatched")

		return
	}

	w.WriteHeader(http.StatusNoContent)
}

func (s *server) handleNextMatch(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad list id")

		return
	}

	l, ok := s.listOrFail(w, r, id)
	if !ok {
		return
	}

	if l.Status == "done" {
		writeError(w, http.StatusConflict, "list is finished")

		return
	}

	songs, err := s.store.Songs(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "reading songs")

		return
	}

	avoid := [2]int64{}

	for i, v := range strings.Split(r.URL.Query().Get("avoid"), ",") {
		if i < 2 {
			avoid[i], _ = strconv.ParseInt(v, 10, 64)
		}
	}

	left, right, ok := pickPair(songs, avoid)
	if !ok {
		writeError(w, http.StatusConflict, "need at least 2 songs")

		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"left": songOut(left), "right": songOut(right),
	})
}

func (s *server) handleRecordMatch(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad list id")

		return
	}

	var body struct {
		Left   int64 `json:"left"`
		Right  int64 `json:"right"`
		Winner int64 `json:"winner"` // song id, 0 = tie
	}
	if err := readJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "bad request")

		return
	}

	l, err := s.store.RecordMatch(r.Context(), id, body.Left, body.Right, body.Winner)
	if err != nil {
		switch {
		case errors.Is(err, ErrNotFound):
			writeError(w, http.StatusNotFound, "match not found")
		case errors.Is(err, ErrInvalidWinner):
			writeError(w, http.StatusBadRequest, err.Error())
		case errors.Is(err, ErrConflict):
			writeError(w, http.StatusConflict, err.Error())
		default:
			writeError(w, http.StatusInternalServerError, "recording match")
		}

		return
	}

	out := map[string]any{
		"matches": l.MatchCount, "stable_streak": l.StableStreak, "done": l.Status == "done",
	}

	// peek the next pair so the client can prefetch it while the current match plays
	if l.Status != "done" {
		if songs, serr := s.store.Songs(r.Context(), id); serr == nil {
			if a, b, ok := pickPair(songs, [2]int64{body.Left, body.Right}); ok {
				out["next"] = map[string]any{"left": songOut(a), "right": songOut(b)}
			}
		}
	}

	writeJSON(w, http.StatusOK, out)
}

func (s *server) handleUndo(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad list id")

		return
	}

	left, right, err := s.store.UndoLast(r.Context(), id)
	if errors.Is(err, ErrNotFound) {
		writeError(w, http.StatusConflict, "nothing to undo")

		return
	}

	if err != nil {
		writeError(w, http.StatusInternalServerError, "undoing match")

		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"left": songOut(left), "right": songOut(right),
	})
}

func (s *server) handleReset(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad list id")

		return
	}

	if _, ok := s.listOrFail(w, r, id); !ok {
		return
	}

	if err := s.store.ResetRanking(r.Context(), id); err != nil {
		writeError(w, http.StatusInternalServerError, "resetting list")

		return
	}

	w.WriteHeader(http.StatusNoContent)
}

func (s *server) handleFinish(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad list id")

		return
	}

	if _, ok := s.listOrFail(w, r, id); !ok {
		return
	}

	if err := s.store.FinishList(r.Context(), id); err != nil {
		writeError(w, http.StatusInternalServerError, "finishing list")

		return
	}

	w.WriteHeader(http.StatusNoContent)
}

func (s *server) handleExport(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad list id")

		return
	}

	l, ok := s.listOrFail(w, r, id)
	if !ok {
		return
	}

	songs, err := s.store.Ranking(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "reading ranking")

		return
	}

	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", contentDisposition(l.Name+"-toplist.csv"))

	cw := csv.NewWriter(w)

	_ = cw.Write([]string{"rank", "title", "artist", "album", "year", "plays", "rating"})
	for i, g := range songs {
		_ = cw.Write([]string{
			strconv.Itoa(i + 1), g.Title, g.Artist, g.Album,
			strconv.Itoa(g.Year), strconv.FormatInt(g.PlayCount, 10),
			strconv.FormatFloat(g.Rating, 'f', 1, 64),
		})
	}

	cw.Flush()
}

// handleAudio streams a song's audio from Jellyfin starting at start seconds.
func (s *server) handleAudio(w http.ResponseWriter, r *http.Request) {
	g, jf, err := s.songAndJf(r)
	if err != nil {
		writeStatusError(w, err)

		return
	}

	start, _ := strconv.ParseFloat(r.URL.Query().Get("start"), 64)
	passthroughAudio(w, r, jf.audioURL(g.JfID, start), jf.token)
}

func (s *server) handleArt(w http.ResponseWriter, r *http.Request) {
	g, jf, err := s.songAndJf(r)
	if err != nil {
		writeStatusError(w, err)

		return
	}

	// audio items carry no image; covers live on the album item. Songs
	// pooled before jf_album_id was stored fall back to a live lookup.
	imageID := g.JfAlbumID
	tag := ""

	if imageID == "" {
		item, err := jf.item(r.Context(), g.JfID)
		if err != nil {
			writeStatusError(w, err)

			return
		}

		imageID = item.AlbumID
		if imageID == "" {
			imageID = g.JfID
		}

		tag = item.ImageTags["Primary"]
	}

	w.Header().Set("Cache-Control", "public, max-age=86400, immutable")
	passthrough(w, r, jf.imageURL(imageID, tag, imageWidth(r)), jf.token)
}

// imageWidth reads the cover width a caller asks for. Zero means the original
// artwork, which is what the full-screen preview wants.
func imageWidth(r *http.Request) int {
	width, err := strconv.Atoi(r.URL.Query().Get("w"))
	if err != nil || width < 16 || width > 1000 {
		return 0
	}

	return width
}

// errBadID is a song id that cannot name a row. It is the caller's mistake,
// so it must not come back as a proxy failure.
var errBadID = errors.New("bad song id")

func (s *server) songAndJf(r *http.Request) (*Song, *jfClient, error) {
	sid, err := pathID(r, "sid")
	if err != nil {
		return nil, nil, errBadID
	}

	g, err := s.store.Song(r.Context(), sid)
	if err != nil {
		return nil, nil, err
	}

	jf, err := s.jellyfin(r.Context())
	if err != nil {
		return nil, nil, err
	}

	return g, jf, nil
}

func writeStatusError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrNotFound):
		writeError(w, http.StatusNotFound, "not found")
	case errors.Is(err, ErrNotConnected):
		writeError(w, http.StatusPreconditionFailed, err.Error())
	case errors.Is(err, errBadID):
		writeError(w, http.StatusBadRequest, err.Error())
	default:
		writeError(w, http.StatusInternalServerError, "proxying media")
	}
}

// passthrough streams an upstream URL to the client, forwarding Range.
func passthrough(w http.ResponseWriter, r *http.Request, u, token string) {
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Minute)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "building upstream request")

		return
	}

	req.Header.Set("Authorization", `MediaBrowser Token="`+token+`"`)

	if rg := r.Header.Get("Range"); rg != "" {
		req.Header.Set("Range", rg)
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		writeError(w, http.StatusBadGateway, "reaching upstream")

		return
	}
	defer func() { _ = resp.Body.Close() }()

	for _, h := range []string{"Content-Type", "Content-Length", "Accept-Ranges", "Content-Range"} {
		if v := resp.Header.Get(h); v != "" {
			w.Header().Set(h, v)
		}
	}

	w.WriteHeader(resp.StatusCode)

	if _, err := io.Copy(w, resp.Body); err != nil {
		slog.Error("copying media", "err", err)
	}
}

// audioBurstBytes is the initial amount sent at full speed so the browser
// can start playback quickly, then the stream settles to audioRateBytesPerSec.
const audioBurstBytes = 48 * 1024

// audioRateBytesPerSec throttles the proxy to ~2x the 192kbps opus stream
// (24KB/s). without this the browser buffer-fills the entire remaining song
// at network speed — megabytes per match for audio the user never hears.
const audioRateBytesPerSec = 48 * 1024

// passthroughAudio streams audio like passthrough but rate-limited: a small
// initial burst for fast start, then a steady rate that lets the browser
// stay ahead of playback without downloading the whole file.
func passthroughAudio(w http.ResponseWriter, r *http.Request, u, token string) {
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Minute)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "building upstream request")

		return
	}

	req.Header.Set("Authorization", `MediaBrowser Token="`+token+`"`)

	if rg := r.Header.Get("Range"); rg != "" {
		req.Header.Set("Range", rg)
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		writeError(w, http.StatusBadGateway, "reaching upstream")

		return
	}
	defer func() { _ = resp.Body.Close() }()

	for _, h := range []string{"Content-Type", "Content-Length", "Accept-Ranges", "Content-Range"} {
		if v := resp.Header.Get(h); v != "" {
			w.Header().Set(h, v)
		}
	}

	w.WriteHeader(resp.StatusCode)

	flusher, _ := w.(http.Flusher)
	buf := make([]byte, 4096)
	start := time.Now()

	var written int64

	for {
		n, err := resp.Body.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return
			}

			written += int64(n)

			if flusher != nil {
				flusher.Flush()
			}

			// After the burst, sleep to maintain the target rate.
			if written > audioBurstBytes {
				expectedSecs := float64(written-audioBurstBytes) / float64(audioRateBytesPerSec)

				expected := time.Duration(expectedSecs * float64(time.Second))
				if d := expected - time.Since(start); d > 0 {
					select {
					case <-ctx.Done():
						return
					case <-time.After(d):
					}
				}
			}
		}

		if err != nil {
			slog.Debug("audio stream ended", "written", written, "err", err)
			return
		}
	}
}

// handleMappings lists the pins: chart text to Jellyfin item, the hand matches
// every pull replays first. Each pin's target is resolved so the settings
// screen can show what the match actually points at.
func (s *server) handleMappings(w http.ResponseWriter, r *http.Request) {
	rows, err := s.store.Mappings(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "reading pins")

		return
	}

	if jf, err := s.jellyfin(r.Context()); err == nil {
		grp := errgroup.Group{}
		grp.SetLimit(4)

		for i := range rows {
			grp.Go(func() error {
				item, err := jf.item(r.Context(), rows[i].JfID)
				if err != nil {
					// a stale or unreachable target lists with no name; the
					// next pull forgets pins that no longer resolve
					return nil
				}

				rows[i].MatchedTitle = item.Name
				rows[i].MatchedArtist = item.artist()
				rows[i].MatchedAlbum = item.Album

				return nil
			})
		}

		_ = grp.Wait()
	}

	out := make([]map[string]any, len(rows))
	for i, m := range rows {
		out[i] = map[string]any{
			"title": m.Title, "artist": m.Artist, "jf_id": m.JfID,
			"matched_title": m.MatchedTitle, "matched_artist": m.MatchedArtist,
			"matched_album": m.MatchedAlbum,
		}
	}

	writeJSON(w, http.StatusOK, out)
}

func (s *server) handleDeleteMapping(w http.ResponseWriter, r *http.Request) {
	title := r.URL.Query().Get("title")
	artist := r.URL.Query().Get("artist")

	if title == "" {
		writeError(w, http.StatusBadRequest, "title is required")

		return
	}

	if err := s.store.DeleteMapping(r.Context(), title, artist); err != nil {
		if errors.Is(err, ErrNotFound) {
			writeError(w, http.StatusNotFound, "no such pin")

			return
		}

		writeError(w, http.StatusInternalServerError, "deleting pin")

		return
	}

	w.WriteHeader(http.StatusNoContent)
}
