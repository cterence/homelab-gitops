package main

import (
	"context"
	"fmt"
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
