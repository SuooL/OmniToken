package store

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/suool/omnitoken/internal/model"
)

// ADR-0020. A Codex fork copies the parent thread's history into a new rollout
// verbatim, changing only the line timestamps — so one generation reaches the
// store twice under two different event_ids. dedup_key is the second uniqueness
// constraint that catches it; these tests are the guarantee that it does, and
// that it never merges anything else.

const forkKey = "cxg:ae967f7e6dbd30de6fbcfea0"

// live is the generation as its own rollout recorded it.
func live(ts int64) model.Event {
	return model.Event{
		EventID: "cx:aaaaaaaaaaaaaaaaaaaaaaaa", DedupKey: forkKey, TS: ts,
		Device: "mac", Source: "codex", Model: "gpt-5.6-sol",
		InputTokens: 1000, OutputTokens: 100, CacheReadTokens: 20,
		CacheCreationTokens: 5, GenMS: 45500, TTFTMS: 5000,
	}
}

// copied is the same generation as a fork replayed it: same usage, same dedup
// key, a new event_id, and the fork's flush instant for a timestamp. gen_ms is
// zero because ADR-0009 already declines to measure a replayed turn.
func copied(ts int64) model.Event {
	e := live(ts)
	e.EventID = "cx:bbbbbbbbbbbbbbbbbbbbbbbb"
	e.GenMS, e.TTFTMS = 0, 0
	return e
}

type totals struct {
	rows                        int
	input, output, read, create int64
}

