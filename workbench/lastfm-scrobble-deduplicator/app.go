package main

import (
	"context"
	"crypto/sha256"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/url"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/cenkalti/backoff/v7"
	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/chromedp"
	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/goccy/go-yaml"
)

type scrobble struct {
	artist        string
	track         string
	timestamp     time.Time
	trackDuration time.Duration
	url           string
}

type durationByTrackByArtist map[string]map[string]string

const (
	customTrackDurationsFile = "track-durations.yaml"
	browserOperationsTimeout = 30 * time.Second
	inputDayFormat           = "02-01-2006"
	lastFMQueryDayFormat     = "2006-01-02"
)

func clickConsentBanner(ctx context.Context) error {
	timeoutCtx, timeoutCancel := context.WithTimeout(ctx, 15*time.Second)
	defer timeoutCancel()

	cookies, err := getCookies(ctx)
	if err != nil {
		return fmt.Errorf("failed to get cookies: %w", err)
	}

	slog.Debug("Got cookies", "cookieCount", len(cookies))

	consentBoxCookieIndex := slices.IndexFunc(cookies, func(cookie *network.Cookie) bool {
		return cookie.Name == "OptanonAlertBoxClosed"
	})

	cookieExpired := false

	if consentBoxCookieIndex != -1 {
		slog.Debug("Consent cookie found")

		consentBoxCookie := cookies[consentBoxCookieIndex]

		if time.Unix(int64(consentBoxCookie.Expires), 0).Before(time.Now()) {
			slog.Info("Consent cookie expired, clicking on banner")

			cookieExpired = true
		}
	}

	if consentBoxCookieIndex == -1 || cookieExpired {
		err = chromedp.Do(timeoutCtx,
			chromedp.WaitVisible(chromedp.ID("onetrust-reject-all-handler")),
			chromedp.Sleep(1*time.Second), // Cookie banner takes a while to come up, we don't want to miss the click
			chromedp.Click(chromedp.ID("onetrust-reject-all-handler")),
			chromedp.Sleep(500*time.Millisecond), // Wait for cookie banner to disappear
		)
		if err != nil {
			if strings.Contains(err.Error(), "context deadline exceeded") {
				slog.Warn("Failed to click on cookie banner, ignoring")
				return nil
			}

			return err
		}

		slog.Debug("Clicked on cookie banner")
	} else {
		slog.Debug("Skipped clicking on cookie banner")
	}

	return nil
}

func libraryURL(c *Config, page int) string {
	u, _ := url.Parse(fmt.Sprintf("https://www.last.fm/user/%s/library?page=%d", c.LastFMUsername, page))

	q := u.Query()
	if !c.From.IsZero() {
		q.Add("from", c.From.Format(lastFMQueryDayFormat))
	}

	if !c.To.IsZero() {
		q.Add("to", c.To.Format(lastFMQueryDayFormat))
	}

	u.RawQuery = q.Encode()

	return u.String()
}

