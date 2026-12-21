package store

import (
	"database/sql"
	"errors"
	"sort"
	"strings"
	"time"

	"github.com/suool/omnitoken/internal/model"
)

// Capacity calibration (ADR-0025): how many tokens one subscription window
// actually holds.
//
// The provider reports a percentage and never the allowance behind it, so the
// allowance has to be learned. The obvious `tokens ÷ percent` on the window in
// front of you does not work — measured on one real 5-hour window, the tokens
// behind one percentage point ranged from 2.3M to 10.9M, and the implied
// capacity drifted from 880M early to 470M late. The provider's meter is not a
// linear function of anything observable from here.
//
// What does work is treating each window as a single noisy measurement and
// accumulating them. Two things make a measurement worth keeping:
//
//   - it is taken at the window's peak percentage, because an integer
//     percentage carries a relative error of 0.5/pct — ±50% at 1%, ±1.7% at 30%;
//   - the window got far enough to matter. Raising that bar from 10% to 30%
//     halved the spread across 23 real windows (40.7% → 26.0%).
//
// Samples live in their own table rather than being recomputed on demand, and
// the reason is not speed: Claude Code keeps 30 days of logs, and a sample has
// to outlive the events it was derived from.

const capacitySchema = `
CREATE TABLE IF NOT EXISTS quota_capacity (
	source TEXT NOT NULL,
	scope TEXT NOT NULL,
	window_minutes INTEGER NOT NULL,
	window_id INTEGER NOT NULL,
	peak_percent REAL NOT NULL,
	tokens_at_peak INTEGER NOT NULL,
	updated_at INTEGER NOT NULL,
	PRIMARY KEY (source, scope, window_minutes, window_id)
);
`

// windowIDHours reduces a reset instant to the window's identity at hour
// resolution, matching LatestQuotas. Derived boundaries (e.g. "resets in N
// seconds") can drift across minute boundaries over the life of a weekly
// window, whereas real windows are at least 5 hours apart.
func windowIDHours(resetsAt int64) int64 { return resetsAt / 3_600_000 }

// quotaPool normalizes a (source, scope) pair to its underlying model pool so
// calibration, window token sums, and 5h/weekly remaining clamps only pair
// readings that draw from the same allowance.
func quotaPool(source, scope string) string {
	s := strings.ToLower(strings.TrimSpace(scope))
	switch source {
	case "antigravity":
		switch {
		case strings.Contains(s, "argon"):
			return "gemini-argon"
		case strings.HasPrefix(s, "gemini"):
			return "gemini"
		case strings.HasPrefix(s, "3p"):
			return "3p"
		}
	case "claude-code":
		switch {
		case strings.Contains(s, "opus"):
			return "opus"
		case strings.Contains(s, "sonnet"):
			return "sonnet"
		case strings.Contains(s, "haiku"):
			return "haiku"
		}
	}
	return "all"
}

// ScopeMatchesModel reports whether an event's model draws from the quota pool
// identified by (source, scope).
func ScopeMatchesModel(source, scope, modelName string) bool {
	pool := quotaPool(source, scope)
	if pool == "all" {
		return true
	}
	m := strings.ToLower(strings.TrimSpace(modelName))
	switch source {
	case "antigravity":
		switch pool {
		case "gemini-argon":
			return strings.Contains(m, "argon")
		case "gemini":
			return strings.HasPrefix(m, "gemini") || strings.Contains(m, "/gemini")
		case "3p":
			return m != "" && !strings.HasPrefix(m, "gemini") && !strings.Contains(m, "/gemini")
		}
	case "claude-code":
		return strings.Contains(m, pool)
	}
	return true
}

// ScopesSharePool reports whether two scopes of the same source draw from the
// same underlying model pool (e.g., gemini-5h and gemini-weekly share "gemini",
// whereas 3p-5h and gemini-argon-wtu-weekly are independent pools).
func ScopesSharePool(source, scopeA, scopeB string) bool {
	return quotaPool(source, scopeA) == quotaPool(source, scopeB)
}

