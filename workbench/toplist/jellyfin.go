package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
)

// jfAuthHeaderBody is the auth params without the "MediaBrowser " scheme;
// Jellyfin 10.11 wants them in the Authorization header, older servers in
// X-Emby-Authorization, so both are sent.
const jfAuthHeaderBody = `Client="Toplist", Device="Toplist", DeviceId="toplist", Version="1.0"`

type jfItem struct {
	ID                string            `json:"Id"`
	AlbumID           string            `json:"AlbumId"`
	Name              string            `json:"Name"`
	AlbumArtist       string            `json:"AlbumArtist"`
	Artists           []string          `json:"Artists"`
	Album             string            `json:"Album"`
	ProductionYear    int               `json:"ProductionYear"`
	IndexNumber       int               `json:"IndexNumber"`
	ParentIndexNumber int               `json:"ParentIndexNumber"`
	RunTimeTicks      int64             `json:"RunTimeTicks"`
	ImageTags         map[string]string `json:"ImageTags"`
	UserData          *struct {
		PlayCount int `json:"PlayCount"`
	} `json:"UserData"`
}

func (i jfItem) artist() string {
	if len(i.Artists) > 0 {
		return i.Artists[0]
	}

	return i.AlbumArtist
}

func (i jfItem) durationMS() int64 {
	return i.RunTimeTicks / 10_000
}

type jfClient struct {
	base   string
	token  string
	userID string
	hc     *http.Client
}

// jellyfin builds a client from the stored token and whichever server address
// wins: the flag, when a deployment pins one, otherwise what Settings holds.
func (s *server) jellyfin(ctx context.Context) (*jfClient, error) {
	m, err := s.store.Settings(ctx)
	if err != nil {
		return nil, err
	}

	base := configureURL(s.jfURL, m["jellyfin_url"])
	if base == "" || m["jellyfin_token"] == "" {
		return nil, ErrNotConnected
	}

	return &jfClient{
		base:   base,
		token:  m["jellyfin_token"],
		userID: m["jellyfin_user_id"],
		hc:     s.hc,
	}, nil
}

// configureURL prefers the configured address, so a server named on the command
// line cannot be pointed elsewhere from the browser.
func configureURL(configured, stored string) string {
	if configured != "" {
		return configured
	}

	return stored
}

