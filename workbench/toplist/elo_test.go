package main

import "testing"

func TestApplyEloWinnerGainsLoserLoses(t *testing.T) {
	l := Song{ID: 1, Rating: 1500}
	r := Song{ID: 2, Rating: 1500}
	applyElo(&l, &r, 1)

	if l.Rating <= 1500 || r.Rating >= 1500 {
		t.Fatalf("winner should gain, loser should drop: %v %v", l.Rating, r.Rating)
	}

	if l.Rating+r.Rating != 3000 {
		t.Fatalf("rating sum should be conserved: %v", l.Rating+r.Rating)
	}
}

func TestApplyEloTieConservesAndDriftsTowardParity(t *testing.T) {
	l := Song{ID: 1, Rating: 1600}
	r := Song{ID: 2, Rating: 1400}
	applyElo(&l, &r, 0)

	if l.Rating >= 1600 || r.Rating <= 1400 {
		t.Fatalf("tie should pull both toward the mean: %v %v", l.Rating, r.Rating)
	}

	if l.Rating+r.Rating != 3000 {
		t.Fatalf("rating sum should be conserved: %v", l.Rating+r.Rating)
	}

	if l.Matches != 1 || r.Matches != 1 {
		t.Fatal("matches should be counted for both sides")
	}
}

func TestApplyEloUpsetIsWorthMore(t *testing.T) {
	fav := Song{ID: 1, Rating: 1800}
	dog := Song{ID: 2, Rating: 1200}
	applyElo(&fav, &dog, 2)

	gain := dog.Rating - 1200
	if gain <= 16 { // favorite winning would move ~1.6 points; an upset must pay far more
		t.Fatalf("underdog upset should be worth many points, got %v", gain)
	}
}

func TestTopSignature(t *testing.T) {
	songs := []Song{
		{ID: 1, Rating: 1600}, {ID: 2, Rating: 1700}, {ID: 3, Rating: 1500},
	}
	if got := topSignature(songs, 2); got != "2,1" {
		t.Fatalf("want 2,1 got %s", got)
	}

	if got := topSignature(songs, 10); got != "2,1,3" {
		t.Fatalf("n above length should cap: %s", got)
	}
}

func TestPickPairPrefersLeastPlayed(t *testing.T) {
	songs := []Song{
		{ID: 1, Rating: 1500, Matches: 0},
		{ID: 2, Rating: 1550, Matches: 0},
		{ID: 3, Rating: 1200, Matches: 5},
	}

	const draws = 2000

	seen := map[int64]int{}

	for range draws {
		a, b, ok := pickPair(songs, [2]int64{})
		if !ok || a.ID == b.ID {
			t.Fatalf("expected two distinct songs, got %d and %d", a.ID, b.ID)
		}

		seen[a.ID]++
		seen[b.ID]++
	}

	// 0.5^5 puts the exhausted song at ~3% of the others: it shows up, rarely
	if fresh := seen[1] + seen[2]; fresh < 2*draws*9/10 {
		t.Fatalf("fresh songs should dominate both sides: %v", seen)
	}

	if seen[3] == 0 {
		t.Fatalf("the least-played bias must be a preference, not a rule: %v", seen)
	}
}

func TestPickPairTooFew(t *testing.T) {
	if _, _, ok := pickPair([]Song{{ID: 1}}, [2]int64{}); ok {
		t.Fatal("one song is no match")
	}
}

func TestPickPairAvoid(t *testing.T) {
	songs := []Song{
		{ID: 1, Rating: 1500}, {ID: 2, Rating: 1500}, {ID: 3, Rating: 1500}, {ID: 4, Rating: 1500},
	}

	// with enough songs, neither just-played song may appear again
	played := map[int64]bool{1: true, 2: true}

	for range 50 {
		a, b, ok := pickPair(songs, [2]int64{1, 2})
		if !ok || a.ID == b.ID || played[a.ID] || played[b.ID] {
			t.Fatalf("just-played songs should rest: %d vs %d", a.ID, b.ID)
		}
	}

	// with only two songs the avoid must eventually give up
	two := songs[:2]

	a, b, ok := pickPair(two, [2]int64{1, 2})
	if !ok || a.ID == b.ID {
		t.Fatal("avoid is a preference, not a rule")
	}
}