// CapacityObservation is one look at a live window: how full the provider says
// it is, and how many subscription tokens this fleet has put into it so far.
type CapacityObservation struct {
	Source        string
	Scope         string
	WindowMinutes int
	ResetsAt      int64
	UsedPercent   float64
	Tokens        int64
}

// CapacitySample is one window's contribution to the estimate.
type CapacitySample struct {
	PeakPercent  float64
	TokensAtPeak int64
	WindowID     int64
}

// Capacity returns the tokens this sample implies the whole window holds.
func (s CapacitySample) Capacity() int64 {
	if s.PeakPercent <= 0 {
		return 0
	}
	return int64(float64(s.TokensAtPeak) / s.PeakPercent * 100)
}

// ObserveCapacity records a live reading against its window, keeping the
// highest percentage that window has reached.
//
// Later readings at the same percentage are ignored rather than merged: tokens
// keep climbing while the percentage sits still, and taking the last one would
// pair a bigger numerator with an unchanged denominator — inflating the
// estimate a little more every poll.
//
// Unusable readings are dropped silently. This runs on every collection cycle,
// and a window with no boundary, no percentage or no tokens is the normal state
// of affairs early on, not an error worth surfacing.
func (s *Store) ObserveCapacity(o CapacityObservation) error {
	if o.ResetsAt <= 0 || o.UsedPercent <= 0 || o.Tokens <= 0 || o.WindowMinutes <= 0 {
		return nil
	}
	_, err := s.db.Exec(
		`INSERT INTO quota_capacity
		   (source, scope, window_minutes, window_id, peak_percent, tokens_at_peak, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(source, scope, window_minutes, window_id) DO UPDATE SET
		   peak_percent = excluded.peak_percent,
		   tokens_at_peak = excluded.tokens_at_peak,
		   updated_at = excluded.updated_at
		 WHERE excluded.peak_percent > quota_capacity.peak_percent`,
		o.Source, o.Scope, o.WindowMinutes, windowIDHours(o.ResetsAt),
		o.UsedPercent, o.Tokens, time.Now().UnixMilli())
	return err
}

// ObserveCapacityFromQuota feeds one freshly stored quota snapshot into the
// calibration (ADR-0034).
//
// It lives on the write path rather than in the panel because a sample must not
// depend on somebody having the page open. Before, the only caller was the live
// endpoint: a window that filled up while nobody was watching taught the
// estimate nothing, and the response cache (ADR-0028) silently skipped most of
// the rest. Hanging it off snapshot insertion means every arrival path — local
// scan, agent push, SSH mirror — maintains it, and none of them can forget to.
//
// The peak check comes first and is the reason this is affordable: ObserveCapacity
// only ever raises a window's peak, so a reading at or below the stored peak
// cannot change anything, and must not pay for a scan of the window's events.
// Quota snapshots arrive every few seconds and the percentage moves maybe a
// hundred times per window, so the expensive half runs about that often.
func (s *Store) ObserveCapacityFromQuota(q model.QuotaSnapshot, now int64) error {
	if q.ResetsAt <= 0 || q.UsedPercent <= 0 || q.WindowMinutes <= 0 {
		return nil
	}
	var peak float64
	err := s.rdb.QueryRow(
		`SELECT peak_percent FROM quota_capacity
		 WHERE source = ? AND scope = ? AND window_minutes = ? AND window_id = ?`,
		q.Source, q.Scope, q.WindowMinutes, windowIDHours(q.ResetsAt)).Scan(&peak)
	switch {
	case err == nil && q.UsedPercent <= peak:
		return nil
	case err != nil && !errors.Is(err, sql.ErrNoRows):
		return err
	}
	start := q.ResetsAt - int64(q.WindowMinutes)*60_000
	// Bound the token sum by the observation instant and the window reset so
	// delayed deliveries or post-reset snapshots never pull later-window tokens
	// into this sample's numerator.
	end := q.ObservedAt
	if end <= 0 || end > now {
		end = now
	}
	if end > q.ResetsAt {
		end = q.ResetsAt
	}
	if end < start {
		return nil
	}
	tokens, err := s.subscriptionTokens(q.Source, q.Scope, start, end)
	if err != nil {
		return err
	}
	return s.ObserveCapacity(CapacityObservation{
		Source: q.Source, Scope: q.Scope, WindowMinutes: q.WindowMinutes,
		ResetsAt: q.ResetsAt, UsedPercent: q.UsedPercent, Tokens: tokens,
	})
}

