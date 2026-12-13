package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func newTestServer(t *testing.T) (*server, *httptest.Server) {
	t.Helper()

	store, err := openStore(t.TempDir() + "/test.db")
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = store.Close() })

	s := &server{
		store: store,
		hc:    &http.Client{},
		token: "tok",
	}
	ts := httptest.NewServer(s.routes())
	t.Cleanup(ts.Close)

	return s, ts
}

func clientWithJar(t *testing.T) *http.Client {
	t.Helper()

	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}

	return &http.Client{Jar: jar}
}

func do(t *testing.T, c *http.Client, method, url, body string) (int, string) {
	t.Helper()

	var r io.Reader
	if body != "" {
		r = strings.NewReader(body)
	}

	req, err := http.NewRequest(method, url, r)
	if err != nil {
		t.Fatal(err)
	}

	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()

	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}

	return resp.StatusCode, string(b)
}

func TestAPILogin(t *testing.T) {
	_, ts := newTestServer(t)
	c := clientWithJar(t)

	if code, _ := do(t, c, "GET", ts.URL+"/api/lists", ""); code != http.StatusUnauthorized {
		t.Fatal("unauthenticated request should be rejected")
	}

	if code, _ := do(t, c, "POST", ts.URL+"/api/login", `{"token":"wrong"}`); code != http.StatusUnauthorized {
		t.Fatal("wrong token should be rejected")
	}

	if code, _ := do(t, c, "POST", ts.URL+"/api/login", `{"token":"tok"}`); code != http.StatusNoContent {
		t.Fatal("correct token should log in")
	}

	if code, _ := do(t, c, "GET", ts.URL+"/api/lists", ""); code != http.StatusOK {
		t.Fatal("cookie should authenticate follow-up requests")
	}
}

func TestAPIRankingFlow(t *testing.T) {
	s, ts := newTestServer(t)
	c := clientWithJar(t)

	if code, _ := do(t, c, "POST", ts.URL+"/api/login", `{"token":"tok"}`); code != 204 {
		t.Fatal("login")
	}

	if code, _ := do(t, c, "POST", ts.URL+"/api/lists",
		`{"name":"Favs","source":"jellyfin","top_n":3,"pool_size":32}`); code != 201 {
		t.Fatal("create list")
	}

	if code, _ := do(t, c, "POST", ts.URL+"/api/lists", `{"name":"X","source":"nope"}`); code != 400 {
		t.Fatal("bad source should be rejected")
	}

	ctx := context.Background()

	for _, g := range []Song{
		{JfID: "a", Title: "Song A", Artist: "A", DurationMS: 200000},
		{JfID: "b", Title: "Song B", Artist: "B", DurationMS: 200000},
		{JfID: "c", Title: "Song C", Artist: "C", DurationMS: 200000},
		{JfID: "d", Title: "Song D", Artist: "D", DurationMS: 200000},
	} {
		g.ListID = 1
		if _, err := s.store.AddSong(ctx, &g); err != nil {
			t.Fatal(err)
		}
	}

	code, body := do(t, c, "GET", ts.URL+"/api/lists/1/match", "")
	if code != 200 {
		t.Fatalf("next match: %d %s", code, body)
	}

	var m struct {
		Left, Right struct {
			ID    int64  `json:"id"`
			Title string `json:"title"`
			Art   string `json:"art"`
		}
	}
	if err := json.Unmarshal([]byte(body), &m); err != nil {
		t.Fatal(err)
	}

	if m.Left.ID == 0 || m.Right.ID == 0 || m.Left.ID == m.Right.ID {
		t.Fatalf("bad pair: %+v", m)
	}

	if m.Left.Art == "" {
		t.Fatal("song payload should carry an art path")
	}

	if code, body := do(t, c, "POST", ts.URL+"/api/lists/1/match",
		`{"left":`+jsonInt(m.Left.ID)+`,"right":`+jsonInt(m.Right.ID)+`,"winner":`+jsonInt(m.Left.ID)+`}`); code != 200 {
		t.Fatal("record match")
	} else {
		var res struct {
			Matches int  `json:"matches"`
			Done    bool `json:"done"`
			Next    struct {
				Left struct {
					ID int64 `json:"id"`
				} `json:"left"`
				Right struct {
					ID int64 `json:"id"`
				} `json:"right"`
			} `json:"next"`
		}
		if err := json.Unmarshal([]byte(body), &res); err != nil {
			t.Fatal(err)
		}

		if res.Matches != 1 || res.Done {
			t.Fatalf("match should be recorded once: %+v", res)
		}

		if res.Next.Left.ID == 0 || res.Next.Right.ID == 0 {
			t.Fatalf("recorded match should peek the next pair: %s", body)
		}

		played := map[int64]bool{m.Left.ID: true, m.Right.ID: true}
		if played[res.Next.Left.ID] && played[res.Next.Right.ID] {
			t.Fatalf("peek should not repeat the played pair: %s", body)
		}
	}

	code, body = do(t, c, "GET", ts.URL+"/api/lists/1/songs", "")
	if code != 200 {
		t.Fatal("songs")
	}

	if !strings.Contains(body, `"wins":1`) || !strings.Contains(body, `"losses":0`) {
		t.Fatalf("pool rows should carry win/loss counts: %s", body)
	}

	// the client orders rows and numbers them; the payload carries no rank
	if strings.Contains(body, `"rank":`) {
		t.Fatalf("pool rows should not be numbered server side: %s", body)
	}

	code, body = do(t, c, "POST", ts.URL+"/api/lists/1/undo", "")
	if code != 200 || !strings.Contains(body, `"left"`) || !strings.Contains(body, `"right"`) {
		t.Fatalf("undo should return the dropped pair: %d %s", code, body)
	}

	code, body = do(t, c, "GET", ts.URL+"/api/lists/1/export.csv", "")
	if code != 200 || !strings.HasPrefix(body, "rank,title,artist") {
		t.Fatalf("export should be csv: %d %s", code, body)
	}

	if code, _ := do(t, c, "POST", ts.URL+"/api/lists/1/finish", ""); code != 204 {
		t.Fatal("finish")
	}

	if code, _ := do(t, c, "GET", ts.URL+"/api/lists/1/match", ""); code != 409 {
		t.Fatal("finished list should refuse new matches")
	}

	// reset revives a finished list: pool kept, matches wiped
	if code, _ := do(t, c, "POST", ts.URL+"/api/lists/1/reset", ""); code != 204 {
		t.Fatal("reset list")
	}

	code, body = do(t, c, "GET", ts.URL+"/api/lists", "")
	if code != 200 || !strings.Contains(body, `"status":"pooling"`) || !strings.Contains(body, `"matches":0`) {
		t.Fatalf("reset list should be a fresh pooling session: %s", body)
	}

	if code, _ := do(t, c, "GET", ts.URL+"/api/lists/1/songs", ""); code != 200 {
		t.Fatal("pool must survive the reset")
	}

	if code, _ := do(t, c, "DELETE", ts.URL+"/api/lists/1", ""); code != 204 {
		t.Fatal("delete list")
	}

	code, body = do(t, c, "GET", ts.URL+"/api/lists", "")
	if code != 200 || strings.Contains(body, `"id":1`) {
		t.Fatalf("deleted list should be gone: %s", body)
	}
}

