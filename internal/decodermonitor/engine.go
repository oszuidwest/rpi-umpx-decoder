package decodermonitor

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	maxOutbox           = 128
	maxMailAttempts     = 5
	maxDeadLetters      = 32
	explicitFaultChecks = 2
)

// freshBaselineReason is routine after every start, reopen or polling gap.
const freshBaselineReason = "no playback progress yet (fresh baseline)"

var silenceSamples = regexp.MustCompile(`\b(\d+) samples silence played\b`)

// decodeErrors mark a corrupt or overflowing stream. The decoder logs them
// thousands of times a minute, so they count once per poll.
var decodeErrors = []string{"Undecipherable code encountered", "samples instead of", "Packet buffer full", "No space left to store packets for recovery"}

// errOutboxFull rejects a transition that needs a notification the queue cannot hold.
var errOutboxFull = errors.New("watchdog outbox is full; cursor was not advanced")

// Incident is persisted with the cursor and notifications in one state commit.
type Incident struct {
	ID                 uint64    `json:"id"`
	Opened             time.Time `json:"opened"`
	LastImpact         time.Time `json:"last_impact"`
	CleanSince         time.Time `json:"-"` // a restart cannot count unobserved time toward recovery
	LastNotice         time.Time `json:"last_notice"`
	Severity           string    `json:"severity"`
	Reason             string    `json:"reason"`
	FirstJournalCursor string    `json:"first_journal_cursor,omitempty"`
	Records            int64     `json:"records"`
	Historical         bool      `json:"historical"`
	Restarts           int       `json:"restarts,omitzero"` // decoder restarts or stops during this incident
	// What the last notice announced; a difference is news, not a reminder.
	// The first restart is news; later ones wait for the next reminder.
	NoticedSeverity   string `json:"noticed_severity"`
	NoticedHistorical bool   `json:"noticed_historical"`
	NoticedRestarts   int    `json:"noticed_restarts,omitzero"`
}

// Mail carries no credentials and has a stable ID for at-least-once delivery.
type Mail struct {
	ID          uint64    `json:"id"`
	Created     time.Time `json:"created"`
	Subject     string    `json:"subject"`
	Body        string    `json:"body"`
	Preview     bool      `json:"preview"`
	Attempts    int       `json:"attempts"`
	NextAttempt time.Time `json:"next_attempt"`
	IncidentID  uint64    `json:"incident_id,omitzero"`
}

// deliverable reports whether m can leave the outbox under this config: real
// mail kept while send_mail is off waits for delivery to be re-enabled.
func (c *Config) deliverable(m *Mail) bool { return m.Preview || c.SendMail }

// parked counts the mail in outbox that waits for send_mail to be re-enabled.
func (c *Config) parked(outbox []Mail) int {
	n := 0
	for i := range outbox {
		if !c.deliverable(&outbox[i]) {
			n++
		}
	}
	return n
}

// DeadLetter retains a mail removed from the outbox after permanent rejection.
type DeadLetter struct {
	Mail
	Status int       `json:"status"`
	Failed time.Time `json:"failed"`
}

// State includes both decoder incidents and separate monitoring uncertainty.
// The playback baseline is not persisted: after a restart the first poll is
// never continuous, so the watchdog starts from a fresh baseline.
type State struct {
	Version         int         `json:"version"`
	Bookmark        Bookmark    `json:"bookmark"`
	LastObserved    time.Time   `json:"-"`
	LastMonotonic   float64     `json:"-"`
	LastPCM         PCM         `json:"-"`
	LastPID         int         `json:"-"`
	Stalled         int         `json:"-"`
	ExplicitFaults  int         `json:"-"`
	DecodeErrors    bool        `json:"-"` // the previous poll had decode errors
	Backup          bool        `json:"-"` // the decoder is playing its backup file
	BackupAt        float64     `json:"-"` // CLOCK_MONOTONIC of the newest backup start, stop or decoder start
	NotHealthySince time.Time   `json:"-"`
	Restarts        []time.Time `json:"-"` // observed decoder restarts within critical_window_seconds
	Recent          []time.Time `json:"recent"`
	Incident        Incident    `json:"incident"`
	UnknownSince    time.Time   `json:"-"` // a restart starts a fresh grace period
	UnknownNoticed  bool        `json:"unknown_noticed"`
	NextID          uint64      `json:"next_id"`
	Outbox          []Mail      `json:"outbox"`

	DeadLetters []DeadLetter `json:"dead_letters,omitempty"`
}