func getStartPage(c *Config) (int, error) {
	timeoutCtx, cancel := context.WithTimeout(c.taskCtx, browserOperationsTimeout)
	defer cancel()

	var (
		pageNumbers   []string
		scrobbleCount int
	)

	noScrobbles := false

	err := chromedp.Do(timeoutCtx,
		chromedp.Func(func(ctx context.Context, t *chromedp.Target) error {
			if err := chromedp.Do(ctx, chromedp.Navigate("https://www.last.fm/user/"+c.LastFMUsername+"/library")); err != nil {
				return fmt.Errorf("failed to navigate to user library: %w", err)
			}

			if c.noLogin {
				if err := clickConsentBanner(ctx); err != nil {
					return fmt.Errorf("failed to click on consent banner: %w", err)
				}
			}

			if err := chromedp.Do(ctx, chromedp.Navigate(libraryURL(c, 1))); err != nil {
				return fmt.Errorf("failed to navigate to user library with from / to dates: %w", err)
			}

			if err := chromedp.Do(ctx, chromedp.WaitVisible(`//h1[@class='content-top-header']`)); err != nil {
				return fmt.Errorf("failed to wait for h1 with content-top-header class: %w", err)
			}

			noDataNodes, err := chromedp.Run(ctx, chromedp.Nodes(`//p[@class='no-data-message']`, chromedp.AtLeast(0)))
			if err != nil {
				return fmt.Errorf("failed to get no-data-message p element: %w", err)
			}
			// Early return if we find no scrobble
			if len(noDataNodes) == 1 {
				noScrobbles = true
				return nil
			}

			scrobbleCountStr, err := chromedp.Run(ctx, chromedp.Text(`//h2[@class='metadata-title' and text()='Scrobbles']/../p`))
			if err != nil {
				return fmt.Errorf("failed to get scrobble count: %w", err)
			}

			scrobbleCountStr = strings.ReplaceAll(scrobbleCountStr, ",", "")

			scrobbleCount, err = strconv.Atoi(scrobbleCountStr)
			if err != nil {
				return fmt.Errorf("failed to convert scrobble count to int: %w", err)
			}

			if c.StartPage != 0 && scrobbleCount > 50 {
				scrobbleCount = c.StartPage * 50
			}

			slog.Info("Scrobbles to process", "count", scrobbleCount)

			if scrobbleCount > 50 {
				pageNumbers, err = chromedp.Run(ctx, chromedp.Evaluate[[]string](`[...document.querySelectorAll('.pagination-page')].map((e) => e.innerText)`))
				if err != nil {
					return fmt.Errorf("failed to get page numbers: %w", err)
				}
			}

			return nil
		}),
	)
	if err != nil {
		return 0, fmt.Errorf("failed to retrieve total pages: %w", err)
	}

	if noScrobbles {
		return 0, ErrNoScrobbles
	}

	if len(pageNumbers) == 0 {
		// There is only one page with less than 50 scrobbles
		if scrobbleCount > 0 {
			return 1, nil
		}

		return 0, errors.New("no pagination found on the page")
	}

	totalPages, err := strconv.Atoi(strings.TrimSpace(strings.Split(pageNumbers[len(pageNumbers)-1], " ")[0]))
	if err != nil {
		return 0, fmt.Errorf("failed to convert total pages number: %w", err)
	}

	slog.Info("Total pages found", "pages", totalPages)

	startPage := totalPages
	if c.StartPage != 0 {
		if c.StartPage > totalPages {
			return 0, fmt.Errorf("start page %d exceeds total pages %d", c.StartPage, totalPages)
		}

		slog.Info("Starting from page", "page", c.StartPage)
		startPage = c.StartPage
	}

	slog.Info("Starting on page", "currentPage", startPage)

	return startPage, nil
}

func getUserTrackDurations(dataDir string) (durationByTrackByArtist, error) {
	customTrackDurationsBytes, err := os.ReadFile(path.Join(dataDir, customTrackDurationsFile))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("failed to read config file: %w", err)
	}

	var userTrackDurations durationByTrackByArtist
	if len(customTrackDurationsBytes) > 0 {
		err = yaml.Unmarshal(customTrackDurationsBytes, &userTrackDurations)
		if err != nil {
			return nil, fmt.Errorf("failed to parse config file: %w", err)
		}
	}

	return userTrackDurations, nil
}

var ErrNoScrobbles = errors.New("no scrobbles found for the selected period")

