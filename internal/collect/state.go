package collect

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const negativeRepoCacheTTL = 5 * time.Minute

type unconsumedStamp struct {
	size        int64
	modTimeNano int64
}

// State tracks per-file read offsets and the cwd→repo cache so scans are
// incremental. Inside ScanSources, intermediate mutations (BeginScan,
// MarkDeliveryDone, RepoFor, Commit) are coalesced in memory and flushed once
// as compact JSON when the scan pass completes or aborts, so a crash can only
// cause re-parsing (which ingestion dedup absorbs), never data loss.
type State struct {
	mu         sync.Mutex
	path       string
	batchDepth int
	dirty      bool
	writes     int64
	negRepoAt  map[string]time.Time
	unconsumed map[string]unconsumedStamp

	Files     map[string]int64  `json:"files"`       // abs path -> committed offset
	RepoByCWD map[string]string `json:"repo_by_cwd"` // cwd -> normalized repo (non-empty persisted; empty cached in memory with TTL)
	// TurnStart carries each file's in-flight turn start across incremental
	// reads (ADR-0009). Written only by Commit, so it advances with the offset
	// and never ahead of it: a failed upload re-reads the same bytes and must
	// see the same turn start, or the retry would measure a different interval.
	TurnStart map[string]int64 `json:"turn_start,omitempty"`
	// InFlight retains the fixed byte boundary and logical deliveries for a
	// file whose scan has not reached Commit yet. A durable sink success can
	// therefore survive process restart without consuming outbox capacity
	// again when a later batch was blocked.
	InFlight map[string]InFlightScan `json:"in_flight,omitempty"`
	// Chunks records, per FullReparse file, the content key of the last sub-chunk
	// delivered at each ordinal, and unlike InFlight it survives Commit
	// (ADR-0032). Each key encodes both item count and digest so an active
	// growing session can verify its committed prefix and deliver only the
	// newly appended events and quotas rather than re-enqueuing the whole chunk.
	Chunks map[string]map[int]string `json:"chunks,omitempty"`
}

type InFlightScan struct {
	Start       int64           `json:"start"`
	End         int64           `json:"end"`
	TurnStartMS int64           `json:"turn_start_ms,omitempty"`
	Delivered   map[string]bool `json:"delivered,omitempty"`
}

func LoadState(path string) (*State, error) {
	st := newState(path)
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return st, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, st); err != nil {
		// Corrupt state: start over; dedup makes re-import safe.
		return newState(path), nil
	}
	st.path = path
	if st.Files == nil {
		st.Files = map[string]int64{}
	}
	if st.RepoByCWD == nil {
		st.RepoByCWD = map[string]string{}
	}
	if st.TurnStart == nil {
		st.TurnStart = map[string]int64{} // state written before ADR-0009
	}
	if st.InFlight == nil {
		st.InFlight = map[string]InFlightScan{}
	}
	if st.Chunks == nil {
		st.Chunks = map[string]map[int]string{}
	}
	for file, scan := range st.InFlight {
		if file == "" || scan.Start < 0 || scan.End < scan.Start {
			delete(st.InFlight, file)
			continue
		}
		if scan.Delivered == nil {
			scan.Delivered = map[string]bool{}
			st.InFlight[file] = scan
		}
	}
	return st, nil
}

func newState(path string) *State {
	return &State{
		path:      path,
		Files:     map[string]int64{},
		RepoByCWD: map[string]string{},
		TurnStart: map[string]int64{},
		InFlight:  map[string]InFlightScan{},
		Chunks:    map[string]map[int]string{},
	}
}

// BeginBatch defers disk persistence until the matching EndBatch call so a
// multi-step / multi-file scan cycle rewrites agent-state.json at most once.
func (s *State) BeginBatch() {
	s.mu.Lock()
	s.batchDepth++
	s.mu.Unlock()
}

// EndBatch completes a batch started with BeginBatch and flushes pending
// mutations in a single compact atomic write when the outermost batch exits.
func (s *State) EndBatch() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.batchDepth > 0 {
		s.batchDepth--
	}
	if s.batchDepth == 0 && s.dirty {
		if err := s.saveLocked(); err != nil {
			return err
		}
		s.dirty = false
	}
	return nil
}

