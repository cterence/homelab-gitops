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

func TestPickPair(t *testing.T) {
	songs := []Song{
		{ID: 1, Rating: 1500, Matches: 0},
		{ID: 2, Rating: 1550, Matches: 0},
		{ID: 3, Rating: 1200, Matches: 5},
		{ID: 4, Rating: 1000, Matches: 6},
	}

	a, b, ok := pickPair(songs, [2]int64{})
	if !ok {
		t.Fatal("expected a pair")
	}

	if a.ID == b.ID {
		t.Fatal("pair must be two distinct songs")
	}
	// heavily-played songs must be avoided while fresh ones exist
	for i := 0; i < 20; i++ {
		a, b, _ = pickPair(songs, [2]int64{})
		if (a.ID == 3 || a.ID == 4) && (b.ID == 3 || b.ID == 4) {
			t.Fatalf("picked exhausted songs: %d %d", a.ID, b.ID)
		}
	}
}

func TestPickPairTooFew(t *testing.T) {
	if _, _, ok := pickPair([]Song{{ID: 1}}, [2]int64{}); ok {
		t.Fatal("one song is no match")
	}
}

func TestPickPairAvoid(t *testing.T) {
	songs := []Song{
		{ID: 1, Rating: 1500}, {ID: 2, Rating: 1500},
	}
	// with only two songs the avoid must eventually give up
	a, b, ok := pickPair(songs, [2]int64{1, 2})
	if !ok || a.ID == b.ID {
		t.Fatal("avoid is a preference, not a rule")
	}
}

func TestPickOpponentPins(t *testing.T) {
	songs := []Song{
		{ID: 1, Rating: 1600}, {ID: 2, Rating: 1610}, {ID: 3, Rating: 900},
	}

	a, b, ok := pickOpponent(songs, 1)
	if !ok || a.ID != 1 {
		t.Fatalf("pin must stay in the pair: %d %d", a.ID, b.ID)
	}

	if b.ID == 1 {
		t.Fatal("opponent must differ from pin")
	}

	if _, _, ok := pickOpponent(songs, 99); !ok {
		t.Fatal("unknown pin falls back to a fresh pair")
	}
}

func TestPickOpponentRefusesTiredChampion(t *testing.T) {
	songs := []Song{
		{ID: 1, Rating: 1700, Matches: 9},
		{ID: 2, Rating: 1500, Matches: 0},
		{ID: 3, Rating: 1500, Matches: 1},
		{ID: 4, Rating: 1500, Matches: 0},
	}

	a, b, ok := pickOpponent(songs, 1)
	if !ok {
		t.Fatal("expected a pair")
	}

	if a.ID == 1 || b.ID == 1 {
		t.Fatalf("champion past the defense cap must step out: %d %d", a.ID, b.ID)
	}
}
