package main

import (
	"math"
	"math/rand/v2"
	"sort"
	"strconv"
	"strings"
)

const (
	startRating   = 1500.0
	kFactor       = 32.0
	stableLimit   = 20 // consecutive matches without top-N change before a list is done
	minMatchesCap = 6  // or every song played at least this many times: a guaranteed end

	// acceptance chances for repeats; penalties are probabilities, not rules
	sameAlbumP  = 0.10 // same album in one match: very unlikely
	sameArtistP = 0.30 // same artist in one match: unlikely
	prevAlbumP  = 0.10 // album from the previous match: very unlikely
	prevArtistP = 0.10 // artist from the previous match: very unlikely
)

// applyElo mutates left/right for one match. winner is a song id, 0 means tie.
func applyElo(left, right *Song, winner int64) {
	expL := 1 / (1 + math.Pow(10, (right.Rating-left.Rating)/400))

	var scoreL float64

	switch winner {
	case 0:
		scoreL = 0.5
	case left.ID:
		scoreL = 1
	default:
		scoreL = 0
	}

	left.Rating += kFactor * (scoreL - expL)
	right.Rating += kFactor * (1 - scoreL - (1 - expL))
	left.Matches++
	right.Matches++
}

// minMatches is the fewest matches any pool song has played.
func minMatches(songs []Song) int {
	m := songs[0].Matches

	for _, s := range songs {
		if s.Matches < m {
			m = s.Matches
		}
	}

	return m
}

// topSignature is the ordered ids of the top n songs by rating.
func topSignature(songs []Song, n int) string {
	s := make([]Song, len(songs))
	copy(s, songs)
	sort.Slice(s, func(i, j int) bool {
		if s[i].Rating != s[j].Rating {
			return s[i].Rating > s[j].Rating
		}

		return s[i].ID < s[j].ID
	})

	if n > len(s) {
		n = len(s)
	}

	parts := make([]string, n)
	for i := range parts {
		parts[i] = strconv.FormatInt(s[i].ID, 10)
	}

	return strings.Join(parts, ",")
}

// pickPair returns a fresh match: both sides from the least-played songs,
// opponents close in rating. The just-played songs rest one match when the
// pool can spare them; album and artist repeats are probabilistic
// penalties, never hard rules.
func pickPair(songs []Song, justPlayed [2]int64) (Song, Song, bool) {
	var prev [2]Song

	for i, id := range justPlayed {
		for _, s := range songs {
			if s.ID == id {
				prev[i] = s

				break
			}
		}
	}

	rested := make([]Song, 0, len(songs))

	for _, s := range songs {
		if s.ID != justPlayed[0] && s.ID != justPlayed[1] {
			rested = append(rested, s)
		}
	}

	if len(rested) >= 2 {
		songs = rested
	}

	if len(songs) < 2 {
		return Song{}, Song{}, false
	}

	// redraw until a pair passes the penalties; the cap keeps them
	// preferences, not rules
	for attempt := 0; ; attempt++ {
		a, b := draw(songs)
		if attempt >= 20 || pairAcceptable(a, b, prev) {
			return a, b, true
		}
	}
}

// pairAcceptable rolls the repeat penalties: each offence is redrawn with
// probability 1-P instead of forbidden outright.
func pairAcceptable(a, b Song, prev [2]Song) bool {
	if a.Album != "" && a.Album == b.Album && rand.Float64() > sameAlbumP {
		return false
	}

	if a.Artist != "" && a.Artist == b.Artist && rand.Float64() > sameArtistP {
		return false
	}

	for _, p := range prev {
		if p.ID == 0 {
			continue
		}

		if p.Album != "" && (a.Album == p.Album || b.Album == p.Album) && rand.Float64() > prevAlbumP {
			return false
		}

		if p.Artist != "" && (a.Artist == p.Artist || b.Artist == p.Artist) && rand.Float64() > prevArtistP {
			return false
		}
	}

	return true
}

// draw picks two distinct songs, both from the least-played pool, the second
// by rating proximity to the first.
func draw(songs []Song) (Song, Song) {
	minM := songs[0].Matches
	for _, s := range songs {
		if s.Matches < minM {
			minM = s.Matches
		}
	}

	var pool []Song

	for _, s := range songs {
		if s.Matches <= minM+2 {
			pool = append(pool, s)
		}
	}

	a := pool[rand.IntN(len(pool))]

	var rest []Song

	for _, s := range songs {
		if s.ID != a.ID && s.Matches <= minM+2 {
			rest = append(rest, s)
		}
	}

	if len(rest) == 0 {
		// small pools: fall back to any other song
		for _, s := range songs {
			if s.ID != a.ID {
				rest = append(rest, s)
			}
		}
	}

	sort.SliceStable(rest, func(i, j int) bool {
		return absDiff(rest[i].Rating, a.Rating) < absDiff(rest[j].Rating, a.Rating)
	})

	top := rest
	if len(top) > 3 {
		top = top[:3]
	}

	b := top[rand.IntN(len(top))]

	return a, b
}

func absDiff(a, b float64) float64 {
	return math.Abs(a - b)
}
