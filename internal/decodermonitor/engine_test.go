package decodermonitor

import (
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

func healthyProbe(at time.Time, frame uint64) *Probe {
	return &Probe{journalRead: journalRead{CaughtUp: true}, Monotonic: float64(at.Unix()),
		Active: "active", MainPID: 100,
		PCM: PCM{State: "RUNNING", Owner: 100, Trigger: "stream-a", Hardware: frame, Applied: frame + 4096}}
}

// testEngine returns an engine with the default config for site "Test",
// changed by tweaks, and an empty state.
func testEngine(tweaks ...func(*Config)) (Engine, State) {
	cfg := DefaultConfig()
	cfg.Site = "Test"
	for _, tweak := range tweaks {
		tweak(&cfg)
	}
	return Engine{Config: cfg}, State{Version: 1}
}

// fillOutbox appends maxOutbox copies of mail with IDs 1 to maxOutbox.
func fillOutbox(s *State, mail *Mail) {
	for i := range maxOutbox {
		m := *mail
		m.ID = uint64(i) + 1
		s.Outbox = append(s.Outbox, m)
	}
}

// backupRecord is a backup file player line from healthyProbe's boot, whose
// monotonic clock reads Unix time.
func backupRecord(at time.Time, verb string) Record {
	return Record{TimeUS: at.UnixMicro(), Monotonic: float64(at.UnixMicro()) / 1e6, Message: "info: " + verb + " backup file player"}
}

func impactRecord(at time.Time) Record {
	return Record{TimeUS: at.UnixMicro(), Message: "warning: Buffer empty: had to jump", Cursor: at.String(), Key: at.String()}
}

func advance(t *testing.T, e *Engine, state *State, p *Probe, at time.Time) {
	t.Helper()
	if err := e.Step(state, p, at); err != nil {
		t.Fatal(err)
	}
}

func TestEngineImpactEscalationAndNoFalseRecovery(t *testing.T) {
	t.Parallel()
	e, s := testEngine()
	at := time.Date(2026, 10, 19, 8, 0, 0, 0, time.UTC)
	advance(t, &e, &s, healthyProbe(at, 0), at)
	for i := 1; i <= 3; i++ {
		now := at.Add(time.Duration(i) * 10 * time.Second)
		p := healthyProbe(now, uint64(i)*1920000)
		p.Records = []Record{impactRecord(now), {TimeUS: now.UnixMicro(), Message: "100 samples silence played"}}
		advance(t, &e, &s, p, now)
	}
	if s.Incident.Severity != "critical" || len(s.Outbox) != 2 {
		t.Fatalf("incident=%+v, notices=%d", s.Incident, len(s.Outbox))
	}
	if s.Incident.Records != 6 {
		t.Fatalf("impact record count: %d", s.Incident.Records)
	}
	for i := 4; i <= 40; i++ {
		now := at.Add(time.Duration(i) * 10 * time.Second)
		advance(t, &e, &s, healthyProbe(now, uint64(i)*1920000), now)
	}
	if s.Incident.ID == 0 {
		t.Fatal("six-minute gap falsely cleared the incident")
	}
	if err := e.Failed(&s, at.Add(410*time.Second), "probe read failed"); err != nil {
		t.Fatal(err)
	}
	for i := 42; i <= 50; i++ {
		now := at.Add(time.Duration(i) * 10 * time.Second)
		p := healthyProbe(now, uint64(i)*1920000)
		p.CaughtUp = false
		advance(t, &e, &s, p, now)
	}
	if s.observing() || !s.Incident.CleanSince.IsZero() || !s.UnknownNoticed {
		t.Fatalf("incomplete observations allowed recovery: %+v", s)
	}
	for i := 51; i <= 141; i++ {
		now := at.Add(time.Duration(i) * 10 * time.Second)
		advance(t, &e, &s, healthyProbe(now, uint64(i)*1920000), now)
	}
	if s.Incident.ID != 0 {
		t.Fatalf("incident did not recover after a fresh 15-minute window: %+v", s.Incident)
	}
	want := []string{"[WARNING]", "[CRITICAL]", "[UNKNOWN]", "[MONITORING OK]", "[RECOVERY]"}
	got := subjects(&s)
	if len(got) != len(want) {
		t.Fatalf("notices %q, want prefixes %q", got, want)
	}
	for i, prefix := range want {
		if !strings.HasPrefix(got[i], prefix) {
			t.Fatalf("notices %q, want prefixes %q", got, want)
		}
	}
}

func TestEngineKernelWatchdogWithoutJournalOrHTTP(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*Probe)
	}{
		{"application_stops", func(p *Probe) { p.PCM.Applied = 4096 }},
		{"hardware_stops", func(p *Probe) { p.PCM.Hardware = 0 }},
		{"both_stop", func(p *Probe) { p.PCM.Applied, p.PCM.Hardware = 4096, 0 }},
		{"journal_also_unavailable", func(p *Probe) { p.PCM.Applied = 4096; p.CaughtUp = false; p.Gap = true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e, s := testEngine()
			cfg := e.Config
			at := time.Now()
			advance(t, &e, &s, healthyProbe(at, 0), at)
			for i := 1; i <= cfg.StalledChecks; i++ {
				now := at.Add(time.Duration(i) * 10 * time.Second)
				p := healthyProbe(now, uint64(i)*1920000)
				tc.change(p)
				advance(t, &e, &s, p, now)
				if i < cfg.StalledChecks && s.Incident.ID != 0 {
					t.Fatal("playback stall opened before enough comparisons")
				}
			}
			if s.Incident.Severity != "critical" || len(s.Outbox) != 1 {
				t.Fatalf("silent freeze not detected: %+v", s)
			}
			if !strings.Contains(s.Incident.Reason, "stopped progressing") {
				t.Fatal(s.Incident.Reason)
			}
			if !s.Incident.CleanSince.IsZero() {
				t.Fatal("frozen playback accrued clean time")
			}
		})
	}
}

