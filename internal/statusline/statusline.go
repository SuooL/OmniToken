// Package statusline renders a one-line Claude Code status line that mixes
// this session's numbers (from Claude Code's own stdin payload) with
// cross-device totals and authoritative quota from an OmniToken server —
// the part single-machine status lines cannot know.
//
// Claude Code invokes this on every render, so the hard rule is: never make
// the user wait. Budget ~300ms total, 200ms on the network, and fall back to
// the last cached response (marked stale) whenever anything is slow or down.
package statusline

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	fetchTimeout = 200 * time.Millisecond
	cacheFresh   = 10 * time.Second
	staleMark    = "⟳"
)

type Config struct {
	Server    string   `json:"server"`
	Token     string   `json:"token,omitempty"`
	Segments  []string `json:"segments,omitempty"`  // order; default below
	Separator string   `json:"separator,omitempty"` // default " · "
	CachePath string   `json:"cache_path,omitempty"`
	NoColor   bool     `json:"no_color,omitempty"`
}

var defaultSegments = []string{"session", "today", "quota"}

func (c *Config) applyDefaults() {
	if c.Server == "" {
		c.Server = "http://127.0.0.1:8787"
	}
	c.Server = strings.TrimSuffix(c.Server, "/")
	if len(c.Segments) == 0 {
		c.Segments = defaultSegments
	}
	if c.Separator == "" {
		c.Separator = " · "
	}
	if c.CachePath == "" {
		home, _ := os.UserHomeDir()
		c.CachePath = filepath.Join(home, ".omnitoken", "statusline-cache.json")
	}
	if os.Getenv("NO_COLOR") != "" {
		c.NoColor = true
	}
}

// LoadConfig reads path if present; a missing file is not an error.
func LoadConfig(path string) (Config, error) {
	var c Config
	data, err := os.ReadFile(path)
	if err == nil {
		if err := json.Unmarshal(data, &c); err != nil {
			return c, err
		}
	} else if !os.IsNotExist(err) {
		return c, err
	}
	return c, nil
}

// sessionInput is the subset of Claude Code's status-line payload we use.
type sessionInput struct {
	Model struct {
		DisplayName string `json:"display_name"`
	} `json:"model"`
	Cost struct {
		TotalCostUSD    float64 `json:"total_cost_usd"`
		TotalDurationMS int64   `json:"total_duration_ms"`
	} `json:"cost"`
	ContextWindow struct {
		TotalInputTokens  int64 `json:"total_input_tokens"`
		TotalOutputTokens int64 `json:"total_output_tokens"`
	} `json:"context_window"`
	// RateLimits is how quota reaches OmniToken (ADR-0011). Claude Code hands
	// the status line its own authoritative numbers, which is why there is no
	// longer an OAuth poller: the data arrives here, already account-level,
	// with no credentials to read and no endpoint to call.
	RateLimits *struct {
		FiveHour       *rateWindow `json:"five_hour"`
		SevenDay       *rateWindow `json:"seven_day"`
		SevenDaySonnet *rateWindow `json:"seven_day_sonnet"`
		SevenDayOpus   *rateWindow `json:"seven_day_opus"`
	} `json:"rate_limits"`
	// Product and Quota carry Antigravity CLI's documented statusLine payload
	// (ADR-0045): quota maps bucket IDs (e.g. gemini-5h, gemini-weekly,
	// gemini-argon-wtu-weekly, 3p-5h, 3p-weekly) to remaining_fraction and
	// reset_time / reset_in_seconds.
	Product string                    `json:"product"`
	Quota   map[string]agyQuotaBucket `json:"quota"`
}

type agyQuotaBucket struct {
	RemainingFraction *float64 `json:"remaining_fraction"`
	ResetTime         string   `json:"reset_time"`
	ResetInSeconds    int64    `json:"reset_in_seconds"`
	Disabled          bool     `json:"disabled"`
}

// rateWindow mirrors one bucket of the status-line payload. resets_at is epoch
// SECONDS here — the OAuth endpoint used RFC3339, so this is not a drop-in
// swap and the collector converts.
type rateWindow struct {
	UsedPercentage float64 `json:"used_percentage"`
	ResetsAt       int64   `json:"resets_at"`
}

