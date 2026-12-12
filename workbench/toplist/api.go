package main

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"
)

type server struct {
	store *Store
	hc    *http.Client
	token string
}

func (s *server) routes() *http.ServeMux {
	api := http.NewServeMux()

	api.HandleFunc("GET /me", s.handleMe)
	api.HandleFunc("GET /settings", s.handleGetSettings)
	api.HandleFunc("POST /settings", s.handleSaveSettings)
	api.HandleFunc("POST /jellyfin/login", s.handleJellyfinLogin)
	api.HandleFunc("GET /jellyfin/search", s.handleJellyfinSearch)
	api.HandleFunc("GET /lists", s.handleGetLists)
	api.HandleFunc("POST /lists", s.handleCreateList)
	api.HandleFunc("DELETE /lists/{id}", s.handleDeleteList)
	api.HandleFunc("GET /lists/{id}/songs", s.handleGetSongs)
	api.HandleFunc("POST /lists/{id}/songs", s.handleAddSong)
	api.HandleFunc("DELETE /lists/{id}/songs/{sid}", s.handleRemoveSong)
	api.HandleFunc("POST /lists/{id}/pool", s.handleBuildPool)
	api.HandleFunc("GET /lists/{id}/unmatched", s.handleUnmatched)
	api.HandleFunc("DELETE /lists/{id}/unmatched", s.handleDismissUnmatched)
	api.HandleFunc("GET /lists/{id}/match", s.handleNextMatch)
	api.HandleFunc("POST /lists/{id}/match", s.handleRecordMatch)
	api.HandleFunc("POST /lists/{id}/undo", s.handleUndo)
	api.HandleFunc("POST /lists/{id}/reset", s.handleReset)
	api.HandleFunc("POST /lists/{id}/finish", s.handleFinish)
	api.HandleFunc("GET /lists/{id}/ranking", s.handleRanking)
	api.HandleFunc("GET /lists/{id}/export.csv", s.handleExport)
	api.HandleFunc("GET /audio/{sid}", s.handleAudio)
	api.HandleFunc("GET /art/{sid}", s.handleArt)

	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("POST /api/login", s.handleLogin)
	mux.Handle("/api/", http.StripPrefix("/api", s.auth(api)))

	return mux
}

func (s *server) auth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := r.Cookie("toplist_token")
		if err != nil || c.Value != s.token {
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
		"rating": g.Rating, "matches": g.Matches, "wins": g.Wins, "losses": g.Losses,
		"art": "/api/art/" + strconv.FormatInt(g.ID, 10),
	}
}

func (s *server) handleLogin(w http.ResponseWriter, r *http.Request) {
	var body struct{ Token string }
	if err := readJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "bad request")

		return
	}

	if body.Token != s.token {
		writeError(w, http.StatusUnauthorized, "wrong token")

		return
	}

	http.SetCookie(w, &http.Cookie{
		Name: "toplist_token", Value: s.token, Path: "/",
		MaxAge: 31536000, HttpOnly: true, SameSite: http.SameSiteLaxMode,
	})
	w.WriteHeader(http.StatusNoContent)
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
			"url": m["jellyfin_url"], "user": m["jellyfin_user_name"],
		},
		"koito":  map[string]any{"url": m["koito_url"], "key_set": m["koito_key"] != ""},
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

func (s *server) handleJellyfinLogin(w http.ResponseWriter, r *http.Request) {
	var body struct{ URL, Username, Password string }
	if err := readJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "bad request")

		return
	}

	body.URL = strings.TrimSuffix(body.URL, "/")

	jf := &jfClient{base: body.URL, hc: s.hc}

	token, userID, userName, err := jf.login(r.Context(), body.URL, body.Username, body.Password)
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())

		return
	}

	ctx := r.Context()
	for k, v := range map[string]string{
		"jellyfin_url": body.URL, "jellyfin_token": token,
		"jellyfin_user_id": userID, "jellyfin_user_name": userName,
	} {
		if err := s.store.SetSetting(ctx, k, v); err != nil {
			writeError(w, http.StatusInternalServerError, "saving jellyfin settings")

			return
		}
	}

	writeJSON(w, http.StatusOK, map[string]string{"user": userName})
}

