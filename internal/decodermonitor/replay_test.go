package decodermonitor

import (
	"archive/zip"
	"bufio"
	"io/fs"
	"os"
	"strings"
	"testing"
	"time"
)

// replay is what an engine mailed while replaying a journal, with the time
// of the last warning, the first critical notice and the last recovery.
type replay struct {
	starvations, incidents, warnings, criticals, recoveries int
	warning, critical, recovery                             string
}

// The fixture holds the BoZ journal of 2026-10-19 (#23) from 07:40 through the
// first critical alert, with only the timestamp and MESSAGE of each line.
// MICROMPX_EVIDENCE_ZIP adds the full journals of the reviewed evidence ZIP.
// The replay is offline: no network, audio device or mail sender takes part.
func TestIncidentReplay(t *testing.T) {
	replayJournal(t, os.DirFS("."), "testdata/boz-2026-10-19.log", 8*time.Hour+16*time.Minute, &replay{13, 1, 1, 1, 0, "07:58:30", "08:15:10", ""})
	if path := os.Getenv("MICROMPX_EVIDENCE_ZIP"); path != "" {
		archive, err := zip.OpenReader(path)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = archive.Close() }()
		end := 10*time.Hour + 45*time.Minute
		replayJournal(t, archive, "boz/journal.log", end, &replay{1433, 1, 1, 8, 1, "07:58:30", "08:15:10", "10:09:20"})
		replayJournal(t, archive, "oudenbosch/journal.log", end, &replay{})
	}
}

// replayJournal polls a fresh engine every 10 s from midnight until end after
// midnight, each poll carrying the journal records logged since the last.
func replayJournal(t *testing.T, fsys fs.FS, name string, end time.Duration, want *replay) {
	t.Run(name, func(t *testing.T) {
		file, err := fsys.Open(name)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = file.Close() }()
		var records []Record
		var got replay
		scanner := bufio.NewScanner(file)
		for scanner.Scan() {
			stamp, message, ok := strings.Cut(scanner.Text(), " ")
			if !ok {
				t.Fatal("unexpected journal format")
			}
			at, err := time.Parse("2006-01-02T15:04:05.999999-0700", stamp)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(message, "Buffer empty") {
				got.starvations++
			}
			records = append(records, Record{TimeUS: at.UnixMicro(), Message: message, Cursor: stamp, Key: stamp})
		}
		if err := scanner.Err(); err != nil {
			t.Fatal(err)
		}
		e, state := testEngine()
		start := time.Date(2026, 10, 19, 0, 0, 0, 0, time.FixedZone("CEST", 2*3600))
		incidents, index := map[uint64]bool{}, 0
		for poll, at := uint64(0), start; !at.After(start.Add(end)); poll, at = poll+1, at.Add(10*time.Second) {
			p := healthyProbe(at, poll*1920000)
			for index < len(records) && records[index].TimeUS <= at.UnixMicro() {
				p.Records = append(p.Records, records[index])
				index++
			}
			advance(t, &e, &state, p, at)
			for _, mail := range state.Outbox {
				if mail.IncidentID != 0 {
					incidents[mail.IncidentID] = true
				}
				switch {
				case strings.Contains(mail.Subject, "[WARNING]"):
					got.warnings++
					got.warning = at.Format(time.TimeOnly)
				case strings.Contains(mail.Subject, "CRITICAL]"):
					got.criticals++
					if got.critical == "" {
						got.critical = at.Format(time.TimeOnly)
					}
				case strings.Contains(mail.Subject, "[RECOVERY]"):
					got.recoveries++
					got.recovery = at.Format(time.TimeOnly)
				}
			}
			state.Outbox = nil // Simulate instant delivery: no mail is sent, reminders stay enabled.
		}
		got.incidents = len(incidents)
		if got != *want {
			t.Fatalf("replay = %+v, want %+v", got, want)
		}
	})
}
