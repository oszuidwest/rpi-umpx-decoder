//go:build linux || darwin

package decodermonitor

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// withinDeadline fails instead of hanging when fn blocks.
func withinDeadline(t *testing.T, fn func() error) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- fn() }()
	select {
	case err := <-done:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("open blocked on a FIFO without a writer")
		return nil
	}
}

func TestPrivateFilesRejectFIFOWithoutBlocking(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	config := filepath.Join(dir, "config.json")
	if err := syscall.Mkfifo(config, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := withinDeadline(t, func() error { _, err := LoadConfig(config); return err }); err == nil {
		t.Fatal("FIFO configuration accepted")
	}
	if _, err := LoadConfig(privateConfig(t, `{"site":"a"}`)); err != nil {
		t.Fatalf("regular 0600 configuration rejected: %v", err)
	}

	cfg := DefaultConfig()
	cfg.StateDir = filepath.Join(dir, "state")
	if err := os.Mkdir(cfg.StateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(cfg.StateDir, "state.json"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := withinDeadline(t, func() error {
		s, err := OpenStore(&cfg)
		if err == nil {
			_ = s.Close()
		}
		return err
	})
	if err == nil {
		t.Fatal("FIFO state file accepted")
	}
}