func TestAPIAvoidMatch(t *testing.T) {
	s, ts := newTestServer(t)
	c := clientWithJar(t)

	if code, _ := do(t, c, "POST", ts.URL+"/api/login", `{"token":"tok"}`); code != 204 {
		t.Fatal("login")
	}

	if code, _ := do(t, c, "POST", ts.URL+"/api/lists",
		`{"name":"Favs","source":"jellyfin","top_n":2,"pool_size":32}`); code != 201 {
		t.Fatal("create list")
	}

	ctx := context.Background()
	ids := []int64{}

	for _, g := range []Song{
		{JfID: "a", Title: "A", Artist: "A"},
		{JfID: "b", Title: "B", Artist: "B"},
		{JfID: "d", Title: "D", Artist: "D"},
	} {
		g.ListID = 1

		id, err := s.store.AddSong(ctx, &g)
		if err != nil {
			t.Fatal(err)
		}

		ids = append(ids, id)
	}

	code, body := do(t, c, "GET", ts.URL+"/api/lists/1/match?avoid="+jsonInt(ids[0])+","+jsonInt(ids[1]), "")
	if code != 200 {
		t.Fatalf("avoided match: %d %s", code, body)
	}

	var m struct {
		Left, Right struct {
			ID int64 `json:"id"`
		}
	}
	if err := json.Unmarshal([]byte(body), &m); err != nil {
		t.Fatal(err)
	}

	// avoid is a preference: with three songs the pair should not repeat the
	// avoided one, but it is not a hard rule
	if m.Left.ID == m.Right.ID {
		t.Fatalf("pair must be distinct: %+v", m)
	}
}

func jsonInt(v int64) string {
	b, _ := json.Marshal(v)

	return string(b)
}

func TestAPIMinMatchesCap(t *testing.T) {
	s, ts := newTestServer(t)
	c := clientWithJar(t)

	if code, _ := do(t, c, "POST", ts.URL+"/api/login", `{"token":"tok"}`); code != 204 {
		t.Fatal("login")
	}

	if code, _ := do(t, c, "POST", ts.URL+"/api/lists",
		`{"name":"Cap","source":"jellyfin","top_n":2,"pool_size":32}`); code != 201 {
		t.Fatal("create list")
	}

	ctx := context.Background()

	var ids []int64

	for _, g := range []Song{
		{JfID: "a", Title: "Song A", Artist: "A", DurationMS: 200000},
		{JfID: "b", Title: "Song B", Artist: "B", DurationMS: 200000},
	} {
		g.ListID = 1

		id, err := s.store.AddSong(ctx, &g)
		if err != nil {
			t.Fatal(err)
		}

		ids = append(ids, id)
	}

	body := func(winner int64) string {
		return `{"left":` + jsonInt(ids[0]) + `,"right":` + jsonInt(ids[1]) + `,"winner":` + jsonInt(winner) + `}`
	}

	for i := 0; i < 5; i++ {
		code, b := do(t, c, "POST", ts.URL+"/api/lists/1/match", body(ids[0]))
		if code != 200 || strings.Contains(b, `"done":true`) {
			t.Fatalf("match %d should not finish the list: %d %s", i+1, code, b)
		}
	}

	code, b := do(t, c, "POST", ts.URL+"/api/lists/1/match", body(ids[1]))
	if code != 200 || !strings.Contains(b, `"done":true`) {
		t.Fatalf("fully-played pool should finish the list: %d %s", code, b)
	}
}

func TestAPICustomPoolSize(t *testing.T) {
	_, ts := newTestServer(t)
	c := clientWithJar(t)

	if code, _ := do(t, c, "POST", ts.URL+"/api/login", `{"token":"tok"}`); code != 204 {
		t.Fatal("login")
	}

	if code, _ := do(t, c, "POST", ts.URL+"/api/lists",
		`{"name":"Custom","source":"jellyfin","pool_size":55}`); code != 201 {
		t.Fatal("any pool size between 2 and 500 should be accepted")
	}

	if code, _ := do(t, c, "POST", ts.URL+"/api/lists",
		`{"name":"TooSmall","source":"jellyfin","pool_size":1}`); code != 400 {
		t.Fatal("pool size below 2 should be rejected")
	}
}

func TestAPIPoolFrozenWhileRanking(t *testing.T) {
	s, ts := newTestServer(t)
	c := clientWithJar(t)

	if code, _ := do(t, c, "POST", ts.URL+"/api/login", `{"token":"tok"}`); code != 204 {
		t.Fatal("login")
	}

	if code, _ := do(t, c, "POST", ts.URL+"/api/lists",
		`{"name":"Frozen","source":"jellyfin","top_n":3,"pool_size":32}`); code != 201 {
		t.Fatal("create list")
	}

	ctx := context.Background()

	var ids []int64

	for _, g := range []Song{
		{JfID: "a", Title: "Song A", Artist: "A", DurationMS: 200000},
		{JfID: "b", Title: "Song B", Artist: "B", DurationMS: 200000},
	} {
		g.ListID = 1

		id, err := s.store.AddSong(ctx, &g)
		if err != nil {
			t.Fatal(err)
		}

		ids = append(ids, id)
	}

	code, body := do(t, c, "GET", ts.URL+"/api/lists/1/match", "")
	if code != 200 {
		t.Fatalf("draw match: %d %s", code, body)
	}

	var m struct {
		Left struct {
			ID int64 `json:"id"`
		} `json:"left"`
		Right struct {
			ID int64 `json:"id"`
		} `json:"right"`
	}
	if err := json.Unmarshal([]byte(body), &m); err != nil {
		t.Fatal(err)
	}

	if code, _ := do(t, c, "POST", ts.URL+"/api/lists/1/match",
		`{"left":`+jsonInt(m.Left.ID)+`,"right":`+jsonInt(m.Right.ID)+`,"winner":`+jsonInt(m.Left.ID)+`}`); code != 200 {
		t.Fatal("record match")
	}

	// active list: every pool mutation is refused
	if code, _ := do(t, c, "POST", ts.URL+"/api/lists/1/pool", ""); code != 409 {
		t.Fatal("pull should be refused while ranking")
	}

	if code, _ := do(t, c, "POST", ts.URL+"/api/lists/1/songs", `{"jf_id":"x"}`); code != 409 {
		t.Fatal("add should be refused while ranking")
	}

	if code, _ := do(t, c, "DELETE", ts.URL+"/api/lists/1/songs/"+jsonInt(ids[0]), ""); code != 409 {
		t.Fatal("remove should be refused while ranking")
	}

	// reset unlocks the pool again
	if code, _ := do(t, c, "POST", ts.URL+"/api/lists/1/reset", ""); code != 204 {
		t.Fatal("reset")
	}

	if code, _ := do(t, c, "DELETE", ts.URL+"/api/lists/1/songs/"+jsonInt(ids[0]), ""); code != 204 {
		t.Fatal("remove should work after reset")
	}
}