func TestPickPairSmallPoolFallsBack(t *testing.T) {
	// one fresh song, one exhausted: the exhausted one must still be paired
	songs := []Song{
		{ID: 1, Rating: 1500, Matches: 0},
		{ID: 2, Rating: 1600, Matches: 9},
	}

	a, b, ok := pickPair(songs, [2]int64{})
	if !ok || a.ID == b.ID {
		t.Fatal("a two-song pool must pair them")
	}
}

func TestPickPairAlbumPenaltyIsPreference(t *testing.T) {
	// every song from one album: the penalty must give up and still pair
	songs := []Song{
		{ID: 1, Rating: 1500, Album: "X"}, {ID: 2, Rating: 1500, Album: "X"},
		{ID: 3, Rating: 1500, Album: "X"}, {ID: 4, Rating: 1500, Album: "X"},
	}

	a, b, ok := pickPair(songs, [2]int64{})
	if !ok || a.ID == b.ID {
		t.Fatal("a same-album pool must still pair")
	}
}

func TestPairAcceptablePenalties(t *testing.T) {
	x := Song{ID: 1, Artist: "A", Album: "X"}
	sameAlbum := Song{ID: 2, Artist: "B", Album: "X"}
	sameArtist := Song{ID: 3, Artist: "A", Album: "Y"}
	stranger := Song{ID: 4, Artist: "Z", Album: "W"}

	var noPrev [2]Song

	accepted := 0

	for range 1000 {
		if pairAcceptable(x, stranger, noPrev) {
			accepted++
		}
	}

	if accepted != 1000 {
		t.Fatal("a stranger pair is always acceptable")
	}

	albumHits, artistHits := 0, 0

	for range 1000 {
		if pairAcceptable(x, sameAlbum, noPrev) {
			albumHits++
		}

		if pairAcceptable(x, sameArtist, noPrev) {
			artistHits++
		}
	}

	if albumHits > 200 || artistHits < 150 || artistHits > 450 {
		t.Fatalf("penalties off: album %d/1000, artist %d/1000", albumHits, artistHits)
	}
}

func TestTitleCore(t *testing.T) {
	cases := map[string]string{
		"Song":                  "Song",
		"Song (2011 Remaster)":  "Song",
		"Song - Single Version": "Song",
		"Song (feat. Someone)":  "Song",
		"Song [Remastered]":     "Song",
	}

	for in, want := range cases {
		if got := titleCore(in); got != want {
			t.Fatalf("titleCore(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestMatchScoreFuzzyTitle(t *testing.T) {
	track := TopTrack{Title: "Song (2011 Remaster)", Artist: "Artist"}
	item := jfItem{Name: "Song", Artists: []string{"Artist"}}

	if matchScore(item, track) < 3 {
		t.Fatal("a remastered title should match the plain one")
	}
}

func TestArtistCore(t *testing.T) {
	cases := map[string]string{
		"Artist":        "Artist",
		"A feat. B":     "A",
		"A ft. B":       "A",
		"A featuring B": "A",
		"A & B":         "A & B",
	}

	for in, want := range cases {
		if got := artistCore(in); got != want {
			t.Fatalf("artistCore(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestPickPairSkipsDuplicateItems(t *testing.T) {
	songs := []Song{
		{ID: 1, JfID: "a", Title: "One"},
		{ID: 2, JfID: "a", Title: "One"},
		{ID: 3, JfID: "b", Title: "Two"},
	}

	for i := range 50 {
		a, b, ok := pickPair(songs, [2]int64{})
		if !ok {
			t.Fatalf("draw %d: expected a pair", i)
		}

		if a.JfID == b.JfID {
			t.Fatalf("draw %d: paired %q with itself", i, a.JfID)
		}
	}

	// every row is the same item: nothing to pair
	same := []Song{{ID: 1, JfID: "a"}, {ID: 2, JfID: "a"}}
	if _, _, ok := pickPair(same, [2]int64{}); ok {
		t.Fatal("a pool of one item repeated has no pair")
	}
}