func sum(t *testing.T, s *Store) totals {
	t.Helper()
	var got totals
	err := s.db.QueryRow(`SELECT COUNT(*), COALESCE(SUM(input_tokens),0), COALESCE(SUM(output_tokens),0),
		COALESCE(SUM(cache_read_tokens),0), COALESCE(SUM(cache_creation_tokens),0) FROM events`).
		Scan(&got.rows, &got.input, &got.output, &got.read, &got.create)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func survivor(t *testing.T, s *Store) (id string, ts int64) {
	t.Helper()
	if err := s.db.QueryRow(`SELECT event_id, ts FROM events WHERE dedup_key = ?`, forkKey).Scan(&id, &ts); err != nil {
		t.Fatal(err)
	}
	return id, ts
}

func open(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "dedup.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

// The whole point: one generation, two rollout files, counted once. And the row
// that survives is the one whose timestamp is real — a fork stamps its copy with
// the flush instant, which on real data sat eleven days away from the truth.
func TestForkedCopyCountedOnce(t *testing.T) {
	const t1, t2 = int64(1785034850000), int64(1785900000000)
	for _, tc := range []struct {
		name  string
		order []model.Event
	}{
		{"original first", []model.Event{live(t1), copied(t2)}},
		{"copy first", []model.Event{copied(t2), live(t1)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := open(t)
			now := time.Now().UnixMilli()
			for _, e := range tc.order {
				if _, err := s.InsertEvents([]model.Event{e}, now); err != nil {
					t.Fatal(err)
				}
			}
			got := sum(t, s)
			want := totals{rows: 1, input: 1000, output: 100, read: 20, create: 5}
			if got != want {
				t.Fatalf("counts = %+v, want %+v (the copy must not add tokens)", got, want)
			}
			id, ts := survivor(t, s)
			if ts != t1 || id != live(t1).EventID {
				t.Errorf("survivor = %s @ %d, want the original %s @ %d — the copy's timestamp is the fork's flush instant, not when the work happened",
					id, ts, live(t1).EventID, t1)
			}
		})
	}
}

// The 845 copies already in the database predate the key. A rescan re-reads both
// rollouts, backfills the key onto the row that has none, and the second one
// then collides — which is how the historical duplicates get cleaned up without
// rebuilding anything (ADR-0020 §3.4).
func TestRescanBackfillsKeyAndRemovesHistoricalDuplicate(t *testing.T) {
	const t1, t2 = int64(1785034850000), int64(1785900000000)
	s := open(t)
	now := time.Now().UnixMilli()

	// History as written by the parser before ADR-0020: no keys, both rows kept.
	before := []model.Event{live(t1), copied(t2)}
	for i := range before {
		before[i].DedupKey = ""
	}
	if n, err := s.InsertEvents(before, now); err != nil || n != 2 {
		t.Fatalf("seeding history: n=%d err=%v", n, err)
	}
	if got := sum(t, s); got.rows != 2 || got.output != 200 {
		t.Fatalf("seed = %+v, want the duplicate that ADR-0020 is about", got)
	}

	// The rescan: same event_ids, now carrying keys.
	if _, err := s.InsertEvents([]model.Event{live(t1), copied(t2)}, now); err != nil {
		t.Fatal(err)
	}
	got := sum(t, s)
	want := totals{rows: 1, input: 1000, output: 100, read: 20, create: 5}
	if got != want {
		t.Fatalf("after rescan = %+v, want %+v", got, want)
	}
	if id, ts := survivor(t, s); id != live(t1).EventID || ts != t1 {
		t.Errorf("survivor = %s @ %d, want %s @ %d", id, ts, live(t1).EventID, t1)
	}

	// A second rescan must be a no-op: the cleanup happens exactly once.
	if _, err := s.InsertEvents([]model.Event{live(t1), copied(t2)}, now); err != nil {
		t.Fatal(err)
	}
	if again := sum(t, s); again != want {
		t.Errorf("second rescan changed the database: %+v, want %+v", again, want)
	}
}

// ADR-0041. dsh copies a session into its new log format with the original
// timestamps, so the two rows tie on ts. A tie must not fall to arrival order:
// the smaller event_id survives whichever copy arrives first.
const dshKey = "dsg:0123456789abcdef01234567"

func dshCopy(id string) model.Event {
	return model.Event{
		EventID: id, DedupKey: dshKey, TS: 1787403618284,
		Device: "mac", Source: "dsh", Model: "deepseek-flash", Provider: "deepseek-official",
		InputTokens: 2, OutputTokens: 273, CacheReadTokens: 100, CacheCreationTokens: 18745,
	}
}

func survivorOf(t *testing.T, s *Store, key string) string {
	t.Helper()
	var id string
	if err := s.db.QueryRow(`SELECT event_id FROM events WHERE dedup_key = ?`, key).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestTiedCopiesKeepSmallerEventIDInAnyOrder(t *testing.T) {
	low, high := dshCopy("dsh:111111111111111111111111"), dshCopy("dsh:999999999999999999999999")
	want := totals{rows: 1, input: 2, output: 273, read: 100, create: 18745}
	for _, tc := range []struct {
		name    string
		batches [][]model.Event
	}{
		{"smaller id first", [][]model.Event{{low}, {high}}},
		{"larger id first", [][]model.Event{{high}, {low}}},
		{"one batch, smaller first", [][]model.Event{{low, high}}},
		{"one batch, larger first", [][]model.Event{{high, low}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := open(t)
			now := time.Now().UnixMilli()
			// Twice over: the second pass is a rescan and must change nothing.
			for pass := 0; pass < 2; pass++ {
				for _, batch := range tc.batches {
					if _, err := s.InsertEvents(batch, now); err != nil {
						t.Fatal(err)
					}
				}
				if got := sum(t, s); got != want {
					t.Fatalf("pass %d: counts = %+v, want %+v", pass, got, want)
				}
				if id := survivorOf(t, s, dshKey); id != low.EventID {
					t.Fatalf("pass %d: survivor = %s, want %s regardless of arrival order", pass, id, low.EventID)
				}
			}
		})
	}
}

// The 221 migrated copies already stored predate the key: both rows exist with
// none. A rescan backfills the key and must leave exactly the smaller id.
func TestRescanRemovesTiedHistoricalCopy(t *testing.T) {
	low, high := dshCopy("dsh:111111111111111111111111"), dshCopy("dsh:999999999999999999999999")
	for _, tc := range []struct {
		name  string
		order []model.Event
	}{
		{"smaller id rescanned first", []model.Event{low, high}},
		{"larger id rescanned first", []model.Event{high, low}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := open(t)
			now := time.Now().UnixMilli()
			history := []model.Event{low, high}
			for i := range history {
				history[i].DedupKey = ""
			}
			if n, err := s.InsertEvents(history, now); err != nil || n != 2 {
				t.Fatalf("seeding history: n=%d err=%v", n, err)
			}
			for _, e := range tc.order {
				if _, err := s.InsertEvents([]model.Event{e}, now); err != nil {
					t.Fatal(err)
				}
			}
			want := totals{rows: 1, input: 2, output: 273, read: 100, create: 18745}
			if got := sum(t, s); got != want {
				t.Fatalf("after rescan = %+v, want %+v", got, want)
			}
			if id := survivorOf(t, s, dshKey); id != low.EventID {
				t.Errorf("survivor = %s, want %s", id, low.EventID)
			}
		})
	}
}

// The owner lookup runs for every keyed event whose stored row has no key yet —
// i.e. for every event of a rescan right after a parser starts emitting keys.
// dedup_key's only index is partial (WHERE dedup_key != ”), which SQLite uses
// only when the query repeats that predicate; without it each lookup scanned the
// whole table, ~50 ms per event on the 238k-row Hub, and ingest batches timed out.
func TestDedupOwnerLookupUsesPartialIndex(t *testing.T) {
	s := open(t)
	rows, err := s.db.Query("EXPLAIN QUERY PLAN "+keyOwnerSQL, dshKey)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, detail)
	}
	if len(plan) != 1 || !strings.Contains(plan[0], "USING INDEX idx_events_dedup_key") {
		t.Fatalf("owner lookup plan = %q, want a search on idx_events_dedup_key", plan)
	}
}