func TestAPIUnmatched(t *testing.T) {
	s, ts := newTestServer(t)
	c := clientWithJar(t)

	if code, _ := do(t, c, "POST", ts.URL+"/api/login", `{"token":"tok"}`); code != 204 {
		t.Fatal("login")
	}

	if code, _ := do(t, c, "POST", ts.URL+"/api/lists",
		`{"name":"Um","source":"jellyfin","top_n":3,"pool_size":32}`); code != 201 {
		t.Fatal("create list")
	}

	ctx := context.Background()

	if err := s.store.SetUnmatched(ctx, 1, []TopTrack{
		{Title: "Lost Song", Artist: "Someone"},
		{Title: "Odd Name", Artist: "Other"},
	}); err != nil {
		t.Fatal(err)
	}

	code, body := do(t, c, "GET", ts.URL+"/api/lists/1/unmatched", "")
	if code != 200 || !strings.Contains(body, "Lost Song") || !strings.Contains(body, "Odd Name") {
		t.Fatalf("unmatched should list stored tracks: %d %s", code, body)
	}

	if !strings.Contains(body, `"id":`) {
		t.Fatalf("each unmatched row needs its own id: %s", body)
	}

	var rows []struct {
		ID     int64  `json:"id"`
		Title  string `json:"title"`
		Artist string `json:"artist"`
	}
	if err := json.Unmarshal([]byte(body), &rows); err != nil {
		t.Fatal(err)
	}

	// dismissing one row by id must leave the other alone, even same title
	if code, _ := do(t, c, "DELETE",
		fmt.Sprintf("%s/api/lists/1/unmatched/%d", ts.URL, rows[0].ID), ""); code != 204 {
		t.Fatal("dismiss unmatched")
	}

	code, body = do(t, c, "GET", ts.URL+"/api/lists/1/unmatched", "")
	if code != 200 || strings.Contains(body, rows[0].Title) || !strings.Contains(body, "Odd Name") {
		t.Fatalf("dismissed entry should be gone: %d %s", code, body)
	}

	if code, body := do(t, c, "DELETE", ts.URL+"/api/lists/1/unmatched/9999", ""); code != http.StatusNotFound {
		t.Fatalf("dismissing a missing row: got %d %s, want 404", code, body)
	}
}

func TestAPIMatchRejectsBadWinner(t *testing.T) {
	s, ts := newTestServer(t)
	c := clientWithJar(t)

	if code, _ := do(t, c, "POST", ts.URL+"/api/login", `{"token":"tok"}`); code != 204 {
		t.Fatal("login")
	}

	if code, _ := do(t, c, "POST", ts.URL+"/api/lists",
		`{"name":"L","source":"jellyfin","top_n":2,"pool_size":32}`); code != 201 {
		t.Fatal("create list")
	}

	ctx := context.Background()

	ids := make([]int64, 0, 3)

	for _, jf := range []string{"a", "b", "c"} {
		id, err := s.store.AddSong(ctx, &Song{ListID: 1, JfID: jf, Title: jf, Artist: "x", DurationMS: 200000})
		if err != nil {
			t.Fatal(err)
		}

		ids = append(ids, id)
	}

	code, body := do(t, c, "POST", ts.URL+"/api/lists/1/match",
		`{"left":`+jsonInt(ids[0])+`,"right":`+jsonInt(ids[1])+`,"winner":`+jsonInt(ids[2])+`}`)
	if code != http.StatusBadRequest {
		t.Fatalf("winner outside the pair: got %d %s, want 400", code, body)
	}

	if code, body := do(t, c, "POST", ts.URL+"/api/lists/99/match",
		`{"left":1,"right":2,"winner":0}`); code != http.StatusNotFound {
		t.Fatalf("match on a missing list: got %d %s, want 404", code, body)
	}

	if code, body := do(t, c, "GET", ts.URL+"/api/lists/99/match", ""); code != http.StatusNotFound {
		t.Fatalf("next match on a missing list: got %d %s, want 404", code, body)
	}

	if code, _ := do(t, c, "POST", ts.URL+"/api/lists/1/finish", ""); code != 204 {
		t.Fatal("finish")
	}

	code, body = do(t, c, "POST", ts.URL+"/api/lists/1/match",
		`{"left":`+jsonInt(ids[0])+`,"right":`+jsonInt(ids[1])+`,"winner":`+jsonInt(ids[0])+`}`)
	if code != http.StatusConflict {
		t.Fatalf("match on a finished list: got %d %s, want 409", code, body)
	}
}

func TestAPIDeleteMissingList(t *testing.T) {
	_, ts := newTestServer(t)
	c := clientWithJar(t)

	if code, _ := do(t, c, "POST", ts.URL+"/api/login", `{"token":"tok"}`); code != 204 {
		t.Fatal("login")
	}

	if code, body := do(t, c, "DELETE", ts.URL+"/api/lists/42", ""); code != http.StatusNotFound {
		t.Fatalf("deleting a missing list: got %d %s, want 404", code, body)
	}
}

func TestAPISettingsDelete(t *testing.T) {
	_, ts := newTestServer(t)
	c := clientWithJar(t)

	if code, _ := do(t, c, "POST", ts.URL+"/api/login", `{"token":"tok"}`); code != 204 {
		t.Fatal("login")
	}

	if code, _ := do(t, c, "POST", ts.URL+"/api/settings",
		`{"koito_url":"https://koito.example","koito_key":"k","lastfm_user":"me"}`); code != 204 {
		t.Fatal("save settings")
	}

	code, body := do(t, c, "GET", ts.URL+"/api/settings", "")
	if code != 200 || !strings.Contains(body, "koito.example") {
		t.Fatalf("settings should be stored: %d %s", code, body)
	}

	if code, _ := do(t, c, "DELETE", ts.URL+"/api/settings/koito", ""); code != 204 {
		t.Fatal("delete koito settings")
	}

	code, body = do(t, c, "GET", ts.URL+"/api/settings", "")
	if code != 200 || strings.Contains(body, "koito.example") || !strings.Contains(body, `"key_set":false`) {
		t.Fatalf("koito settings should be gone: %d %s", code, body)
	}

	if !strings.Contains(body, `"me"`) {
		t.Fatalf("deleting koito must keep last.fm: %s", body)
	}

	if code, body := do(t, c, "DELETE", ts.URL+"/api/settings/nope", ""); code != http.StatusBadRequest {
		t.Fatalf("unknown settings group: got %d %s, want 400", code, body)
	}
}

func TestAPILogout(t *testing.T) {
	_, ts := newTestServer(t)
	c := clientWithJar(t)

	if code, _ := do(t, c, "POST", ts.URL+"/api/login", `{"token":"tok"}`); code != 204 {
		t.Fatal("login")
	}

	if code, _ := do(t, c, "GET", ts.URL+"/api/me", ""); code != 204 {
		t.Fatal("session should be valid after login")
	}

	if code, _ := do(t, c, "POST", ts.URL+"/api/logout", ""); code != 204 {
		t.Fatal("logout")
	}

	if code, body := do(t, c, "GET", ts.URL+"/api/me", ""); code != http.StatusUnauthorized {
		t.Fatalf("session should be gone after logout: %d %s", code, body)
	}
}

