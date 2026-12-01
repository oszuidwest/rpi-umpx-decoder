package main

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
)

func journalOK(context.Context) error { return nil }

func TestCLIHelpAndUsage(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want int
	}{
		{"help", []string{"-help"}, 0}, {"unknown_flag", []string{"-restart"}, 2}, {"unexpected_argument", []string{"start"}, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var output, diagnostics bytes.Buffer
			if got := run(t.Context(), tc.args, &output, &diagnostics, journalOK); got != tc.want {
				t.Fatalf("exit=%d, want=%d: %s", got, tc.want, diagnostics.String())
			}
		})
	}
}

type countingTransport struct{ requests atomic.Int32 }

func (c *countingTransport) RoundTrip(*http.Request) (*http.Response, error) {
	c.requests.Add(1)
	return nil, errors.New("check mode must stay offline")
}

// Check mode builds a real Graph sender with mail enabled and a heartbeat URL,
// so any token, sendMail or heartbeat request shows up on the default transport.
// Not parallel: it swaps http.DefaultTransport.
func TestCLICheckHasNoStateOrMailSideEffects(t *testing.T) {
	transport := &countingTransport{}
	previous := http.DefaultTransport
	http.DefaultTransport = transport
	t.Cleanup(func() { http.DefaultTransport = previous })
	dir := t.TempDir()
	email := filepath.Join(dir, "email.json")
	credentials := `{"tenant_id":"00000000-0000-0000-0000-000000000001","client_id":"00000000-0000-0000-0000-000000000002",` +
		`"client_secret":"fixture-not-a-real-secret","from_address":"sender@example.invalid","recipients":"one@example.invalid"}`
	if err := os.WriteFile(email, []byte(credentials), 0o600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "config.json")
	data := `{"site":"Test transmitter", "state_dir":"` + filepath.ToSlash(filepath.Join(dir, "state")) + `",` +
		`"send_mail":true, "email_file":"` + filepath.ToSlash(email) + `", "heartbeat_url":"https://heartbeat.example.invalid"}`
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	var output, diagnostics bytes.Buffer
	if code := run(t.Context(), []string{"-config", path, "-check"}, &output, &diagnostics, journalOK); code != 0 {
		t.Fatalf("exit=%d: %s", code, diagnostics.String())
	}
	output.Reset()
	noJournal := func(context.Context) error { return errors.New("no journal for the current boot") }
	if code := run(t.Context(), []string{"-config", path, "-check"}, &output, &diagnostics, noJournal); code != 1 ||
		output.Len() != 0 || !bytes.Contains(diagnostics.Bytes(), []byte("no journal for the current boot")) {
		t.Fatalf("check passed without a journal for the current boot: exit=%d output=%q", code, output.String())
	}
	if _, err := os.Stat(filepath.Join(dir, "state")); !os.IsNotExist(err) {
		t.Fatal("check mode touched state")
	}
	if n := transport.requests.Load(); n != 0 {
		t.Fatalf("check mode made %d HTTP requests", n)
	}
}