func (s *State) persistOrDirtyLocked() error {
	if s.batchDepth > 0 {
		s.dirty = true
		return nil
	}
	if err := s.saveLocked(); err != nil {
		return err
	}
	s.dirty = false
	return nil
}

// ResetOffsets forgets every file offset so the next pass re-reads all logs
// from the start. Returns how many files were forgotten.
//
// The cwd→repo cache is deliberately kept. TurnStart, InFlight, and Chunks go
// with the offsets so re-reads measure from clean boundaries.
func (s *State) ResetOffsets() (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := len(s.Files)
	oldFiles, oldTurnStart, oldInFlight, oldChunks := s.Files, s.TurnStart, s.InFlight, s.Chunks
	oldUnconsumed := s.unconsumed
	s.Files = map[string]int64{}
	s.TurnStart = map[string]int64{}
	s.InFlight = map[string]InFlightScan{}
	s.Chunks = map[string]map[int]string{}
	s.unconsumed = nil
	if err := s.saveLocked(); err != nil {
		s.Files, s.TurnStart, s.InFlight, s.Chunks = oldFiles, oldTurnStart, oldInFlight, oldChunks
		s.unconsumed = oldUnconsumed
		return n, err
	}
	s.dirty = false
	return n, nil
}

// ChunkDelivered reports whether the chunk at this ordinal was last delivered
// with exactly this content key under a committed offset (ADR-0032).
func (s *State) ChunkDelivered(file string, ordinal int, key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.Chunks[file][ordinal] == key
}

// ChunkKey returns the last committed cross-scan key for (file, ordinal), or "".
func (s *State) ChunkKey(file string, ordinal int) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.Chunks[file][ordinal]
}

// SkipUnconsumed reports whether file still has the exact same size and mtime
// as a prior scan that returned Consumed == 0 (e.g. mid-write JSON/zstd frame
// or incomplete trailing JSONL line), avoiding repeated disk reads and state
// churn until the writer flushes more bytes.
func (s *State) SkipUnconsumed(file string, size, modTimeNano int64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.unconsumed == nil {
		return false
	}
	st, ok := s.unconsumed[file]
	return ok && st.size == size && st.modTimeNano == modTimeNano
}

// MarkUnconsumed records a (size, mtime) stamp for a file whose latest scan
// consumed zero bytes.
func (s *State) MarkUnconsumed(file string, size, modTimeNano int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.unconsumed == nil {
		s.unconsumed = map[string]unconsumedStamp{}
	}
	s.unconsumed[file] = unconsumedStamp{size: size, modTimeNano: modTimeNano}
}

func (s *State) Offset(file string) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.Files[file]
}

// TurnStartFor returns the in-flight turn start carried over for a file.
func (s *State) TurnStartFor(file string) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.TurnStart[file]
}

func (s *State) InFlightFor(file string) (InFlightScan, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	scan, ok := s.InFlight[file]
	if !ok {
		return InFlightScan{}, false
	}
	scan.Delivered = cloneDelivered(scan.Delivered)
	return scan, true
}

func (s *State) BeginScan(file string, start, end, turnStartMS int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.InFlight[file]; ok {
		return nil
	}
	s.InFlight[file] = InFlightScan{
		Start:       start,
		End:         end,
		TurnStartMS: turnStartMS,
		Delivered:   map[string]bool{},
	}
	s.dirty = true
	return nil
}

func (s *State) DeliveryDone(file, key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.InFlight[file].Delivered[key]
}

func (s *State) MarkDeliveryDone(file, key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	scan, ok := s.InFlight[file]
	if !ok {
		return os.ErrInvalid
	}
	if scan.Delivered[key] {
		return nil
	}
	scan.Delivered = cloneDelivered(scan.Delivered)
	scan.Delivered[key] = true
	s.InFlight[file] = scan
	s.dirty = true
	return nil
}

