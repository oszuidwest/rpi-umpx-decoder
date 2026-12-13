package decodermonitor

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestEngineStartupGrace(t *testing.T) {
	for _, active := range []string{"activating", "active", "failed"} {
		t.Run(active, func(t *testing.T) {
			t.Parallel()
			e, s := testEngine(func(c *Config) { c.UnknownSeconds = 10 })
			cfg := e.Config
			at := time.Now()
			for i := 0; i < cfg.StartupGraceSeconds/cfg.PollSeconds; i++ {
				now := at.Add(seconds(i * cfg.PollSeconds))
				p := healthyProbe(now, 0)
				p.Monotonic, p.ActiveEnterMonotonic = 1000+float64(i*cfg.PollSeconds), 1000
				p.Active, p.PCM = active, PCM{State: "closed"}
				if active == "activating" {
					p.MainPID, p.ActiveEnterMonotonic = 0, 0
				}
				if active == "failed" {
					p.MainPID = 0
				}
				advance(t, &e, &s, p, now)
				if s.Incident.ID != 0 || s.observing() {
					t.Fatalf("startup became an incident or health at poll %d: %+v", i, s)
				}
			}
			if len(s.Outbox) != 1 || !strings.HasPrefix(s.Outbox[0].Subject, "[UNKNOWN]") ||
				!strings.Contains(s.Outbox[0].Body, "Reason: decoder starting (") {
				t.Fatalf("startup uncertainty not explained: %+v", s.Outbox)
			}
		})
	}
}

func TestEngineStartupGraceBlocksRecovery(t *testing.T) {
	t.Parallel()
	e, s := testEngine()
	cfg := e.Config
	at := time.Now()
	advance(t, &e, &s, healthyProbe(at, 0), at)
	at = at.Add(10 * time.Second)
	p := healthyProbe(at, 1920000)
	p.Records = []Record{impactRecord(at)}
	advance(t, &e, &s, p, at)
	lastImpact := s.Incident.LastImpact
	// The next healthy poll could recover; a starting decoder must earn no credit.
	s.Incident.CleanSince = at.Add(-seconds(cfg.RecoverySeconds))
	for i := 1; i <= 3; i++ {
		now := at.Add(seconds(i * cfg.PollSeconds))
		p := healthyProbe(now, 0)
		p.PCM.State = "closed"
		p.ActiveEnterMonotonic = p.Monotonic - float64(i*cfg.PollSeconds)
		advance(t, &e, &s, p, now)
		if s.Incident.Severity != "warning" || !s.Incident.LastImpact.Equal(lastImpact) ||
			!s.Incident.CleanSince.IsZero() || s.observing() || len(s.Outbox) != 1 {
			t.Fatalf("startup fault escalated or earned recovery credit: %+v", s)
		}
	}
}

func TestEngineStartupFaultExpires(t *testing.T) {
	for _, tc := range []struct {
		name, active string
		grace, age   int
	}{
		{"activating", "activating", 60, 0},
		{"closed", "active", 60, 0},
		{"failed_after_start", "failed", 60, 0},
		{"configured_grace", "activating", 30, 0},
		{"already_starting", "active", 60, 50},
		{"never_active", "active", 60, 1000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e, s := testEngine(func(c *Config) { c.StartupGraceSeconds, c.UnknownSeconds = tc.grace, 3600 })
			cfg := e.Config
			at := time.Now()
			expires := max(tc.grace-tc.age, 0)
			for elapsed := 0; elapsed <= expires+cfg.PollSeconds; elapsed += cfg.PollSeconds {
				now := at.Add(seconds(elapsed))
				p := healthyProbe(now, 0)
				p.Monotonic, p.ActiveEnterMonotonic = 1000+float64(elapsed), float64(1000-tc.age)
				p.Active, p.PCM = tc.active, PCM{State: "closed"}
				if tc.active != "active" {
					p.MainPID = 0
				}
				advance(t, &e, &s, p, now)
				if elapsed < expires+cfg.PollSeconds {
					if s.Incident.ID != 0 || s.observing() {
						t.Fatalf("fault confirmed before grace plus two polls at %ds: %+v", elapsed, s)
					}
				} else if s.Incident.Severity != "critical" || len(s.Outbox) != 1 ||
					!strings.HasPrefix(s.Outbox[0].Subject, "[CRITICAL]") {
					t.Fatalf("fault not confirmed after grace at %ds: %+v", elapsed, s)
				}
			}
		})
	}
}