func TestAPIRematchSong(t *testing.T) {
	s, ts := newTestServer(t)
	c := clientWithJar(t)

	if code, _ := do(t, c, "POST", ts.URL+"/api/login", `{"token":"tok"}`); code != 204 {
		t.Fatal("login")
	}

	if code, _ := do(t, c, "POST", ts.URL+"/api/lists",
		`{"name":"L","source":"jellyfin","top_n":2,"pool_size":32}`); code != 201 {
		t.Fatal("create list")
	}

	ctx := context.Background()

	ids := make([]int64, 0, 2)

	for _, jf := range []string{"a", "b"} {
		id, err := s.store.AddSong(ctx, &Song{ListID: 1, JfID: jf, Title: jf, Artist: "x", DurationMS: 200000})
		if err != nil {
			t.Fatal(err)
		}

		ids = append(ids, id)
	}

	if _, err := s.store.RecordMatch(ctx, 1, ids[0], ids[1], ids[0]); err != nil {
		t.Fatal(err)
	}

	before, err := s.store.Song(ctx, ids[0])
	if err != nil {
		t.Fatal(err)
	}

	// a stand-in Jellyfin that serves one fixed item for any id
	jf := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"Id":"new","AlbumId":"alb","Name":"Fixed","Artists":["New Artist"],
			"Album":"New Album","ProductionYear":2001,"RunTimeTicks":2000000000,"IndexNumber":7}`))
	}))
	t.Cleanup(jf.Close)

	for k, v := range map[string]string{
		"jellyfin_url": jf.URL, "jellyfin_token": "tok", "jellyfin_user_id": "u",
	} {
		if err := s.store.SetSetting(ctx, k, v); err != nil {
			t.Fatal(err)
		}
	}

	code, body := do(t, c, "PUT", ts.URL+"/api/lists/1/songs/"+jsonInt(ids[0]), `{"jf_id":"new"}`)
	if code != http.StatusNoContent {
		t.Fatalf("rematch: %d %s", code, body)
	}

	after, err := s.store.Song(ctx, ids[0])
	if err != nil {
		t.Fatal(err)
	}

	if after.JfID != "new" || after.Title != "Fixed" || after.TrackNumber != 7 {
		t.Fatalf("media pointer not taken from jellyfin: %+v", after)
	}

	if after.Rating != before.Rating || after.Matches != before.Matches {
		t.Fatalf("rematch must keep the ranking: %v/%v -> %v/%v",
			before.Rating, before.Matches, after.Rating, after.Matches)
	}

	if code, body := do(t, c, "PUT", ts.URL+"/api/lists/1/songs/9999", `{"jf_id":"new"}`); code != http.StatusNotFound {
		t.Fatalf("rematch of a missing song: got %d %s, want 404", code, body)
	}

	if code, body := do(t, c, "PUT", ts.URL+"/api/lists/1/songs/"+jsonInt(ids[0]), `{}`); code != http.StatusBadRequest {
		t.Fatalf("rematch without jf_id: got %d %s, want 400", code, body)
	}
}

func TestAPILoginRateLimit(t *testing.T) {
	_, ts := newTestServer(t)
	c := clientWithJar(t)

	for i := range maxLoginFailures {
		code, body := do(t, c, "POST", ts.URL+"/api/login", `{"token":"wrong"}`)
		if code != http.StatusUnauthorized {
			t.Fatalf("attempt %d: got %d %s, want 401", i+1, code, body)
		}
	}

	if code, body := do(t, c, "POST", ts.URL+"/api/login", `{"token":"wrong"}`); code != http.StatusTooManyRequests {
		t.Fatalf("attempt past the limit: got %d %s, want 429", code, body)
	}

	if code, body := do(t, c, "POST", ts.URL+"/api/login", `{"token":"tok"}`); code != http.StatusTooManyRequests {
		t.Fatalf("the right token must stay blocked while limited: got %d %s", code, body)
	}
}

func TestAPIPoolFill(t *testing.T) {
	// the chart top is three tracks the library does not have, so a pull of
	// pool_size entries matches nothing and only a filling pull gets a pool
	chart := []string{"Ghost One", "Ghost Two", "Ghost Three", "Real A", "Real B", "Real C"}
	real := map[string]string{"Real A": "Artist A", "Real B": "Artist B", "Real C": "Artist C"}

	koito := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Token k" {
			t.Errorf("koito auth header: %q", got)
		}

		var b strings.Builder

		b.WriteString(`{"items":[`)

		for i, title := range chart {
			if i > 0 {
				b.WriteString(",")
			}

			artist := "Nobody"
			if a, ok := real[title]; ok {
				artist = a
			}

			fmt.Fprintf(&b, `{"item":{"title":%q,"artists":[{"name":%q}],"listen_count":10}}`, title, artist)
		}

		b.WriteString(`],"has_next_page":false}`)
		_, _ = io.WriteString(w, b.String())
	}))
	t.Cleanup(koito.Close)

	jf := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b strings.Builder

		b.WriteString(`{"Items":[`)

		if artist, ok := real[r.URL.Query().Get("SearchTerm")]; ok {
			fmt.Fprintf(&b, `{"Id":%q,"Name":%q,"Artists":[%q],"RunTimeTicks":2000000000}`,
				"id-"+artist, r.URL.Query().Get("SearchTerm"), artist)
		}

		b.WriteString(`]}`)
		_, _ = io.WriteString(w, b.String())
	}))
	t.Cleanup(jf.Close)

	s, ts := newTestServer(t)
	c := clientWithJar(t)

	if code, _ := do(t, c, "POST", ts.URL+"/api/login", `{"token":"tok"}`); code != 204 {
		t.Fatal("login")
	}

	ctx := context.Background()

	for k, v := range map[string]string{
		"jellyfin_url": jf.URL, "jellyfin_token": "t", "jellyfin_user_id": "u",
		"koito_url": koito.URL, "koito_key": "k",
	} {
		if err := s.store.SetSetting(ctx, k, v); err != nil {
			t.Fatal(err)
		}
	}

	if code, body := do(t, c, "POST", ts.URL+"/api/lists",
		`{"name":"Fill","source":"koito","top_n":2,"pool_size":3}`); code != 201 {
		t.Fatalf("create list: %d %s", code, body)
	}

	if code, body := do(t, c, "POST", ts.URL+"/api/lists/1/pool", ""); code != http.StatusUnprocessableEntity {
		t.Fatalf("a pull that only reaches missing tracks should fail: %d %s", code, body)
	}

	code, body := do(t, c, "POST", ts.URL+"/api/lists/1/pool", `{"fill":true}`)
	if code != http.StatusOK {
		t.Fatalf("filling pull: %d %s", code, body)
	}

	var res struct {
		Added   int `json:"added"`
		Skipped int `json:"skipped"`
	}
	if err := json.Unmarshal([]byte(body), &res); err != nil {
		t.Fatal(err)
	}

	if res.Added != 3 || res.Skipped != 3 {
		t.Fatalf("fill should stop at pool_size: %+v", res)
	}

	code, body = do(t, c, "GET", ts.URL+"/api/lists/1/unmatched", "")
	if code != 200 || strings.Count(body, `"title":`) != 3 {
		t.Fatalf("unmatched should list the three gaps only: %d %s", code, body)
	}
}

func TestAPIQuickConnect(t *testing.T) {
	var approved atomic.Bool

	approved.Store(false)

	jf := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "" {
			t.Errorf("%s needs the client auth header", r.URL.Path)
		}

		switch r.URL.Path {
		case "/QuickConnect/Initiate":
			_, _ = io.WriteString(w, `{"Code":"123456","Secret":"sec"}`)
		case "/QuickConnect/Connect":
			if r.URL.Query().Get("secret") != "sec" {
				t.Errorf("poll secret: %q", r.URL.Query().Get("secret"))
			}

			_, _ = fmt.Fprintf(w, `{"Authenticated":%t}`, approved.Load())
		case "/Users/AuthenticateWithQuickConnect":
			var body struct{ Secret string }
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Secret != "sec" {
				t.Errorf("exchange body: %+v %v", body, err)
			}

			_, _ = io.WriteString(w, `{"AccessToken":"tk","User":{"Id":"u1","Name":"me"}}`)
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	}))
	t.Cleanup(jf.Close)

	_, ts := newTestServer(t)
	c := clientWithJar(t)

	if code, _ := do(t, c, "POST", ts.URL+"/api/login", `{"token":"tok"}`); code != 204 {
		t.Fatal("login")
	}

	code, body := do(t, c, "POST", ts.URL+"/api/jellyfin/quickconnect", `{"url":"`+jf.URL+`/"}`)
	if code != 200 || !strings.Contains(body, `"code":"123456"`) || !strings.Contains(body, `"secret":"sec"`) {
		t.Fatalf("initiate: %d %s", code, body)
	}

	poll := `{"url":"` + jf.URL + `","secret":"sec"}`

	code, body = do(t, c, "POST", ts.URL+"/api/jellyfin/quickconnect/connect", poll)
	if code != http.StatusAccepted || !strings.Contains(body, `"approved":false`) {
		t.Fatalf("unapproved poll should stay pending: %d %s", code, body)
	}

	approved.Store(true)

	code, body = do(t, c, "POST", ts.URL+"/api/jellyfin/quickconnect/connect", poll)
	if code != 200 || !strings.Contains(body, `"user":"me"`) {
		t.Fatalf("approved poll should log in: %d %s", code, body)
	}

	code, body = do(t, c, "GET", ts.URL+"/api/settings", "")
	if code != 200 || !strings.Contains(body, `"url":"`+jf.URL+`"`) || !strings.Contains(body, `"user":"me"`) {
		t.Fatalf("login should be stored: %d %s", code, body)
	}

	if code, body := do(t, c, "POST", ts.URL+"/api/jellyfin/quickconnect", `{"url":""}`); code != 400 {
		t.Fatalf("missing url: got %d %s, want 400", code, body)
	}
}

func TestAPIJellyfinSearchTrackNumber(t *testing.T) {
	jf := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// an untitled track is only identifiable by where it sits in the album
		_, _ = io.WriteString(w, `{"Items":[{"Id":"x","Name":"Untitled","Album":"()",
			"Artists":["Sigur Rós"],"IndexNumber":7,"ParentIndexNumber":2,"RunTimeTicks":40000000}]}`)
	}))
	t.Cleanup(jf.Close)

	s, ts := newTestServer(t)
	c := clientWithJar(t)

	if code, _ := do(t, c, "POST", ts.URL+"/api/login", `{"token":"tok"}`); code != 204 {
		t.Fatal("login")
	}

	ctx := context.Background()

	for k, v := range map[string]string{"jellyfin_url": jf.URL, "jellyfin_token": "t"} {
		if err := s.store.SetSetting(ctx, k, v); err != nil {
			t.Fatal(err)
		}
	}

	code, body := do(t, c, "GET", ts.URL+"/api/jellyfin/search?q=untitled", "")
	if code != 200 || !strings.Contains(body, `"track":7`) || !strings.Contains(body, `"disc":2`) {
		t.Fatalf("search results should carry the album position: %d %s", code, body)
	}
}

func TestAPIPoolUsesPinnedMatch(t *testing.T) {
	chart := []string{"Pinned Chart", "Found Song", "Gone Chart"}

	koito := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b strings.Builder

		b.WriteString(`{"items":[`)

		for i, title := range chart {
			if i > 0 {
				b.WriteString(",")
			}

			fmt.Fprintf(&b, `{"item":{"title":%q,"artists":[{"name":"DJ"}],"listen_count":9}}`, title)
		}

		b.WriteString(`],"has_next_page":false}`)
		_, _ = io.WriteString(w, b.String())
	}))
	t.Cleanup(koito.Close)

	jf := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		// only this chart entry is findable by search
		case "/Items":
			if r.URL.Query().Get("SearchTerm") != "Found Song" {
				_, _ = io.WriteString(w, `{"Items":[]}`)

				return
			}

			_, _ = io.WriteString(w, `{"Items":[{"Id":"found","Name":"Found Song","Artists":["DJ"],"RunTimeTicks":20000000}]}`)
		// a pin resolves an item search cannot see, named as its chart entry
		case "/Users/u/Items/pinned":
			_, _ = io.WriteString(w, `{"Id":"pinned","Name":"Pinned Chart","Artists":["DJ"],"RunTimeTicks":20000000}`)
		case "/Users/u/Items/gone":
			http.NotFound(w, r)
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	}))
	t.Cleanup(jf.Close)

	s, ts := newTestServer(t)
	c := clientWithJar(t)

	if code, _ := do(t, c, "POST", ts.URL+"/api/login", `{"token":"tok"}`); code != 204 {
		t.Fatal("login")
	}

	ctx := context.Background()

	for k, v := range map[string]string{
		"jellyfin_url": jf.URL, "jellyfin_token": "t", "jellyfin_user_id": "u",
		"koito_url": koito.URL, "koito_key": "k",
	} {
		if err := s.store.SetSetting(ctx, k, v); err != nil {
			t.Fatal(err)
		}
	}

	if code, body := do(t, c, "POST", ts.URL+"/api/lists",
		`{"name":"Pins","source":"koito","top_n":2,"pool_size":3}`); code != 201 {
		t.Fatalf("create list: %d %s", code, body)
	}

	for title, jfID := range map[string]string{"Pinned Chart": "pinned", "Gone Chart": "gone"} {
		if err := s.store.SetMapping(ctx, title, "DJ", jfID); err != nil {
			t.Fatal(err)
		}
	}

	code, body := do(t, c, "POST", ts.URL+"/api/lists/1/pool", "")
	if code != 200 {
		t.Fatalf("pull: %d %s", code, body)
	}

	var res struct {
		Added   int `json:"added"`
		Skipped int `json:"skipped"`
	}
	if err := json.Unmarshal([]byte(body), &res); err != nil {
		t.Fatal(err)
	}

	if res.Added != 2 || res.Skipped != 1 {
		t.Fatalf("a pin should resolve what search cannot: %+v", res)
	}

	// a pin whose item is gone is dropped, so it cannot miss forever
	if _, err := s.store.Mapping(ctx, "Gone Chart", "DJ"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("stale pin should be deleted, got %v", err)
	}

	if _, err := s.store.Mapping(ctx, "Pinned Chart", "DJ"); err != nil {
		t.Fatalf("a used pin should stay: %v", err)
	}
}

func TestAPIAddSongRecordsMapping(t *testing.T) {
	jf := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"Id":"x","Name":"Real Song","Artists":["DJ"],"RunTimeTicks":20000000}`)
	}))
	t.Cleanup(jf.Close)

	s, ts := newTestServer(t)
	c := clientWithJar(t)

	if code, _ := do(t, c, "POST", ts.URL+"/api/login", `{"token":"tok"}`); code != 204 {
		t.Fatal("login")
	}

	ctx := context.Background()

	for k, v := range map[string]string{
		"jellyfin_url": jf.URL, "jellyfin_token": "t", "jellyfin_user_id": "u",
	} {
		if err := s.store.SetSetting(ctx, k, v); err != nil {
			t.Fatal(err)
		}
	}

	if code, body := do(t, c, "POST", ts.URL+"/api/lists",
		`{"name":"Map","source":"jellyfin","top_n":2,"pool_size":4}`); code != 201 {
		t.Fatalf("create list: %d %s", code, body)
	}

	if code, body := do(t, c, "POST", ts.URL+"/api/lists/1/songs",
		`{"jf_id":"x","title":"What Does Your Soul Look Like , Pt. 4","artist":"DJ Shadow"}`); code != 201 {
		t.Fatalf("add song: %d %s", code, body)
	}

	jfID, err := s.store.Mapping(ctx, "What Does Your Soul Look Like , Pt. 4", "DJ Shadow")
	if err != nil || jfID != "x" {
		t.Fatalf("a hand match should be pinned: %q %v", jfID, err)
	}
}

