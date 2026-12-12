package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
)

// TopTrack is one entry of a most-played chart from any source.
type TopTrack struct {
	Title  string
	Artist string
	Plays  int
}

func httpGet(ctx context.Context, hc *http.Client, u string, header map[string]string) ([]byte, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, 0, err
	}

	for k, v := range header {
		req.Header.Set(k, v)
	}

	resp, err := hc.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))

	return body, resp.StatusCode, err
}

// topKoito pulls the all-time top tracks from a Koito instance,
// paging until the limit is met.
func topKoito(ctx context.Context, hc *http.Client, base, apiKey string, limit int) ([]TopTrack, error) {
	var out []TopTrack

	for page := 1; len(out) < limit; page++ {
		// without an explicit period the deployed server returns an empty chart
		u := strings.TrimSuffix(base, "/") +
			"/apis/web/v1/top/tracks?limit=50&page=" + strconv.Itoa(page) + "&period=all_time"

		body, status, err := httpGet(ctx, hc, u, map[string]string{"Authorization": "Token " + apiKey})
		if err != nil {
			return nil, err
		}

		if status != http.StatusOK {
			return nil, fmt.Errorf("koito returned %d", status)
		}

		var res struct {
			Items []struct {
				Item struct {
					Title       string                  `json:"title"`
					Artists     []struct{ Name string } `json:"artists"`
					ListenCount int64                   `json:"listen_count"`
				} `json:"item"`
			} `json:"items"`
			HasNextPage bool `json:"has_next_page"`
		}
		if err := json.Unmarshal(body, &res); err != nil {
			return nil, err
		}

		for _, it := range res.Items {
			artist := ""
			if len(it.Item.Artists) > 0 {
				artist = it.Item.Artists[0].Name
			}

			out = append(out, TopTrack{Title: it.Item.Title, Artist: artist, Plays: int(it.Item.ListenCount)})
		}

		if !res.HasNextPage {
			break
		}
	}

	return out[:min(len(out), limit)], nil
}

// topLastfm pulls the all-time top tracks for a user from Last.fm.
func topLastfm(ctx context.Context, hc *http.Client, apiKey, user string, limit int) ([]TopTrack, error) {
	u := "https://ws.audioscrobbler.com/2.0/?" + url.Values{
		"method":  {"user.gettoptracks"},
		"user":    {user},
		"api_key": {apiKey},
		"format":  {"json"},
		"limit":   {strconv.Itoa(min(limit, 200))},
	}.Encode()

	body, status, err := httpGet(ctx, hc, u, nil)
	if err != nil {
		return nil, err
	}

	if status != http.StatusOK {
		return nil, fmt.Errorf("last.fm returned %d", status)
	}

	var res struct {
		TopTracks struct {
			Track []struct {
				Name      string                `json:"name"`
				Artist    struct{ Name string } `json:"artist"`
				PlayCount json.Number           `json:"playcount"`
			} `json:"track"`
		} `json:"toptracks"`
	}
	if err := json.Unmarshal(body, &res); err != nil {
		return nil, err
	}

	out := make([]TopTrack, 0, len(res.TopTracks.Track))
	for _, t := range res.TopTracks.Track {
		plays, _ := t.PlayCount.Int64()
		out = append(out, TopTrack{Title: t.Name, Artist: t.Artist.Name, Plays: int(plays)})
	}

	return out, nil
}

// topJellyfin pulls the most played tracks straight from the server.
func topJellyfin(ctx context.Context, jf *jfClient, limit int) ([]TopTrack, error) {
	items, err := jf.topByPlays(ctx, limit)
	if err != nil {
		return nil, err
	}

	out := make([]TopTrack, 0, len(items))
	for _, i := range items {
		t := TopTrack{Title: i.Name, Artist: i.artist()}
		if i.UserData != nil {
			t.Plays = i.UserData.PlayCount
		}

		out = append(out, t)
	}

	return out, nil
}

func norm(s string) string {
	var b strings.Builder

	for _, r := range strings.ToLower(s) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
		default:
			b.WriteRune(' ')
		}
	}

	return strings.Join(strings.Fields(b.String()), " ")
}

func matchScore(item jfItem, t TopTrack) int {
	score := func(want, have string) int {
		switch {
		case want == have:
			return 2
		case strings.Contains(have, want) || strings.Contains(want, have):
			return 1
		default:
			return 0
		}
	}

	return score(norm(t.Title), norm(item.Name)) + score(norm(t.Artist), norm(item.artist()))
}

// matchTrack resolves a chart entry to a Jellyfin audio item.
func matchTrack(ctx context.Context, jf *jfClient, t TopTrack) (*jfItem, error) {
	items, err := jf.searchTracks(ctx, t.Title)
	if err != nil {
		return nil, err
	}

	if len(items) == 0 {
		return nil, nil
	}

	sort.SliceStable(items, func(x, y int) bool {
		return matchScore(items[x], t) > matchScore(items[y], t)
	})

	best := items[0]
	if matchScore(best, t) < 3 {
		return nil, nil
	}

	return &best, nil
}
