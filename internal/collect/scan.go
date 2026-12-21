package collect

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/suool/omnitoken/internal/model"
	"github.com/suool/omnitoken/internal/parser/antigravity"
	"github.com/suool/omnitoken/internal/parser/claudecode"
	"github.com/suool/omnitoken/internal/parser/codex"
	"github.com/suool/omnitoken/internal/parser/dsh"
	"github.com/suool/omnitoken/internal/parser/gemini"
)

const (
	sinkBatch          = 2000
	crossScanChunkSize = 64
	quotaChunkOrdinal  = -1
)

// Sink delivers a batch of events durably (DB insert or HTTP push).
// A file's offset is only committed after its events are accepted.
type Sink func([]model.Event) error

// QuotaSink delivers quota snapshots (ADR-0007). A non-nil sink is part of the
// source-cursor durability boundary: its error leaves the offset uncommitted.
// A nil sink explicitly opts out of collecting snapshots.
type QuotaSink func([]model.QuotaSnapshot) error

// ParseFunc is the incremental-parser contract shared by all tool parsers:
// consume complete lines from r and return the events, quota snapshots, and
// the byte count consumed (excluding any trailing partial line).
type ParseFunc func(r io.Reader, device string, turnStartMS int64) model.ParseResult

// ParsePathFunc extends ParseFunc for log formats whose session identity lives
// in the file path (Antigravity transcript.jsonl) or whose extension picks the
// decoder (Gemini CLI .json vs .jsonl).
type ParsePathFunc func(path string, r io.Reader, device string, turnStartMS int64) model.ParseResult

// SourceSpec pairs a set of log directories with the parser for their format.
// FullReparse marks formats whose lines are not self-contained (Codex rollout
// files carry model/cwd context in header lines): on any growth the whole
// file is re-parsed — event IDs are deterministic, so ingestion dedup makes
// that free of double counting.
type SourceSpec struct {
	Dirs        []string
	Parse       ParseFunc
	ParsePath   ParsePathFunc     // optional; takes precedence over Parse
	Match       func(string) bool // optional; defaults to *.jsonl and *.jsonl.zstd
	FullReparse bool
}

// LocalSpecs builds the scan specs for logs on this machine.
//
// codexProbe is this machine's config.toml evidence about which model_provider
// ids spend the ChatGPT subscription (ADR-0033). It is wired in here and
// deliberately not in SSHSpecs: the provider block lives on the machine that
// wrote the log, so answering for a remote host out of this host's config would
// be a guess wearing the label of evidence — the same boundary RefineProvider
// draws for the Claude probe. A nil probe leaves Codex on its built-in id.
func LocalSpecs(claudeDirs, codexDirs, dshDirs, antigravityDirs, geminiDirs []string, codexProbe func() CodexAuthProbe) []SourceSpec {
	var trusted func(string) bool
	if codexProbe != nil {
		trusted = func(p string) bool { return codexProbe().Trusts(p) }
	}
	return []SourceSpec{
		{Dirs: claudeDirs, Parse: claudecode.Parse},
		{Dirs: codexDirs, Parse: codex.ParseWith(trusted), FullReparse: true},
		// dsh files are zstd-compressed, reparsed whole each scan (ADR-0029).
		{Dirs: dshDirs, Parse: dsh.Parse, FullReparse: true},
		// Antigravity compact transcripts are append-only JSONL (ADR-0042).
		{Dirs: antigravityDirs, ParsePath: antigravity.ParsePath, Match: antigravity.MatchFile},
		// Gemini CLI rewrites session-*.json in place, so FullReparse (ADR-0042).
		{Dirs: geminiDirs, ParsePath: gemini.ParsePath, Match: gemini.MatchFile, FullReparse: true},
	}
}