func TestAPIURLFromConfig(t *testing.T) {
	jf := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/QuickConnect/Initiate" {
			_, _ = io.WriteString(w, `{"Code":"123456","Secret":"sec"}`)

			return
		}

		_, _ = io.WriteString(w, `{"Items":[{"Id":"x","Name":"Song","Artists":["A"],"RunTimeTicks":20000000}]}`)
	}))
	t.Cleanup(jf.Close)

	s, ts := newTestServer(t)
	s.jfURL = jf.URL

	c := clientWithJar(t)

	if code, _ := do(t, c, "POST", ts.URL+"/api/login", `{"token":"tok"}`); code != 204 {
		t.Fatal("login")
	}

	// the token stays in the database, the server address comes from the flag
	if err := s.store.SetSetting(context.Background(), "jellyfin_token", "t"); err != nil {
		t.Fatal(err)
	}

	if code, body := do(t, c, "GET", ts.URL+"/api/jellyfin/search?q=song", ""); code != 200 {
		t.Fatalf("search should use the configured url: %d %s", code, body)
	}

	code, body := do(t, c, "GET", ts.URL+"/api/settings", "")
	if code != 200 || !strings.Contains(body, `"url":"`+jf.URL+`"`) || !strings.Contains(body, `"locked":true`) {
		t.Fatalf("settings should report the configured url as locked: %d %s", code, body)
	}

	// a body url cannot point the server elsewhere once one is configured
	if code, body := do(t, c, "POST", ts.URL+"/api/jellyfin/quickconnect",
		`{"url":"https://wrong.example"}`); code != 200 {
		t.Fatalf("quick connect should ignore the body url: %d %s", code, body)
	}
}

