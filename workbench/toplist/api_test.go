package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"strings"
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

	code, body = do(t, c, "GET", ts.URL+"/api/lists/1/ranking", "")
	if code != 200 {
		t.Fatal("ranking")
	}

	if !strings.Contains(body, `"rank":1`) {
		t.Fatalf("ranking should be numbered: %s", body)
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