func TestEngineIgnoresFECAndZeroSilence(t *testing.T) {
	t.Parallel()
	e, s := testEngine()
	at := time.Now()
	advance(t, &e, &s, healthyProbe(at, 0), at)
	for i := 1; i < 120; i++ {
		now := at.Add(time.Duration(i) * 10 * time.Second)
		p := healthyProbe(now, uint64(i)*1920000)
		p.Records = []Record{{TimeUS: now.UnixMicro(), Message: "Recovered packet using FEC"}, {TimeUS: now.UnixMicro(), Message: "0 samples silence played"}}
		advance(t, &e, &s, p, now)
	}
	if len(s.Outbox) != 0 || s.Incident.ID != 0 || !s.observing() {
		t.Fatalf("clean decoder alarmed: %+v", s)
	}
}

func TestEnginePlaybackReopenAndCounterWrap(t *testing.T) {
	t.Parallel()
	e, s := testEngine()
	at := time.Now()
	advance(t, &e, &s, healthyProbe(at, ^uint64(0)-10000), at)
	at = at.Add(10 * time.Second)
	advance(t, &e, &s, healthyProbe(at, 10000), at)
	if s.Incident.ID != 0 || !s.observing() {
		t.Fatal("counter wrap became a stall")
	}
	at = at.Add(10 * time.Second)
	p := healthyProbe(at, 0)
	p.PCM.Trigger = "reopened"
	advance(t, &e, &s, p, at)
	if s.Incident.ID != 0 || s.observing() {
		t.Fatal("reopen must establish a fresh baseline, not alarm or recover")
	}
}

func TestEngineUnknownGapAndDelayedBackfill(t *testing.T) {
	t.Parallel()
	e, s := testEngine()
	at := time.Now()
	e.Started = at // records from before the watch started are backfill
	p := healthyProbe(at, 0)
	p.Gap, p.CaughtUp = true, false
	p.Records = []Record{impactRecord(at.Add(-10 * time.Minute))}
	advance(t, &e, &s, p, at)
	if len(s.Outbox) != 0 || s.observing() {
		t.Fatal("backfill generated a live notice or false health")
	}
	at = at.Add(10 * time.Second)
	advance(t, &e, &s, healthyProbe(at, 1920000), at)
	if len(s.Outbox) != 1 || !strings.Contains(s.Outbox[0].Subject, "RETROSPECTIVE") {
		t.Fatalf("missing retrospective summary: %+v", s.Outbox)
	}
}

func TestEngineOutboxBackpressureDoesNotDropMail(t *testing.T) {
	for _, tc := range []struct {
		name     string
		sendMail bool
		queued   []Mail
		full     bool
	}{
		{"previews", false, []Mail{{Preview: true}}, true},
		{"real_mail", true, []Mail{{}}, true},
		// Real mail kept while sending is off cannot drain and must not
		// block the previews that stand in for it.
		{"parked_real_mail", false, []Mail{{}}, false},
		{"parked_and_previews", false, []Mail{{}, {Preview: true}}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e, s := testEngine(func(c *Config) { c.SendMail = tc.sendMail })
			for _, mail := range tc.queued {
				fillOutbox(&s, &mail)
			}
			s.NextID = uint64(len(s.Outbox))
			queued := len(s.Outbox)
			at := time.Now()
			p := healthyProbe(at, 0)
			p.Active = "inactive"
			advance(t, &e, &s, p, at)
			err := e.Step(&s, p, at.Add(10*time.Second))
			if tc.full {
				if !errors.Is(err, errOutboxFull) || len(s.Outbox) != queued {
					t.Fatalf("full outbox silently dropped an incident or mail: %v outbox=%d", err, len(s.Outbox))
				}
				return
			}
			if err != nil || len(s.Outbox) != queued+1 || !s.Outbox[queued].Preview {
				t.Fatalf("parked real mail blocked a preview: %v outbox=%d", err, len(s.Outbox))
			}
		})
	}
}

