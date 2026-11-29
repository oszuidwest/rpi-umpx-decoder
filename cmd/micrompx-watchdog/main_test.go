package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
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

func TestCLICheckHasNoStateOrMailSideEffects(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	data := `{"site":"Test transmitter", "state_dir":"` + filepath.ToSlash(filepath.Join(dir, "state")) + `"}`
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
}