func getScrobbles(c *Config, currentPage int) ([]scrobble, error) {
	timeoutCtx, timeoutCancel := context.WithTimeout(c.taskCtx, browserOperationsTimeout)
	defer timeoutCancel()

	slog.Debug("get scrobble library page", "page", currentPage)

	err := chromedp.Do(timeoutCtx,
		chromedp.Navigate(libraryURL(c, currentPage)),
		chromedp.WaitVisible(chromedp.CSS(`.top-bar`)),
		// Remove the top bar to avoid clicking on it by accident when deleting scrobbles
		chromedp.Evaluate[chromedp.Void]("let node1 = document.querySelector('.top-bar'); node1.parentNode.removeChild(node1)"),
		chromedp.Evaluate[chromedp.Void]("let node2 = document.querySelector('.masthead'); node2.parentNode.removeChild(node2)"),
	)
	if err != nil {
		return nil, fmt.Errorf("navigating to page %d: %w", currentPage, err)
	}

	scrobbleRows, err := chromedp.Run(timeoutCtx,
		chromedp.Evaluate[[]string](`[...document.querySelectorAll('.chartlist-row')].map((e) => JSON.stringify({
			artist: e.querySelector("input[name='artist_name']")?.value,
			track: e.querySelector("input[name='track_name']")?.value,
			timestamp: e.querySelector("input[name='timestamp']")?.value,
			url: e.querySelector("td.chartlist-name a")?.href
		}))`),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to retrieve scrobble rows: %w", err)
	}

	scrobbles := []scrobble{}

	slog.Info("Scrobbles found on page", "count", len(scrobbleRows))

	for _, row := range scrobbleRows {
		scrobble, err := generateScrobble(row)
		if err != nil {
			slog.Error("Failed to generate scrobble", "error", err)
			continue
		}

		slog.Debug("Generated scrobble", "artist", scrobble.artist, "track", scrobble.track, "timestamp", scrobble.timestamp)
		scrobbles = append(scrobbles, scrobble)
	}

	slices.Reverse(scrobbles)

	return scrobbles, nil
}

type scrobbleRow struct {
	Artist    string `json:"artist"`
	Track     string `json:"track"`
	Timestamp string `json:"timestamp"`
	URL       string `json:"url"`
}

func generateScrobble(row string) (scrobble, error) {
	var r scrobbleRow
	if err := json.Unmarshal([]byte(row), &r); err != nil {
		return scrobble{}, fmt.Errorf("failed to parse row: %w", err)
	}

	r.Artist = strings.TrimSpace(r.Artist)
	r.Track = strings.TrimSpace(r.Track)

	if r.Artist == "" {
		return scrobble{}, fmt.Errorf("artist not found in row: %s", row)
	}

	if r.Track == "" {
		return scrobble{}, fmt.Errorf("track not found in row: %s", row)
	}

	// Timestamp is 1754948517
	timestampInt, err := strconv.ParseInt(strings.TrimSpace(r.Timestamp), 10, 64)
	if err != nil {
		return scrobble{}, fmt.Errorf("failed to parse timestamp: %w", err)
	}

	if r.URL == "" {
		return scrobble{}, errors.New("url not found in row")
	}

	return scrobble{
		artist:    r.Artist,
		track:     r.Track,
		timestamp: time.Unix(timestampInt, 0),
		url:       r.URL,
	}, nil
}

var ErrUnknownTrackAlreadyInMap = errors.New("no duration found in cache or MusicBrainz API, track already saved in unknown track durations")