func TestEngineFaultsAndMissingTelemetry(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*Probe)
		reason string
	}{
		{"inactive", func(p *Probe) { p.Active = "inactive" }, "decoder service is not active"},
		{"deactivating", func(p *Probe) { p.Active, p.MainPID = "deactivating", 0 }, "decoder service is not active"},
		{"no_pid", func(p *Probe) { p.MainPID = 0 }, "decoder service is not active"},
		{"negative_pid", func(p *Probe) { p.MainPID = -1 }, "decoder service is not active"},
		{"xrun", func(p *Probe) { p.PCM.State = "XRUN" }, "playback PCM is not running (XRUN)"},
		{"closed", func(p *Probe) { p.PCM = PCM{State: "closed"} }, "playback PCM is not running (closed)"},
		{"journal_unavailable", func(p *Probe) {
			p.Active, p.Gap, p.CaughtUp = "inactive", true, false
		}, "decoder service is not active"},
		{"missing", func(p *Probe) { p.PCM = PCM{State: "unavailable"} }, ""},
		{"foreign_audio", func(p *Probe) { p.PCM.Owner = 200 }, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e, s := testEngine()
			at := time.Now()
			p := healthyProbe(at, 0)
			tc.change(p)
			advance(t, &e, &s, p, at)
			if s.Incident.ID != 0 || len(s.Outbox) != 0 || s.observing() {
				t.Fatalf("first fault or missing telemetry was not unknown: %+v", s)
			}
			at = at.Add(10 * time.Second)
			p = healthyProbe(at, 1920000)
			tc.change(p)
			advance(t, &e, &s, p, at)
			if tc.reason == "" {
				if s.Incident.ID != 0 || len(s.Outbox) != 0 || s.observing() {
					t.Fatalf("unverified telemetry became health or an incident: %+v", s)
				}
			} else if s.Incident.Severity != "critical" || s.Incident.Reason != tc.reason || len(s.Outbox) != 1 {
				t.Fatalf("two faults did not confirm the original critical reason: %+v", s)
			}
		})
	}
}

// A PCM held by another process is unobserved in every owned state. The same
// states held by the decoder, and a closed PCM, are fault rows in
// TestEngineFaultsAndMissingTelemetry.
func TestEngineForeignPCMOwnerIsUnknown(t *testing.T) {
	for _, tc := range []struct{ name, state string }{
		{"foreign_xrun", "XRUN"},
		{"foreign_prepared", "PREPARED"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e, s := testEngine()
			at := time.Now()
			for i := range 3 {
				p := healthyProbe(at, uint64(i)*1920000)
				p.PCM.State, p.PCM.Owner = tc.state, 200
				advance(t, &e, &s, p, at)
				if i == 0 && s.Incident.ID != 0 {
					t.Fatalf("first poll skipped fault confirmation: %+v", s.Incident)
				}
				if p.Reason != "playback PCM owner PID 200 differs from decoder MainPID 100" {
					t.Fatalf("poll %d reason = %q", i, p.Reason)
				}
				at = at.Add(10 * time.Second)
			}
			if s.Incident.ID != 0 || len(s.Outbox) != 0 || s.observing() {
				t.Fatalf("foreign PCM state became a fault or health: %+v", s)
			}
		})
	}
}

func TestEngineExplicitFaultsRequireContinuousPolls(t *testing.T) {
	for _, tc := range []struct {
		name      string
		interrupt func(*testing.T, *Engine, *State, time.Time) time.Time
	}{
		{"healthy", func(t *testing.T, e *Engine, s *State, at time.Time) time.Time {
			advance(t, e, s, healthyProbe(at, 1920000), at)
			return at.Add(10 * time.Second)
		}},
		{"service_unknown", func(t *testing.T, e *Engine, s *State, at time.Time) time.Time {
			p := healthyProbe(at, 1920000)
			p.Active = "unknown"
			advance(t, e, s, p, at)
			return at.Add(10 * time.Second)
		}},
		{"pcm_unavailable", func(t *testing.T, e *Engine, s *State, at time.Time) time.Time {
			p := healthyProbe(at, 1920000)
			p.PCM.State = "unavailable"
			advance(t, e, s, p, at)
			return at.Add(10 * time.Second)
		}},
		{"foreign_audio", func(t *testing.T, e *Engine, s *State, at time.Time) time.Time {
			p := healthyProbe(at, 1920000)
			p.PCM.Owner = 200
			advance(t, e, s, p, at)
			return at.Add(10 * time.Second)
		}},
		{"failed_read", func(t *testing.T, e *Engine, s *State, at time.Time) time.Time {
			if err := e.Failed(s, at, "probe read failed"); err != nil {
				t.Fatal(err)
			}
			return at.Add(10 * time.Second)
		}},
		{"late_poll", func(_ *testing.T, _ *Engine, _ *State, at time.Time) time.Time {
			return at.Add(20*time.Second + time.Nanosecond)
		}},
		{"clock_rewind", func(_ *testing.T, _ *Engine, _ *State, at time.Time) time.Time {
			return at.Add(-20 * time.Second)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e, s := testEngine()
			at := time.Now()
			p := healthyProbe(at, 0)
			p.Active = "inactive"
			advance(t, &e, &s, p, at)
			at = tc.interrupt(t, &e, &s, at.Add(10*time.Second))
			p = healthyProbe(at, 2*1920000)
			p.Active = "inactive"
			advance(t, &e, &s, p, at)
			if s.Incident.ID != 0 || len(s.Outbox) != 0 || s.observing() {
				t.Fatalf("nonconsecutive faults opened an incident or counted as health: %+v", s)
			}
			at = at.Add(10 * time.Second)
			advance(t, &e, &s, p, at)
			if s.Incident.Severity != "critical" || len(s.Outbox) != 1 {
				t.Fatalf("fault confirmation did not resume after interruption: %+v", s)
			}
		})
	}
}

