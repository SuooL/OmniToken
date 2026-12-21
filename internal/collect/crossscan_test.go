package collect

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/suool/omnitoken/internal/model"
)

// lineParse is a FullReparse spec whose parser turns each whitespace-separated
// token into an event with that EventID — enough to exercise the delivery layer
// without a real log format.
func lineParse(t *testing.T, dir string) SourceSpec {
	t.Helper()
	return SourceSpec{
		Dirs:        []string{dir},
		FullReparse: true,
		Parse: func(r io.Reader, _ string, _ int64) model.ParseResult {
			data, err := io.ReadAll(r)
			if err != nil {
				t.Fatal(err)
			}
			toks := strings.Fields(string(data))
			evs := make([]model.Event, len(toks))
			for i, tok := range toks {
				evs[i] = model.Event{EventID: tok}
			}
			return model.ParseResult{Events: evs, Consumed: int64(len(data))}
		},
	}
}

func appendTokens(t *testing.T, path string, first, count int, flag int) {
	t.Helper()
	var b strings.Builder
	for i := first; i < first+count; i++ {
		fmt.Fprintf(&b, "event-%d\n", i)
	}
	f, err := os.OpenFile(path, flag, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(b.String()); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

// TestFullReparseSkipsUnchangedChunksAcrossScans is the core of the cross-scan
// dedup (ADR-0032): a growing FullReparse file re-reads from byte zero every
// scan, but a chunk whose content has not changed since it was last delivered
// must not be sent to the sink again. Only the frontier chunk (which grew) and
// any chunk whose events changed should be re-delivered.
func TestFullReparseSkipsUnchangedChunksAcrossScans(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "rollout.jsonl")
	statePath := filepath.Join(dir, "state.json")
	spec := lineParse(t, dir)

	var delivered [][]string
	sink := func(events []model.Event) error {
		ids := make([]string, len(events))
		for i, e := range events {
			ids[i] = e.EventID
		}
		delivered = append(delivered, ids)
		return nil
	}
	scan := func() {
		st := loadScanState(t, statePath)
		if _, err := ScanSources([]SourceSpec{spec}, "device", st, nil, sink, nil, time.Time{}); err != nil {
			t.Fatalf("scan: %v", err)
		}
	}

	// chunk 0 = [0:2000] full, chunk 1 = [2000:2500] partial.
	appendTokens(t, logPath, 0, 2500, os.O_CREATE|os.O_TRUNC|os.O_WRONLY)
	scan()
	if len(delivered) != 2 || delivered[0][0] != "event-0" || delivered[1][0] != "event-2000" {
		t.Fatalf("first scan delivered %d batches starting %v, want [event-0 event-2000]",
			len(delivered), batchStarts(delivered))
	}
	delivered = nil

	// Append 100 events: both chunk 0 and the committed 500-event prefix of
	// chunk 1 are byte-for-byte unchanged, so only the 100 new events deliver.
	appendTokens(t, logPath, 2500, 100, os.O_APPEND|os.O_WRONLY)
	scan()
	if len(delivered) != 1 {
		t.Fatalf("second scan delivered %d batches (%v), want 1 — unchanged prefixes must be skipped",
			len(delivered), batchStarts(delivered))
	}
	if delivered[0][0] != "event-2500" || len(delivered[0]) != 100 {
		t.Fatalf("second scan delivered %d events starting %s, want only the 100 appended events from event-2500",
			len(delivered[0]), delivered[0][0])
	}

	// Nothing appended: the whole file is unchanged, so nothing is re-delivered.
	delivered = nil
	scan()
	if len(delivered) != 0 {
		t.Fatalf("no-growth scan delivered %d batches (%v), want 0", len(delivered), batchStarts(delivered))
	}
}

// TestFullReparseRedeliversChunkWhoseEventsChanged guards the case that makes
// cross-scan dedup content-keyed rather than byte-keyed: when a turn closes,
// closeTurn writes gen_ms back over already-delivered events (ADR-0009), so the
// same bytes now parse to different events. That chunk MUST re-deliver, or the
// gen_ms fill never reaches the store. Here the parser stamps a field onto
// chunk 0's events on the second pass while the bytes are untouched.
func TestFullReparseRedeliversChunkWhoseEventsChanged(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "rollout.jsonl")
	statePath := filepath.Join(dir, "state.json")

	backfill := false
	spec := SourceSpec{
		Dirs:        []string{dir},
		FullReparse: true,
		Parse: func(r io.Reader, _ string, _ int64) model.ParseResult {
			data, err := io.ReadAll(r)
			if err != nil {
				t.Fatal(err)
			}
			toks := strings.Fields(string(data))
			evs := make([]model.Event, len(toks))
			for i, tok := range toks {
				evs[i] = model.Event{EventID: tok}
				if backfill && i < 2000 { // chunk 0's events gain a measured interval
					evs[i].GenMS = 5000
				}
			}
			return model.ParseResult{Events: evs, Consumed: int64(len(data))}
		},
	}

	var delivered [][]string
	sink := func(events []model.Event) error {
		ids := make([]string, len(events))
		for i, e := range events {
			ids[i] = e.EventID
		}
		delivered = append(delivered, ids)
		return nil
	}
	scan := func() {
		st := loadScanState(t, statePath)
		if _, err := ScanSources([]SourceSpec{spec}, "device", st, nil, sink, nil, time.Time{}); err != nil {
			t.Fatalf("scan: %v", err)
		}
	}

	appendTokens(t, logPath, 0, 2500, os.O_CREATE|os.O_TRUNC|os.O_WRONLY)
	scan()
	delivered = nil

	// The turn closes: chunk 0's events gain gen_ms, and the file also grows.
	backfill = true
	appendTokens(t, logPath, 2500, 100, os.O_APPEND|os.O_WRONLY)
	scan()

	if got := batchStarts(delivered); len(got) != 2 || got[0] != "event-0" || got[1] != "event-2000" {
		t.Fatalf("re-delivered %v, want both chunks [event-0 event-2000] — chunk 0 changed, chunk 1 grew", got)
	}
}