func getTrackDuration(ctx context.Context, c *Config, userTrackDurations durationByTrackByArtist, s *scrobble) error {
	// Check if track is in userTrackDurations
	if userTrackDurations != nil && userTrackDurations[s.artist] != nil && userTrackDurations[s.artist][s.track] != "" {
		// Convert to duration with 4m0s format
		trackDuration, err := time.ParseDuration(userTrackDurations[s.artist][s.track])
		if err == nil && trackDuration <= 0 {
			err = errors.New("duration must be positive")
		}

		if err != nil {
			// A malformed or non-positive entry would silently disable or
			// mis-fire duplicate detection, so skip the scrobble instead.
			return fmt.Errorf("invalid duration %q in track durations for %s - %s: %w", userTrackDurations[s.artist][s.track], s.artist, s.track, err)
		}

		s.trackDuration = trackDuration
		slog.Debug("Found track duration in user track durations", "artist", s.artist, "track", s.track, "duration", s.trackDuration)

		return nil
	}

	if c.unknownTrackDurations[s.artist] != nil {
		if _, found := c.unknownTrackDurations[s.artist][s.track]; found {
			return ErrUnknownTrackAlreadyInMap
		}
	}

	query := fmt.Sprintf(`artist:"%s" AND recording:"%s"`, s.artist, s.track)
	// Hash the query
	queryHasher := sha256.New()
	queryHasher.Write([]byte(query))
	cacheKey := fmt.Sprintf("mbquery:%x", queryHasher.Sum(nil))

	cacheGetStartTime := time.Now()
	cachedTrackDuration, err := c.cache.Get(ctx, cacheKey)
	slog.Debug("Cache get", "took", time.Since(cacheGetStartTime), "key", cacheKey)

	if err != nil {
		if errors.Is(err, ErrCacheMiss) {
			c.runStats.cacheMisses++

			slog.Debug("Cache miss for track duration query", "artist", s.artist, "track", s.track)

			trackDuration, err := backoff.Retry(ctx, func() (time.Duration, error) {
				return getTrackDurationFromMusicBrainz(c, s.artist, s.track)
			}, backoff.WithBackOff(backoff.NewExponentialBackOff()), backoff.WithMaxTries(10))
			if err != nil {
				return fmt.Errorf("failed to get track duration from MusicBrainz API: %w", err)
			}

			if trackDuration == 0 {
				trackDuration, err = getTrackDurationFromLastFM(c, s.url)
				if err != nil {
					slog.Warn("Could not get track duration from Last.fm", "error", err, "scrobbleURL", s.url)
				}
			}

			if trackDuration <= 0 {
				return addToUnknownTrackDurations(c, s.artist, s.track)
			}

			s.trackDuration = trackDuration
			cacheTrackDuration(ctx, c, cacheKey, trackDuration)
			slog.Debug("Found track duration", "artist", s.artist, "track", s.track, "duration", s.trackDuration)

			return nil
		}

		return fmt.Errorf("failed to get cached track duration: %w", err)
	}

	c.runStats.cacheHits++

	s.trackDuration, err = time.ParseDuration(cachedTrackDuration)
	if err != nil {
		return fmt.Errorf("failed to parse cached track duration: %w", err)
	}

	if s.trackDuration <= 0 {
		cacheDeleteStartTime := time.Now()

		if err := c.cache.Delete(ctx, cacheKey); err != nil {
			slog.Warn("Failed to delete cache entry", "key", cacheKey)
		}

		slog.Debug("Cache delete", "took", time.Since(cacheDeleteStartTime), "key", cacheKey)

		return addToUnknownTrackDurations(c, s.artist, s.track)
	}

	slog.Debug("Cache hit for track duration query", "artist", s.artist, "track", s.track, "duration", s.trackDuration)

	return nil
}

func addToUnknownTrackDurations(c *Config, artist, track string) error {
	if c.unknownTrackDurations[artist] == nil {
		c.unknownTrackDurations[artist] = make(map[string]string)
	}

	if _, found := c.unknownTrackDurations[artist][track]; !found {
		c.unknownTrackDurations[artist][track] = ""
		c.runStats.unknownTrackDurationsCount++
	} else {
		return ErrUnknownTrackAlreadyInMap
	}

	return fmt.Errorf("track %s - %s, saved to unknown track durations", artist, track)
}

func getTrackDurationFromMusicBrainz(c *Config, artist, track string) (time.Duration, error) {
	query := fmt.Sprintf(`artist:"%s" AND recording:"%s"`, artist, track)

	resp, err := c.mb.SearchRecording(query, -1, -1)
	if err != nil {
		return 0, fmt.Errorf("failed to search MusicBrainz: %w", err)
	}

	if len(resp.Recordings) == 0 {
		// Not found, don't return an error and skip setting cache
		return 0, nil
	}

	if len(resp.Recordings) > 1 {
		slog.Debug("Multiple MusicBrainz recordings found, using the first one", "query", query, "count", len(resp.Recordings))

		for i, rec := range resp.Recordings {
			slog.Debug("Recording", "index", i, "artist", rec.ArtistCredit.NameCredits, "track", rec.Title, "duration", rec.Length)
		}
	}

	duration := time.Duration(resp.Recordings[0].Length) * time.Millisecond

	return duration, nil
}