func TestEngineExplicitFaultDebouncesEscalationAndBlocksRecovery(t *testing.T) {
	t.Parallel()
	e, s := testEngine()
	at := time.Now()
	advance(t, &e, &s, healthyProbe(at, 0), at)
	at = at.Add(10 * time.Second)
	p := healthyProbe(at, 1920000)
	p.Records = []Record{impactRecord(at)}
	advance(t, &e, &s, p, at)
	if s.Incident.CleanSince.IsZero() {
		t.Fatal("healthy playback did not start the clean interval")
	}
	lastImpact := s.Incident.LastImpact
	at = at.Add(10 * time.Second)
	p = healthyProbe(at, 2*1920000)
	p.PCM.State = "closed"
	advance(t, &e, &s, p, at)
	if s.observing() || !s.Incident.CleanSince.IsZero() || s.Incident.Severity != "warning" ||
		!s.Incident.LastImpact.Equal(lastImpact) || len(s.Outbox) != 1 {
		t.Fatalf("first fault escalated or accrued recovery credit: %+v", s)
	}
	at = at.Add(10 * time.Second)
	p = healthyProbe(at, 3*1920000)
	p.Active = "inactive"
	advance(t, &e, &s, p, at)
	if s.Incident.Severity != "critical" || s.Incident.Reason != "decoder service is not active" ||
		!s.Incident.LastImpact.Equal(at) || len(s.Outbox) != 2 {
		t.Fatalf("consecutive explicit faults did not escalate: %+v", s)
	}
}

func subjects(s *State) []string {
	var result []string
	for _, mail := range s.Outbox {
		result = append(result, mail.Subject)
	}
	return result
}

func TestEngineRetrospectiveIncidentAnnouncesLiveRecurrenceAndEscalation(t *testing.T) {
	t.Parallel()
	e, s := testEngine()
	at := time.Now()
	e.Started = at // records from before the watch started are backfill
	p := healthyProbe(at, 0)
	p.Records = []Record{impactRecord(at.Add(-time.Hour))}
	advance(t, &e, &s, p, at)
	if got := subjects(&s); len(got) != 1 || !strings.HasPrefix(got[0], "[RETROSPECTIVE WARNING]") {
		t.Fatalf("no retrospective summary: %q", got)
	}
	// A backlog escalates the retrospective incident while not caught up.
	at = at.Add(10 * time.Second)
	p = healthyProbe(at, 1920000)
	p.CaughtUp = false
	old := at.Add(-time.Hour)
	p.Records = []Record{impactRecord(old), impactRecord(old.Add(time.Second)), impactRecord(old.Add(2 * time.Second))}
	advance(t, &e, &s, p, at)
	at = at.Add(10 * time.Second)
	advance(t, &e, &s, healthyProbe(at, 2*1920000), at)
	if got := subjects(&s); len(got) != 2 || !strings.HasPrefix(got[1], "[RETROSPECTIVE CRITICAL]") {
		t.Fatalf("escalation during a backlog was not announced: %q", got)
	}
	at = at.Add(10 * time.Second)
	p = healthyProbe(at, 3*1920000)
	p.Records = []Record{impactRecord(at)}
	advance(t, &e, &s, p, at)
	if got := subjects(&s); len(got) != 3 || !strings.HasPrefix(got[2], "[CRITICAL]") {
		t.Fatalf("live recurrence not announced as live news: %q", got)
	}
}

func TestEngineLiveRecordsWithLongPollAreNotRetrospective(t *testing.T) {
	t.Parallel()
	e, s := testEngine(func(c *Config) { c.PollSeconds = 60 })
	at := time.Now()
	advance(t, &e, &s, healthyProbe(at.Add(-time.Minute), 0), at.Add(-time.Minute))
	p := healthyProbe(at, 1920000)
	p.Records = []Record{impactRecord(at.Add(-50 * time.Second))}
	advance(t, &e, &s, p, at)
	if got := subjects(&s); len(got) != 1 || !strings.HasPrefix(got[0], "[WARNING]") {
		t.Fatalf("live record from the last poll labelled retrospective: %q", got)
	}
}

// A record logged while the watchdog was watching stays live when a journal
// backlog delays reading it, so a long fault still gets its incident mail.
func TestEngineBacklogDuringWatchIsLive(t *testing.T) {
	t.Parallel()
	e, s := testEngine()
	start := time.Now()
	e.Started = start
	advance(t, &e, &s, healthyProbe(start, 0), start)
	at := start.Add(10 * time.Minute)
	p := healthyProbe(at, 1920000)
	p.CaughtUp = false
	p.Records = []Record{impactRecord(start.Add(10 * time.Second))}
	advance(t, &e, &s, p, at)
	if s.Incident.Historical {
		t.Fatalf("record logged while watching became backfill: %+v", s.Incident)
	}
	if got := subjects(&s); !slices.ContainsFunc(got, func(subject string) bool { return strings.HasPrefix(subject, "[WARNING]") }) {
		t.Fatalf("incident mail held back by the journal backlog: %q", got)
	}
}