func batchStarts(batches [][]string) []string {
	out := make([]string, len(batches))
	for i, b := range batches {
		if len(b) > 0 {
			out[i] = b[0]
		}
	}
	return out
}

func TestFullReparseSingleEventAppendDeliversOnlyNewDeltaAndNewQuotas(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "rollout.jsonl")
	statePath := filepath.Join(dir, "state.json")

	spec := SourceSpec{
		Dirs:        []string{dir},
		FullReparse: true,
		Parse: func(r io.Reader, device string, _ int64) model.ParseResult {
			data, err := io.ReadAll(r)
			if err != nil {
				t.Fatal(err)
			}
			toks := strings.Fields(string(data))
			var evs []model.Event
			var qs []model.QuotaSnapshot
			for i, tok := range toks {
				if strings.HasPrefix(tok, "noop-") {
					continue
				}
				evs = append(evs, model.Event{EventID: tok})
				ts := int64(1_700_000_000_000 + i*1000)
				pct := float64(10 + i/50)
				qs = append(qs,
					model.QuotaSnapshot{
						Device: device, Source: "codex", LimitID: "codex",
						Scope: "primary", WindowMinutes: 300,
						UsedPercent: pct, ResetsAt: 1_700_018_000_000, ObservedAt: ts,
					},
					model.QuotaSnapshot{
						Device: device, Source: "codex", LimitID: "codex",
						Scope: "secondary", WindowMinutes: 10080,
						UsedPercent: pct / 2, ResetsAt: 1_700_600_000_000, ObservedAt: ts,
					},
				)
			}
			return model.ParseResult{Events: evs, Quotas: qs, Consumed: int64(len(data))}
		},
	}

	var gotEvents []model.Event
	var gotQuotas []model.QuotaSnapshot
	sink := func(evs []model.Event) error {
		gotEvents = append(gotEvents, evs...)
		return nil
	}
	quotaSink := func(qs []model.QuotaSnapshot) error {
		gotQuotas = append(gotQuotas, qs...)
		return nil
	}

	// Initial session has 150 events (well inside a single 2000-event sinkBatch)
	// and 300 raw quota observations across 3 distinct percent steps.
	appendTokens(t, logPath, 0, 150, os.O_CREATE|os.O_TRUNC|os.O_WRONLY)
	st := loadScanState(t, statePath)
	n, err := ScanSources([]SourceSpec{spec}, "mac", st, nil, sink, quotaSink, time.Time{})
	if err != nil {
		t.Fatalf("first scan: %v", err)
	}
	if n != 150 || len(gotEvents) != 150 {
		t.Fatalf("first scan events: n=%d delivered=%d, want 150", n, len(gotEvents))
	}
	if len(gotQuotas) == 0 || len(gotQuotas) >= 300 {
		t.Fatalf("first scan delivered %d quotas, want consecutive identical readings collapsed (<300)", len(gotQuotas))
	}

	// Reload state from disk (simulating agent restart), then append 1 new event.
	gotEvents = nil
	gotQuotas = nil
	appendTokens(t, logPath, 150, 1, os.O_APPEND|os.O_WRONLY)
	st = loadScanState(t, statePath)
	n, err = ScanSources([]SourceSpec{spec}, "mac", st, nil, sink, quotaSink, time.Time{})
	if err != nil {
		t.Fatalf("second scan: %v", err)
	}
	if n != 1 || len(gotEvents) != 1 || gotEvents[0].EventID != "event-150" {
		t.Fatalf("second scan events: n=%d got=%v, want only [event-150]", n, gotEvents)
	}
	if len(gotQuotas) != 2 {
		t.Fatalf("second scan quotas = %d, want only the 2 newly appended snapshots", len(gotQuotas))
	}

	// Append non-usage bytes: file size grows, but events and quotas are unchanged.
	gotEvents = nil
	gotQuotas = nil
	f, err := os.OpenFile(logPath, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("noop-1\n"); err != nil {
		f.Close()
		t.Fatal(err)
	}
	f.Close()
	n, err = ScanSources([]SourceSpec{spec}, "mac", st, nil, sink, quotaSink, time.Time{})
	if err != nil {
		t.Fatalf("noop growth scan: %v", err)
	}
	if n != 0 || len(gotEvents) != 0 || len(gotQuotas) != 0 {
		t.Fatalf("noop growth scan: n=%d events=%d quotas=%d, want all 0", n, len(gotEvents), len(gotQuotas))
	}
}