// ScanSources incrementally parses all matched log files under each spec's dirs,
// attributing events to device and resolving repos via resolveRepo.
// quotaSink may be nil.
//
// notBefore is the start of collection for this source: events with an earlier
// timestamp are dropped instead of being handed to the sink, and an event
// exactly at that instant is kept. The zero time means no window.
func ScanSources(specs []SourceSpec, device string, st *State, resolveRepo func(string) string, sink Sink, quotaSink QuotaSink, notBefore time.Time) (int, error) {
	if st != nil {
		st.BeginBatch()
	}
	total := 0
	var scanErr error
	for _, spec := range specs {
		for _, f := range listFiles(spec.Dirs, spec.Match) {
			n, err := scanFile(f, spec, device, st, resolveRepo, sink, quotaSink, notBefore)
			total += n
			if err != nil {
				scanErr = err
				break
			}
		}
		if scanErr != nil {
			break
		}
	}
	if st != nil {
		if flushErr := st.EndBatch(); scanErr == nil && flushErr != nil {
			scanErr = flushErr
		}
	}
	return total, scanErr
}

// dropBefore removes events older than notBefore. The boundary instant itself
// is kept: a window that starts on a date should contain everything from that
// date's first millisecond on.
func dropBefore(events []model.Event, notBefore time.Time) []model.Event {
	if notBefore.IsZero() {
		return events
	}
	cutoff := notBefore.UnixMilli()
	kept := events[:0]
	for _, e := range events {
		if e.TS >= cutoff {
			kept = append(kept, e)
		}
	}
	return kept
}

func listFiles(dirs []string, match func(string) bool) []string {
	if match == nil {
		match = defaultLogMatch
	}
	var files []string
	for _, dir := range dirs {
		filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil // skip unreadable subtrees
			}
			if !d.IsDir() && match(path) {
				files = append(files, path)
			}
			return nil
		})
	}
	sort.Strings(files)
	return files
}

func defaultLogMatch(path string) bool {
	// dsh compresses its JSONL (session.jsonl.zstd), so match that too —
	// filepath.Ext sees ".zstd" and would otherwise skip it (ADR-0029).
	return filepath.Ext(path) == ".jsonl" || strings.HasSuffix(path, ".jsonl.zstd")
}