func TestEngineUncertainInputsBlockHealth(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*Probe)
	}{
		{"service_status_unknown", func(p *Probe) { p.Active = "unknown" }},
		{"journal_suppressed", func(p *Probe) {
			p.Records = []Record{{TimeUS: time.Now().UnixMicro(), Message: "Suppressed 1234 messages from micrompx.service"}}
		}},
		{"gap_after_backfill", func(p *Probe) { p.Gap = true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e, s := testEngine()
			at := time.Now()
			advance(t, &e, &s, healthyProbe(at, 0), at)
			at = at.Add(10 * time.Second)
			advance(t, &e, &s, healthyProbe(at, 1920000), at)
			if !s.observing() {
				t.Fatal("healthy baseline not established")
			}
			at = at.Add(10 * time.Second)
			p := healthyProbe(at, 2*1920000)
			tc.change(p)
			advance(t, &e, &s, p, at)
			if s.observing() || s.Incident.ID != 0 {
				t.Fatalf("uncertain input treated as health or as a fault: %+v", s.Incident)
			}
		})
	}
}

func TestEngineRemindersAreDeduplicated(t *testing.T) {
	t.Parallel()
	e, s := testEngine()
	at := time.Now()
	p := healthyProbe(at, 0)
	p.Active = "inactive"
	advance(t, &e, &s, p, at)
	if len(s.Outbox) != 0 {
		t.Fatal("unconfirmed fault queued mail")
	}
	advance(t, &e, &s, p, at.Add(10*time.Second))
	if s.Incident.Severity != "critical" || len(s.Outbox) != 1 {
		t.Fatal("confirmed fault did not queue the initial critical")
	}
	for i := 2; i <= 190; i++ {
		now := at.Add(time.Duration(i) * 10 * time.Second)
		p := healthyProbe(now, 0)
		p.Active = "inactive"
		advance(t, &e, &s, p, now)
	}
	if got := subjects(&s); len(got) != 1 {
		t.Fatalf("reminder queued while the incident's mail is still pending: %q", got)
	}
	s.Outbox = nil
	for i := 191; i <= 290; i++ {
		now := at.Add(time.Duration(i) * 10 * time.Second)
		p := healthyProbe(now, 0)
		p.Active = "inactive"
		advance(t, &e, &s, p, now)
	}
	if got := subjects(&s); len(got) != 1 || !strings.HasPrefix(got[0], "[REMINDER CRITICAL]") {
		t.Fatalf("missing single reminder after delivery: %q", got)
	}
}

func ExampleEngine() {
	cfg := DefaultConfig()
	cfg.Site = "Example transmitter"
	s := State{Version: 1}
	now := time.Date(2026, 10, 19, 8, 0, 0, 0, time.UTC)
	p := healthyProbe(now, 0)
	p.Active = "inactive"
	engine := Engine{Config: cfg}
	if err := engine.Step(&s, p, now); err != nil {
		panic(err)
	}
	err := engine.Step(&s, p, now.Add(10*time.Second))
	fmt.Println(err, s.Incident.Severity, s.Outbox[0].Preview)
	// Output: <nil> critical true
}

func TestEngineUnknownReasonInMail(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		change     func(*Probe, *State)
	}{
		{"journal_error_first", "journal unavailable: permission denied", func(p *Probe, _ *State) {
			p.JournalErr, p.Gap, p.CaughtUp = errors.New("permission denied\nmore detail"), true, false
			p.StatusErr, p.PCMErr = errors.New("systemctl failed"), errors.New("PCM failed")
			p.Active, p.PCM.State = "unknown", "unavailable"
		}},
		{"gap_first", "journal continuity lost; missing history cannot be reconstructed", func(p *Probe, _ *State) {
			p.Gap, p.CaughtUp, p.Active = true, false, "unknown"
		}},
		{"backlog_first", "journal reader has not caught up", func(p *Probe, _ *State) {
			p.CaughtUp, p.Active = false, "unknown"
		}},
		{"suppressed_first", "journal reported suppressed messages", func(p *Probe, _ *State) {
			p.Records = []Record{{Message: "Suppressed messages with private operational data"}}
			p.Active = "unknown"
		}},
		{"systemctl_error", "decoder service status unavailable: systemctl failed", func(p *Probe, _ *State) {
			p.Active, p.StatusErr = "unknown", errors.New("systemctl failed")
		}},
		{"systemctl_unknown", "decoder service status unknown", func(p *Probe, _ *State) { p.Active = "unknown" }},
		{"pcm_error", "playback PCM unavailable: /proc/asound/card/pcm0p/sub0/status: permission denied", func(p *Probe, _ *State) {
			p.PCM.State, p.PCMErr = "unavailable", errors.New("/proc/asound/card/pcm0p/sub0/status: permission denied")
		}},
		{"pcm_unavailable", "playback PCM unavailable", func(p *Probe, _ *State) { p.PCM.State = "unavailable" }},
		{"owner_mismatch", "playback PCM owner PID 321 differs from decoder MainPID 100", func(p *Probe, _ *State) { p.PCM.Owner = 321 }},
		{"fresh_baseline", "no playback progress yet (fresh baseline)", func(_ *Probe, s *State) { s.LastObserved = time.Time{} }},
		{"pending_progress", "playback pointers have not both progressed yet", func(p *Probe, s *State) { p.PCM.Applied = s.LastPCM.Applied }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e, s := testEngine()
			cfg := e.Config
			at := time.Now()
			advance(t, &e, &s, healthyProbe(at, 0), at)
			at = at.Add(10 * time.Second)
			p := healthyProbe(at, 1920000)
			tc.change(p, &s)
			s.UnknownSince = at.Add(-seconds(cfg.UnknownSeconds))
			advance(t, &e, &s, p, at)
			if p.Reason != tc.want || s.observing() || len(s.Outbox) != 1 || !strings.HasPrefix(s.Outbox[0].Subject, "[UNKNOWN]") || !strings.Contains(s.Outbox[0].Body, "Reason: "+tc.want+"\n") {
				t.Fatalf("unknown reason missing or inconsistent: reason=%q mail=%+v", p.Reason, s.Outbox)
			}
		})
	}
}