func TestFullReparseMidWriteZeroConsumedPreservesCommittedChunksAndSkipsUnchangedRetries(t *testing.T) {
	dir := t.TempDir()
	logDir := filepath.Join(dir, "logs")
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(logDir, "session-1.json")
	statePath := filepath.Join(dir, "state.json")

	midWrite := false
	parseCalls := 0
	spec := SourceSpec{
		Dirs:        []string{logDir},
		FullReparse: true,
		Match:       func(p string) bool { return filepath.Ext(p) == ".json" },
		Parse: func(r io.Reader, _ string, _ int64) model.ParseResult {
			parseCalls++
			data, _ := io.ReadAll(r)
			if midWrite {
				// Simulate Gemini CLI / DSH returning Consumed=0 on a truncated mid-write file.
				return model.ParseResult{Consumed: 0}
			}
			toks := strings.Fields(string(data))
			evs := make([]model.Event, len(toks))
			for i, tok := range toks {
				evs[i] = model.Event{EventID: tok}
			}
			return model.ParseResult{Events: evs, Consumed: int64(len(data))}
		},
	}

	var delivered []string
	sink := func(evs []model.Event) error {
		for _, e := range evs {
			delivered = append(delivered, e.EventID)
		}
		return nil
	}

	appendTokens(t, logPath, 0, 100, os.O_CREATE|os.O_TRUNC|os.O_WRONLY)
	st := loadScanState(t, statePath)
	if _, err := ScanSources([]SourceSpec{spec}, "mac", st, nil, sink, nil, time.Time{}); err != nil {
		t.Fatal(err)
	}
	committedOffset := st.Offset(logPath)
	if committedOffset <= 0 || len(delivered) != 100 {
		t.Fatalf("initial commit failed: offset=%d delivered=%d", committedOffset, len(delivered))
	}

	// File grows mid-write: parser returns Consumed=0.
	delivered = nil
	midWrite = true
	appendTokens(t, logPath, 100, 1, os.O_APPEND|os.O_WRONLY)
	writesBefore := st.writeCount()
	parseCalls = 0
	if _, err := ScanSources([]SourceSpec{spec}, "mac", st, nil, sink, nil, time.Time{}); err != nil {
		t.Fatal(err)
	}
	if parseCalls != 1 {
		t.Fatalf("mid-write parseCalls = %d, want 1", parseCalls)
	}
	if got := st.Offset(logPath); got != committedOffset {
		t.Fatalf("mid-write wiped committed offset: got %d, want %d", got, committedOffset)
	}
	if st.writeCount() != writesBefore {
		t.Fatalf("mid-write Consumed=0 wrote state.json (%d -> %d), want 0 writes", writesBefore, st.writeCount())
	}

	// Re-scanning the exact same unchanged mid-write file should not even re-parse it.
	if _, err := ScanSources([]SourceSpec{spec}, "mac", st, nil, sink, nil, time.Time{}); err != nil {
		t.Fatal(err)
	}
	if parseCalls != 1 {
		t.Fatalf("unchanged mid-write file was re-parsed (%d calls, want still 1)", parseCalls)
	}

	// Writer finishes flushing event-101: committed chunks must still be intact,
	// so only event-100 and event-101 are delivered (not all 102!).
	midWrite = false
	appendTokens(t, logPath, 101, 1, os.O_APPEND|os.O_WRONLY)
	if _, err := ScanSources([]SourceSpec{spec}, "mac", st, nil, sink, nil, time.Time{}); err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(delivered) != "[event-100 event-101]" {
		t.Fatalf("after mid-write recovery delivered = %v, want only [event-100 event-101]", delivered)
	}
}