func TestAPIMissedRowsCarryTheAlbum(t *testing.T) {
	albums := map[string]string{"/apis/web/v1/album/11": "Reich: Drumming", "/apis/web/v1/album/12": "Six Pianos"}

	koito := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if title, ok := albums[r.URL.Path]; ok {
			_, _ = fmt.Fprintf(w, `{"id":0,"title":%q}`, title)

			return
		}

		// two chart entries that match, two that miss with only an album id
		_, _ = io.WriteString(w, `{"items":[
			{"item":{"title":"Found One","artists":[{"name":"A"}],"album_id":1,"listen_count":3}},
			{"item":{"title":"Found Two","artists":[{"name":"B"}],"album_id":2,"listen_count":2}},
			{"item":{"title":"Six Pianos","artists":[{"name":"Steve Reich"}],"album_id":11,"listen_count":2}},
			{"item":{"title":"Six Pianos","artists":[{"name":"Steve Reich"}],"album_id":12,"listen_count":1}}
		],"has_next_page":false}`)
	}))
	t.Cleanup(koito.Close)

	jf := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// the library holds the two findable chart tracks and neither Six Pianos
		known := map[string]string{"Found One": "A", "Found Two": "B"}

		term := r.URL.Query().Get("SearchTerm")

		artist, ok := known[term]
		if !ok {
			_, _ = io.WriteString(w, `{"Items":[]}`)

			return
		}

		_, _ = fmt.Fprintf(w, `{"Items":[{"Id":%q,"Name":%q,"Artists":[%q],"RunTimeTicks":20000000}]}`,
			term, term, artist)
	}))
	t.Cleanup(jf.Close)

	s, ts := newTestServer(t)
	c := clientWithJar(t)

	if code, _ := do(t, c, "POST", ts.URL+"/api/login", `{"token":"tok"}`); code != 204 {
		t.Fatal("login")
	}

	ctx := context.Background()

	for k, v := range map[string]string{
		"jellyfin_url": jf.URL, "jellyfin_token": "t", "jellyfin_user_id": "u",
		"koito_url": koito.URL, "koito_key": "k",
	} {
		if err := s.store.SetSetting(ctx, k, v); err != nil {
			t.Fatal(err)
		}
	}

	if code, body := do(t, c, "POST", ts.URL+"/api/lists",
		`{"name":"Albums","source":"koito","top_n":2,"pool_size":4}`); code != 201 {
		t.Fatalf("create list: %d %s", code, body)
	}

	if code, body := do(t, c, "POST", ts.URL+"/api/lists/1/pool", ""); code != 200 {
		t.Fatalf("pull: %d %s", code, body)
	}

	code, body := do(t, c, "GET", ts.URL+"/api/lists/1/unmatched", "")
	if code != 200 {
		t.Fatalf("unmatched: %d %s", code, body)
	}

	var rows []struct {
		Title  string `json:"title"`
		Artist string `json:"artist"`
		Album  string `json:"album"`
	}
	if err := json.Unmarshal([]byte(body), &rows); err != nil {
		t.Fatal(err)
	}

	if len(rows) != 2 {
		t.Fatalf("both misses should be reported: %s", body)
	}

	// the two rows are told apart only by the album the chart id names
	if rows[0].Album != "Reich: Drumming" || rows[1].Album != "Six Pianos" {
		t.Fatalf("missed rows should carry their album: %+v", rows)
	}
}

func TestAPIPoolDropsDuplicateItems(t *testing.T) {
	koito := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// the same recording sits on two albums, so the chart lists it twice
		_, _ = io.WriteString(w, `{"items":[
			{"item":{"title":"Six Pianos","artists":[{"name":"Steve Reich"}],"album_id":11,"listen_count":9}},
			{"item":{"title":"Other Song","artists":[{"name":"Someone"}],"album_id":12,"listen_count":8}},
			{"item":{"title":"Six Pianos","artists":[{"name":"Steve Reich"}],"album_id":13,"listen_count":7}}
		],"has_next_page":false}`)
	}))
	t.Cleanup(koito.Close)

	jf := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// both Six Pianos entries resolve to the one item the library holds
		if r.URL.Query().Get("SearchTerm") == "Other Song" {
			_, _ = io.WriteString(w, `{"Items":[{"Id":"other","Name":"Other Song","Artists":["Someone"],"RunTimeTicks":20000000}]}`)

			return
		}

		_, _ = io.WriteString(w, `{"Items":[{"Id":"singleton","Name":"Six Pianos","Artists":["Steve Reich"],"RunTimeTicks":20000000}]}`)
	}))
	t.Cleanup(jf.Close)

	s, ts := newTestServer(t)
	c := clientWithJar(t)

	if code, _ := do(t, c, "POST", ts.URL+"/api/login", `{"token":"tok"}`); code != 204 {
		t.Fatal("login")
	}

	ctx := context.Background()

	for k, v := range map[string]string{
		"jellyfin_url": jf.URL, "jellyfin_token": "t", "jellyfin_user_id": "u",
		"koito_url": koito.URL, "koito_key": "k",
	} {
		if err := s.store.SetSetting(ctx, k, v); err != nil {
			t.Fatal(err)
		}
	}

	if code, body := do(t, c, "POST", ts.URL+"/api/lists",
		`{"name":"Dup","source":"koito","top_n":2,"pool_size":4}`); code != 201 {
		t.Fatalf("create list: %d %s", code, body)
	}

	code, body := do(t, c, "POST", ts.URL+"/api/lists/1/pool", "")
	if code != 200 {
		t.Fatalf("pull: %d %s", code, body)
	}

	var res struct {
		Added     int `json:"added"`
		Duplicate int `json:"duplicate"`
	}
	if err := json.Unmarshal([]byte(body), &res); err != nil {
		t.Fatal(err)
	}

	if res.Duplicate != 1 || res.Added != 2 {
		t.Fatalf("one item, listed twice, enters the pool once: %+v", res)
	}

	songs, err := s.store.Songs(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}

	seen := map[string]int{}
	for _, g := range songs {
		seen[g.JfID]++
	}

	if seen["singleton"] != 1 {
		t.Fatalf("a pool must hold one row per jellyfin item: %+v", seen)
	}
}