func TestEngineReasonNamesFaultAwaitingConfirmation(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, want string
		change     func(*Probe)
	}{
		{"service", "decoder service is not active (awaiting confirmation)", func(p *Probe) { p.Active = "inactive" }},
		{"pcm", "playback PCM is not running (closed) (awaiting confirmation)", func(p *Probe) { p.PCM.State = "closed" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e, s := testEngine()
			at := time.Now()
			p := healthyProbe(at, 0)
			tc.change(p)
			advance(t, &e, &s, p, at)
			if p.Reason != tc.want || s.Incident.ID != 0 {
				t.Fatalf("first explicit fault: reason=%q incident=%+v", p.Reason, s.Incident)
			}
		})
	}
}

func TestEngineJournalErrorKeepsBookmark(t *testing.T) {
	t.Parallel()
	e, s := testEngine()
	at := time.Now()
	s.Bookmark = Bookmark{Cursor: "saved", Key: "proof"}
	p := healthyProbe(at, 0)
	p.JournalErr, p.Gap, p.CaughtUp = errors.New("journalctl failed"), true, false
	p.Bookmark = Bookmark{Cursor: "other"}
	advance(t, &e, &s, p, at)
	if s.Bookmark != (Bookmark{Cursor: "saved", Key: "proof"}) {
		t.Fatalf("unreadable journal moved the bookmark: %+v", s.Bookmark)
	}
}

func TestEngineGapRereadCountsStarvationOnce(t *testing.T) {
	t.Parallel()
	e, s := testEngine()
	at := time.Now()
	records := []Record{impactRecord(at.Add(-2 * time.Second)), impactRecord(at.Add(-time.Second)), {TimeUS: at.UnixMicro(), Message: "critical: Packet buffer full... ignoring packet 1"}}
	p := healthyProbe(at, 0)
	p.Records = records
	advance(t, &e, &s, p, at)
	// The next poll lost continuity and re-reads the same records; the
	// completed re-read has caught up.
	at = at.Add(10 * time.Second)
	p = healthyProbe(at, 1920000)
	p.Records, p.Gap = records, true
	advance(t, &e, &s, p, at)
	if p.Reason != "journal continuity lost; missing history cannot be reconstructed" {
		t.Fatalf("gap re-read reason = %q", p.Reason)
	}
	if s.Incident.Severity != "warning" || len(s.Recent) != 2 ||
		s.Recent[0].UnixMicro() != records[0].TimeUS || s.Recent[1].UnixMicro() != records[1].TimeUS {
		t.Fatalf("re-read records were counted twice: %+v recent=%v", s.Incident, s.Recent)
	}
}

func TestEngineStarvationEscalationNamesItsReason(t *testing.T) {
	t.Parallel()
	e, s := testEngine()
	at := time.Now()
	s.Incident = Incident{ID: 1, Opened: at, Severity: "warning", Reason: "decoder service restarted or stopped (MainPID 100 → 200)"}
	s.NextID = 1
	p := healthyProbe(at, 0)
	p.Records = []Record{impactRecord(at.Add(-2 * time.Second)), impactRecord(at.Add(-time.Second)), impactRecord(at)}
	advance(t, &e, &s, p, at)
	want := "decoder reported buffer starvation or decode errors 3 times within 1m0s"
	if s.Incident.Severity != "critical" || s.Incident.Reason != want {
		t.Fatalf("escalation kept the earlier reason: %+v", s.Incident)
	}
	if got := subjects(&s); len(got) != 1 || !strings.HasPrefix(got[0], "[CRITICAL]") || !strings.Contains(s.Outbox[0].Body, "Reason: "+want+"\n") {
		t.Fatalf("critical notice does not name the escalation: %q %s", got, s.Outbox[0].Body)
	}
}

// A record from the future, for example after a clock step, is not proof of
// a live outage.
func TestEngineFutureRecordIsHistorical(t *testing.T) {
	t.Parallel()
	e, s := testEngine()
	at := time.Now()
	p := healthyProbe(at, 0)
	p.Records = []Record{impactRecord(at.Add(time.Minute))}
	advance(t, &e, &s, p, at)
	if got := subjects(&s); !s.Incident.Historical || len(got) != 1 || !strings.HasPrefix(got[0], "[RETROSPECTIVE WARNING]") {
		t.Fatalf("future record announced as live: %+v %q", s.Incident, got)
	}
}