// Engine contains no I/O.
// Engine turns observations into state. Started is when this process began
// watching; records logged before it are backfill. It lives outside State,
// so a store reload cannot move it.
type Engine struct {
	Config  Config
	Started time.Time
}

func (s *State) nextID() uint64 { s.NextID++; return s.NextID }

// observing reports whether the latest observations were complete.
func (s *State) observing() bool { return s.UnknownSince.IsZero() }

func (e *Engine) enqueue(s *State, now time.Time, subject, body string, incidentID uint64) error {
	// Real mail kept while send_mail is off cannot drain, so it does not count.
	// Real mail is only queued while sending is on and previews only while it
	// is off, each below maxOutbox: the outbox never exceeds 2*maxOutbox.
	if pending := len(s.Outbox) - e.Config.parked(s.Outbox); pending >= maxOutbox {
		return errOutboxFull
	}
	id := s.nextID()
	s.Outbox = append(s.Outbox, Mail{
		ID: id, Created: now, Subject: subject + " - " + e.Config.Site,
		Body:       fmt.Sprintf("Location: %s\nNotification ID: %d\nDetected: %s\n\n%s\n\nObserve-only: no restart, reset or audio change was performed.\nThis does not certify RF or audible programme health.\n", e.Config.Site, id, now.Format(time.RFC3339), body),
		Preview:    !e.Config.SendMail,
		IncidentID: incidentID,
	})
	return nil
}

func (e *Engine) unknown(s *State, now time.Time, reason string) error {
	s.Incident.CleanSince = time.Time{}
	if s.UnknownSince.IsZero() {
		s.UnknownSince = now
	}
	if !s.UnknownNoticed && now.Sub(s.UnknownSince) >= seconds(e.Config.UnknownSeconds) {
		if err := e.enqueue(s, now, "[UNKNOWN] Decoder monitoring unavailable", "Reason: "+reason+"\n\nThe watchdog cannot currently establish complete, current decoder observations. Check journal access/continuity, playback status, storage and watchdog logs. No audio recovery has been inferred.", 0); err != nil {
			return err
		}
		s.UnknownNoticed = true
	}
	return nil
}

// Failed records uncertainty without clearing an existing decoder incident.
func (e *Engine) Failed(s *State, now time.Time, reason string) error {
	s.LastObserved = time.Time{}
	return e.unknown(s, now, reason)
}

func (e *Engine) observed(s *State, now time.Time) error {
	if s.UnknownNoticed {
		if err := e.enqueue(s, now, "[MONITORING OK] Decoder observations resumed", "Complete current monitoring observations have resumed. This is not an audio-incident recovery notification.", 0); err != nil {
			return err
		}
	}
	s.UnknownSince, s.UnknownNoticed = time.Time{}, false
	return nil
}

// Step applies one bounded read without I/O. Store.Update commits the resulting
// cursor, incident and notifications together.
func (e *Engine) Step(s *State, p *Probe, now time.Time) error {
	continuous := !s.LastObserved.IsZero() && now.Sub(s.LastObserved) >= 0 && now.Sub(s.LastObserved) <= 2*seconds(e.Config.PollSeconds)
	if !continuous {
		// A restart, a polling gap or Failed starts a fresh session. Its
		// recovery clock restarts too, because impact or unknown always runs.
		s.Stalled, s.ExplicitFaults, s.DecodeErrors, s.NotHealthySince = 0, 0, false, time.Time{}
		s.Backup, s.BackupAt = false, 0
	}
	e.observeService(s, p, now, continuous)
	p.Reason = p.unknownReason()
	e.records(s, p, now)
	starting := e.starting(s, p, now)
	progress, fault := e.playback(s, p, continuous, starting)
	if progress {
		s.NotHealthySince = time.Time{}
	}
	if fault != "" {
		e.impact(s, now, "critical", fault, false)
	}
	// The current read can still report an incident while journal continuity is
	// uncertain. Neither EOF nor ActiveState alone permits recovery.
	if p.Reason != "" || (!progress && fault == "") {
		p.because("playback pointers have not both progressed yet")
		if err := e.unknown(s, now, p.Reason); err != nil {
			return err
		}
	} else if err := e.observed(s, now); err != nil {
		return err
	}
	if p.JournalErr == nil {
		s.Bookmark = p.Bookmark // an unreadable journal says nothing about the cursor
	}
	s.LastPCM, s.LastPID = p.PCM, p.MainPID
	if p.Active == "unknown" {
		s.LastPID = 0 // a failed status read cannot establish a restart baseline
	}
	s.LastObserved, s.LastMonotonic = now, p.Monotonic
	// playback only reports progress without a fault.
	if err := e.recover(s, now, progress); err != nil {
		return err
	}
	return e.notice(s, p.CaughtUp, now)
}

