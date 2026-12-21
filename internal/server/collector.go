package server

import (
	"log"
	"math/rand"
	"slices"
	"time"

	"github.com/suool/omnitoken/internal/collect"
	"github.com/suool/omnitoken/internal/model"
	"github.com/suool/omnitoken/internal/store"
)

const (
	sshMinInterval          = time.Minute
	sshJitterMax            = 15 * time.Second
	localProcRefreshCadence = 30 * time.Second
)

type sshScheduler struct {
	jitter  func(time.Duration) time.Duration
	nextDue time.Time
}

func newSSHScheduler(jitter func(time.Duration) time.Duration) *sshScheduler {
	return &sshScheduler{jitter: jitter}
}

// Due reports whether an SSH pull should run at now and advances the deadline
// only when it does. Deadlines use elapsed time rather than a truncated tick
// count, so odd local intervals can delay a pull but can never run one early.
func (s *sshScheduler) Due(now time.Time) bool {
	if !s.nextDue.IsZero() && now.Before(s.nextDue) {
		return false
	}
	jitter := s.jitter(sshJitterMax)
	jitter = min(max(jitter, 0), sshJitterMax)
	s.nextDue = now.Add(sshMinInterval + jitter)
	return true
}

func randomSSHJitter(bound time.Duration) time.Duration {
	if bound <= 0 {
		return 0
	}
	return time.Duration(rand.Int63n(int64(bound) + 1))
}

// runCollectors periodically scans the server machine's own logs (push-free
// for the host) and pulls remote hosts over SSH. First run performs the full
// historical backfill automatically because all offsets start at zero.
func (s *Server) runCollectors() {
	interval := time.Duration(s.cfg.Collect.IntervalSeconds) * time.Second
	// SSH pulls are heavier. They run immediately once, then on an elapsed-time
	// cadence of at least 60s with bounded jitter so a fleet does not synchronize.
	sshSchedule := newSSHScheduler(randomSSHJitter)
	// Broadcast hooks the storage layer: the local-collector path must notify
	// SSE subscribers exactly like HTTP ingest does (references.md).
	probe := collect.NewCachedProber(10 * time.Minute)
	insert := func(events []model.Event, origin store.DeviceOrigin) error {
		inserted, err := s.store.InsertEventsFrom(events, s.currentTime().UnixMilli(), origin)
		if err == nil && inserted > 0 {
			s.notifyLiveChange()
		}
		return err
	}
	// Two channels, two levels of confidence about whose machine did the work
	// (ADR-0015). This machine reports itself; an SSH mirror only holds a copy
	// of the remote's logs, and that copy may be shared with other machines.
	localSink := func(events []model.Event) error {
		collect.RefineProvider(events, probe) // this machine's own logs only (F9)
		return insert(events, store.OriginSelf)
	}
	mirrorSink := func(events []model.Event) error {
		return insert(events, store.OriginObserved)
	}
	quotaSink := func(qs []model.QuotaSnapshot) error {
		inserted, err := s.store.InsertQuotas(qs)
		if err == nil && inserted > 0 {
			s.notifyLiveChange()
		}
		return err
	}
	codexProbe := collect.NewCachedCodexProber(s.cfg.Collect.CodexDirs, 10*time.Minute)
	localSpecs := collect.LocalSpecs(
		s.cfg.Collect.LocalDirs,
		s.cfg.Collect.CodexDirs,
		s.cfg.Collect.DshDirs,
		s.cfg.Collect.AntigravityDirs,
		s.cfg.Collect.GeminiDirs,
		codexProbe,
	)
	// Claude quota arrives through the status line, not an API call
	// (ADR-0011): Claude Code hands `omnitoken statusline` its own
	// account-level numbers, which get dropped in a file this reads.
	quotaReader := collect.NewStatusQuotaReader(s.cfg.DeviceName, s.cfg.StatuslineCachePath)
	// The server machine collects its own process state the same way an agent
	// does (ADR-0012) — it is just another monitored machine.
	var lastProcSessions []model.ProcSession
	var lastProcCommit time.Time
	procSink := func() {
		now := s.currentTime()
		report, err := collect.LiveProcesses(s.cfg.DeviceName, now)
		if err != nil {
			log.Printf("collect[procs]: %v", err)
			return
		}
		if !lastProcCommit.IsZero() && now.Sub(lastProcCommit) < localProcRefreshCadence && slices.Equal(lastProcSessions, report.Sessions) {
			return
		}
		changed, err := s.store.ApplyProcReport(report)
		if err != nil {
			log.Printf("collect[procs]: store: %v", err)
			return
		}
		lastProcSessions = append(lastProcSessions[:0], report.Sessions...)
		lastProcCommit = now
		if changed {
			s.notifyLiveChange()
		}
	}
	for {
		if s.cfg.LocalEnabled() {
			procSink()
			if err := quotaReader.CollectAndDeliver(time.Now(), quotaSink); err != nil {
				log.Printf("quota[statusline]: store: %v", err)
			}
		}
		if s.cfg.LocalEnabled() {
			// No start window on our own logs: we know they are ours.
			n, err := collect.ScanSources(localSpecs, s.cfg.DeviceName, s.state, collect.LocalRepoResolver, localSink, quotaSink, time.Time{})
			if err != nil {
				log.Printf("collect[local]: %v", err)
			} else if n > 0 {
				log.Printf("collect[local]: %d events", n)
			}
		}
		if sshSchedule.Due(time.Now()) {
			for _, h := range s.cfg.Collect.SSHHosts {
				since, err := h.SinceTime()
				if err != nil {
					log.Printf("collect[ssh %s]: %v — skipping this host", h.DeviceName(), err)
					continue
				}
				mirror, err := collect.SyncSSHHost(h, s.cfg.MirrorRoot)
				if err != nil {
					log.Printf("collect[ssh %s]: %v", h.DeviceName(), err)
					continue
				}
				n, err := collect.ScanSources(collect.MirrorSpecs(mirror), h.DeviceName(), s.state, collect.SSHRepoResolver(h.Host), mirrorSink, quotaSink, since)
				if err != nil {
					log.Printf("collect[ssh %s]: scan: %v", h.DeviceName(), err)
				} else if n > 0 {
					log.Printf("collect[ssh %s]: %d events", h.DeviceName(), n)
				}
			}
		}
		time.Sleep(interval)
	}
}