// The Bergen op Zoom journal at the start of the 2026-12-10 incident, sampled:
// decode errors every half second, then the switch to the backup file.
func TestEngineDecodeErrorsAndBackupFileReplay(t *testing.T) {
	t.Parallel()
	file, err := os.Open("testdata/boz-2026-12-10-decode-errors.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	journal, _, err := parseJournal(file, Bookmark{}, maxRecords)
	if err != nil {
		t.Fatal(err)
	}
	e, s := testEngine(func(c *Config) { c.RecoverySeconds, c.CriticalCount = 60, 2 })
	start := time.UnixMicro(journal.Records[0].TimeUS).Truncate(10 * time.Second).Add(-20 * time.Second)
	var frame uint64
	poll := func(i int, records ...Record) {
		at := start.Add(time.Duration(i) * 10 * time.Second)
		frame += 1920000
		p := healthyProbe(at, frame)
		p.Boot = "fixture"
		for i := range records {
			records[i].Boot = p.Boot
		}
		for len(journal.Records) > 0 && journal.Records[0].TimeUS <= at.UnixMicro() {
			p.Records = append(p.Records, journal.Records[0])
			journal.Records = journal.Records[1:]
		}
		p.Records = append(p.Records, records...)
		advance(t, &e, &s, p, at)
	}
	poll(0)
	poll(1, Record{TimeUS: start.Add(5 * time.Second).UnixMicro(), Message: "critical: Packet buffer full... ignoring packet 1"})
	poll(2, Record{TimeUS: start.Add(15 * time.Second).UnixMicro(), Message: "warning: Received out of range packet 1, but playback timestamp is 2, accepting"})
	poll(3)
	if s.Incident.ID != 0 {
		t.Fatalf("polls with decode errors that do not follow each other opened an incident: %+v", s.Incident)
	}
	poll(4)
	// One confirmed poll of decode errors and the backup start, which does not count toward critical.
	if s.Incident.Records != 2 || s.Incident.Severity != "warning" || !s.Backup {
		t.Fatalf("decode errors or backup file not reported: %+v backup=%v", s.Incident, s.Backup)
	}
	// The backup file keeps the incident open without new impact records.
	for i := 5; i <= 12; i++ {
		poll(i)
	}
	if s.Incident.Severity != "critical" {
		t.Fatalf("incident not critical or recovered while the backup file played: %q", subjects(&s))
	}
	// Logged after the wall clock stepped back past the start.
	stopped := backupRecord(start.Add(125*time.Second), "Stopped")
	stopped.TimeUS = start.Add(5 * time.Second).UnixMicro()
	poll(13, stopped)
	// The clean interval starts at the poll that saw the stop.
	if s.Backup || !s.Incident.CleanSince.Equal(start.Add(130*time.Second)) {
		t.Fatalf("backup stop not observed or clean interval started early: %+v", s.Incident)
	}
	// Logged after the stop by the wall clock, before it by the monotonic one.
	replayed := backupRecord(start.Add(10*time.Second), "Started")
	replayed.TimeUS = start.Add(126 * time.Second).UnixMicro()
	poll(14, replayed)
	if s.Backup {
		t.Fatal("a replayed older backup start undid the stop")
	}
	same := start.Add(145 * time.Second)
	poll(15, backupRecord(same, "Started"), backupRecord(same, "Stopped"))
	if s.Backup {
		t.Fatal("a stop with the same timestamp as its start was ignored")
	}
}

func TestEngineMatchesEachDecodeError(t *testing.T) {
	t.Parallel()
	for _, message := range []string{"error: Undecipherable code encountered", "error: Decoded 387 samples instead of 816 at packet ts 1", "critical: Packet buffer full... ignoring packet 1", "critical: No space left to store packets for recovery"} {
		if !isDecodeError(message) {
			t.Errorf("%q is not a decode error", message)
		}
	}
}

// Backup events are ordered by the monotonic clock: a backup start logged
// before the wall clock stepped back an hour still precedes a later decoder
// restart. A start in the decoder's own start microsecond came after it.
func TestEngineBackupOrderIgnoresWallClock(t *testing.T) {
	t.Parallel()
	e, s := testEngine()
	at := time.Now()
	decoderStart := float64(at.Unix()) - 1
	started := backupRecord(at, "Started")
	started.TimeUS, started.Monotonic = at.Add(time.Hour).UnixMicro(), decoderStart
	for i, records := range [][]Record{{started}, nil} {
		p := healthyProbe(at.Add(time.Duration(i)*10*time.Second), uint64(i)*1920000)
		p.ActiveEnterMonotonic, p.Records = decoderStart, records
		advance(t, &e, &s, p, at.Add(time.Duration(i)*10*time.Second))
		if !s.Backup {
			t.Fatalf("poll %d: the decoder start ended a backup started with it", i)
		}
	}
	at = at.Add(20 * time.Second)
	p := healthyProbe(at, 3840000)
	p.MainPID, p.ActiveEnterMonotonic = 200, p.Monotonic-5
	advance(t, &e, &s, p, at)
	if s.Backup {
		t.Fatal("a decoder restart after the backup start did not end it")
	}
}

// A record from an earlier boot is backfill even when the wall clock puts it
// inside the watch, and its backup start does not count.
func TestEngineEarlierBootRecordIsBackfill(t *testing.T) {
	t.Parallel()
	e, s := testEngine()
	at := time.Now()
	e.Started = at.Add(-time.Minute)
	p := healthyProbe(at, 0)
	earlier := backupRecord(at, "Started")
	earlier.Boot = "earlier"
	p.Records = []Record{earlier}
	advance(t, &e, &s, p, at)
	if s.Backup || !s.Incident.Historical || s.Incident.Records != 1 {
		t.Fatalf("an earlier boot's backup start became live: %+v backup=%v", s.Incident, s.Backup)
	}
}

// Decode errors are confirmed within this boot: an earlier boot's backlog
// neither arms the confirmation nor takes a live error's place.
func TestEngineDecodeErrorsConfirmWithinBoot(t *testing.T) {
	t.Parallel()
	e, s := testEngine()
	at := time.Now().Truncate(time.Microsecond) // journal precision
	e.Started = at
	decode := func(at time.Time, boot string) Record {
		return Record{TimeUS: at.UnixMicro(), Boot: boot, Message: "error: Undecipherable code encountered"}
	}
	for i, records := range [][]Record{
		{decode(at, "earlier")},
		{decode(at.Add(10*time.Second), "")},
		{decode(at.Add(15*time.Second), "earlier"), decode(at.Add(20*time.Second), "")},
	} {
		now := at.Add(time.Duration(i) * 10 * time.Second)
		p := healthyProbe(now, uint64(i)*1920000)
		p.Records = records
		advance(t, &e, &s, p, now)
		if live := s.Incident.ID != 0 && !s.Incident.Historical; live != (i == 2) || s.Incident.Records != []int64{0, 0, 1}[i] {
			t.Fatalf("poll %d: live incident %v: %+v", i, live, s.Incident)
		}
	}
	if !s.Incident.LastImpact.Equal(at.Add(20 * time.Second)) {
		t.Fatalf("an earlier boot's decode error took the live error's place: %+v", s.Incident)
	}
}

// A watchdog restart keeps a backup file that still plays: the resumed journal
// would hold its stop. On 2026-12-10 it played for 50 minutes after the last
// other impact. A reboot forgets it, and the new boot's clock starts at zero.
func TestEngineBackupSurvivesWatchdogRestart(t *testing.T) {
	t.Parallel()
	e, s := testEngine(func(c *Config) { c.RecoverySeconds = 60 })
	at := time.Now()
	decoderStart := float64(at.Unix()) - 60
	p := healthyProbe(at, 0)
	p.Boot, p.ActiveEnterMonotonic = "a", decoderStart
	p.Records = []Record{backupRecord(at, "Started")}
	p.Records[0].Boot = p.Boot
	advance(t, &e, &s, p, at)
	data, err := jsonv2.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	s = State{}
	if err := jsonv2.Unmarshal(data, &s, jsonv2.RejectUnknownMembers(true)); err != nil {
		t.Fatal(err)
	}
	for i := 3; i <= 12; i++ {
		at := at.Add(time.Duration(i) * 10 * time.Second)
		p := healthyProbe(at, uint64(i)*1920000)
		p.Boot, p.ActiveEnterMonotonic = "a", decoderStart
		advance(t, &e, &s, p, at)
	}
	if !s.Backup || slices.ContainsFunc(subjects(&s), func(subject string) bool { return strings.HasPrefix(subject, "[RECOVERY]") }) {
		t.Fatalf("a watchdog restart forgot the backup file: %q", subjects(&s))
	}
	at = at.Add(time.Hour)
	p = healthyProbe(at, 0)
	p.Boot = "b"
	advance(t, &e, &s, p, at)
	if s.Backup {
		t.Fatal("a reboot kept the backup file playing")
	}
	at = at.Add(10 * time.Second)
	p = healthyProbe(at, 1920000)
	p.Boot, p.Records = "b", []Record{{Boot: "b", TimeUS: at.UnixMicro(), Monotonic: 30, Message: "info: Started backup file player"}}
	advance(t, &e, &s, p, at)
	if !s.Backup {
		t.Fatal("a backup start after a reboot was ignored")
	}
}

// A backup start logged before the watchdog started is not live impact. A
// journal gap keeps it, and an older stop does not end it.
func TestEngineBacklogBackupStartIsNotLive(t *testing.T) {
	t.Parallel()
	e, s := testEngine()
	at := time.Now()
	e.Started = at
	decoderStart := float64(at.Add(-2 * time.Hour).Unix())
	p := healthyProbe(at, 0)
	p.ActiveEnterMonotonic, p.CaughtUp = decoderStart, false
	p.Records = []Record{backupRecord(at.Add(-time.Hour), "Started")}
	advance(t, &e, &s, p, at)
	if !s.Incident.Historical || len(s.Outbox) != 0 {
		t.Fatalf("a backlog backup start became live: %+v %q", s.Incident, subjects(&s))
	}
	at = at.Add(time.Minute)
	p = healthyProbe(at, 1920000)
	p.ActiveEnterMonotonic, p.CaughtUp, p.Gap = decoderStart, false, true
	p.Records = []Record{backupRecord(at.Add(-3*time.Hour), "Stopped")}
	advance(t, &e, &s, p, at)
	if !s.Backup || !s.Incident.Historical {
		t.Fatalf("a journal gap or a stop from before the decoder start ended the backup file: %+v", s.Incident)
	}
}