func (e *Engine) recover(s *State, now time.Time, playbackOK bool) error {
	if s.Incident.ID == 0 || !s.observing() || !playbackOK {
		return nil
	}
	if s.Incident.CleanSince.IsZero() {
		s.Incident.CleanSince = now
	}
	if now.Sub(s.Incident.CleanSince) < seconds(e.Config.RecoverySeconds) {
		return nil
	}
	body := fmt.Sprintf("Incident %d: no new decoder-impact messages during %s of current observations, with playback pointers progressing. Last impact: %s.\n", s.Incident.ID, seconds(e.Config.RecoverySeconds), s.Incident.LastImpact.Format(time.RFC3339))
	if s.Incident.Restarts > 0 {
		body += fmt.Sprintf("Decoder restarts or stops: %d\n", s.Incident.Restarts)
	}
	body += "This is not a measurement of RF or programme audio."
	if err := e.enqueue(s, now, "[RECOVERY] Decoder impact observations cleared", body, 0); err != nil {
		return err
	}
	s.Incident, s.Recent, s.Restarts = Incident{}, nil, nil
	return nil
}

func (e *Engine) observeService(s *State, p *Probe, now time.Time, continuous bool) {
	if s.NotHealthySince.IsZero() {
		s.NotHealthySince = now
	}
	if continuous && s.LastPID > 0 && p.Active != "unknown" && p.MainPID != s.LastPID {
		// A crash loop can reach RUNNING between restarts, so repeated restarts
		// escalate like repeated buffer starvation.
		s.Restarts = append(e.inWindow(s.Restarts, now), now)
		if len(s.Restarts) >= e.Config.CriticalCount {
			e.impact(s, now, "critical", fmt.Sprintf("decoder service restarting repeatedly (%d restarts within %s, latest MainPID %d → %d)", len(s.Restarts), seconds(e.Config.CriticalWindowSecs), s.LastPID, p.MainPID), false)
		} else {
			e.impact(s, now, "warning", fmt.Sprintf("decoder service restarted or stopped (MainPID %d → %d)", s.LastPID, p.MainPID), false)
		}
		s.Incident.Restarts++
	}
}

func (e *Engine) starting(s *State, p *Probe, now time.Time) bool {
	grace := float64(e.Config.StartupGraceSeconds)
	// /proc/uptime includes suspend time; on a Pi without suspend it agrees
	// with systemd's CLOCK_MONOTONIC ActiveEnterTimestampMonotonic.
	age := p.Monotonic - p.ActiveEnterMonotonic
	// A negative age is a start between the uptime and systemctl samples.
	// Repeated starts cannot renew grace without observed playback progress.
	recent := p.ActiveEnterMonotonic > 0 && age < grace
	return (p.Active == "activating" || recent) && now.Sub(s.NotHealthySince) < seconds(e.Config.StartupGraceSeconds)
}

// foreignPCM reports an open playback device held by a process other than
// the active decoder.
func (p *Probe) foreignPCM() bool {
	return p.Active == "active" && p.PCM.State != "closed" && p.PCM.State != "unavailable" && p.PCM.Owner != p.MainPID
}