// serverData is what we cache: only the fields the line renders.
type serverData struct {
	TodayTokens int64       `json:"today_tokens"`
	TodayCost   float64     `json:"today_cost"`
	Devices     int         `json:"devices"`
	Quotas      []quotaLine `json:"quotas"`
	FetchedAt   time.Time   `json:"fetched_at"`
}

type quotaLine struct {
	Label       string  `json:"label"`
	UsedPercent float64 `json:"used_percent"`
	RemainMin   int     `json:"remain_minutes"`
}

// Run renders one status line. It never returns an error for "server down" —
// that path prints what it can (cached or session-only) and succeeds.
func Run(cfg Config, stdin io.Reader, stdout io.Writer) error {
	return run(cfg, stdin, stdout, false)
}

// Capture reads the payload for its quota and prints nothing (ADR-0011).
//
// Claude Code allows one statusLine command, but OmniToken only needs to *see*
// that payload — it does not need to own the rendering. This mode lets someone
// keep whatever status line they already use and still feed OmniToken, by
// having a small wrapper hand the same stdin to both. See docs/configuration.md.
func Capture(cfg Config, stdin io.Reader) error {
	return run(cfg, stdin, io.Discard, true)
}

func run(cfg Config, stdin io.Reader, stdout io.Writer, captureOnly bool) error {
	cfg.applyDefaults()

	var sess sessionInput
	if stdin != nil {
		if raw, err := io.ReadAll(io.LimitReader(stdin, 1<<20)); err == nil && len(raw) > 0 {
			_ = json.Unmarshal(raw, &sess) // malformed input must not break the line
		}
	}

	// Capture before rendering: a status line that fails to draw still leaves
	// usable quota behind. Errors are swallowed on purpose — this command's
	// contract is to print a line, and anything on stdout or a non-zero exit
	// would corrupt the user's status bar.
	captureRateLimits(cfg, sess, time.Now())
	if captureOnly {
		// Deliberately no fetch and no render: this path runs alongside
		// somebody else's status line and must add as little latency as it can.
		return nil
	}

	data, stale := loadOrFetch(cfg)
	line := render(cfg, sess, data, stale)
	_, err := fmt.Fprintln(stdout, line)
	return err
}

// loadOrFetch returns server data plus whether it is stale (cache used
// because the live fetch failed).
func loadOrFetch(cfg Config) (*serverData, bool) {
	cached := readCache(cfg.CachePath)
	if cached != nil && time.Since(cached.FetchedAt) < cacheFresh {
		return cached, false
	}
	fresh, err := fetch(cfg)
	if err != nil || fresh == nil {
		return cached, cached != nil
	}
	writeCache(cfg.CachePath, fresh)
	return fresh, false
}

