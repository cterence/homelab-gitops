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

	// pairing weights, also preferences: every extra match halves a song's
	// chance, every 20 rating points away halves the opponent's
	leastPlayedWeight = 0.5
	ratingHalfLife    = 20.0

	// pairDraws bounds the redraws spent dodging the repeat penalties
	pairDraws = 20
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
	// preferences, not rules, so a run that never passes still returns a pair
	var fallback [2]Song

	spare := false

	for range pairDraws {
		a, b := draw(songs)
		// two rows can still share one Jellyfin item in a pool pulled before
		// duplicates were dropped, and a song cannot play against itself
		if a.JfID != "" && a.JfID == b.JfID {
			continue
		}

		if !spare {
			fallback, spare = [2]Song{a, b}, true
		}

		if pairAcceptable(a, b, prev) {
			return a, b, true
		}
	}

	if spare {
		return fallback[0], fallback[1], true
	}

	// every row is the same item: there is no pair to draw
	return Song{}, Song{}, false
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

// draw picks two distinct songs. The first is weighted toward the least-played
// songs, the second toward a close rating; both are preferences, so a song that
// is behind or far away still comes up now and then.
func draw(songs []Song) (Song, Song) {
	minM := songs[0].Matches
	for _, s := range songs {
		if s.Matches < minM {
			minM = s.Matches
		}
	}

	a := pickWeighted(songs, func(s Song) float64 {
		return math.Pow(leastPlayedWeight, float64(s.Matches-minM))
	})

	rest := make([]Song, 0, len(songs)-1)
	for _, s := range songs {
		if s.ID != a.ID {
			rest = append(rest, s)
		}
	}

	b := pickWeighted(rest, func(s Song) float64 {
		return math.Pow(leastPlayedWeight, float64(s.Matches-minM)) *
			math.Pow(0.5, absDiff(s.Rating, a.Rating)/ratingHalfLife)
	})

	return a, b
}

// pickWeighted draws one song with a probability proportional to weight.
func pickWeighted(songs []Song, weight func(Song) float64) Song {
	total := 0.0
	for _, s := range songs {
		total += weight(s)
	}

	roll := rand.Float64() * total
	for _, s := range songs {
		if roll -= weight(s); roll <= 0 {
			return s
		}
	}

	return songs[len(songs)-1] // float drift landed past the last bucket
}

func absDiff(a, b float64) float64 {
	return math.Abs(a - b)
}
