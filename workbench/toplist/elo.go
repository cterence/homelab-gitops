package main

import (
	"math"
	"math/rand/v2"
	"sort"
	"strconv"
	"strings"
)

const (
	startRating = 1500.0
	kFactor     = 32.0
	stableLimit = 20 // consecutive matches without top-N change before a list is done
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

func samePair(a, b Song, avoid [2]int64) bool {
	return (a.ID == avoid[0] && b.ID == avoid[1]) || (a.ID == avoid[1] && b.ID == avoid[0])
}

// pickPair returns a fresh match: both sides from the least-played songs,
// opponents close in rating. avoid (optional) is a pair not to repeat.
func pickPair(songs []Song, avoid [2]int64) (Song, Song, bool) {
	if len(songs) < 2 {
		return Song{}, Song{}, false
	}

	for attempt := 0; ; attempt++ {
		a, b := draw(songs)
		if attempt >= 5 || !samePair(a, b, avoid) {
			return a, b, true
		}
	}
}

// pickOpponent returns a match for pin: opponent close in rating, biased to
// least played. A pin whose match count outgrows the pool's least-played
// song by more than two is refused, so a favorite cannot hog the arena.
func pickOpponent(songs []Song, pin int64) (Song, Song, bool) {
	var a Song

	found := false

	for _, s := range songs {
		if s.ID == pin {
			a, found = s, true
			break
		}
	}

	if !found {
		return pickPair(songs, [2]int64{})
	}

	minM := songs[0].Matches
	for _, s := range songs {
		if s.Matches < minM {
			minM = s.Matches
		}
	}

	if a.Matches > minM+2 {
		return pickPair(songs, [2]int64{})
	}

	var rest []Song

	for _, s := range songs {
		if s.ID != pin && s.Matches <= minM+2 {
			rest = append(rest, s)
		}
	}

	if len(rest) == 0 {
		return Song{}, Song{}, false
	}

	sort.SliceStable(rest, func(i, j int) bool {
		return absDiff(rest[i].Rating, a.Rating) < absDiff(rest[j].Rating, a.Rating)
	})

	top := rest
	if len(top) > 3 {
		top = top[:3]
	}

	b := top[rand.IntN(len(top))]

	return a, b, true
}

// draw picks two distinct songs: first from the least-played pool,
// then the closest-rated opponent among the top 3.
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
		if s.ID != a.ID {
			rest = append(rest, s)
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