// systemctl is read after /proc/uptime, so a start between the two samples
// has an ActiveEnterTimestampMonotonic later than the uptime.
func TestEngineStartAfterUptimeSampleIsStarting(t *testing.T) {
	t.Parallel()
	e, s := testEngine()
	at := time.Now()
	p := healthyProbe(at, 0)
	p.Monotonic, p.ActiveEnterMonotonic, p.PCM = 1000, 1000.5, PCM{State: "closed"}
	advance(t, &e, &s, p, at)
	if want := "decoder starting (playback PCM is not running (closed))"; p.Reason != want {
		t.Fatalf("reason = %q, want %q", p.Reason, want)
	}
	// The bound since the decoder was last healthy still ends the grace.
	s.NotHealthySince = at.Add(-seconds(e.Config.StartupGraceSeconds))
	if e.starting(&s, p, at) {
		t.Fatal("a fresh start timestamp renewed an expired startup bound")
	}
}

func TestEngineCrashLoopCannotRenewGrace(t *testing.T) {
	t.Parallel()
	e, s := testEngine(func(c *Config) { c.UnknownSeconds = 3600 })
	cfg := e.Config
	at := time.Now()
	for elapsed := 0; elapsed <= cfg.StartupGraceSeconds+cfg.PollSeconds; elapsed += cfg.PollSeconds {
		now := at.Add(seconds(elapsed))
		p := healthyProbe(now, 0)
		p.Monotonic, p.ActiveEnterMonotonic = 1000+float64(elapsed), 1000+float64(elapsed)
		// Fresh start timestamps without a PID change: only the grace is tested.
		p.PCM = PCM{State: "closed"}
		advance(t, &e, &s, p, now)
		if elapsed < cfg.StartupGraceSeconds+cfg.PollSeconds {
			if s.Incident.Severity == "critical" || s.observing() {
				t.Fatalf("crash loop confirmed early or counted as health at %ds: %+v", elapsed, s)
			}
		} else if s.Incident.Severity != "critical" || !strings.HasPrefix(s.Outbox[len(s.Outbox)-1].Subject, "[CRITICAL]") {
			t.Fatalf("fresh timestamps hid crash loop beyond the grace: %+v", s)
		}
	}
}

func TestEnginePlaybackProgressRenewsStartupBound(t *testing.T) {
	t.Parallel()
	e, s := testEngine(func(c *Config) { c.UnknownSeconds = 3600 })
	at := time.Now()
	for elapsed := 0; elapsed <= 80; elapsed += 10 {
		now := at.Add(seconds(elapsed))
		p := healthyProbe(now, uint64(elapsed)*192000)
		if elapsed <= 60 {
			p.PCM.State = "unavailable"
		}
		advance(t, &e, &s, p, now)
	}
	if !s.observing() {
		t.Fatal("playback never established progress")
	}
	for elapsed := 90; elapsed <= 120; elapsed += 10 {
		now := at.Add(seconds(elapsed))
		p := healthyProbe(now, 0)
		p.PCM.State, p.ActiveEnterMonotonic = "closed", float64(at.Add(90*time.Second).Unix())
		advance(t, &e, &s, p, now)
		if s.Incident.ID != 0 || s.observing() {
			t.Fatalf("old unhealthy streak denied a fresh startup grace: %+v", s)
		}
	}
}

func TestEngineRestartWarningAndRecovery(t *testing.T) {
	for _, pid := range []int{200, 0} {
		t.Run(fmt.Sprint(pid), func(t *testing.T) {
			t.Parallel()
			e, s := testEngine()
			cfg := e.Config
			at := time.Now()
			advance(t, &e, &s, healthyProbe(at, 0), at)
			advance(t, &e, &s, healthyProbe(at.Add(10*time.Second), 1920000), at.Add(10*time.Second))
			at = at.Add(20 * time.Second)
			p := healthyProbe(at, 0)
			p.MainPID, p.PCM = pid, PCM{State: "closed"}
			p.ActiveEnterMonotonic = p.Monotonic
			if pid == 0 {
				p.Active = "activating"
			}
			s.Backup = true // a new decoder process ends the backup file too
			advance(t, &e, &s, p, at)
			reason := fmt.Sprintf("decoder service restarted or stopped (MainPID 100 → %d)", pid)
			if s.Incident.Severity != "warning" || s.Incident.Reason != reason || len(s.Outbox) != 1 ||
				!strings.HasPrefix(s.Outbox[0].Subject, "[WARNING]") || !strings.Contains(s.Outbox[0].Body, reason) ||
				!s.Incident.CleanSince.IsZero() {
				t.Fatalf("restart not reported immediately: %+v", s)
			}
			for elapsed := 10; elapsed <= cfg.RecoverySeconds+20; elapsed += 10 {
				now := at.Add(seconds(elapsed))
				p := healthyProbe(now, uint64(elapsed)*192000)
				p.MainPID, p.PCM.Owner = 200, 200
				advance(t, &e, &s, p, now)
				if elapsed < cfg.RecoverySeconds+20 && s.Incident.ID == 0 {
					t.Fatalf("restart recovered before 15 minutes of progress at %ds", elapsed)
				}
			}
			if s.Incident.ID != 0 || len(s.Outbox) != 2 || !strings.HasPrefix(s.Outbox[1].Subject, "[RECOVERY]") || !strings.Contains(s.Outbox[1].Body, "Decoder restarts or stops: 1\n") {
				t.Fatalf("restart failed to recover after clean interval: %+v", s)
			}
		})
	}
}