func (s *server) handleJellyfinSearch(w http.ResponseWriter, r *http.Request) {
	jf, err := jfFromSettings(r.Context(), s.store, s.hc)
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
		out = append(out, map[string]any{
			"jf_id": g.JfID, "title": g.Title, "artist": g.Artist,
			"album": g.Album, "year": g.Year, "duration_ms": g.DurationMS,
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
	}
	if err := readJSON(r, &body); err != nil || body.JfID == "" {
		writeError(w, http.StatusBadRequest, "bad request")

		return
	}

	if l, lerr := s.store.List(r.Context(), id); lerr == nil && l.Status != "pooling" {
		writeError(w, http.StatusConflict, "pool is frozen; reset the ranking to edit it")

		return
	}

	jf, err := jfFromSettings(r.Context(), s.store, s.hc)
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

	if l, lerr := s.store.List(r.Context(), id); lerr == nil && l.Status != "pooling" {
		writeError(w, http.StatusConflict, "pool is frozen; reset the ranking to edit it")

		return
	}

	if err := s.store.RemoveSong(r.Context(), id, sid); err != nil {
		writeError(w, http.StatusInternalServerError, "removing song")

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
		if m["koito_url"] == "" || m["koito_key"] == "" {
			return nil, errors.New("koito is not configured")
		}

		return topKoito(ctx, s.hc, m["koito_url"], m["koito_key"], limit)
	case "lastfm":
		if m["lastfm_user"] == "" || m["lastfm_key"] == "" {
			return nil, errors.New("last.fm is not configured")
		}

		return topLastfm(ctx, s.hc, m["lastfm_key"], m["lastfm_user"], limit)
	default:
		jf, err := jfFromSettings(ctx, s.store, s.hc)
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

	l, err := s.store.List(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "reading list")

		return
	}

	// the pool freezes once ranking starts and stays frozen once done:
	// editing it would invalidate the matches already played
	if l.Status != "pooling" {
		writeError(w, http.StatusConflict, "pool is frozen; reset the ranking to edit it")

		return
	}

	jf, err := jfFromSettings(r.Context(), s.store, s.hc)
	if err != nil {
		writeError(w, http.StatusPreconditionFailed, err.Error())

		return
	}

	tracks, err := s.topTracks(r.Context(), l.Source, l.PoolSize)
	if err != nil {
		writeError(w, http.StatusPreconditionFailed, err.Error())

		return
	}

	if len(tracks) == 0 {
		writeError(w, http.StatusUnprocessableEntity, "stats source returned no tracks")

		return
	}

	var songs []Song

	skipped := 0

	var missed []TopTrack

	for _, t := range tracks {
		item, err := matchTrack(r.Context(), jf, t)
		if err != nil {
			writeError(w, http.StatusBadGateway, "searching jellyfin: "+err.Error())

			return
		}

		if item == nil {
			skipped++

			missed = append(missed, t)

			continue
		}

		g := songFromItem(item)
		if g.Artist != "" && t.Plays > 0 {
			g.PlayCount = int64(t.Plays)
		}

		songs = append(songs, g)
	}

	if len(songs) < 2 {
		writeError(w, http.StatusUnprocessableEntity, "matched fewer than 2 songs in jellyfin")

		return
	}

	if err := s.store.ReplacePool(r.Context(), id, songs); err != nil {
		writeError(w, http.StatusInternalServerError, "saving pool")

		return
	}

	// the unmatched report persists with the pool until the next pull
	if err := s.store.SetUnmatched(r.Context(), id, missed); err != nil {
		writeError(w, http.StatusInternalServerError, "saving unmatched report")

		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"added": len(songs), "skipped": skipped,
	})
}

func (s *server) handleUnmatched(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad list id")

		return
	}

	rows, err := s.store.UnmatchedFor(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "reading unmatched")

		return
	}

	out := make([]map[string]any, len(rows))
	for i, u := range rows {
		out[i] = map[string]any{"title": u.Title, "artist": u.Artist}
	}

	writeJSON(w, http.StatusOK, out)
}

func (s *server) handleDismissUnmatched(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad list id")

		return
	}

	title := r.URL.Query().Get("title")
	artist := r.URL.Query().Get("artist")

	if title == "" {
		writeError(w, http.StatusBadRequest, "title is required")

		return
	}

	if err := s.store.DismissUnmatched(r.Context(), id, title, artist); err != nil {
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

	l, err := s.store.List(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "reading list")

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
		writeError(w, http.StatusInternalServerError, "recording match")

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

	if err := s.store.FinishList(r.Context(), id); err != nil {
		writeError(w, http.StatusInternalServerError, "finishing list")

		return
	}

	w.WriteHeader(http.StatusNoContent)
}

func (s *server) handleRanking(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad list id")

		return
	}

	songs, err := s.store.Ranking(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "reading ranking")

		return
	}

	out := make([]map[string]any, len(songs))
	for i, g := range songs {
		row := songOut(g)
		row["rank"] = i + 1
		out[i] = row
	}

	writeJSON(w, http.StatusOK, out)
}

func (s *server) handleExport(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad list id")

		return
	}

	l, err := s.store.List(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "reading list")

		return
	}

	songs, err := s.store.Ranking(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "reading ranking")

		return
	}

	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="`+l.Name+`-toplist.csv"`)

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
	passthrough(w, r, jf.audioURL(g.JfID, start), jf.token)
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
	passthrough(w, r, jf.imageURL(imageID, tag), jf.token)
}

func (s *server) songAndJf(r *http.Request) (*Song, *jfClient, error) {
	sid, err := pathID(r, "sid")
	if err != nil {
		return nil, nil, errors.New("bad song id")
	}

	g, err := s.store.Song(r.Context(), sid)
	if err != nil {
		return nil, nil, err
	}

	jf, err := jfFromSettings(r.Context(), s.store, s.hc)
	if err != nil {
		return nil, nil, err
	}

	return g, jf, nil
}

func writeStatusError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrNotFound):
		writeError(w, http.StatusNotFound, "not found")
	case strings.Contains(err.Error(), "jellyfin"):
		writeError(w, http.StatusPreconditionFailed, err.Error())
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