func (e *Engine) playback(s *State, p *Probe, continuous, starting bool) (progress bool, fault string) {
	unobserved := false
	switch {
	case p.Active == "unknown":
		unobserved = true
	case p.Active != "active" || p.MainPID <= 0:
		fault = "decoder service is not active"
	case p.PCM.State == "unavailable":
		unobserved = true
	case p.foreignPCM():
		// Another process holds the device, so its state says nothing about the decoder.
		unobserved = true
	case p.PCM.State != "RUNNING":
		fault = "playback PCM is not running (" + p.PCM.State + ")"
	}
	if fault != "" {
		// The first explicit fault is unknown; pointer stalls are confirmed below.
		return false, s.confirmFault(p, fault, starting)
	}
	s.ExplicitFaults = 0
	if unobserved {
		return false, ""
	}
	same := continuous && s.LastPID == p.MainPID && s.LastPCM.Owner == p.PCM.Owner && s.LastPCM.Trigger == p.PCM.Trigger && s.LastPCM.State == "RUNNING" && p.Monotonic > s.LastMonotonic
	if !same {
		p.because(freshBaselineReason)
		s.Stalled = 0
		return false, ""
	}
	// Counter wrap or a rewind is not a stall: only equality is used. A reopen
	// changes trigger/owner and must establish a fresh baseline first.
	if s.LastPCM.Applied == p.PCM.Applied || s.LastPCM.Hardware == p.PCM.Hardware {
		s.Stalled++
		if s.Stalled >= e.Config.StalledChecks {
			return false, "playback sample delivery or hardware position stopped progressing"
		}
		return false, ""
	}
	s.Stalled = 0
	return true, ""
}

// confirmFault reports an explicit fault only outside the startup grace and
// once it has been seen on consecutive polls; until then it is named as the
// reason for being unknown.
func (s *State) confirmFault(p *Probe, fault string, starting bool) string {
	if starting {
		s.ExplicitFaults = 0
		p.because("decoder starting (" + fault + ")")
		return ""
	}
	s.ExplicitFaults = min(s.ExplicitFaults+1, explicitFaultChecks)
	if s.ExplicitFaults < explicitFaultChecks {
		p.because(fault + " (awaiting confirmation)")
		return ""
	}
	return fault
}

func isDecodeError(message string) bool {
	return slices.ContainsFunc(decodeErrors, func(m string) bool { return strings.Contains(message, m) })
}

const backupReason = "decoder switched to its backup file"

// backupEvent keeps the newest backup event, so a replayed older record
// cannot undo a newer start, stop or decoder start. Events are ordered by
// CLOCK_MONOTONIC, which no wall-clock step moves. On a tie the later one in
// journal order wins.
func (s *State) backupEvent(at float64, playing bool) {
	if at >= s.BackupAt {
		s.BackupAt, s.Backup = at, playing
	}
}

func (e *Engine) records(s *State, p *Probe, now time.Time) {
	if p.Active != "unknown" && p.ActiveEnterMonotonic > s.BackupAt {
		// A decoder start ends a backup file logged before it. A journal record
		// wins a tie, so polling an unchanged activation keeps its state.
		s.BackupAt, s.Backup = p.ActiveEnterMonotonic, false
	}
	decoding := false
	for i := range p.Records {
		record := &p.Records[i]
		thisBoot := record.Boot == p.Boot
		// Like explicit faults, decode errors are impact once two consecutive
		// polls of this boot have them. A gap re-read repeats records already
		// counted.
		if !decoding && !p.Gap && thisBoot && isDecodeError(record.Message) {
			decoding = true
			if s.DecodeErrors {
				e.journalImpact(s, record, now, "decoder reported decode errors or packet overflow", true, true)
			}
		}
		e.record(s, record, now, thisBoot)
	}
	s.DecodeErrors = decoding
	if s.Backup && p.CaughtUp {
		// The backup file plays without further impact records; it is impact
		// until it stops. A backlog may still hold its stop.
		e.impact(s, now, "warning", backupReason, false)
	}
}

func (e *Engine) record(s *State, record *Record, now time.Time, thisBoot bool) {
	started := strings.Contains(record.Message, "Started backup file player")
	if started || strings.Contains(record.Message, "Stopped backup file player") {
		// A record from an earlier boot predates this boot's decoder start.
		if thisBoot {
			s.backupEvent(record.Monotonic, started)
		}
		// The stop is impact too, so the clean interval starts after it.
		e.journalImpact(s, record, now, backupReason, false, thisBoot)
	}
	starvation := strings.Contains(record.Message, "Buffer empty")
	impact := starvation
	// The literal check skips the regexp for the bulk of fault-burst lines.
	if strings.Contains(record.Message, "samples silence played") {
		if match := silenceSamples.FindStringSubmatch(record.Message); len(match) == 2 {
			n, err := strconv.ParseUint(match[1], 10, 64)
			impact = impact || (err == nil && n > 0)
		}
	}
	if impact {
		e.journalImpact(s, record, now, "decoder reported buffer starvation or inserted silence", starvation, thisBoot)
	}
}