// DiscardScan drops a file's in-flight ledger and its cross-scan chunk keys,
// used when the file was truncated or replaced (ADR-0032).
func (s *State) DiscardScan(file string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.unconsumed, file)
	scan, hadScan := s.InFlight[file]
	chunks, hadChunks := s.Chunks[file]
	if !hadScan && !hadChunks {
		return nil
	}
	delete(s.InFlight, file)
	delete(s.Chunks, file)
	if err := s.persistOrDirtyLocked(); err != nil {
		if hadScan {
			s.InFlight[file] = scan
		}
		if hadChunks {
			s.Chunks[file] = chunks
		}
		return err
	}
	return nil
}

// Commit advances a file's offset, its turn-start carry, and (for FullReparse
// scans) its cross-scan chunk keys together.
func (s *State) Commit(file string, offset, turnStartMS int64, chunks map[int]string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.unconsumed, file)

	oldOffset, hadOffset := s.Files[file]
	oldTurnStart, hadTurnStart := s.TurnStart[file]
	oldScan, hadScan := s.InFlight[file]
	oldChunks, hadChunks := s.Chunks[file]

	changed := !hadOffset || oldOffset != offset || hadScan
	if turnStartMS > 0 && (!hadTurnStart || oldTurnStart != turnStartMS) {
		changed = true
	}
	if chunks != nil && (!hadChunks || !maps.Equal(oldChunks, chunks)) {
		changed = true
	}
	if !changed && !s.dirty {
		return nil
	}

	s.Files[file] = offset
	if turnStartMS > 0 {
		s.TurnStart[file] = turnStartMS
	}
	delete(s.InFlight, file)
	if chunks != nil {
		if s.Chunks == nil {
			s.Chunks = map[string]map[int]string{}
		}
		if len(chunks) == 0 {
			delete(s.Chunks, file)
		} else {
			s.Chunks[file] = chunks
		}
	}
	if err := s.persistOrDirtyLocked(); err != nil {
		if hadOffset {
			s.Files[file] = oldOffset
		} else {
			delete(s.Files, file)
		}
		if hadTurnStart {
			s.TurnStart[file] = oldTurnStart
		} else {
			delete(s.TurnStart, file)
		}
		if hadScan {
			s.InFlight[file] = oldScan
		}
		if chunks != nil {
			if hadChunks {
				s.Chunks[file] = oldChunks
			} else {
				delete(s.Chunks, file)
			}
		}
		return err
	}
	return nil
}

// RepoFor caches per (device, cwd): different machines can have the same
// path pointing at different repos. Empty resolutions are cached in memory
// only with a short TTL so transient SSH errors or newly initialized git repos
// heal automatically on a later scan.
func (s *State) RepoFor(device, cwd string, resolve func(string) string) string {
	key := device + "|" + cwd
	s.mu.Lock()
	if repo, ok := s.RepoByCWD[key]; ok && repo != "" {
		s.mu.Unlock()
		return repo
	}
	if s.negRepoAt != nil {
		if ts, ok := s.negRepoAt[key]; ok && time.Since(ts) < negativeRepoCacheTTL {
			s.mu.Unlock()
			return ""
		}
	}
	s.mu.Unlock()

	repo := resolve(cwd)
	s.mu.Lock()
	defer s.mu.Unlock()
	if repo == "" {
		if s.negRepoAt == nil {
			s.negRepoAt = map[string]time.Time{}
		}
		s.negRepoAt[key] = time.Now()
		return ""
	}
	delete(s.negRepoAt, key)
	if s.RepoByCWD[key] != repo {
		s.RepoByCWD[key] = repo
		_ = s.persistOrDirtyLocked()
	}
	return repo
}

func (s *State) saveLocked() error {
	data, err := json.Marshal(s)
	if err != nil {
		return err
	}
	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".state-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, s.path); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	s.writes++
	return nil
}

func (s *State) writeCount() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.writes
}

func cloneDelivered(src map[string]bool) map[string]bool {
	dst := make(map[string]bool, len(src))
	for key, delivered := range src {
		dst[key] = delivered
	}
	return dst
}