// ResetCapacity drops every learned sample for one source.
//
// For when the samples were derived under a classification since proved wrong,
// and cannot heal on their own: ObserveCapacity refuses to lower a window's
// peak, so a row recorded at 100% with a numerator of nearly zero is stuck at
// the capacity it implies until it ages out of the 30-window memory — which for
// a weekly window is over half a year.
//
// Deleting here is safe in a way deleting events never is: this table holds no
// counts, only a calibration derived from quota_snapshots and events, and
// BackfillCapacity rebuilds it from those two.
func (s *Store) ResetCapacity(source string) (int, error) {
	res, err := s.db.Exec(`DELETE FROM quota_capacity WHERE source = ?`, source)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

// capacityMinPeak is the percentage a window must reach to be worth learning
// from. Measured, not chosen: at 10% the spread across 23 real windows was
// 40.7%, at 30% it was 26.0%.
const capacityMinPeak = 30.0

// capacityFractionalMinPeak is the statistically equivalent peak threshold for
// providers reporting fractional percentages (Antigravity reports 0.1%
// granularity, quantum 0.05%, so 0.05/3.0 = 1.67% relative quantization error,
// matching integer providers at 30%: 0.5/30 = 1.67%).
const capacityFractionalMinPeak = 3.0

// capacityWindowMemory is how many recent windows the estimate considers.
// Bounded so a plan change or a shift in the provider's accounting ages out on
// its own — nobody has to clear a cache.
const capacityWindowMemory = 30

// capacityMinSamples is the point below which no estimate is offered. Showing
// nothing is better than showing a number derived from two windows for noisy
// integer-percent meters. Fractional providers stabilize sooner.
const (
	capacityMinSamples           = 3
	capacityFractionalMinSamples = 2
)

func capacityThresholdsFor(source string) (minPeak float64, minSamples int) {
	if source == "antigravity" {
		return capacityFractionalMinPeak, capacityFractionalMinSamples
	}
	return capacityMinPeak, capacityMinSamples
}

// CapacitySamples returns the most recent windows that reached minPeak, newest
// first.
func (s *Store) CapacitySamples(source, scope string, windowMinutes int, minPeak float64, limit int) ([]CapacitySample, error) {
	rows, err := s.rdb.Query(
		`SELECT peak_percent, tokens_at_peak, window_id FROM quota_capacity
		 WHERE source = ? AND scope = ? AND window_minutes = ? AND peak_percent >= ?
		 ORDER BY window_id DESC LIMIT ?`,
		source, scope, windowMinutes, minPeak, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CapacitySample
	for rows.Next() {
		var c CapacitySample
		if err := rows.Scan(&c.PeakPercent, &c.TokensAtPeak, &c.WindowID); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// CapacityEstimate is how many tokens a window of this kind holds, or ok=false
// when too few windows have been observed to say.
//
// The 25th percentile rather than the mean or the median: this number exists so
// the user does not overrun a quota, and both of those sit too high. On the
// same 13 real samples the median was 333M and this is 314M.
func (s *Store) CapacityEstimate(source, scope string, windowMinutes int) (int64, bool, error) {
	minPeak, minSamples := capacityThresholdsFor(source)
	samples, err := s.CapacitySamples(source, scope, windowMinutes, minPeak, capacityWindowMemory)
	if err != nil {
		return 0, false, err
	}
	if len(samples) < minSamples {
		return 0, false, nil
	}
	caps := make([]int64, 0, len(samples))
	for _, c := range samples {
		if v := c.Capacity(); v > 0 {
			caps = append(caps, v)
		}
	}
	if len(caps) < minSamples {
		return 0, false, nil
	}
	sort.Slice(caps, func(i, j int) bool { return caps[i] < caps[j] })
	return caps[len(caps)/4], true, nil
}

// Anchoring the estimate on the window in front of you (ADR-0034).
//
// CapacityEstimate answers "what does a window of this kind hold", learned
// across past windows. That is the right question to ask when the live window
// has barely started, and the wrong one to put on screen beside an
// authoritative percentage: the panel was showing "已用 11%" and "还剩 67M" at
// the same time, off by a factor of 2.6, because the 25th percentile of past
// windows knows nothing about this one. The percentage is the number the
// provider vouches for, so the estimate has to agree with it wherever it can.
//
// So the two are combined by precision, and the weight follows from the one
// error term that can be quantified for the live reading:
//
//   - the provider reports an INTEGER percentage, so a reading of `pct` carries
//     half a point of rounding — relative error 0.5/pct. That is ±50% at 1% and
//     ±1.7% at 30%.
//   - using another window's allowance for this one costs the cross-window
//     spread ADR-0025 measured on 13 real samples: a coefficient of variation
//     of 26%.
//
// Inverse-variance weighting of those two gives w = pct²/(pct² + (0.5/0.26)²),
// so the live ratio takes over as soon as the percentage is coarse enough to
// divide by, and the learned prior carries a window that has barely opened.
const (
	// capacityPriorCV is the cross-window spread of the learned estimate
	// (ADR-0025 §2, peak ≥ 30% samples). Measured, not chosen.
	capacityPriorCV = 0.26
	// capacityQuantum is the rounding in an integer percentage: half a point.
	capacityQuantum = 0.5
	// capacityLiveOnlyMinPercent is how full a window must be before its own
	// ratio is used with no prior behind it at all — 10% keeps integer-percent
	// rounding error under 5%. Fractional providers (Antigravity, quantum 0.05%)
	// achieve the exact same ≤5% rounding bound at 1.0%.
	capacityLiveOnlyMinPercent           = 10.0
	capacityFractionalLiveOnlyMinPercent = 1.0
	capacityFractionalQuantum            = 0.05
)

// CapacityForWindow combines what past windows taught with what this window is
// currently reporting, assuming integer-percentage provider precision.
func CapacityForWindow(prior int64, priorOK bool, tokens int64, pct float64) (int64, bool) {
	return CapacityForWindowWithSource("", prior, priorOK, tokens, pct)
}

// CapacityForWindowWithSource is CapacityForWindow parameterized by source
// precision: Antigravity reports fractional remaining_fraction values rather
// than integer percentages, so its live ratio stabilizes at a lower threshold.
func CapacityForWindowWithSource(source string, prior int64, priorOK bool, tokens int64, pct float64) (int64, bool) {
	live, liveOK := 0.0, false
	if tokens > 0 && pct > 0 {
		live, liveOK = float64(tokens)/pct*100, true
	}
	minPct := capacityLiveOnlyMinPercent
	quantum := capacityQuantum
	if source == "antigravity" {
		minPct = capacityFractionalLiveOnlyMinPercent
		quantum = capacityFractionalQuantum
	}
	switch {
	case !liveOK:
		return prior, priorOK && prior > 0
	case !priorOK || prior <= 0:
		if pct < minPct {
			return 0, false
		}
		return int64(live), true
	}
	// Inverse-variance weight; see the block comment above.
	k := quantum / capacityPriorCV
	w := pct * pct / (pct*pct + k*k)
	return int64(w*live + (1-w)*float64(prior)), true
}

// BackfillCapacity derives samples from history that predates the calibration
// table, so the estimate does not start from nothing.
//
// Without it the feature is unusable for a long time by construction: five-hour
// windows would need a day to gather three samples and weekly windows three
// weeks. The inputs are already on disk — every quota snapshot ever stored, and
// the events they can be paired with.
//
// Idempotent, because ObserveCapacity only ever raises a window's peak. Running
// it again after more history arrives simply sharpens what is there.
func (s *Store) BackfillCapacity(since time.Time) (int, error) {
	rows, err := s.rdb.Query(
		`SELECT sub.source, sub.scope, sub.window_minutes, sub.resets_at, sub.used_percent, sub.observed_at
		 FROM (SELECT source, scope, window_minutes, resets_at, used_percent, observed_at,
		              ROW_NUMBER() OVER (
		                PARTITION BY source, scope, window_minutes, resets_at / 3600000
		                ORDER BY used_percent DESC, observed_at ASC) AS rn
		       FROM quota_snapshots
		       WHERE observed_at >= ? AND resets_at > 0 AND observed_at <= resets_at
		         AND used_percent >= CASE WHEN source = 'antigravity' THEN ? ELSE ? END) sub
		 LEFT JOIN quota_capacity qc
		   ON qc.source = sub.source
		  AND qc.scope = sub.scope
		  AND qc.window_minutes = sub.window_minutes
		  AND qc.window_id = sub.resets_at / 3600000
		 WHERE sub.rn = 1
		   AND (qc.peak_percent IS NULL OR sub.used_percent > qc.peak_percent)`,
		since.UnixMilli(), capacityFractionalMinPeak, capacityMinPeak)
	if err != nil {
		return 0, err
	}
	type peak struct {
		source, scope string
		windowMinutes int
		resetsAt      int64
		pct           float64
		observedAt    int64
	}
	var peaks []peak
	for rows.Next() {
		var p peak
		if err := rows.Scan(&p.source, &p.scope, &p.windowMinutes, &p.resetsAt, &p.pct, &p.observedAt); err != nil {
			rows.Close()
			return 0, err
		}
		peaks = append(peaks, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}

	filled := 0
	for _, p := range peaks {
		start := p.resetsAt - int64(p.windowMinutes)*60_000
		tokens, err := s.subscriptionTokens(p.source, p.scope, start, p.observedAt)
		if err != nil {
			return filled, err
		}
		if tokens == 0 {
			continue // the window's events have aged out of the log
		}
		if err := s.ObserveCapacity(CapacityObservation{
			Source: p.source, Scope: p.scope, WindowMinutes: p.windowMinutes,
			ResetsAt: p.resetsAt, UsedPercent: p.pct, Tokens: tokens,
		}); err != nil {
			return filled, err
		}
		filled++
	}
	return filled, nil
}

// subscriptionTokens sums the traffic that counts against a quota window: only
// the subscription channel and models matching scope's pool count (ADR-0018 §7).
func (s *Store) subscriptionTokens(source, scope string, from, to int64) (int64, error) {
	rows, err := s.rdb.Query(
		`SELECT provider, model, COALESCE(SUM(input_tokens+output_tokens+cache_read_tokens+cache_creation_tokens),0)
		 FROM events WHERE source = ? AND ts >= ? AND ts <= ? GROUP BY provider, model`,
		source, from, to)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	var total int64
	for rows.Next() {
		var provider, modelName string
		var tokens int64
		if err := rows.Scan(&provider, &modelName, &tokens); err != nil {
			return 0, err
		}
		if IsSubscription(source, provider) && ScopeMatchesModel(source, scope, modelName) {
			total += tokens
		}
	}
	return total, rows.Err()
}
