package decodermonitor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// rejectingSender returns a real Graph sender whose token or sendMail request
// answers status while *reject is set. Accepted mail must carry wantSubject;
// *accepted counts it.
func rejectingSender(t *testing.T, endpoint string, status int, reject *bool, accepted *int, wantSubject ...string) *graphSender {
	t.Helper()
	config := testEmail()
	client := newGraphSender(&config)
	client.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.String() == client.tokenURL {
			if *reject && endpoint == "token" {
				return mailResponse(status, "sensitive upstream diagnostic"), nil
			}
			return mailResponse(200, `{"access_token":"fixture-token","token_type":"Bearer","expires_in":3600}`), nil
		}
		if *reject {
			return mailResponse(status, "sensitive upstream diagnostic"), nil
		}
		var payload struct {
			Message graphMessage `json:"message"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Fatal(err)
		}
		if *accepted >= len(wantSubject) || payload.Message.Subject != wantSubject[*accepted] {
			t.Fatalf("unexpected accepted mail: %q", payload.Message.Subject)
		}
		*accepted++
		return mailResponse(http.StatusAccepted, ""), nil
	})
	return client
}

func TestMessageRejectionDeadLettersAndRestart(t *testing.T) {
	for _, status := range []int{400, 404} {
		t.Run(fmt.Sprintf("sendMail/%d", status), func(t *testing.T) {
			t.Parallel()
			cfg, store := testStore(t)
			cfg.SendMail = true
			at := time.Now()
			mail := Mail{ID: 1, Subject: "rejected", Body: "incident details", IncidentID: 7, Created: at}
			if err := store.Update(func(s *State) error {
				s.Outbox = []Mail{mail, {ID: 2, Subject: "next", Created: at}}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			reject, accepted := true, 0
			runner := Runner{Config: cfg, Store: store, Sender: rejectingSender(t, "sendMail", status, &reject, &accepted, "next")}
			at = rejectUntilDeadLetter(t, &runner, at)
			restartMailRunner(t, &runner)
			checkDeadLetter(t, &runner, &mail, status, at)
			reject = false
			if err := runner.deliver(t.Context(), at); err != nil {
				t.Fatal(err)
			}
			if !runner.ready(at) || accepted != 1 {
				t.Fatal("next mail was not accepted after the dead letter")
			}
			restartMailRunner(t, &runner)
			s, err := runner.Store.Snapshot()
			if err != nil || len(s.Outbox) != 0 || len(s.DeadLetters) != 1 {
				t.Fatalf("acceptance not durable: %+v %v", s, err)
			}
		})
	}
}

// A sender-wide rejection would reject every later mail too: the mail stays at
// the head of the queue and the stuck queue withholds the heartbeat.
func TestSenderWideMailRejectionRetriesAtHead(t *testing.T) {
	for _, tc := range []struct {
		endpoint string
		status   int
	}{
		{"token", 400}, {"token", 401}, {"token", 403}, {"token", 404},
		{"sendMail", 401}, {"sendMail", 403},
	} {
		t.Run(fmt.Sprintf("%s/%d", tc.endpoint, tc.status), func(t *testing.T) {
			t.Parallel()
			cfg, store := testStore(t)
			cfg.SendMail = true
			at := time.Now()
			created := at
			if err := store.Update(func(s *State) error {
				s.Outbox = []Mail{{ID: 1, Subject: "first", Created: at}, {ID: 2, Subject: "next", Created: at}}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			reject, accepted := true, 0
			r := Runner{Config: cfg, Store: store, Sender: rejectingSender(t, tc.endpoint, tc.status, &reject, &accepted, "[DELAYED] first", "[DELAYED] next")}
			for attempt := 1; attempt <= 2*maxMailAttempts; attempt++ {
				if err := r.deliver(t.Context(), at); err != nil {
					t.Fatal(err)
				}
				s, err := r.Store.Snapshot()
				if err != nil || len(s.Outbox) != 2 || s.Outbox[0].ID != 1 || s.Outbox[0].Attempts != attempt || len(s.DeadLetters) != 0 {
					t.Fatalf("mail dead-lettered or reordered on attempt %d: %+v %v", attempt, s, err)
				}
				at = s.Outbox[0].NextAttempt
				if attempt == maxMailAttempts {
					restartMailRunner(t, &r)
				}
			}
			if err := r.Store.Update(func(s *State) error { s.LastObserved = at; return nil }); err != nil {
				t.Fatal(err)
			}
			if at.Sub(created) < 5*time.Minute || r.ready(at) {
				t.Fatalf("stuck queue did not withhold the heartbeat (queued for %v)", at.Sub(created))
			}
			reject = false
			for range 2 {
				if err := r.deliver(t.Context(), at); err != nil {
					t.Fatal(err)
				}
			}
			if s, err := r.Store.Snapshot(); err != nil || len(s.Outbox) != 0 || accepted != 2 || !r.ready(at) {
				t.Fatalf("queue did not drain after the fix: %+v %v", s, err)
			}
		})
	}
}

func restartMailRunner(t *testing.T, r *Runner) {
	t.Helper()
	r.Store = reopenStore(t, &r.Config, r.Store)
}

// rejectUntilDeadLetter lets the first queued mail fail maxMailAttempts times,
// with a restart before the last attempt, and returns the time of that attempt.
func rejectUntilDeadLetter(t *testing.T, r *Runner, at time.Time) time.Time {
	t.Helper()
	for attempt := 1; attempt <= maxMailAttempts; attempt++ {
		if err := r.deliver(t.Context(), at); err != nil {
			t.Fatal(err)
		}
		s, err := r.Store.Snapshot()
		if err != nil {
			t.Fatal(err)
		}
		if attempt < maxMailAttempts {
			if len(s.Outbox) != 2 || s.Outbox[0].Attempts != attempt || len(s.DeadLetters) != 0 {
				t.Fatalf("premature dead letter on attempt %d: %+v", attempt, s)
			}
			at = s.Outbox[0].NextAttempt
		}
		if attempt == maxMailAttempts-1 {
			restartMailRunner(t, r) // The retry count must survive a restart too.
		}
	}
	return at
}

func checkDeadLetter(t *testing.T, r *Runner, mail *Mail, status int, at time.Time) {
	t.Helper()
	s, err := r.Store.Snapshot()
	if err != nil || len(s.Outbox) != 1 || s.Outbox[0].ID != 2 || len(s.DeadLetters) != 1 {
		t.Fatalf("dead letter or next mail lost on restart: %+v %v", s, err)
	}
	d := s.DeadLetters[0]
	if d.ID != mail.ID || d.Subject != mail.Subject || d.Body != mail.Body || d.IncidentID != mail.IncidentID ||
		d.Attempts != maxMailAttempts || d.Status != status || !d.Created.Equal(mail.Created) || !d.Failed.Equal(at) {
		t.Fatalf("incomplete dead letter: %+v", d)
	}
	// A restart requires fresh observations before any heartbeat.
	if err := r.Store.Update(func(s *State) error { s.LastObserved = at; return nil }); err != nil {
		t.Fatal(err)
	}
	if !r.ready(at) {
		t.Fatalf("heartbeat withheld after HTTP %d dead letter", status)
	}
}

func TestTransientMailFailuresNeverDeadLetter(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"408", &deliveryError{status: 408}},
		{"429", &deliveryError{status: 429}},
		{"500", &deliveryError{status: 500}},
		{"503", &deliveryError{status: 503}},
		{"transport", errors.New("M365 request failed")},
		{"timeout", context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg, store := testStore(t)
			cfg.SendMail = true
			at := time.Now()
			if err := store.Update(func(s *State) error {
				s.Outbox = []Mail{{ID: 1, Created: at}, {ID: 2, Created: at}}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			sender := &fakeSender{err: tc.err}
			r := Runner{Config: cfg, Store: store, Sender: sender}
			for attempt := 1; attempt <= 20; attempt++ {
				if err := r.deliver(t.Context(), at); err != nil {
					t.Fatal(err)
				}
				s, err := store.Snapshot()
				if err != nil || len(s.Outbox) != 2 || s.Outbox[0].ID != 1 || s.Outbox[0].Attempts != attempt ||
					len(s.DeadLetters) != 0 || sender.calls != attempt {
					t.Fatalf("transient failure discarded mail on attempt %d: %+v %v", attempt, s, err)
				}
				at = s.Outbox[0].NextAttempt
			}
		})
	}
}

func TestMailDeadLetterUsesLatestFailure(t *testing.T) {
	t.Parallel()
	cfg, store := testStore(t)
	cfg.SendMail = true
	at := time.Now()
	if err := store.Update(func(s *State) error {
		s.Outbox = []Mail{{ID: 1, Attempts: 4, Created: at}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	sender := &fakeSender{err: &deliveryError{status: 503}}
	r := Runner{Config: cfg, Store: store, Sender: sender}
	if err := r.deliver(t.Context(), at); err != nil {
		t.Fatal(err)
	}
	s, err := store.Snapshot()
	if err != nil || len(s.Outbox) != 1 || s.Outbox[0].Attempts != 5 || len(s.DeadLetters) != 0 {
		t.Fatalf("latest transient failure dead-lettered: %+v %v", s, err)
	}
	sender.err = fmt.Errorf("send: %w", &deliveryError{status: 404})
	if err := r.deliver(t.Context(), s.Outbox[0].NextAttempt); err != nil {
		t.Fatal(err)
	}
	s, err = store.Snapshot()
	if err != nil || len(s.Outbox) != 0 || len(s.DeadLetters) != 1 || s.DeadLetters[0].Attempts != 6 {
		t.Fatalf("latest permanent failure after threshold not dead-lettered: %+v %v", s, err)
	}
}

func TestDeadLetterBoundAndSnapshotIsolation(t *testing.T) {
	t.Parallel()
	cfg, store := testStore(t)
	cfg.SendMail = true
	at := time.Now()
	if err := store.Update(func(s *State) error {
		for i := range 34 {
			s.Outbox = append(s.Outbox, Mail{ID: uint64(i + 1), Attempts: 4, Created: at})
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	r := Runner{Config: cfg, Store: store, Sender: &fakeSender{err: &deliveryError{status: 400}}}
	for range 34 {
		if err := r.deliver(t.Context(), at); err != nil {
			t.Fatal(err)
		}
	}
	s, err := store.Snapshot()
	if err != nil || len(s.Outbox) != 0 || len(s.DeadLetters) != 32 {
		t.Fatalf("dead-letter bound not applied: %+v %v", s, err)
	}
	for i, d := range s.DeadLetters {
		if d.ID != uint64(i+3) {
			t.Fatalf("oldest dead letters were not dropped: %+v", s.DeadLetters)
		}
	}
	s.DeadLetters[0].Subject = "outside mutation"
	sentinel := errors.New("abort")
	if err := store.Update(func(s *State) error {
		s.DeadLetters[0].Attempts = 99
		return sentinel
	}); !errors.Is(err, sentinel) {
		t.Fatal(err)
	}
	s, err = store.Snapshot()
	if err != nil || s.DeadLetters[0].Subject != "" || s.DeadLetters[0].Attempts != 5 {
		t.Fatalf("dead letters mutated outside a commit: %+v %v", s.DeadLetters, err)
	}
}

// Not parallel: it captures the process-wide default logger.
func TestDeadLetterLogRequiresCommit(t *testing.T) {
	logs := captureLogs(t)
	cfg, store := testStore(t)
	cfg.SendMail = true
	at := time.Now()
	if err := store.Update(func(s *State) error {
		s.Outbox = []Mail{{ID: 7, Subject: "rejected", Attempts: 4, Created: at}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// A nonempty transaction directory makes atomicWrite fail before rename.
	path := filepath.Join(cfg.StateDir, transactionName)
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(path, "keep"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	r := Runner{Config: cfg, Store: store, Sender: &fakeSender{err: &deliveryError{status: 404}}}
	if err := r.deliver(t.Context(), at); err == nil {
		t.Fatal("failed dead-letter commit was acknowledged")
	}
	if strings.Contains(logs.String(), "dead-lettered") {
		t.Fatal("uncommitted dead letter was logged")
	}
	s, err := store.Snapshot()
	if err != nil || len(s.Outbox) != 1 || s.Outbox[0].Attempts != 4 || len(s.DeadLetters) != 0 {
		t.Fatalf("failed dead-letter commit lost mail: %+v %v", s, err)
	}
	if err := os.RemoveAll(path); err != nil {
		t.Fatal(err)
	}
	if err := r.deliver(t.Context(), at); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logs.String(), `level=ERROR msg="watchdog M365 mail dead-lettered" notification_id=7 subject=rejected status=404 attempts=5`) {
		t.Fatalf("missing dead-letter error log: %s", logs.String())
	}
}

func TestStoreRejectsOversizedDeadLetters(t *testing.T) {
	t.Parallel()
	cfg, store := testStore(t)
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(State{Version: 1, DeadLetters: make([]DeadLetter, 33)})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfg.StateDir, "state.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	if reopened, err := OpenStore(&cfg); err == nil {
		_ = reopened.Close()
		t.Fatal("oversized dead-letter history accepted")
	}
}

// State written before the credential latch was removed still loads, and the
// old flag no longer withholds the heartbeat.
func TestStoreLoadsStateWithRemovedCredentialFlag(t *testing.T) {
	t.Parallel()
	cfg, store := testStore(t)
	data := []byte(`{"version":1,"recent":[],"incident":{},"unknown_noticed":false,"next_id":3,"outbox":[],"mail_credential_failed":true}`)
	if err := os.WriteFile(filepath.Join(cfg.StateDir, "state.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	store = reopenStore(t, &cfg, store)
	at := time.Now()
	if err := store.Update(func(s *State) error { s.LastObserved = at; return nil }); err != nil {
		t.Fatal(err)
	}
	r := Runner{Config: cfg, Store: store}
	if s, err := store.Snapshot(); err != nil || s.NextID != 3 || !r.ready(at) {
		t.Fatalf("old state not usable: %+v %v", s, err)
	}
}