func scanFile(path string, spec SourceSpec, device string, st *State, resolveRepo func(string) string, sink Sink, quotaSink QuotaSink, notBefore time.Time) (int, error) {
	info, err := os.Stat(path)
	if err != nil {
		return 0, nil
	}
	offset := st.Offset(path)
	if info.Size() < offset {
		// File truncated/replaced (e.g. rsync rewrote it): re-read; dedup absorbs repeats.
		offset = 0
		if err := st.DiscardScan(path); err != nil {
			return 0, fmt.Errorf("discard scan state for truncated %s: %w", path, err)
		}
	}

	inFlight, resuming := st.InFlightFor(path)
	if resuming && info.Size() < inFlight.End {
		// The fixed input boundary no longer exists. Forget only the in-flight
		// delivery ledger and safely re-read; durable ingestion deduplicates it.
		if err := st.DiscardScan(path); err != nil {
			return 0, fmt.Errorf("discard scan state for replaced %s: %w", path, err)
		}
		resuming = false
	}
	if !resuming && info.Size() == offset {
		return 0, nil
	}
	modTimeNano := info.ModTime().UnixNano()
	if !resuming && st.SkipUnconsumed(path, info.Size(), modTimeNano) {
		return 0, nil
	}

	start, end := offset, info.Size()
	if resuming {
		start, end = inFlight.Start, inFlight.End
	} else if spec.FullReparse {
		start = 0
	}
	fh, err := os.Open(path)
	if err != nil {
		return 0, nil
	}
	defer fh.Close()
	if _, err := fh.Seek(start, 0); err != nil {
		return 0, nil
	}

	var res model.ParseResult
	if spec.ParsePath != nil {
		res = spec.ParsePath(path, io.LimitReader(fh, end-start), device, st.TurnStartFor(path))
	} else {
		res = spec.Parse(io.LimitReader(fh, end-start), device, st.TurnStartFor(path))
	}
	if !resuming {
		if res.Consumed == 0 {
			// Mid-write JSON/zstd frame or incomplete trailing JSONL line: preserve
			// committed offset and cross-scan chunks untouched and retry only after
			// size or mtime advances.
			st.MarkUnconsumed(path, info.Size(), modTimeNano)
			return 0, nil
		}
		end = start + res.Consumed
		if err := st.BeginScan(path, start, end, res.TurnStartMS); err != nil {
			return 0, fmt.Errorf("begin scan state for %s: %w", path, err)
		}
		inFlight, _ = st.InFlightFor(path)
	} else if start+res.Consumed != end {
		return 0, fmt.Errorf(
			"resume scan state for %s: parser consumed %d bytes, want %d",
			path, res.Consumed, end-start,
		)
	}
	events := dropBefore(res.Events, notBefore)
	for i := range events {
		if events[i].CWD != "" && resolveRepo != nil {
			events[i].Repo = st.RepoFor(device, events[i].CWD, resolveRepo)
		}
	}

	var (
		eventsToDeliver []model.Event
		quotasToDeliver []model.QuotaSnapshot
		nextChunks      map[int]string
	)
	if spec.FullReparse {
		eventsToDeliver, nextChunks, err = selectFullReparseEvents(path, events, st)
		if err != nil {
			return 0, fmt.Errorf("identify event chunks for %s: %w", path, err)
		}
		if quotaSink != nil && len(res.Quotas) > 0 {
			quotasToDeliver, err = selectFullReparseQuotas(path, res.Quotas, st, nextChunks)
			if err != nil {
				return 0, fmt.Errorf("identify quota chunks for %s: %w", path, err)
			}
		}
	} else {
		eventsToDeliver = events
		if quotaSink != nil && len(res.Quotas) > 0 {
			quotasToDeliver = collapseConsecutiveQuotas(res.Quotas)
		}
	}

	for bStart := 0; bStart < len(eventsToDeliver); bStart += sinkBatch {
		bEnd := min(bStart+sinkBatch, len(eventsToDeliver))
		ordinal := bStart / sinkBatch
		batch := eventsToDeliver[bStart:bEnd]
		key, err := logicalDeliveryKey("events", ordinal, batch)
		if err != nil {
			return 0, fmt.Errorf("identify event batch for %s: %w", path, err)
		}
		if st.DeliveryDone(path, key) {
			continue
		}
		if err := sink(batch); err != nil {
			return 0, err // do not commit offset; retry next scan
		}
		if err := st.MarkDeliveryDone(path, key); err != nil {
			return 0, fmt.Errorf("persist event delivery for %s: %w", path, err)
		}
	}
	if quotaSink != nil && len(quotasToDeliver) > 0 {
		key, err := logicalDeliveryKey("quotas", 0, quotasToDeliver)
		if err != nil {
			return 0, fmt.Errorf("identify quota batch for %s: %w", path, err)
		}
		if !st.DeliveryDone(path, key) {
			if err := quotaSink(quotasToDeliver); err != nil {
				return 0, fmt.Errorf("quota sink for %s: %w", path, err)
			}
			if err := st.MarkDeliveryDone(path, key); err != nil {
				return 0, fmt.Errorf("persist quota delivery for %s: %w", path, err)
			}
		}
	}

	// The offset covers the dropped lines as well: they were read and
	// deliberately left out of the window, not deferred to a later pass.
	if err := st.Commit(path, end, inFlight.TurnStartMS, nextChunks); err != nil {
		return 0, fmt.Errorf("commit state for %s: %w", path, err)
	}
	return len(eventsToDeliver), nil
}

// selectFullReparseEvents partitions a FullReparse event stream into compact
// cross-scan sub-chunks (64 events) and verifies committed prefix digests on
// growing frontier chunks so appending 1 event delivers only that 1 event,
// while still re-delivering any sub-chunk whose earlier events mutated (e.g.
// Codex closeTurn backfilling gen_ms or applySessionChannel promotion).
func selectFullReparseEvents(path string, events []model.Event, st *State) ([]model.Event, map[int]string, error) {
	nextChunks := make(map[int]string, (len(events)+crossScanChunkSize-1)/crossScanChunkSize+1)
	var toDeliver []model.Event
	for start := 0; start < len(events); start += crossScanChunkSize {
		end := min(start+crossScanChunkSize, len(events))
		ordinal := start / crossScanChunkSize
		chunk := events[start:end]
		key, err := crossScanKey("events", ordinal, len(chunk), chunk)
		if err != nil {
			return nil, nil, err
		}
		nextChunks[ordinal] = key
		prevKey := st.ChunkKey(path, ordinal)
		if prevKey == key {
			continue
		}
		if prevCount, ok := parseCrossScanCount("events", ordinal, prevKey); ok && prevCount < len(chunk) {
			prefixKey, err := crossScanKey("events", ordinal, prevCount, chunk[:prevCount])
			if err != nil {
				return nil, nil, err
			}
			if prefixKey == prevKey {
				toDeliver = append(toDeliver, chunk[prevCount:]...)
				continue
			}
		}
		toDeliver = append(toDeliver, chunk...)
	}
	return toDeliver, nextChunks, nil
}

