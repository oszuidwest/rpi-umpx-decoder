package decodermonitor

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"
)

func testStore(t *testing.T) (Config, *Store) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("local watchdog storage runs on Linux")
	}
	cfg := DefaultConfig()
	cfg.Site = "Test"
	cfg.StateDir = filepath.Join(t.TempDir(), "state")
	s, err := OpenStore(&cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return cfg, s
}

// reopenStore closes s and opens the same state again, as a restart would.
func reopenStore(t *testing.T, cfg *Config, s *Store) *Store {
	t.Helper()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenStore(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	return reopened
}

func TestStoreAtomicStateAndRestart(t *testing.T) {
	t.Parallel()
	cfg, store := testStore(t)
	if second, err := OpenStore(&cfg); err == nil {
		_ = second.Close()
		t.Fatal("two watchdogs own the same state")
	}
	at := time.Now()
	if err := store.Update(func(s *State) error {
		s.Bookmark = Bookmark{Cursor: "saved", Key: "proof"}
		s.Incident = Incident{ID: 1, Severity: "critical"}
		s.Outbox = []Mail{{ID: 2, Subject: "pending", Created: at}}
		s.NextID = 100
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.Update(func(_ *State) error { return nil }); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(cfg.StateDir, "state.json")
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("non-private state: %s %v", path, err)
	}
	s, err := reopenStore(t, &cfg, store).Snapshot()
	if err != nil || s.Bookmark.Cursor != "saved" || s.Incident.Severity != "critical" || len(s.Outbox) != 1 {
		t.Fatalf("state lost on restart: %+v %v", s, err)
	}
}

func TestStoreFailedTransitionDoesNotAdvanceCursor(t *testing.T) {
	t.Parallel()
	cfg, store := testStore(t)
	if err := store.Update(func(s *State) error { s.Bookmark.Cursor = "old"; return nil }); err != nil {
		t.Fatal(err)
	}
	sentinel := errors.New("do not commit")
	err := store.Update(func(s *State) error { s.Bookmark.Cursor = "new"; return sentinel })
	if !errors.Is(err, sentinel) {
		t.Fatal(err)
	}
	state, err := store.Snapshot()
	if err != nil || state.Bookmark.Cursor != "old" {
		t.Fatalf("failed transition committed: %+v %v", state, err)
	}
	if state, err := reopenStore(t, &cfg, store).Snapshot(); err != nil || state.Bookmark.Cursor != "old" {
		t.Fatalf("failed transition advanced the cursor on disk: %+v %v", state.Bookmark, err)
	}
}

func TestStoreReplacesInterruptedTransaction(t *testing.T) {
	t.Parallel()
	cfg, store := testStore(t)
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	transaction := filepath.Join(cfg.StateDir, transactionName)
	leftover := `{"interrupted":"` + strings.Repeat("x", 8192) + `"}`
	if err := os.WriteFile(transaction, []byte(leftover), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(transaction, 0o644); err != nil { //nolint:gosec // Deliberately public leftover must not leak its mode.
		t.Fatal(err)
	}
	reopened, err := OpenStore(&cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	if err := reopened.Update(func(s *State) error { s.Bookmark.Cursor = "next"; return nil }); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(cfg.StateDir, "state.json")
	data, err := os.ReadFile(path) //nolint:gosec // Fixed path inside this test's temporary state directory.
	if err != nil || !json.Valid(data) || strings.Contains(string(data), "interrupted") {
		t.Fatalf("state was not replaced cleanly: %v", err)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("state inherited the leftover mode: %v", err)
	}
	if _, err := os.Lstat(transaction); !os.IsNotExist(err) {
		t.Fatalf("interrupted transaction left behind: %v", err)
	}
}

func TestStoreSkipsUnchangedStateAndKeepsBaselineInMemory(t *testing.T) {
	t.Parallel()
	cfg, store := testStore(t)
	at := time.Now()
	path := filepath.Join(cfg.StateDir, "state.json")
	for range 2 {
		if err := store.Update(func(s *State) error { s.Bookmark.Cursor = "saved"; return nil }); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := store.Update(func(s *State) error {
		s.LastObserved, s.Stalled, s.LastPCM.Applied = at, 1, 42
		s.NotHealthySince = at
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("state rewritten although no durable field changed")
	}
	s, err := store.Snapshot()
	if err != nil || !s.LastObserved.Equal(at) || s.Stalled != 1 || s.LastPCM.Applied != 42 || !s.NotHealthySince.Equal(at) {
		t.Fatalf("in-memory baseline lost: %+v %v", s, err)
	}
	if err := store.Update(func(s *State) error { s.Bookmark.Cursor = "moved"; return nil }); err != nil {
		t.Fatal(err)
	}
	s, err = reopenStore(t, &cfg, store).Snapshot()
	if err != nil || s.Bookmark.Cursor != "moved" || !s.LastObserved.IsZero() || s.Stalled != 0 || s.LastPCM.Applied != 0 || !s.NotHealthySince.IsZero() {
		t.Fatalf("restart did not start from a fresh baseline: %+v %v", s, err)
	}
}

func TestStoreCorruptionAndSymlinkFailClosed(t *testing.T) {
	t.Parallel()
	cfg, store := testStore(t)
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfg.StateDir, "state.json"), []byte(`{"version":99}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if s, err := OpenStore(&cfg); err == nil {
		_ = s.Close()
		t.Fatal("corrupt state silently discarded")
	}
	if err := os.Remove(filepath.Join(cfg.StateDir, "state.json")); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "outside.json")
	if err := os.WriteFile(outside, []byte(`{"version":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(cfg.StateDir, "state.json")); err != nil {
		t.Fatal(err)
	}
	if s, err := OpenStore(&cfg); err == nil {
		_ = s.Close()
		t.Fatal("state symlink escaped root")
	}
}

func TestStoreRewritesAfterAmbiguousCommit(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("root bypasses the directory permissions that make the sync fail")
	}
	cfg, store := testStore(t)
	if err := store.Update(func(s *State) error { s.Bookmark.Cursor = "before"; return nil }); err != nil {
		t.Fatal(err)
	}
	// Write and search permission allow the rename; without read permission
	// the directory cannot be opened for its sync.
	if err := os.Chmod(cfg.StateDir, 0o300); err != nil { //nolint:gosec // Owner-only directory without read permission.
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(cfg.StateDir, 0o700) }) //nolint:gosec // Restores the private state directory mode.
	change := func(s *State) error { s.Bookmark.Cursor = "renamed"; return nil }
	for range 2 {
		if err := store.Update(change); err == nil {
			t.Fatal("unsynced state was acknowledged as committed")
		}
	}
	if err := os.Chmod(cfg.StateDir, 0o700); err != nil { //nolint:gosec // Restores the private state directory mode.
		t.Fatal(err)
	}
	// The rename happened, so memory must follow disk rather than the old cache.
	if err := store.Update(func(*State) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if s, err := store.Snapshot(); err != nil || s.Bookmark.Cursor != "renamed" {
		t.Fatalf("memory diverged from the ambiguous commit: %+v %v", s.Bookmark, err)
	}
}

func TestIncidentFirstJournalCursorPersistsAndAppearsInNotice(t *testing.T) {
	for _, tc := range []struct {
		name, cursor, hint string
		kernelFirst        bool
	}{
		{"journal", "s=first;i=1", "journalctl -u micrompx.service --cursor='s=first;i=1'", false},
		{"quoted_cursor", "s=first'entry", "journalctl -u micrompx.service --cursor='s=first'\\''entry'", false},
		{"kernel_then_journal", "s=first;i=1", "journalctl -u micrompx.service --cursor='s=first;i=1'", true},
		{"kernel_only", "", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg, store := testStore(t)
			e := Engine{Config: cfg}
			at := time.Now().UTC()
			step := func(store *Store, p *Probe, now time.Time) {
				t.Helper()
				if err := store.Update(func(s *State) error { return e.Step(s, p, now) }); err != nil {
					t.Fatal(err)
				}
			}
			// Kernel faults use two consecutive polls, so the scenarios also hold
			// where explicit faults must be confirmed before an incident opens.
			if tc.kernelFirst {
				for i := range 2 {
					now := at.Add(time.Duration(i-1) * 10 * time.Second)
					p := healthyProbe(now, 0)
					p.PCM.State = "XRUN"
					step(store, p, now)
				}
				s, err := store.Snapshot()
				if err != nil {
					t.Fatal(err)
				}
				checkIncidentCursorNotice(t, &s, "", "")
			}
			if tc.cursor != "" {
				now := at.Add(10 * time.Second)
				p := healthyProbe(now, 1920000)
				first, second := impactRecord(now), impactRecord(now.Add(time.Second))
				first.Cursor, second.Cursor = tc.cursor, "s=second"
				p.Records = []Record{{Cursor: "unrelated", Message: "Buffer filling"}, first, second}
				step(store, p, now)
				if !tc.kernelFirst {
					s, err := store.Snapshot()
					if err != nil {
						t.Fatal(err)
					}
					checkIncidentCursorNotice(t, &s, tc.cursor, tc.hint)
				}
			}
			reopened := reopenStore(t, &cfg, store)
			s, err := reopened.Snapshot()
			if err != nil || s.Incident.FirstJournalCursor != tc.cursor {
				t.Fatalf("first journal impact cursor lost or overwritten: %+v %v", s.Incident, err)
			}
			// Simulate delivered mail, then request an escalation or reminder.
			if err := reopened.Update(func(s *State) error { s.Outbox = nil; return nil }); err != nil {
				t.Fatal(err)
			}
			for i := range 2 {
				now := at.Add(seconds(cfg.ReminderSeconds) + time.Minute + time.Duration(i)*10*time.Second)
				p := healthyProbe(now, 2*1920000)
				p.PCM.State = "XRUN"
				if tc.cursor != "" {
					p.Records = []Record{impactRecord(now)}
				}
				step(reopened, p, now)
			}
			s, err = reopened.Snapshot()
			if err != nil {
				t.Fatal(err)
			}
			checkIncidentCursorNotice(t, &s, tc.cursor, tc.hint)
		})
	}
}

func checkIncidentCursorNotice(t *testing.T, s *State, cursor, hint string) {
	t.Helper()
	if s.Incident.FirstJournalCursor != cursor || len(s.Outbox) != 1 {
		t.Fatalf("wrong incident cursor or notice count: %+v", s)
	}
	body := s.Outbox[0].Body
	if hint == "" {
		if strings.Contains(body, "journalctl") || strings.Contains(body, "Export journal records") {
			t.Fatalf("kernel-only notice has a journal hint: %s", body)
		}
	} else if !strings.Contains(body, hint+"\n") {
		t.Fatalf("notice lacks the first impact's export command %q: %s", hint, body)
	}
}

// Every slice is cloned: neither a caller's snapshot nor a change that
// edits in place and is then refused (for example by a full outbox) may alter
// the committed state.
func TestStoreIsolatesCommittedSlices(t *testing.T) {
	at := time.Date(2026, 11, 29, 8, 0, 0, 0, time.UTC)
	later := at.Add(time.Hour)
	for _, tc := range []struct {
		name string
		edit func(*State)
	}{
		{"recent", func(s *State) { s.Recent[0] = later }},
		{"outbox", func(s *State) { s.Outbox[0].Attempts = 5 }},
		{"dead_letters", func(s *State) { s.DeadLetters[0].Attempts = 99 }},
		// Engine.observeService prunes restarts in place.
		{"restarts", func(s *State) { s.Restarts = append(s.Restarts[:0], later) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, store := testStore(t)
			seed := func(s *State) {
				s.NextID, s.Recent, s.Restarts = 2, []time.Time{at}, []time.Time{at}
				s.Outbox = []Mail{{ID: 1, Created: at}}
				s.DeadLetters = []DeadLetter{{Mail: Mail{ID: 2, Attempts: 5}, Status: 400, Failed: at}}
			}
			if err := store.Update(func(s *State) error { seed(s); return nil }); err != nil {
				t.Fatal(err)
			}
			snapshot, err := store.Snapshot()
			if err != nil {
				t.Fatal(err)
			}
			tc.edit(&snapshot)
			sentinel := errors.New("refused")
			if err := store.Update(func(s *State) error { tc.edit(s); return sentinel }); !errors.Is(err, sentinel) {
				t.Fatal(err)
			}
			want := State{Version: 1}
			seed(&want)
			if got, err := store.Snapshot(); err != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("committed state was altered outside a commit:\n got %+v\nwant %+v %v", got, want, err)
			}
		})
	}
}

// Real mail parked while send_mail is off and previews are each capped at
// maxOutbox, so a state holding both must still load.
func TestStoreLoadsParkedMailAndPreviews(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		mails int
		ok    bool
	}{{2 * maxOutbox, true}, {2*maxOutbox + 1, false}} {
		cfg, store := testStore(t)
		if err := store.Update(func(s *State) error {
			for i := range tc.mails {
				s.Outbox = append(s.Outbox, Mail{ID: uint64(i) + 1, Preview: i%2 == 0})
			}
			s.NextID = 2*maxOutbox + 1
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if err := store.Close(); err != nil {
			t.Fatal(err)
		}
		reopened, err := OpenStore(&cfg)
		if err == nil {
			_ = reopened.Close()
		}
		if (err == nil) != tc.ok {
			t.Fatalf("outbox of %d mails: load error %v, want ok=%v", tc.mails, err, tc.ok)
		}
	}
}

// A hand-edited state that would crash the mail worker or make delivery
// delete the wrong mail is refused like a corrupt file.
func TestStoreRejectsInconsistentState(t *testing.T) {
	for _, tc := range []struct {
		name, reason string
		change       func(*State)
	}{
		{"valid", "", func(*State) {}},
		{"negative_attempts", "mail 2 has negative attempts", func(s *State) { s.Outbox[0].Attempts = -3 }},
		{"negative_dead_letter_attempts", "mail 1 has negative attempts", func(s *State) { s.DeadLetters[0].Attempts = -1 }},
		{"duplicate_outbox_id", "outbox mail id 2 appears twice", func(s *State) { s.Outbox[1].ID = 2 }},
		{"next_id_below_mail", "next_id 2 is below mail id 3", func(s *State) { s.NextID = 2 }},
		{"next_id_below_dead_letter", "next_id 0 is below mail id 1", func(s *State) { s.NextID, s.Outbox, s.Incident = 0, nil, Incident{} }},
		{"next_id_below_incident", "next_id 3 is below incident id 4", func(s *State) { s.Incident.ID = 4 }},
		{"version", "unsupported version 2", func(s *State) { s.Version = 2 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg, store := testStore(t)
			if err := store.Close(); err != nil {
				t.Fatal(err)
			}
			s := State{Version: 1, NextID: 3, Incident: Incident{ID: 1},
				Outbox:      []Mail{{ID: 2}, {ID: 3}},
				DeadLetters: []DeadLetter{{Mail: Mail{ID: 1, Attempts: 5}, Status: 400}}}
			tc.change(&s)
			data, err := json.Marshal(s)
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(cfg.StateDir, "state.json")
			if err := os.WriteFile(path, data, 0o600); err != nil {
				t.Fatal(err)
			}
			reopened, err := OpenStore(&cfg)
			if err == nil {
				_ = reopened.Close()
			}
			if tc.reason == "" {
				if err != nil {
					t.Fatalf("consistent state refused: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatal("inconsistent state accepted")
			}
			for _, want := range []string{path, tc.reason, "move the file aside to start fresh"} {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("error %q does not name %q", err, want)
				}
			}
		})
	}
}

func TestStoreStrictRoundTrip(t *testing.T) {
	t.Parallel()
	cfg, store := testStore(t)
	at := time.Date(2026, 11, 29, 8, 0, 0, 123456789, time.UTC)
	want := State{
		Version:  1,
		Bookmark: Bookmark{Cursor: "s=1;i=2", Key: "proof"},
		Recent:   []time.Time{at, at.Add(time.Second)},
		Incident: Incident{ID: 1, Opened: at, LastImpact: at.Add(time.Second), LastNotice: at.Add(2 * time.Second),
			Severity: "critical", Reason: "reason", FirstJournalCursor: "s=1", Records: 3, Historical: true,
			NoticedSeverity: "warning", NoticedHistorical: true},
		UnknownNoticed: true,
		NextID:         3,
		Outbox:         []Mail{{ID: 2, Created: at, Subject: "s", Body: "b", Preview: true, Attempts: 1, NextAttempt: at.Add(time.Minute), IncidentID: 1}},
		DeadLetters:    []DeadLetter{{Mail: Mail{ID: 3, Created: at, Subject: "dead", Attempts: 5, NextAttempt: at}, Status: 400, Failed: at.Add(time.Hour)}},
	}
	if err := store.Update(func(s *State) error { *s = want; return nil }); err != nil {
		t.Fatal(err)
	}
	reopened := reopenStore(t, &cfg, store)
	got, err := reopened.Snapshot()
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("state changed across a reopen:\n got %+v\nwant %+v\n%v", got, want, err)
	}
	if err := reopened.Close(); err != nil {
		t.Fatal(err)
	}
	for _, content := range []string{
		`{"version":1,"next_id":0,"evidence":"x"}`,
		`{"version":1,"next_id":0,"dead_letters":[{"id":0,"status":400,"note":"x"}]}`,
		`{"version":1,"version":1}`,
		`{"Version":1}`,
	} {
		if err := os.WriteFile(filepath.Join(cfg.StateDir, "state.json"), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		reopened, err := OpenStore(&cfg)
		if err == nil {
			_ = reopened.Close()
			t.Fatalf("lenient state parse accepted %s", content)
		}
	}
}

func TestOpenStoreRequiresPrivateDirectory(t *testing.T) {
	t.Parallel()
	cfg, store := testStore(t)
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(cfg.StateDir, 0o755); err != nil { //nolint:gosec // Deliberately public directory must be refused.
		t.Fatal(err)
	}
	if reopened, err := OpenStore(&cfg); err == nil {
		_ = reopened.Close()
		t.Fatal("state directory readable by others accepted")
	}
}