// journalImpact applies impact logged at record. Counted impact escalates to
// critical at critical_count within critical_window_seconds.
func (e *Engine) journalImpact(s *State, record *Record, now time.Time, reason string, counted, thisBoot bool) {
	eventTime := time.UnixMicro(record.TimeUS)
	// A record from before this process started watching, or from an earlier
	// boot whatever its wall time, is backfill: it says what happened, not
	// that an outage is live. A record logged while watching is live even if
	// a backlog delays reading it.
	historical := !thisBoot || eventTime.Before(e.Started) || eventTime.After(now.Add(2*time.Second))
	e.impact(s, eventTime, "warning", reason, historical)
	if s.Incident.Records == 0 {
		s.Incident.FirstJournalCursor = record.Cursor
	}
	s.Incident.Records++
	if counted {
		s.Recent = slices.DeleteFunc(e.inWindow(s.Recent, eventTime), func(t time.Time) bool { return t.After(eventTime) })
		// A gap re-read returns records already seen; count each one once.
		if !slices.ContainsFunc(s.Recent, eventTime.Equal) {
			s.Recent = append(s.Recent, eventTime)
		}
		if len(s.Recent) >= e.Config.CriticalCount {
			e.impact(s, eventTime, "critical", fmt.Sprintf("decoder reported buffer starvation or decode errors %d times within %s", len(s.Recent), seconds(e.Config.CriticalWindowSecs)), historical)
		}
		if len(s.Recent) > e.Config.CriticalCount {
			s.Recent = s.Recent[len(s.Recent)-e.Config.CriticalCount:]
		}
	}
}

// inWindow drops times older than critical_window_seconds before end.
func (e *Engine) inWindow(times []time.Time, end time.Time) []time.Time {
	cutoff := end.Add(-seconds(e.Config.CriticalWindowSecs))
	return slices.DeleteFunc(times, func(t time.Time) bool { return t.Before(cutoff) })
}

func (e *Engine) impact(s *State, when time.Time, severity, reason string, historical bool) {
	if s.Incident.ID == 0 {
		s.Incident = Incident{ID: s.nextID(), Opened: when, Severity: severity, Reason: reason, Historical: historical}
	}
	if severity == "critical" {
		s.Incident.Severity = severity
		s.Incident.Reason = reason
	}
	if !historical {
		s.Incident.Historical = false
	}
	if when.After(s.Incident.LastImpact) {
		s.Incident.LastImpact = when
	}
	s.Incident.CleanSince = time.Time{}
}

func (e *Engine) notice(s *State, caughtUp bool, now time.Time) error {
	i := &s.Incident
	if i.ID == 0 || (!caughtUp && i.Historical) {
		return nil
	}
	changed := i.LastNotice.IsZero() || i.NoticedSeverity != i.Severity || i.NoticedHistorical != i.Historical || (i.NoticedRestarts == 0 && i.Restarts > 0)
	reminder := s.observing() && now.Sub(i.LastNotice) >= seconds(e.Config.ReminderSeconds)
	if !changed && (!reminder || slices.ContainsFunc(s.Outbox, func(m Mail) bool { return m.IncidentID == i.ID })) {
		return nil
	}
	label := strings.ToUpper(i.Severity)
	if i.Historical {
		label = "RETROSPECTIVE " + label
	}
	if !changed {
		label = "REMINDER " + label
	}
	body := fmt.Sprintf("Incident %d\nReason: %s\nFirst impact: %s\nLast impact: %s\nImpact log records: %d (not independent physical dropouts)\nSeverity: %s\n", i.ID, i.Reason, i.Opened.Format(time.RFC3339), i.LastImpact.Format(time.RFC3339), i.Records, i.Severity)
	if i.Restarts > 0 {
		body += fmt.Sprintf("Decoder restarts or stops: %d\n", i.Restarts)
	}
	if i.FirstJournalCursor != "" {
		body += "Export journal records:\njournalctl -u micrompx.service --cursor='" + strings.ReplaceAll(i.FirstJournalCursor, "'", "'\\''") + "'\n"
	}
	if err := e.enqueue(s, now, "["+label+"] MicroMPX decoder incident", body, i.ID); err != nil {
		return err
	}
	i.LastNotice, i.NoticedSeverity, i.NoticedHistorical, i.NoticedRestarts = now, i.Severity, i.Historical, i.Restarts
	return nil
}