// selectFullReparseQuotas verifies the committed quota prefix for a FullReparse
// file and returns only newly appended quota snapshots (collapsed for
// consecutive unchanged steps).
func selectFullReparseQuotas(path string, quotas []model.QuotaSnapshot, st *State, nextChunks map[int]string) ([]model.QuotaSnapshot, error) {
	key, err := crossScanKey("quotas", 0, len(quotas), quotas)
	if err != nil {
		return nil, err
	}
	nextChunks[quotaChunkOrdinal] = key
	prevKey := st.ChunkKey(path, quotaChunkOrdinal)
	if prevKey == key {
		return nil, nil
	}
	if prevCount, ok := parseCrossScanCount("quotas", 0, prevKey); ok && prevCount < len(quotas) {
		prefixKey, err := crossScanKey("quotas", 0, prevCount, quotas[:prevCount])
		if err != nil {
			return nil, err
		}
		if prefixKey == prevKey {
			return collapseConsecutiveQuotas(quotas[prevCount:]), nil
		}
	}
	return collapseConsecutiveQuotas(quotas), nil
}

type quotaSeriesKey struct {
	device        string
	source        string
	limitID       string
	scope         string
	windowMinutes int
}

type quotaStateKey struct {
	usedPercent float64
	windowHour  int64
	planType    string
}

// collapseConsecutiveQuotas removes redundant intermediate identical readings
// within a single quota batch while keeping every distinct state transition's
// earliest observation and each series' final observation (for UI freshness).
func collapseConsecutiveQuotas(qs []model.QuotaSnapshot) []model.QuotaSnapshot {
	if len(qs) <= 2 {
		return qs
	}
	lastState := make(map[quotaSeriesKey]quotaStateKey, 4)
	pendingTail := make(map[quotaSeriesKey]*model.QuotaSnapshot, 4)
	var seriesOrder []quotaSeriesKey
	out := make([]model.QuotaSnapshot, 0, min(len(qs), 16))

	for _, q := range qs {
		sk := quotaSeriesKey{
			device:        q.Device,
			source:        q.Source,
			limitID:       q.LimitID,
			scope:         q.Scope,
			windowMinutes: q.WindowMinutes,
		}
		st := quotaStateKey{
			usedPercent: q.UsedPercent,
			windowHour:  q.ResetsAt / 3_600_000,
			planType:    q.PlanType,
		}
		prev, seen := lastState[sk]
		if !seen {
			seriesOrder = append(seriesOrder, sk)
			lastState[sk] = st
			out = append(out, q)
			continue
		}
		if prev == st {
			qCopy := q
			pendingTail[sk] = &qCopy
			continue
		}
		delete(pendingTail, sk)
		lastState[sk] = st
		out = append(out, q)
	}
	for _, sk := range seriesOrder {
		if tail := pendingTail[sk]; tail != nil {
			out = append(out, *tail)
		}
	}
	return out
}

func crossScanKey(kind string, ordinal, count int, payload any) (string, error) {
	canonical, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(canonical)
	return fmt.Sprintf("%s:%d:%d:%x", kind, ordinal, count, sum[:16]), nil
}

func parseCrossScanCount(kind string, ordinal int, key string) (int, bool) {
	if key == "" {
		return 0, false
	}
	prefix := fmt.Sprintf("%s:%d:", kind, ordinal)
	rest, ok := strings.CutPrefix(key, prefix)
	if !ok {
		return 0, false
	}
	countStr, digestHex, ok := strings.Cut(rest, ":")
	if !ok || digestHex == "" {
		return 0, false
	}
	n, err := strconv.Atoi(countStr)
	if err != nil || n <= 0 {
		return 0, false
	}
	return n, true
}

func logicalDeliveryKey(kind string, ordinal int, payload any) (string, error) {
	canonical, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(canonical)
	return fmt.Sprintf("%s:%d:%x", kind, ordinal, sum), nil
}