func TestAPIDuplicateEntryStaysResolvable(t *testing.T) {
	koito := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/apis/web/v1/album/13" {
			_, _ = io.WriteString(w, `{"id":13,"title":"Six Pianos"}`)

			return
		}

		_, _ = io.WriteString(w, `{"items":[
			{"item":{"title":"Six Pianos","artists":[{"name":"Steve Reich"}],"album_id":11,"listen_count":9}},
			{"item":{"title":"Other Song","artists":[{"name":"Someone"}],"album_id":12,"listen_count":8}},
			{"item":{"title":"Six Pianos","artists":[{"name":"Steve Reich"}],"album_id":13,"listen_count":7}}
		],"has_next_page":false}`)
	}))
	t.Cleanup(koito.Close)

	jf := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("SearchTerm") == "Other Song" {
			_, _ = io.WriteString(w, `{"Items":[{"Id":"other","Name":"Other Song","Artists":["Someone"],"RunTimeTicks":20000000}]}`)

			return
		}

		_, _ = io.WriteString(w, `{"Items":[{"Id":"singleton","Name":"Six Pianos","Artists":["Steve Reich"],"RunTimeTicks":20000000}]}`)
	}))
	t.Cleanup(jf.Close)

	s, ts := newTestServer(t)
	c := clientWithJar(t)

	if code, _ := do(t, c, "POST", ts.URL+"/api/login", `{"token":"tok"}`); code != 204 {
		t.Fatal("login")
	}

	ctx := context.Background()

	for k, v := range map[string]string{
		"jellyfin_url": jf.URL, "jellyfin_token": "t", "jellyfin_user_id": "u",
		"koito_url": koito.URL, "koito_key": "k",
	} {
		if err := s.store.SetSetting(ctx, k, v); err != nil {
			t.Fatal(err)
		}
	}

	if code, body := do(t, c, "POST", ts.URL+"/api/lists",
		`{"name":"Dup","source":"koito","top_n":2,"pool_size":4}`); code != 201 {
		t.Fatalf("create list: %d %s", code, body)
	}

	if code, body := do(t, c, "POST", ts.URL+"/api/lists/1/pool", ""); code != 200 {
		t.Fatalf("pull: %d %s", code, body)
	}

	code, body := do(t, c, "GET", ts.URL+"/api/lists/1/unmatched", "")
	if code != 200 {
		t.Fatalf("unmatched: %d %s", code, body)
	}

	var rows []struct {
		Title         string `json:"title"`
		Album         string `json:"album"`
		Reason        string `json:"reason"`
		MatchedTitle  string `json:"matched_title"`
		MatchedArtist string `json:"matched_artist"`
		MatchedAlbum  string `json:"matched_album"`
	}
	if err := json.Unmarshal([]byte(body), &rows); err != nil {
		t.Fatal(err)
	}

	// the dropped entry is still offered, with the album that tells it apart
	// and the pool item it resolved to
	if len(rows) != 1 || rows[0].Reason != "duplicate" || rows[0].Album != "Six Pianos" ||
		rows[0].MatchedTitle != "Six Pianos" || rows[0].MatchedArtist != "Steve Reich" ||
		rows[0].MatchedAlbum != "" {
		t.Fatalf("a deduped entry should stay resolvable by hand: %s", body)
	}
}

func TestAPIMissingListIs404(t *testing.T) {
	_, ts := newTestServer(t)
	c := clientWithJar(t)

	if code, _ := do(t, c, "POST", ts.URL+"/api/login", `{"token":"tok"}`); code != 204 {
		t.Fatal("login")
	}

	for _, tt := range []struct{ name, method, path string }{
		{"songs", "GET", "/api/lists/9999/songs"},
		{"unmatched", "GET", "/api/lists/9999/unmatched"},
		{"export", "GET", "/api/lists/9999/export.csv"},
		{"reset", "POST", "/api/lists/9999/reset"},
		{"finish", "POST", "/api/lists/9999/finish"},
		{"delete", "DELETE", "/api/lists/9999"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			code, body := do(t, c, tt.method, ts.URL+tt.path, "")
			if code != http.StatusNotFound {
				t.Fatalf("%s %s: got %d, want 404: %s", tt.method, tt.path, code, body)
			}
		})
	}
}

func TestAPICreateListClampsTopN(t *testing.T) {
	_, ts := newTestServer(t)
	c := clientWithJar(t)

	if code, _ := do(t, c, "POST", ts.URL+"/api/login", `{"token":"tok"}`); code != 204 {
		t.Fatal("login")
	}

	if code, body := do(t, c, "POST", ts.URL+"/api/lists",
		`{"name":"bad","source":"jellyfin","top_n":999,"pool_size":10}`); code != 201 {
		t.Fatalf("create: %d %s", code, body)
	}

	code, body := do(t, c, "GET", ts.URL+"/api/lists", "")
	if code != 200 {
		t.Fatalf("lists: %d %s", code, body)
	}

	var lists []struct {
		TopN int `json:"top_n"`
	}
	if err := json.Unmarshal([]byte(body), &lists); err != nil {
		t.Fatal(err)
	}

	if len(lists) != 1 || lists[0].TopN != 10 {
		t.Fatalf("top_n should clamp to the pool size: %s", body)
	}
}

func TestAddSongIsAtomic(t *testing.T) {
	store, err := openStore(t.TempDir() + "/dup.db")
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = store.Close() })

	ctx := context.Background()

	listID, err := store.CreateList(ctx, &List{Name: "L", Source: "jellyfin", TopN: 2, PoolSize: 10})
	if err != nil {
		t.Fatal(err)
	}

	const taps = 8

	var wg sync.WaitGroup

	ids := make([]int64, taps)
	start := make(chan struct{})

	for i := range taps {
		wg.Add(1)

		go func() {
			defer wg.Done()

			<-start

			id, err := store.AddSong(ctx, &Song{ListID: listID, JfID: "same", Title: "T"})
			if err != nil {
				t.Error(err)

				return
			}

			ids[i] = id
		}()
	}

	close(start)
	wg.Wait()

	songs, err := store.Songs(ctx, listID)
	if err != nil {
		t.Fatal(err)
	}

	if len(songs) != 1 {
		t.Fatalf("one Jellyfin item should pool once, got %d rows", len(songs))
	}

	for i, id := range ids {
		if id != songs[0].ID {
			t.Fatalf("tap %d got id %d, want the pooled id %d", i, id, songs[0].ID)
		}
	}
}

func TestAPIArtAsksForTheRequestedWidth(t *testing.T) {
	s, ts := newTestServer(t)
	c := clientWithJar(t)

	if code, _ := do(t, c, "POST", ts.URL+"/api/login", `{"token":"tok"}`); code != 204 {
		t.Fatal("login")
	}

	var query string

	jf := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query = r.URL.RawQuery

		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write([]byte("cover"))
	}))
	defer jf.Close()

	ctx := context.Background()
	for k, v := range map[string]string{"jellyfin_url": jf.URL, "jellyfin_token": "tok"} {
		if err := s.store.SetSetting(ctx, k, v); err != nil {
			t.Fatal(err)
		}
	}

	listID, err := s.store.CreateList(ctx, &List{Name: "L", Source: "jellyfin", TopN: 2, PoolSize: 10})
	if err != nil {
		t.Fatal(err)
	}

	songID, err := s.store.AddSong(ctx, &Song{ListID: listID, JfID: "song", JfAlbumID: "album"})
	if err != nil {
		t.Fatal(err)
	}

	if code, body := do(t, c, "GET", ts.URL+"/api/art/"+jsonInt(songID)+"?w=80", ""); code != 200 {
		t.Fatalf("art: %d %s", code, body)
	}

	if !strings.Contains(query, "fillWidth=80") {
		t.Fatalf("a row width should reach Jellyfin, upstream asked %q", query)
	}

	if code, _ := do(t, c, "GET", ts.URL+"/api/art/"+jsonInt(songID), ""); code != 200 {
		t.Fatal("art without a width")
	}

	if strings.Contains(query, "fillWidth") {
		t.Fatalf("the preview wants the original, upstream asked %q", query)
	}
}