func getTrackDurationFromLastFM(c *Config, url string) (time.Duration, error) {
	var duration time.Duration

	timeoutCtx, timeoutCancel := context.WithTimeout(c.taskCtx, browserOperationsTimeout)
	defer timeoutCancel()

	ctx, cancel := chromedp.NewContext(timeoutCtx)
	defer cancel()

	err := chromedp.Do(ctx,
		chromedp.Navigate(url),
		chromedp.WaitVisible(`//div[@class='header-new-content']`),
	)
	if err != nil {
		return duration, err
	}

	trackDurationText, err := chromedp.Run(ctx, chromedp.Evaluate[string](`[...document.querySelectorAll('.catalogue-metadata-heading')].find((e) => e.innerText == "Length")?.nextElementSibling?.innerText`))
	if err != nil {
		if errors.Is(err, chromedp.ErrJSUndefined) {
			return duration, nil
		}

		return duration, err
	}

	duration, err = time.ParseDuration(strings.ReplaceAll(trackDurationText, ":", "m") + "s")
	if err != nil {
		return duration, err
	}

	slog.Debug("Parsed duration from last.fm", "trackDurationText", trackDurationText, "calculatedDuration", duration)

	return duration, nil
}

func cacheTrackDuration(ctx context.Context, c *Config, cacheKey string, duration time.Duration) {
	cacheSetStartTime := time.Now()
	err := c.cache.Set(ctx, cacheKey, duration.String())
	slog.Debug("Cache set", "took", time.Since(cacheSetStartTime), "key", cacheKey)

	if err != nil {
		slog.Error("Failed to cache track duration", "error", err)
	}
}

func processScrobblesFromStartToEndPage(ctx context.Context, c *Config, startPage int, endPage int, userTrackDurations durationByTrackByArtist) error {
	var prevPageLastScrobble *scrobble

	for currentPage := startPage; currentPage >= endPage; currentPage-- {
		slog.Info("Processing page", "page", currentPage)

		scrobbles, err := backoff.Retry(ctx, func() ([]scrobble, error) {
			return getScrobbles(c, currentPage)
		}, backoff.WithMaxTries(3))
		if err != nil {
			return err
		}

		var (
			previousScrobble *scrobble
			firstScrobble    *scrobble
		)

		for i, currentScrobble := range scrobbles {
			previousScrobble = processPreviousAndCurrentScrobbles(ctx, c, previousScrobble, &currentScrobble, userTrackDurations)
			if i == 0 {
				firstScrobble = &currentScrobble
			}

			c.runStats.processedScrobbles++
		}

		// The previous page's last scrobble is not carried into the row loop:
		// a delete click can only target rows in the current page DOM.
		if prevPageLastScrobble != nil && firstScrobble != nil {
			handlePageBoundary(ctx, c, prevPageLastScrobble, firstScrobble)
		}

		if len(scrobbles) > 0 {
			prevPageLastScrobble = &scrobbles[len(scrobbles)-1]
		} else {
			prevPageLastScrobble = nil
		}
	}

	return nil
}

// isDuplicatePair reports whether two successive scrobbles of the same track
// with distinct timestamps sit below the duplicate threshold.
func isDuplicatePair(prev, cur *scrobble, duplicateThreshold int) bool {
	sameTrack := cur.artist == prev.artist && cur.track == prev.track && cur.timestamp != prev.timestamp

	return sameTrack && belowThreshold(prev, cur, duplicateThreshold)
}

// handlePageBoundary checks the duplicate pair straddling a page boundary.
// The previous page's row is no longer in the DOM, so the in-page scrobble
// (the first row of the current page) is the one deleted.
func handlePageBoundary(ctx context.Context, c *Config, prevPageLast, first *scrobble) {
	if !isDuplicatePair(prevPageLast, first, c.DuplicateThreshold) {
		return
	}

	alreadyHandled := slices.ContainsFunc(c.deletedScrobbles, func(s *scrobble) bool {
		return s.artist == first.artist && s.track == first.track && s.timestamp.Equal(first.timestamp)
	})
	if alreadyHandled {
		return
	}

	slog.Info("🎯 Duplicate scrobble detected at page boundary!", "artist", first.artist, "track", first.track)

	if !c.CanDelete {
		c.deletedScrobbles = append(c.deletedScrobbles, first)
		return
	}

	if err := deleteScrobbleWithRetries(ctx, c, first, true); err != nil {
		slog.Warn("failed to delete boundary duplicate scrobble", "error", err)
		return
	}

	c.deletedScrobbles = append(c.deletedScrobbles, first)
}