func TestEngineRestartRequiresKnownPreviousPID(t *testing.T) {
	for _, tc := range []struct {
		name      string
		interrupt func(*testing.T, *Engine, *State, *Probe, time.Time) time.Time
	}{
		{"watchdog_start", func(t *testing.T, _ *Engine, s *State, _ *Probe, at time.Time) time.Time {
			data, err := json.Marshal(s)
			if err != nil {
				t.Fatal(err)
			}
			*s = State{}
			if err := json.Unmarshal(data, s); err != nil {
				t.Fatal(err)
			}
			return at
		}},
		{"polling_gap", func(_ *testing.T, _ *Engine, _ *State, _ *Probe, at time.Time) time.Time { return at.Add(time.Minute) }},
		{"failed_poll", func(t *testing.T, e *Engine, s *State, _ *Probe, at time.Time) time.Time {
			if err := e.Failed(s, at, "probe read failed"); err != nil {
				t.Fatal(err)
			}
			return at.Add(10 * time.Second)
		}},
		{"previous_pid_zero", func(_ *testing.T, _ *Engine, s *State, _ *Probe, at time.Time) time.Time {
			s.LastPID = 0
			return at
		}},
		{"systemctl_failed", func(t *testing.T, e *Engine, s *State, p *Probe, at time.Time) time.Time {
			p.Active, p.MainPID = "unknown", 0
			advance(t, e, s, p, at)
			return at.Add(10 * time.Second)
		}},
		{"systemctl_unknown_with_pid", func(t *testing.T, e *Engine, s *State, p *Probe, at time.Time) time.Time {
			p.Active = "unknown"
			advance(t, e, s, p, at)
			return at.Add(10 * time.Second)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e, s := testEngine(func(c *Config) { c.UnknownSeconds = 3600 })
			at := time.Now()
			advance(t, &e, &s, healthyProbe(at, 0), at)
			at = at.Add(10 * time.Second)
			p := healthyProbe(at, 1920000)
			at = tc.interrupt(t, &e, &s, p, at)
			p.Active, p.MainPID, p.PCM.Owner = "active", 200, 200
			p.Monotonic = float64(at.Unix())
			advance(t, &e, &s, p, at)
			if s.Incident.ID != 0 || len(s.Outbox) != 0 || s.observing() {
				t.Fatalf("unknown previous PID became a restart or health: %+v", s)
			}
		})
	}
}

func TestEngineStartupBoundResetsAfterObservationBreak(t *testing.T) {
	t.Parallel()
	e, s := testEngine(func(c *Config) { c.UnknownSeconds = 3600 })
	cfg := e.Config
	at := time.Now()
	for elapsed := 0; elapsed < cfg.StartupGraceSeconds; elapsed += 10 {
		now := at.Add(seconds(elapsed))
		p := healthyProbe(now, 0)
		p.Active, p.MainPID = "activating", 0
		advance(t, &e, &s, p, now)
	}
	at = at.Add(seconds(cfg.StartupGraceSeconds) + time.Minute) // polling gap
	for elapsed := 0; elapsed <= 20; elapsed += 10 {
		now := at.Add(seconds(elapsed))
		p := healthyProbe(now, 0)
		p.Active, p.MainPID = "activating", 0
		advance(t, &e, &s, p, now)
		if s.Incident.ID != 0 || len(s.Outbox) != 0 || s.observing() {
			t.Fatalf("unobserved time consumed startup grace: %+v", s)
		}
	}
}

func TestEngineStartupGraceRestartsFaultConfirmation(t *testing.T) {
	t.Parallel()
	e, s := testEngine()
	cfg := e.Config
	at := time.Now()
	for i, active := range []string{"inactive", "activating", "inactive", "inactive"} {
		now := at.Add(seconds(i * cfg.PollSeconds))
		p := healthyProbe(now, 0)
		p.Active, p.MainPID = active, 0
		advance(t, &e, &s, p, now)
		if i < 3 {
			if s.Incident.ID != 0 || s.observing() {
				t.Fatalf("grace retained an earlier fault confirmation at poll %d: %+v", i, s)
			}
		} else if s.Incident.Severity != "critical" {
			t.Fatalf("faults after grace were not confirmed: %+v", s)
		}
	}
}