func fetch(cfg Config) (*serverData, error) {
	client := &http.Client{Timeout: fetchTimeout}
	get := func(path string, out any) error {
		req, err := http.NewRequest("GET", cfg.Server+path, nil)
		if err != nil {
			return err
		}
		if cfg.Token != "" {
			req.Header.Set("Authorization", "Bearer "+cfg.Token)
		}
		resp, err := client.Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("status %s", resp.Status)
		}
		return json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(out)
	}

	var overview struct {
		Today struct {
			TotalTokens int64 `json:"total_tokens"`
		} `json:"today"`
		Costs map[string]struct {
			RealUSD       float64 `json:"real_usd"`
			EquivalentUSD float64 `json:"equivalent_usd"`
			UnknownUSD    float64 `json:"unknown_usd"`
		} `json:"costs"`
		ByDevice []struct {
			Key string `json:"key"`
		} `json:"by_device"`
	}
	if err := get("/api/v1/overview?days=1", &overview); err != nil {
		return nil, err
	}
	var quota struct {
		Quotas []struct {
			Source        string  `json:"source"`
			Scope         string  `json:"scope"`
			WindowMinutes int     `json:"window_minutes"`
			UsedPercent   float64 `json:"used_percent"`
			ResetsAt      int64   `json:"resets_at"`
			ObservedAt    int64   `json:"observed_at"`
			Expired       bool    `json:"expired"`
		} `json:"quotas"`
	}
	_ = get("/api/v1/quota", &quota) // quota is optional; keep the rest of the line

	d := &serverData{
		TodayTokens: overview.Today.TotalTokens,
		Devices:     len(overview.ByDevice),
		FetchedAt:   time.Now(),
	}
	if c, ok := overview.Costs["today"]; ok {
		// All three buckets: the status line shows one figure for the day, and
		// dropping the not-yet-classified slice would make it shrink for a
		// reason nobody could see (ADR-0018 §6).
		d.TodayCost = c.RealUSD + c.EquivalentUSD + c.UnknownUSD
	}
	now := time.Now().UnixMilli()
	type pickedQuota struct {
		line       quotaLine
		windowHour int64
		observedAt int64
	}
	bestByLabel := map[string]pickedQuota{}
	var labelOrder []string
	var agTight5h, agTightWk *quotaLine
	for _, q := range quota.Quotas {
		// Only authoritative primary windows belong on a status line; an
		// expired snapshot is stale state, not a current number.
		if q.Expired || q.ResetsAt == 0 {
			continue
		}
		if q.Source == "claude-code" && q.Scope != "five_hour" && q.Scope != "seven_day" {
			// Per-model Claude windows (seven_day_opus/sonnet) stay off the
			// compact one-line status bar.
			continue
		}
		winLabel := ""
		switch q.WindowMinutes {
		case 300:
			winLabel = "5h"
		case 10080:
			winLabel = "周"
		default:
			switch q.Scope {
			case "five_hour", "secondary":
				winLabel = "5h"
			case "seven_day", "primary":
				winLabel = "周"
			default:
				continue
			}
		}
		remainMin := int(max(q.ResetsAt-now, 0) / 60000)
		if q.Source == "antigravity" {
			cand := quotaLine{
				Label:       "ag" + winLabel,
				UsedPercent: q.UsedPercent,
				RemainMin:   remainMin,
			}
			if winLabel == "5h" {
				if agTight5h == nil || cand.UsedPercent > agTight5h.UsedPercent {
					c := cand
					agTight5h = &c
				}
			} else if agTightWk == nil || cand.UsedPercent > agTightWk.UsedPercent {
				c := cand
				agTightWk = &c
			}
			continue
		}
		label := winLabel
		if q.Source == "codex" {
			label = "cx" + label
		}
		cand := pickedQuota{
			line: quotaLine{
				Label:       label,
				UsedPercent: q.UsedPercent,
				RemainMin:   remainMin,
			},
			windowHour: q.ResetsAt / 3_600_000,
			observedAt: q.ObservedAt,
		}
		prev, seen := bestByLabel[label]
		if !seen {
			labelOrder = append(labelOrder, label)
			bestByLabel[label] = cand
			continue
		}
		if cand.windowHour > prev.windowHour ||
			(cand.windowHour == prev.windowHour && cand.observedAt > prev.observedAt) ||
			(cand.windowHour == prev.windowHour && cand.observedAt == prev.observedAt && cand.line.UsedPercent > prev.line.UsedPercent) {
			bestByLabel[label] = cand
		}
	}
	for _, label := range labelOrder {
		d.Quotas = append(d.Quotas, bestByLabel[label].line)
	}
	if agTight5h != nil {
		d.Quotas = append(d.Quotas, *agTight5h)
	}
	if agTightWk != nil {
		d.Quotas = append(d.Quotas, *agTightWk)
	}
	return d, nil
}

func readCache(path string) *serverData {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var d serverData
	if err := json.Unmarshal(data, &d); err != nil {
		return nil
	}
	return &d
}

func writeCache(path string, d *serverData) {
	data, err := json.Marshal(d)
	if err != nil {
		return
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return
	}
	tmp, err := os.CreateTemp(dir, ".statusline-cache-*")
	if err != nil {
		return
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
	}
}
