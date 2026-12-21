package collect

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/suool/omnitoken/internal/model"
)

// A rescan has to survive the process that ordered it: the reset is written to
// disk, so the pass that follows (and any restart after it) re-reads from zero.
func TestResetOffsetsClearsPositionsAndPersists(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	st, err := LoadState(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Commit("/logs/a.jsonl", 4096, 1785319024000, nil); err != nil {
		t.Fatal(err)
	}
	if err := st.Commit("/logs/b.jsonl", 128, 0, nil); err != nil {
		t.Fatal(err)
	}
	// A resolved repo, which the reset must not throw away.
	st.RepoFor("mac", "/src/omnitoken", func(string) string { return "local:OmniToken" })

	n, err := st.ResetOffsets()
	if err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Errorf("ResetOffsets reported %d files, want 2", n)
	}

	reloaded, err := LoadState(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := reloaded.Offset("/logs/a.jsonl"); got != 0 {
		t.Errorf("offset after reset = %d, want 0", got)
	}
	// The turn-start carry describes the boundary an offset sits at, so leaving
	// it behind would make the first re-read measure from the wrong instant.
	if got := reloaded.TurnStartFor("/logs/a.jsonl"); got != 0 {
		t.Errorf("turn start after reset = %d, want 0", got)
	}
	// The repo cache costs a git probe per directory and has nothing to do with
	// what the parsers derive from log bytes.
	probed := false
	repo := reloaded.RepoFor("mac", "/src/omnitoken", func(string) string {
		probed = true
		return "wrong"
	})
	if probed || repo != "local:OmniToken" {
		t.Errorf("repo cache lost by reset: repo=%q reprobed=%v", repo, probed)
	}
}

func TestCommitAndResetClearInFlightDeliveries(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	file := "/logs/a.jsonl"
	st, err := LoadState(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.BeginScan(file, 0, 128, 42); err != nil {
		t.Fatal(err)
	}
	if err := st.MarkDeliveryDone(file, "events:0:digest"); err != nil {
		t.Fatal(err)
	}
	if err := st.Commit(file, 128, 42, nil); err != nil {
		t.Fatal(err)
	}
	reloaded, err := LoadState(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := reloaded.InFlightFor(file); ok {
		t.Fatal("Commit retained an in-flight delivery ledger")
	}

	if err := reloaded.BeginScan(file, 0, 256, 84); err != nil {
		t.Fatal(err)
	}
	if err := reloaded.MarkDeliveryDone(file, "events:0:other"); err != nil {
		t.Fatal(err)
	}
	if _, err := reloaded.ResetOffsets(); err != nil {
		t.Fatal(err)
	}
	reloaded, err = LoadState(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := reloaded.InFlightFor(file); ok {
		t.Fatal("ResetOffsets retained an in-flight delivery ledger")
	}
}

func TestLoadStateDiscardsInvalidInFlightBoundary(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	data := []byte(`{
	  "files": {"/logs/a.jsonl": 64},
	  "repo_by_cwd": {},
	  "turn_start": {},
	  "in_flight": {
	    "/logs/a.jsonl": {
	      "start": 128,
	      "end": 32,
	      "delivered": {"events:0:untrusted": true}
	    }
	  }
	}`)
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}

	st, err := LoadState(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := st.InFlightFor("/logs/a.jsonl"); ok {
		t.Fatal("invalid in-flight boundary was trusted")
	}
	if got := st.Offset("/logs/a.jsonl"); got != 64 {
		t.Fatalf("valid committed offset = %d, want 64", got)
	}
}

func TestScanSourcesCoalescesStateWritesToSingleCompactSave(t *testing.T) {
	dir := t.TempDir()
	statePath := filepath.Join(dir, "state.json")
	for _, name := range []string{"a.jsonl", "b.jsonl", "c.jsonl"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("{}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	spec := SourceSpec{
		Dirs: []string{dir},
		ParsePath: func(path string, r io.Reader, device string, _ int64) model.ParseResult {
			data, _ := io.ReadAll(r)
			base := filepath.Base(path)
			return model.ParseResult{
				Events: []model.Event{{
					EventID: "ev-" + base,
					CWD:     "/work/" + base,
				}},
				Quotas: []model.QuotaSnapshot{{
					Device:        device,
					Source:        "codex",
					LimitID:       "codex",
					Scope:         "primary",
					WindowMinutes: 300,
					UsedPercent:   25,
					ObservedAt:    12345,
				}},
				Consumed: int64(len(data)),
			}
		},
	}

	st, err := LoadState(statePath)
	if err != nil {
		t.Fatal(err)
	}
	resolveRepo := func(cwd string) string { return "github.com/org/" + filepath.Base(cwd) }
	nopSink := func([]model.Event) error { return nil }
	nopQuotaSink := func([]model.QuotaSnapshot) error { return nil }

	if _, err := ScanSources([]SourceSpec{spec}, "mac", st, resolveRepo, nopSink, nopQuotaSink, time.Time{}); err != nil {
		t.Fatalf("ScanSources: %v", err)
	}
	if got := st.writeCount(); got != 1 {
		t.Fatalf("state disk writes across 3 grown files = %d, want 1 coalesced write", got)
	}

	raw, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte("\n")) {
		t.Fatalf("state.json is pretty-printed instead of compact JSON:\n%s", raw)
	}

	// Subsequent 10s scan with no file growth must perform 0 disk writes.
	if _, err := ScanSources([]SourceSpec{spec}, "mac", st, resolveRepo, nopSink, nopQuotaSink, time.Time{}); err != nil {
		t.Fatalf("idle ScanSources: %v", err)
	}
	if got := st.writeCount(); got != 1 {
		t.Fatalf("idle scan wrote state.json (writes=%d, want still 1)", got)
	}
}