// An empty key means "no second opinion", never "same as the other empty one".
// 341 local events have no key at all (old Codex, MCP counter turn ids), and
// every source other than Codex leaves it empty entirely.
func TestEmptyDedupKeysNeverMerge(t *testing.T) {
	s := open(t)
	var events []model.Event
	for i, id := range []string{"cc:msg_1:req_1", "cc:msg_2:req_2", "cx:no_key_at_all"} {
		events = append(events, model.Event{
			EventID: id, TS: int64(1785034850000 + i), Device: "mac",
			Source: "claude-code", OutputTokens: 10,
		})
	}
	n, err := s.InsertEvents(events, time.Now().UnixMilli())
	if err != nil || n != 3 {
		t.Fatalf("n=%d err=%v — rows without a key must all be kept", n, err)
	}
	if got := sum(t, s); got.rows != 3 || got.output != 30 {
		t.Errorf("counts = %+v, want 3 rows / 30 output", got)
	}
}

// Same generation, same key, same event_id — the ordinary re-scan / double
// channel case ADR-0004 already covered. Adding a key must not disturb it, and
// in particular must not delete the row and re-insert it.
func TestSameEventTwiceIsStillIdempotent(t *testing.T) {
	s := open(t)
	now := time.Now().UnixMilli()
	if n, err := s.InsertEvents([]model.Event{live(1785034850000)}, now); err != nil || n != 1 {
		t.Fatalf("first: n=%d err=%v", n, err)
	}
	n, err := s.InsertEvents([]model.Event{live(1785034850000)}, now)
	if err != nil || n != 0 {
		t.Fatalf("repeat: n=%d err=%v, want 0 inserted", n, err)
	}
	want := totals{rows: 1, input: 1000, output: 100, read: 20, create: 5}
	if got := sum(t, s); got != want {
		t.Errorf("counts = %+v, want %+v", got, want)
	}
}

// Two genuinely different generations must never be merged by the key, however
// similar. This is the failure mode that matters most: an undercount is
// invisible, unlike the overcount being fixed.
func TestDistinctKeysBothSurvive(t *testing.T) {
	s := open(t)
	a := live(1785034850000)
	b := live(1785034860000)
	b.EventID = "cx:cccccccccccccccccccccccc"
	b.DedupKey = "cxg:5fbe85d7f16f2193dc199915"
	n, err := s.InsertEvents([]model.Event{a, b}, time.Now().UnixMilli())
	if err != nil || n != 2 {
		t.Fatalf("n=%d err=%v", n, err)
	}
	if got := sum(t, s); got.rows != 2 || got.output != 200 {
		t.Errorf("counts = %+v, want both generations kept", got)
	}
}

// The database, not the caller, is what guarantees this: no code path may write
// two rows sharing a key, so a future producer that forgets the resolution
// cannot reintroduce the duplicate.
func TestDedupKeyUniquenessIsEnforcedBySchema(t *testing.T) {
	s := open(t)
	if _, err := s.db.Exec(
		`INSERT INTO events (event_id, ts, dedup_key) VALUES ('a', 1, ?), ('b', 2, ?)`,
		forkKey, forkKey); err == nil {
		t.Fatal("the schema must reject two rows with the same dedup_key")
	}
	if _, err := s.db.Exec(
		`INSERT INTO events (event_id, ts, dedup_key) VALUES ('c', 1, ''), ('d', 2, '')`); err != nil {
		t.Fatalf("empty keys must stay exempt from the constraint: %v", err)
	}
}

func TestIntraBatchCopyReplacedByOriginalReportsSingleNetInsert(t *testing.T) {
	s := open(t)
	const tOrig, tCopy = int64(1785034850000), int64(1785900000000)
	// Single batch where the forked copy appears before the original.
	n, err := s.InsertEvents([]model.Event{copied(tCopy), live(tOrig)}, tCopy)
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("InsertEvents([copy, orig]) reported inserted = %d, want 1 net row", n)
	}
}