func processPreviousAndCurrentScrobbles(ctx context.Context, c *Config, previousScrobble *scrobble, currentScrobble *scrobble, userTrackDurations durationByTrackByArtist) *scrobble {
	err := getTrackDuration(ctx, c, userTrackDurations, currentScrobble)
	if err != nil {
		if !errors.Is(err, ErrUnknownTrackAlreadyInMap) {
			slog.Warn("failed to get track duration, skipping scrobble", "error", err)
		}

		c.runStats.skippedScrobbleUnknownDuration++

		return currentScrobble
	}

	slog.Debug("Track duration found", "artist", currentScrobble.artist, "track", currentScrobble.track, "duration", currentScrobble.trackDuration)

	if previousScrobble != nil {
		if isDuplicatePair(previousScrobble, currentScrobble, c.DuplicateThreshold) {
			slog.Info("🎯 Duplicate scrobble detected!", "artist", currentScrobble.artist, "track", currentScrobble.track, "duration", currentScrobble.trackDuration)

			// The previous (older) scrobble is deleted; record that one so the
			// CSV can be used to undo the deletion. Record only deletions that
			// actually happened.
			if !c.CanDelete {
				c.deletedScrobbles = append(c.deletedScrobbles, previousScrobble)
			} else if err := deleteScrobbleWithRetries(ctx, c, previousScrobble, false); err != nil {
				slog.Warn("failed to delete scrobble", "error", err)
			} else {
				c.deletedScrobbles = append(c.deletedScrobbles, previousScrobble)

				slog.Info("Previous scrobble deleted", "artist", previousScrobble.artist, "track", previousScrobble.track, "timestamp", previousScrobble.timestamp)
			}

			return currentScrobble
		}

		if c.CompleteThreshold > 0 && belowThreshold(previousScrobble, currentScrobble, c.CompleteThreshold) {
			slog.Info("⏳ Incomplete scrobble detected!", "artist", currentScrobble.artist, "track", currentScrobble.track, "previousScrobbleTimestamp", previousScrobble.timestamp, "currentScrobbleTimestamp", currentScrobble.timestamp)

			if !c.CanDelete {
				c.deletedScrobbles = append(c.deletedScrobbles, currentScrobble)
			} else if err := deleteScrobbleWithRetries(ctx, c, currentScrobble, true); err != nil {
				slog.Warn("failed to delete scrobble", "error", err)

				return currentScrobble
			} else {
				c.deletedScrobbles = append(c.deletedScrobbles, currentScrobble)

				slog.Info("Current scrobble deleted", "artist", currentScrobble.artist, "track", currentScrobble.track, "timestamp", currentScrobble.timestamp)
			}

			return previousScrobble
		}
	}

	return currentScrobble
}

// belowThreshold reports whether the time between two successive scrobbles is
// less than pct percent of the current scrobble's track duration. An
// out-of-order timestamp (clock-skewed scrobble) is never below the threshold.
func belowThreshold(prev, cur *scrobble, pct int) bool {
	if cur.timestamp.Before(prev.timestamp) {
		return false
	}

	completionPercentage := min((float64(cur.timestamp.Sub(prev.timestamp))/float64(cur.trackDuration))*100, 100)

	return completionPercentage < float64(pct)
}

// xpathString builds an XPath 1.0 string literal, switching quote kind or
// falling back to concat() when the value contains the active quote character.
func xpathString(s string) string {
	if !strings.Contains(s, `'`) {
		return `'` + s + `'`
	}

	if !strings.Contains(s, `"`) {
		return `"` + s + `"`
	}

	parts := strings.Split(s, `'`)

	lit := make([]string, 0, len(parts)+1)
	for i, p := range parts {
		lit = append(lit, `'`+p+`'`)
		if i < len(parts)-1 {
			lit = append(lit, `"'"`)
		}
	}

	return "concat(" + strings.Join(lit, ",") + ")"
}

