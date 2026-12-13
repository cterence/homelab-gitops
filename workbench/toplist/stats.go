package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"

	"golang.org/x/sync/errgroup"
)

// TopTrack is one entry of a most-played chart from any source. Album is only
// set when the source knows it, and AlbumID when it only knows the id: it tells
// apart two rows that would otherwise read the same.
type TopTrack struct {
	Title   string
	Artist  string
	Album   string
	AlbumID int
	Plays   int
	// Reason is set on a report row only: "duplicate" means the entry resolved
	// to an item the pool already holds.
	Reason string
	// Matched is set on duplicate report rows: the pooled item's display line.
	Matched string
}

// matchedLine builds a duplicate report row's display line, mirroring the
// UI's meta() join of non-empty parts.
func matchedLine(s Song) string {
	parts := make([]string, 0, 3)

	for _, p := range []string{s.Title, s.Artist, s.Album} {
		if p != "" {
			parts = append(parts, p)
		}
	}

	return strings.Join(parts, " · ")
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
					AlbumID     int                     `json:"album_id"`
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

			out = append(out, TopTrack{
				Title: it.Item.Title, Artist: artist, AlbumID: it.Item.AlbumID,
				Plays: int(it.Item.ListenCount),
			})
		}

		if !res.HasNextPage || len(res.Items) == 0 {
			// an empty page ends the chart even if the server claims another
			break
		}
	}

	out = out[:min(len(out), limit)]
	// the album has to be known before matching, not just for the report: two
	// recordings of one song differ only in it
	nameAlbums(ctx, hc, base, apiKey, out)

	return out, nil
}

