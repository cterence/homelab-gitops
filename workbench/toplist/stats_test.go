package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestSearchTerm(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{"stray space before comma", "What Does Your Soul Look Like , Pt. 4", "What Does Your Soul Look Like, Pt. 4"},
		{"stray space before colon", "Song : Reprise", "Song: Reprise"},
		{"stray space before question", "Who Are You ?", "Who Are You?"},
		{"many spaces", "A  B   C", "A B C"},
		{"leading and trailing", "  A B  ", "A B"},
		{"tab and newline", "A\tB\nC", "A B C"},
		{"untouched", "What Does Your Soul Look Like, Pt. 4", "What Does Your Soul Look Like, Pt. 4"},
		{"empty", "", ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := searchTerm(tt.in); got != tt.want {
				t.Fatalf("searchTerm(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

// A Jellyfin that only finds the item for a query with tidy punctuation
// spacing, which is how the real server behaves.
func TestMatchTrackTidiesPunctuation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var items []string

		if strings.Contains(r.URL.Query().Get("SearchTerm"), ", Pt. 4") {
			items = append(items, `{"Id":"abc","AlbumId":"alb",`+
				`"Name":"What Does Your Soul Look Like, Pt. 4","Artists":["DJ Shadow"]}`)
		}

		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"Items":[%s]}`, strings.Join(items, ","))
	}))
	t.Cleanup(srv.Close)

	jf := &jfClient{base: srv.URL, token: "tok", userID: "u", hc: srv.Client()}

	track := TopTrack{Title: "What Does Your Soul Look Like , Pt. 4", Artist: "DJ Shadow", Plays: 9}

	item, err := matchTrack(context.Background(), jf, track)
	if err != nil {
		t.Fatal(err)
	}

	if item == nil {
		t.Fatal("a stray space before the comma must not hide the library item")
	}

	if item.ID != "abc" {
		t.Fatalf("matched the wrong item: %+v", item)
	}
}

func TestTitleStem(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{"part abbreviation", "What Does Your Soul Look Like , Pt. 4", "What Does Your Soul Look Like"},
		{"part spelled out", "What Does Your Soul Look Like, Part 4", "What Does Your Soul Look Like"},
		{"volume", "Selected Ambient Works, Vol. 2", "Selected Ambient Works"},
		{"bracketed", "X (Pt. 2)", "X"},
		{"no number", "Six Pianos", "Six Pianos"},
		{"number is the title", "Part 4", ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := titleStem(tt.in); got != tt.want {
				t.Fatalf("titleStem(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestMatchScorePartSuffix(t *testing.T) {
	item := jfItem{Name: "What Does Your Soul Look Like, Part 4", Artists: []string{"DJ Shadow"}}
	chart := TopTrack{Title: "What Does Your Soul Look Like , Pt. 4", Artist: "DJ Shadow"}

	// the library writes "Part 4", the chart "Pt. 4": the stem decides it
	if got := matchScore(item, chart); got < 3 {
		t.Fatalf("part suffix should still score a match: got %d", got)
	}
}

func TestMatchTrackPrefersChartAlbum(t *testing.T) {
	jf := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// one song, two recordings: title and artist cannot tell them apart
		_, _ = io.WriteString(w, `{"Items":[
			{"Id":"other","Name":"Six Pianos","Artists":["Steve Reich"],
			 "Album":"Steve Reich: Six Pianos & Terry Riley: Keyboard Study #1","RunTimeTicks":20000000},
			{"Id":"mine","Name":"Six Pianos","Artists":["Steve Reich"],
			 "Album":"Reich: Drumming, Music for Mallet Instruments, 6 Pianos","RunTimeTicks":20000000}
		]}`)
	}))
	t.Cleanup(jf.Close)

	chart := TopTrack{
		Title: "Six Pianos", Artist: "Steve Reich",
		Album: "Reich: Drumming, Music for Mallet Instruments, 6 Pianos",
	}

	item, err := matchTrack(context.Background(), &jfClient{base: jf.URL, hc: jf.Client()}, chart)
	if err != nil {
		t.Fatal(err)
	}

	if item == nil || item.ID != "mine" {
		t.Fatalf("the album should pick the recording the chart means: %+v", item)
	}
}