func TestEngineRepeatedRestartsEscalateEvenWhenPlaybackStarts(t *testing.T) {
	t.Parallel()
	e, s := testEngine(func(c *Config) { c.UnknownSeconds = 3600 })
	cfg := e.Config
	at := time.Now()
	// The decoder crashes right after opening its PCM: activating and a
	// RUNNING poll under a fresh PID alternate, so pointers never progress.
	for i := range 2*cfg.CriticalCount + 1 {
		now := at.Add(seconds(i * cfg.PollSeconds))
		p := healthyProbe(now, uint64(i)*1920000)
		p.Monotonic, p.ActiveEnterMonotonic = 1000+float64(i*cfg.PollSeconds), 1000+float64(i*cfg.PollSeconds)
		p.MainPID, p.PCM.Owner = 100+i, 100+i
		if i%2 == 1 {
			p.Active, p.MainPID = "activating", 0
		}
		advance(t, &e, &s, p, now)
	}
	if s.Incident.Severity != "critical" || !strings.Contains(s.Incident.Reason, "restarting repeatedly") {
		t.Fatalf("crash loop that reaches RUNNING stayed below critical: %+v", s.Incident)
	}
	if got := subjects(&s); len(got) != 2 || !strings.HasPrefix(got[0], "[WARNING]") || !strings.HasPrefix(got[1], "[CRITICAL]") {
		t.Fatalf("want one restart warning, then one critical: %q", got)
	}
}

func TestEngineRestartsOutsideCriticalWindowStayWarning(t *testing.T) {
	t.Parallel()
	e, s := testEngine(func(c *Config) { c.UnknownSeconds = 3600 })
	cfg := e.Config
	at := time.Now()
	pid := 100
	// One restart every window plus a poll: the incident stays open, but no
	// two restarts fall inside one critical window.
	for i := range 3*(cfg.CriticalWindowSecs/cfg.PollSeconds+1) + 1 {
		now := at.Add(seconds(i * cfg.PollSeconds))
		if i > 0 && i%(cfg.CriticalWindowSecs/cfg.PollSeconds+1) == 0 {
			pid++
		}
		p := healthyProbe(now, uint64(i)*1920000)
		p.MainPID, p.PCM.Owner = pid, pid
		advance(t, &e, &s, p, now)
	}
	if pid != 100+3 || s.Incident.Severity != "warning" || len(s.Restarts) != 1 {
		t.Fatalf("restarts outside the critical window escalated: pid=%d %+v restarts=%v", pid, s.Incident, s.Restarts)
	}
}

// A restart during a critical incident is news once; a later one, outside the
// restart window, shows in the next reminder.
func TestEngineRestartDuringCriticalIncident(t *testing.T) {
	t.Parallel()
	e, s := testEngine()
	at := time.Now()
	advance(t, &e, &s, healthyProbe(at, 0), at)
	p := healthyProbe(at.Add(10*time.Second), 1920000)
	p.Records = []Record{impactRecord(at.Add(time.Second)), impactRecord(at.Add(2 * time.Second)), impactRecord(at.Add(3 * time.Second))}
	advance(t, &e, &s, p, at.Add(10*time.Second))
	if s.Incident.Severity != "critical" || len(s.Outbox) != 1 {
		t.Fatalf("starvation not critical: %+v", s)
	}
	s.Outbox = nil
	for elapsed := 20; elapsed <= 1000; elapsed += 10 {
		pid := 200 // restarts at 20 s and 100 s
		if elapsed >= 100 {
			pid = 300
		}
		now := at.Add(seconds(elapsed))
		p := healthyProbe(now, uint64(elapsed)*192000)
		p.MainPID, p.PCM.Owner = pid, pid
		advance(t, &e, &s, p, now)
		switch {
		case elapsed == 20:
			if len(s.Outbox) != 1 || !strings.HasPrefix(s.Outbox[0].Subject, "[CRITICAL]") || !strings.Contains(s.Outbox[0].Body, "Decoder restarts or stops: 1\n") {
				t.Fatalf("first restart during a critical incident not reported at once: %+v", s.Outbox)
			}
		case len(s.Outbox) > 0 && elapsed < 900:
			t.Fatalf("a later restart was reported before the reminder at %ds: %q", elapsed, subjects(&s))
		case len(s.Outbox) > 0:
			if !strings.HasPrefix(s.Outbox[0].Subject, "[REMINDER CRITICAL]") || !strings.Contains(s.Outbox[0].Body, "Decoder restarts or stops: 2\n") {
				t.Fatalf("reminder lacks the restart count: %+v", s.Outbox)
			}
			return
		}
		s.Outbox = nil
	}
	t.Fatal("no reminder")
}