// nameAlbums turns the chart's album ids into names, one lookup per distinct
// album, so a chart of 100 tracks costs a handful of requests.
func nameAlbums(ctx context.Context, hc *http.Client, base, apiKey string, tracks []TopTrack) {
	ids := make(map[int]bool)

	for _, t := range tracks {
		if t.AlbumID != 0 {
			ids[t.AlbumID] = true
		}
	}

	var mu sync.Mutex

	names := make(map[int]string, len(ids))

	grp, gctx := errgroup.WithContext(ctx)
	grp.SetLimit(poolWorkers)

	for id := range ids {
		grp.Go(func() error {
			title, err := koitoAlbumTitle(gctx, hc, base, apiKey, id)
			if err != nil {
				// an unknown album only costs the tie-break
				return nil //nolint:nilerr
			}

			mu.Lock()
			names[id] = title
			mu.Unlock()

			return nil
		})
	}

	_ = grp.Wait()

	for i := range tracks {
		if tracks[i].Album == "" {
			tracks[i].Album = names[tracks[i].AlbumID]
		}
	}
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
		t := TopTrack{Title: i.Name, Artist: i.artist(), Album: i.Album}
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

// albumScore ranks two equally named candidates. It never decides whether a
// match is accepted, only which of several recordings of one song is meant.
func albumScore(item jfItem, t TopTrack) int {
	want, have := norm(t.Album), norm(item.Album)

	switch {
	case want == "":
		return 0
	case want == have:
		return 2
	case strings.Contains(have, want) || strings.Contains(want, have):
		return 1
	default:
		return 0
	}
}

func matchScore(item jfItem, t TopTrack) int {
	// version noise ("2011 Remaster", "- Single Version") must not sink a match
	titleScore := func(want, have string) int {
		switch {
		case norm(want) == norm(have), norm(titleCore(want)) == norm(titleCore(have)):
			return 2
		// "X, Pt. 4" and "X, Part 4" name the same track, and so does dropping
		// the number: the album carries at most one of each part
		case titleStem(want) != "" && norm(titleStem(want)) == norm(titleStem(have)):
			return 1
		case strings.Contains(norm(have), norm(want)) || strings.Contains(norm(want), norm(have)):
			return 1
		default:
			return 0
		}
	}

	// featuring credits must not sink an artist match: "A feat. B" is A
	artistScore := func(want, have string) int {
		switch {
		case want == have, artistCore(want) == artistCore(have):
			return 2
		case strings.Contains(have, want) || strings.Contains(want, have):
			return 1
		default:
			return 0
		}
	}

	return titleScore(t.Title, item.Name) + artistScore(norm(t.Artist), norm(item.artist()))
}

// artistCore strips featuring credits: "A feat. B" -> "A".
func artistCore(s string) string {
	for _, sep := range []string{" feat", " ft.", " featuring", " x ", "with"} {
		if i := strings.Index(strings.ToLower(s), sep); i > 0 {
			return strings.TrimSpace(s[:i])
		}
	}

	return s
}

// titleCore strips version noise from a title: "X (2011 Remaster)" -> "X".
func titleCore(s string) string {
	if i := strings.IndexAny(s, "(["); i > 0 {
		s = s[:i]
	}

	if i := strings.Index(s, " - "); i > 0 {
		s = s[:i]
	}

	return strings.TrimSpace(s)
}

// partSuffix matches a trailing part or volume number: "X, Pt. 4", "X, Part 4".
var partSuffix = regexp.MustCompile(`(?i)[\s,]*[(\[]?\s*(?:pt|part|vol|volume)\.?\s*\d+\s*[)\]]?\s*$`)

// titleStem drops that trailing number, so a chart entry written "X, Pt. 4"
// still reaches the item a library files as "X, Part 4" and the other way
// round; the number itself is what the two spellings disagree on.
func titleStem(s string) string {
	stem := strings.TrimSpace(partSuffix.ReplaceAllString(s, ""))

	if norm(stem) == "" {
		return ""
	}

	return stem
}

// searchTerm tidies a chart title before it goes to Jellyfin. A stray space
// before the punctuation ("Like , Pt. 4") makes the server miss the item whose
// name is "Like, Pt. 4", and the score would have accepted it.
func searchTerm(s string) string {
	s = strings.Join(strings.Fields(s), " ")

	for _, p := range []string{",", ".", ";", ":", "!", "?", ")", "]"} {
		s = strings.ReplaceAll(s, " "+p, p)
	}

	return s
}

// matchTrack resolves a chart entry to a Jellyfin audio item. Several query
// shapes are tried so slightly different names still land: the full title,
// the title without version noise, then title plus artist.
func matchTrack(ctx context.Context, jf *jfClient, t TopTrack) (*jfItem, error) {
	terms := []string{searchTerm(t.Title)}

	if core := titleCore(t.Title); core != t.Title {
		terms = append(terms, searchTerm(core))
	}

	// "Pt. 4" and "Part 4" are the same track written two ways, and a library
	// search wants the literal words, so drop the number before the artist
	if stem := titleStem(t.Title); stem != "" && stem != t.Title {
		terms = append(terms, searchTerm(stem))
	}

	terms = append(terms, searchTerm(t.Title+" "+t.Artist))

	// last resort: the item's title may differ entirely, the artist still finds it
	if t.Artist != "" {
		terms = append(terms, t.Artist)
	}

	for _, term := range terms {
		items, err := jf.searchTracks(ctx, term)
		if err != nil {
			return nil, err
		}

		if len(items) == 0 {
			continue
		}

		// equal scores are broken by the album: two recordings of one song have
		// the same title and artist, and the album is what tells them apart
		sort.SliceStable(items, func(x, y int) bool {
			sx, sy := matchScore(items[x], t), matchScore(items[y], t)
			if sx != sy {
				return sx > sy
			}

			return albumScore(items[x], t) > albumScore(items[y], t)
		})

		if matchScore(items[0], t) >= 3 {
			best := items[0]

			return &best, nil
		}
	}

	return nil, nil
}

// koitoAlbumTitle names one album. The chart only carries album_id, so the
// report cannot show an album name without asking for it.
func koitoAlbumTitle(ctx context.Context, hc *http.Client, base, apiKey string, id int) (string, error) {
	u := strings.TrimSuffix(base, "/") + "/apis/web/v1/album/" + strconv.Itoa(id)

	body, status, err := httpGet(ctx, hc, u, map[string]string{"Authorization": "Token " + apiKey})
	if err != nil {
		return "", err
	}

	if status != http.StatusOK {
		return "", fmt.Errorf("koito returned %d", status)
	}

	var out struct {
		Title string `json:"title"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return "", err
	}

	return out.Title, nil
}