// login authenticates against Jellyfin and returns the access token.
func (j *jfClient) login(ctx context.Context, base, username, password string) (token, userID, userName string, err error) {
	body, _ := json.Marshal(map[string]string{"Username": username, "Pw": password})

	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		base+"/Users/AuthenticateByName", bytes.NewReader(body))
	if err != nil {
		return "", "", "", err
	}

	req.Header.Set("Content-Type", "application/json")
	// Jellyfin 10.11 reads the session's App from the Authorization header
	// only; X-Emby-Authorization keeps older servers working.
	req.Header.Set("Authorization", "MediaBrowser "+jfAuthHeaderBody)
	req.Header.Set("X-Emby-Authorization", jfAuthHeaderBody)

	resp, err := j.hc.Do(req)
	if err != nil {
		return "", "", "", err
	}
	defer func() { _ = resp.Body.Close() }()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return "", "", "", err
	}

	if resp.StatusCode != http.StatusOK {
		var problem struct {
			Message string `json:"message"`
		}
		if err := json.Unmarshal(raw, &problem); err == nil && problem.Message != "" {
			return "", "", "", errors.New(problem.Message)
		}

		return "", "", "", fmt.Errorf("jellyfin returned %s", resp.Status)
	}

	var out struct {
		AccessToken string `json:"AccessToken"`
		User        struct {
			ID   string `json:"Id"`
			Name string `json:"Name"`
		} `json:"User"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", "", "", err
	}

	if out.AccessToken == "" {
		return "", "", "", errors.New("jellyfin returned no token")
	}

	return out.AccessToken, out.User.ID, out.User.Name, nil
}

// quickConnectStart opens a device-code login: Jellyfin returns a code the
// user approves in a client already signed in, plus the secret that names it.
func (j *jfClient) quickConnectStart(ctx context.Context) (code, secret string, err error) {
	var out struct {
		Code   string `json:"Code"`
		Secret string `json:"Secret"`
	}

	if err := j.post(ctx, "/QuickConnect/Initiate", nil, &out); err != nil {
		return "", "", err
	}

	if out.Code == "" || out.Secret == "" {
		return "", "", errors.New("jellyfin returned no quick connect code; the server may have it disabled")
	}

	return out.Code, out.Secret, nil
}

// quickConnectApproved reports whether the user entered the code yet.
func (j *jfClient) quickConnectApproved(ctx context.Context, secret string) (bool, error) {
	var out struct {
		Authenticated bool `json:"Authenticated"`
	}

	if err := j.get(ctx, "/QuickConnect/Connect", url.Values{"secret": {secret}}, &out); err != nil {
		return false, err
	}

	return out.Authenticated, nil
}

// quickConnectLogin trades an approved secret for an access token.
func (j *jfClient) quickConnectLogin(ctx context.Context, secret string) (token, userID, userName string, err error) {
	var out struct {
		AccessToken string `json:"AccessToken"`
		User        struct {
			ID   string `json:"Id"`
			Name string `json:"Name"`
		} `json:"User"`
	}

	if err := j.post(ctx, "/Users/AuthenticateWithQuickConnect", map[string]string{"Secret": secret}, &out); err != nil {
		return "", "", "", err
	}

	if out.AccessToken == "" {
		return "", "", "", errors.New("jellyfin returned no token")
	}

	return out.AccessToken, out.User.ID, out.User.Name, nil
}

// post sends a JSON body, or none when in is nil, and decodes the reply.
func (j *jfClient) post(ctx context.Context, path string, in, out any) error {
	var body io.Reader

	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return err
		}

		body = bytes.NewReader(raw)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, j.base+path, body)
	if err != nil {
		return err
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "MediaBrowser "+jfAuthHeaderBody)
	req.Header.Set("X-Emby-Authorization", jfAuthHeaderBody)

	resp, err := j.hc.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return err
	}

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("jellyfin %s: %s", path, resp.Status)
	}

	return json.Unmarshal(raw, out)
}

func (j *jfClient) get(ctx context.Context, path string, q url.Values, out any) error {
	u := j.base + path
	if q != nil {
		u += "?" + q.Encode()
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}

	auth := `MediaBrowser Token="` + j.token + `", ` + jfAuthHeaderBody
	req.Header.Set("Authorization", auth)
	req.Header.Set("X-Emby-Authorization", auth)

	resp, err := j.hc.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusNotFound {
		return ErrNotFound
	}

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("jellyfin %s: %s", path, resp.Status)
	}

	return json.NewDecoder(resp.Body).Decode(out)
}

// searchTracks finds audio items matching a free-text query.
func (j *jfClient) searchTracks(ctx context.Context, term string) ([]jfItem, error) {
	q := url.Values{
		"SearchTerm":       {term},
		"IncludeItemTypes": {"Audio"},
		"Recursive":        {"true"},
		"Limit":            {"30"},
	}

	var out struct {
		Items []jfItem `json:"Items"`
	}
	if err := j.get(ctx, "/Items", q, &out); err != nil {
		return nil, err
	}

	return out.Items, nil
}

// item fetches a single audio item by id.
func (j *jfClient) item(ctx context.Context, id string) (*jfItem, error) {
	var out jfItem
	if err := j.get(ctx, "/Users/"+j.userID+"/Items/"+id, nil, &out); err != nil {
		return nil, err
	}

	return &out, nil
}

// topByPlays returns the most played audio items library-wide.
func (j *jfClient) topByPlays(ctx context.Context, limit int) ([]jfItem, error) {
	q := url.Values{
		"SortBy":           {"PlayCount"},
		"SortOrder":        {"Descending"},
		"IncludeItemTypes": {"Audio"},
		"Recursive":        {"true"},
		"Limit":            {strconv.Itoa(limit)},
	}

	var out struct {
		Items []jfItem `json:"Items"`
	}
	if err := j.get(ctx, "/Users/"+j.userID+"/Items", q, &out); err != nil {
		return nil, err
	}

	return out.Items, nil
}

// audioURL streams from the given second; Jellyfin remuxes or transcodes to
// a progressive ogg stream when direct play is impossible, so the match can
// start mid-song without range support. Auth comes from the Authorization
// header (passthrough); Jellyfin 12 rejects the api_key query param here.
// The bitrate cap keeps previews fast: lossless files transcode to small
// opus instead of shipping 40 MB FLACs, files under the cap direct-play.
func (j *jfClient) audioURL(id string, startSecs float64) string {
	q := url.Values{
		"DeviceId":             {"toplist"},
		"StartTimeTicks":       {strconv.FormatInt(int64(startSecs*10_000_000), 10)},
		"MaxAudioChannels":     {"2"},
		"MaxStreamingBitrate":  {"192000"},
		"Container":            {"mp3,aac,m4a,flac,wav,ogg,opus,webma,webm"},
		"TranscodingContainer": {"ogg"},
		"TranscodingProtocol":  {"http"},
		"AudioCodec":           {"opus"},
	}

	return j.base + "/Audio/" + id + "/universal?" + q.Encode()
}

func (j *jfClient) imageURL(id, tag string, width int) string {
	// format=jpg: PNG sources can be megabytes at 600px; JPEG at q75 is
	// typically 10x smaller. album covers rarely need transparency.
	q := url.Values{"quality": {"75"}, "format": {"jpg"}}
	if tag != "" {
		q.Set("tag", tag)
	}

	// without a width Jellyfin sends the original artwork, which is what a row
	// drawn 40px wide must not download
	if width > 0 {
		q.Set("fillWidth", strconv.Itoa(width))
	}

	return j.base + "/Items/" + id + "/Images/Primary?" + q.Encode()
}

func songFromItem(g *jfItem) Song {
	plays := int64(0)
	if g.UserData != nil {
		plays = int64(g.UserData.PlayCount)
	}

	return Song{
		JfID:        g.ID,
		JfAlbumID:   g.AlbumID,
		Title:       g.Name,
		Artist:      g.artist(),
		Album:       g.Album,
		Year:        g.ProductionYear,
		ArtTag:      g.ImageTags["Primary"],
		TrackNumber: g.IndexNumber,
		DiscNumber:  g.ParentIndexNumber,
		DurationMS:  g.durationMS(),
		PlayCount:   plays,
	}
}
