package main

import (
	"context"
	"errors"
	"testing"
)

// seedList creates a list and gives it n songs, returning the song ids.
func seedList(t *testing.T, store *Store, name string, n int) int64 {
	t.Helper()

	ctx := context.Background()

	id, err := store.CreateList(ctx, &List{Name: name, Source: "koito", TopN: 2, PoolSize: 4})
	if err != nil {
		t.Fatal(err)
	}

	for i := range n {
		if _, err := store.AddSong(ctx, &Song{
			ListID: id, JfID: name + string(rune('a'+i)), Title: "T", Artist: "A",
		}); err != nil {
			t.Fatal(err)
		}
	}

	return id
}

func TestSetUnmatchedCollapsesRepeats(t *testing.T) {
	store, err := openStore(t.TempDir() + "/store.db")
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = store.Close() })

	ctx := context.Background()

	id := seedList(t, store, "um", 1)

	// the chart lists the same track twice; nothing in the payload tells the
	// two rows apart, so storing both would only offer an unusable choice
	twice := TopTrack{Title: "Six Pianos", Artist: "Steve Reich"}

	if err := store.SetUnmatched(ctx, id, []TopTrack{twice, twice, {Title: "Other", Artist: "Someone"}}); err != nil {
		t.Fatal(err)
	}

	rows, err := store.UnmatchedFor(ctx, id)
	if err != nil {
		t.Fatal(err)
	}

	if len(rows) != 2 {
		t.Fatalf("repeated tracks should collapse: got %d rows %+v", len(rows), rows)
	}
}

func TestDismissUnmatchedByID(t *testing.T) {
	store, err := openStore(t.TempDir() + "/store.db")
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = store.Close() })

	ctx := context.Background()

	id := seedList(t, store, "um", 1)

	if err := store.SetUnmatched(ctx, id, []TopTrack{
		{Title: "Six Pianos", Artist: "Steve Reich"},
		{Title: "Piano Phase", Artist: "Steve Reich"},
	}); err != nil {
		t.Fatal(err)
	}

	rows, err := store.UnmatchedFor(ctx, id)
	if err != nil {
		t.Fatal(err)
	}

	if err := store.DismissUnmatched(ctx, id, rows[0].ID); err != nil {
		t.Fatal(err)
	}

	left, err := store.UnmatchedFor(ctx, id)
	if err != nil {
		t.Fatal(err)
	}

	if len(left) != 1 || left[0].ID != rows[1].ID {
		t.Fatalf("dismissing by id must remove exactly one row: %+v", left)
	}

	if err := store.DismissUnmatched(ctx, id, rows[0].ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("dismissing a missing row: got %v, want ErrNotFound", err)
	}
}

func TestDeleteListKeepsOtherLists(t *testing.T) {
	store, err := openStore(t.TempDir() + "/store.db")
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = store.Close() })

	ctx := context.Background()

	keep := seedList(t, store, "keep", 4)
	drop := seedList(t, store, "drop", 1)

	kept, err := store.Songs(ctx, keep)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := store.RecordMatch(ctx, keep, kept[0].ID, kept[1].ID, kept[0].ID); err != nil {
		t.Fatal(err)
	}

	if err := store.SetUnmatched(ctx, keep, []TopTrack{{Title: "Lost", Artist: "Someone"}}); err != nil {
		t.Fatal(err)
	}

	if err := store.DeleteList(ctx, drop); err != nil {
		t.Fatal(err)
	}

	songs, err := store.Songs(ctx, keep)
	if err != nil {
		t.Fatal(err)
	}

	if len(songs) != len(kept) {
		t.Fatalf("deleting list %d changed list %d: %d songs -> %d", drop, keep, len(kept), len(songs))
	}

	l, err := store.List(ctx, keep)
	if err != nil {
		t.Fatal(err)
	}

	if l.MatchCount != 1 {
		t.Fatalf("deleting list %d dropped a match from list %d: %d matches left", drop, keep, l.MatchCount)
	}

	unmatched, err := store.UnmatchedFor(ctx, keep)
	if err != nil {
		t.Fatal(err)
	}

	if len(unmatched) != 1 {
		t.Fatalf("deleting list %d dropped the unmatched report of list %d", drop, keep)
	}
}

func TestDeleteListDropsOwnChildren(t *testing.T) {
	store, err := openStore(t.TempDir() + "/store.db")
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = store.Close() })

	ctx := context.Background()

	id := seedList(t, store, "gone", 3)

	if err := store.SetUnmatched(ctx, id, []TopTrack{{Title: "Lost", Artist: "Someone"}}); err != nil {
		t.Fatal(err)
	}

	if err := store.DeleteList(ctx, id); err != nil {
		t.Fatal(err)
	}

	for _, q := range []string{
		`SELECT COUNT(*) FROM songs WHERE list_id = ?`,
		`SELECT COUNT(*) FROM matches WHERE list_id = ?`,
		`SELECT COUNT(*) FROM unmatched WHERE list_id = ?`,
	} {
		var n int
		if err := store.db.QueryRowContext(ctx, q, id).Scan(&n); err != nil {
			t.Fatal(err)
		}

		if n != 0 {
			t.Fatalf("%s left %d orphan rows for list %d", q, n, id)
		}
	}
}

func TestDeleteListMissing(t *testing.T) {
	store, err := openStore(t.TempDir() + "/store.db")
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = store.Close() })

	if err := store.DeleteList(context.Background(), 42); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleting a missing list: got %v, want ErrNotFound", err)
	}
}

func TestRecordMatchRefusesFinishedList(t *testing.T) {
	store, err := openStore(t.TempDir() + "/store.db")
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = store.Close() })

	ctx := context.Background()

	id := seedList(t, store, "done", 3)

	songs, err := store.Songs(ctx, id)
	if err != nil {
		t.Fatal(err)
	}

	if err := store.FinishList(ctx, id); err != nil {
		t.Fatal(err)
	}

	_, err = store.RecordMatch(ctx, id, songs[0].ID, songs[1].ID, songs[0].ID)
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("recording on a finished list: got %v, want ErrConflict", err)
	}
}

func TestRecordMatchRefusesForeignWinner(t *testing.T) {
	store, err := openStore(t.TempDir() + "/store.db")
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = store.Close() })

	ctx := context.Background()

	id := seedList(t, store, "pair", 3)

	songs, err := store.Songs(ctx, id)
	if err != nil {
		t.Fatal(err)
	}

	_, err = store.RecordMatch(ctx, id, songs[0].ID, songs[1].ID, songs[2].ID)
	if !errors.Is(err, ErrInvalidWinner) {
		t.Fatalf("winner outside the pair: got %v, want ErrInvalidWinner", err)
	}
}