// scrobbleXPath locates the timestamp input of the scrobble row matching
// artist and track, so a shared timestamp can't select another track's row.
func scrobbleXPath(artist, track, timestamp string, last bool) string {
	x := `(//tr[contains(@class,'chartlist-row')][.//input[@name='artist_name' and @value=` + xpathString(artist) +
		`]][.//input[@name='track_name' and @value=` + xpathString(track) +
		`]]//input[@name='timestamp' and @value='` + timestamp + `'])`
	if last {
		x += `[last()]`
	}

	return x
}

func deleteScrobble(c *Config, s *scrobble, deleteCurrentScrobble bool) error {
	timeoutCtx, cancel := context.WithTimeout(c.taskCtx, 3*time.Second)
	defer cancel()

	xpathPrefix := scrobbleXPath(s.artist, s.track, strconv.FormatInt(s.timestamp.Unix(), 10), deleteCurrentScrobble)

	slog.Debug("Attempting to delete scrobble", "timestamp", s.timestamp, "xpath", xpathPrefix)

	err := chromedp.Do(timeoutCtx,
		// Click away to close any previous popup
		chromedp.MouseClickXY(0, 0),
		chromedp.Click(xpathPrefix+`/../../../../button`),
		chromedp.WaitVisible(`//tr[contains(@class,'show-focus-controls')]`),
		chromedp.Click(xpathPrefix+`/../../../../button`),
		chromedp.WaitVisible(xpathPrefix+`/../button`),
		chromedp.Click(xpathPrefix+`/../button`),
	)
	if err != nil {
		return fmt.Errorf("failed delete scrobble: %w", err)
	}

	return nil
}

func deleteScrobbleWithRetries(ctx context.Context, c *Config, s *scrobble, deleteCurrentScrobble bool) error {
	_, err := backoff.Retry(ctx, func() (struct{}, error) {
		return struct{}{}, deleteScrobble(c, s, deleteCurrentScrobble)
	}, backoff.WithMaxTries(3))
	if err != nil {
		c.runStats.scrobbleDeleteFails++
		return err
	}

	return nil
}

func logStats(ctx context.Context, c *Config) error {
	c.runStats.elapsedTime = time.Since(c.startTime)

	telegramMessage := fmt.Sprintf("Run of %s\n", c.startTime.Format(time.RFC1123))

	var deletedScrobblesStat string
	if c.CanDelete {
		deletedScrobblesStat = fmt.Sprintf("Duplicated scrobbles deleted: %d", len(c.deletedScrobbles))
	} else {
		deletedScrobblesStat = fmt.Sprintf("Duplicated scrobbles not deleted: %d", len(c.deletedScrobbles))
	}

	messages := []string{
		"Run statistics:",
		deletedScrobblesStat,
		fmt.Sprintf("MusicBrainz API cache hits: %d", c.runStats.cacheHits),
		fmt.Sprintf("MusicBrainz API cache misses: %d", c.runStats.cacheMisses),
		fmt.Sprintf("Scrobbles processed: %d", c.runStats.processedScrobbles),
		fmt.Sprintf("Unknown duration track count: %d", c.runStats.unknownTrackDurationsCount),
		fmt.Sprintf("Scrobbles skipped due to unknown track duration: %d", c.runStats.skippedScrobbleUnknownDuration),
		fmt.Sprintf("Scrobbles not deleted due to error: %d", c.runStats.scrobbleDeleteFails),
		fmt.Sprintf("Elapsed time: %s", c.runStats.elapsedTime.Truncate(time.Millisecond/10)),
	}

	for _, m := range messages {
		slog.Info(m)
		telegramMessage = strings.Join([]string{telegramMessage, m}, "\n")
	}

	if c.telegramBot != nil {
		if err := sendTelegramMessage(ctx, c, telegramMessage); err != nil {
			return fmt.Errorf("failed to send telegram message: %w", err)
		}

		slog.Info("Sent telegram message")
	}

	return nil
}