func TestImageWidth(t *testing.T) {
	for _, tt := range []struct {
		name string
		url  string
		want int
	}{
		{"none", "/api/art/1", 0},
		{"row", "/api/art/1?w=80", 80},
		{"too small", "/api/art/1?w=4", 0},
		{"too big", "/api/art/1?w=4000", 0},
		{"not a number", "/api/art/1?w=wide", 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := imageWidth(httptest.NewRequest(http.MethodGet, tt.url, nil)); got != tt.want {
				t.Fatalf("imageWidth(%s) = %d, want %d", tt.url, got, tt.want)
			}
		})
	}
}

func TestAPIStalePinIsRejected(t *testing.T) {
	// the pin's key is chart text, which another entry can share, so the item
	// it names must still look like a match before it is used
	jf := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/Items":
			// the pin must not stop the search from finding the right item
			if r.URL.Query().Get("SearchTerm") == "Other Song" {
				_, _ = io.WriteString(w, `{"Items":[{"Id":"other","Name":"Other Song","Artists":["Someone"],"Album":"Other","RunTimeTicks":20000000}]}`)

				return
			}

			_, _ = io.WriteString(w, `{"Items":[{"Id":"right","Name":"Six Pianos","Artists":["Steve Reich"],"Album":"Drumming","RunTimeTicks":20000000}]}`)
		case "/Users/u/Items/pinned":
			// the pinned item is another recording entirely
			_, _ = io.WriteString(w, `{"Id":"pinned","Name":"Six Pianos","Artists":["Carsten Cording"],"Album":"Six Pianos","RunTimeTicks":20000000}`)
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	}))
	t.Cleanup(jf.Close)

	koito := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"items":[
			{"item":{"title":"Other Song","artists":[{"name":"Someone"}],"listen_count":6}},
			{"item":{"title":"Six Pianos","artists":[{"name":"Steve Reich"}],"listen_count":5}}
		],"has_next_page":false}`)
	}))
	t.Cleanup(koito.Close)

	s, ts := newTestServer(t)
	c := clientWithJar(t)

	if code, _ := do(t, c, "POST", ts.URL+"/api/login", `{"token":"tok"}`); code != 204 {
		t.Fatal("login")
	}

	ctx := context.Background()

	for k, v := range map[string]string{
		"jellyfin_url": jf.URL, "jellyfin_token": "t", "jellyfin_user_id": "u",
		"koito_url": koito.URL, "koito_key": "k",
	} {
		if err := s.store.SetSetting(ctx, k, v); err != nil {
			t.Fatal(err)
		}
	}

	if err := s.store.SetMapping(ctx, "Six Pianos", "Steve Reich", "pinned"); err != nil {
		t.Fatal(err)
	}

	if code, body := do(t, c, "POST", ts.URL+"/api/lists",
		`{"name":"Pin","source":"koito","top_n":2,"pool_size":4}`); code != 201 {
		t.Fatalf("create list: %d %s", code, body)
	}

	if code, body := do(t, c, "POST", ts.URL+"/api/lists/1/pool", ""); code != 200 {
		t.Fatalf("pull: %d %s", code, body)
	}

	// the pull must have matched the chart entry, not replayed the stale pin
	songs, err := s.store.Songs(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}

	ids := map[string]bool{}
	for _, g := range songs {
		ids[g.JfID] = true
	}

	if !ids["right"] || ids["pinned"] {
		t.Fatalf("a stale pin must not decide the match: %v", ids)
	}

	if _, err := s.store.Mapping(ctx, "Six Pianos", "Steve Reich"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a pin that matches nothing should be dropped, got %v", err)
	}
}

func TestAPIMappings(t *testing.T) {
	s, ts := newTestServer(t)
	c := clientWithJar(t)

	if code, _ := do(t, c, "POST", ts.URL+"/api/login", `{"token":"tok"}`); code != 204 {
		t.Fatal("login")
	}

	ctx := context.Background()

	if err := s.store.SetMapping(ctx, "Six Pianos", "Steve Reich", "x"); err != nil {
		t.Fatal(err)
	}

	code, body := do(t, c, "GET", ts.URL+"/api/mappings", "")
	if code != 200 || !strings.Contains(body, `"title":"Six Pianos"`) || !strings.Contains(body, `"jf_id":"x"`) {
		t.Fatalf("settings should list pins: %d %s", code, body)
	}

	if code, _ := do(t, c, "DELETE",
		ts.URL+"/api/mappings?title=Six+Pianos&artist=Steve+Reich", ""); code != 204 {
		t.Fatal("forget a pin")
	}

	if code, _ := do(t, c, "DELETE", ts.URL+"/api/mappings?title=Six+Pianos", ""); code != 404 {
		t.Fatal("forgetting an absent pin should 404")
	}

	if code, body := do(t, c, "GET", ts.URL+"/api/mappings", ""); code != 200 || strings.TrimSpace(body) != "[]" {
		t.Fatalf("the pin should be gone: %d %s", code, body)
	}
}

func TestAPIMappingsShowTarget(t *testing.T) {
	jf := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/Users/u/Items/it1":
			_, _ = io.WriteString(w,
				`{"Id":"it1","Name":"What Does Your Soul Look Like, Pt. 4","Artists":["DJ Shadow"],`+
					`"Album":"Endtroducing.....","RunTimeTicks":20000000}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(jf.Close)

	s, ts := newTestServer(t)
	c := clientWithJar(t)

	if code, _ := do(t, c, "POST", ts.URL+"/api/login", `{"token":"tok"}`); code != 204 {
		t.Fatal("login")
	}

	ctx := context.Background()

	for k, v := range map[string]string{
		"jellyfin_url": jf.URL, "jellyfin_token": "t", "jellyfin_user_id": "u",
	} {
		if err := s.store.SetSetting(ctx, k, v); err != nil {
			t.Fatal(err)
		}
	}

	if err := s.store.SetMapping(ctx, "Soul Pt 4", "DJ Shadow", "it1"); err != nil {
		t.Fatal(err)
	}

	if err := s.store.SetMapping(ctx, "Gone", "SW.", "nope"); err != nil {
		t.Fatal(err)
	}

	code, body := do(t, c, "GET", ts.URL+"/api/mappings", "")
	if code != 200 {
		t.Fatalf("list pins: %d %s", code, body)
	}

	var pins []map[string]any
	if err := json.Unmarshal([]byte(body), &pins); err != nil {
		t.Fatalf("decode pins: %v", err)
	}

	byID := map[string]map[string]any{}
	for _, p := range pins {
		byID[p["jf_id"].(string)] = p
	}

	if got := byID["it1"]["matched_title"]; got != "What Does Your Soul Look Like, Pt. 4" {
		t.Fatalf("pin should name its target: %v in %s", got, body)
	}

	if got := byID["it1"]["matched_artist"]; got != "DJ Shadow" {
		t.Fatalf("pin should name the target artist: %v in %s", got, body)
	}

	if got := byID["it1"]["matched_album"]; got != "Endtroducing....." {
		t.Fatalf("pin should name the target album: %v in %s", got, body)
	}

	// a pin whose item is gone is still listed, target just left empty
	if p, ok := byID["nope"]; !ok || p["matched_title"] != "" {
		t.Fatalf("stale pin should be listed with an empty target: %s", body)
	}
}