func writeUnknownTrackDurations(unknownTrackDurations durationByTrackByArtist, dataDir string) error {
	userTrackDurations, err := getUserTrackDurations(dataDir)
	if err != nil {
		return err
	}

	for artist, tracks := range userTrackDurations {
		if unknownTrackDurations[artist] == nil {
			unknownTrackDurations[artist] = make(map[string]string)
		}

		maps.Copy(unknownTrackDurations[artist], tracks)
	}

	bytes, err := yaml.Marshal(unknownTrackDurations)
	if err != nil {
		return fmt.Errorf("failed to marshal unknown track durations to YAML: %w", err)
	}

	bytes = append([]byte("# This file lists tracks that the program could not find a duration for using the MusicBrainz API\n# If a track has an unknown duration, this program will never delete its duplicate scrobbles\n# Specify the duration of each track using the Go time ParseDuration format (ex: 5m06s), then rerun the program\n# You may use it to override a track length, but you must strictly match the scrobble's artist and track name\n\n"), bytes...)

	// Truncate on write: a shorter rewrite must not leave a stale YAML tail.
	err = os.WriteFile(path.Join(dataDir, customTrackDurationsFile), bytes, 0666)
	if err != nil {
		if errors.Is(err, os.ErrPermission) {
			slog.Warn("Failed to save unknown track durations in "+customTrackDurationsFile, "error", err)
			slog.Info(fmt.Sprintf(`Save the following YAML in a file named "%s" in this program's directory and follow the instructions`, customTrackDurationsFile))
			fmt.Println("\n" + string(bytes))

			return nil
		}

		return fmt.Errorf("failed to save unknown track durations file: %w", err)
	}

	slog.Info("Unknown track durations saved to file", "file", path.Join(dataDir, customTrackDurationsFile))

	return nil
}

func exportScrobblesToCSV(c *Config, baseFilename string) error {
	timestamp := c.startTime.Format("20060102-150405")
	filename := fmt.Sprintf("%s-%s.csv", baseFilename, timestamp)

	slices.SortFunc(c.deletedScrobbles, func(s1, s2 *scrobble) int {
		return s1.timestamp.Compare(s2.timestamp)
	})

	file, err := os.Create(path.Join(c.DataDir, filename))
	if err != nil {
		return fmt.Errorf("could not create deleted scrobble file %s: %w", filename, err)
	}
	defer CloseFile(file)

	writer := csv.NewWriter(file)
	defer writer.Flush()

	// header
	_ = writer.Write([]string{"Artist", "Track", "Timestamp", "TimestampString"})

	for _, s := range c.deletedScrobbles {
		record := []string{
			s.artist,
			s.track,
			s.timestamp.Format(time.RFC3339),
			strconv.FormatInt(s.timestamp.Unix(), 10),
		}
		_ = writer.Write(record)
	}

	writer.Flush()

	if err := writer.Error(); err != nil {
		return fmt.Errorf("failed to write deleted scrobbles CSV: %w", err)
	}

	if c.CanDelete {
		slog.Info("Deleted scrobbles saved to file", "file", file.Name())
	} else {
		slog.Info("Would-be deleted scrobbles saved to file", "file", file.Name())
	}

	return nil
}

func finishRun(ctx context.Context, c *Config) error {
	defer c.close()

	// Write the local records first: a Telegram failure must not cost us the
	// CSV and durations files of an already-destructive run.
	if len(c.unknownTrackDurations) > 0 {
		err := writeUnknownTrackDurations(c.unknownTrackDurations, c.DataDir)
		if err != nil {
			return err
		}
	}

	if len(c.deletedScrobbles) > 0 {
		if err := exportScrobblesToCSV(c, "deleted-scrobbles"); err != nil {
			return err
		}
	}

	if err := logStats(ctx, c); err != nil {
		return fmt.Errorf("failed to log stats: %w", err)
	}

	return nil
}

func sendTelegramMessage(ctx context.Context, c *Config, message string) error {
	params := &bot.SendMessageParams{
		ParseMode: models.ParseModeMarkdown,
		ChatID:    c.TelegramChatID,
		Text:      bot.EscapeMarkdown(message),
	}

	_, err := c.telegramBot.SendMessage(ctx, params)
	if err != nil {
		return err
	}

	return nil
}
