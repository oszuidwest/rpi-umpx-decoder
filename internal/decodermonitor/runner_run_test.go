package decodermonitor

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

type readinessProbe struct {
	unavailable atomic.Bool
	reads       uint64
}

func (p *readinessProbe) Read(_ context.Context, _ Bookmark) (Probe, error) {
	p.reads++
	probe := *healthyProbe(time.Now(), p.reads*1920000)
	probe.CaughtUp = !p.unavailable.Load()
	return probe, nil
}

type joiningSender struct{ entered, exited chan struct{} }

func (s joiningSender) SendMail(ctx context.Context, _, _ string) error {
	close(s.entered)
	<-ctx.Done()
	// Make worker cleanup observable separately from cancellation.
	time.Sleep(time.Second)
	close(s.exited)
	return ctx.Err()
}

// Not parallel: the heartbeat client uses the process-wide default transport.
func TestRunnerRunHeartbeatCadenceAndMailWorkerJoin(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg, store := testStore(t)
		cfg.HeartbeatURL = "https://heartbeat.example.invalid"
		cfg.SendMail, cfg.UnknownSeconds = true, 3600
		probe := &readinessProbe{}
		sender := joiningSender{entered: make(chan struct{}), exited: make(chan struct{})}
		r := Runner{Config: cfg, Store: store, Probe: probe, Sender: sender}
		pinged := make(chan time.Time, 32)
		previous := http.DefaultTransport
		http.DefaultTransport = roundTripFunc(func(*http.Request) (*http.Response, error) {
			pinged <- time.Now()
			if !r.ready(time.Now()) {
				t.Error("heartbeat sent without current observations")
			}
			return mailResponse(http.StatusNoContent, ""), nil
		})
		defer func() { http.DefaultTransport = previous }()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- r.Run(ctx) }()
		checkPings := func(want int) {
			t.Helper()
			synctest.Wait()
			if got := len(pinged); got != want {
				t.Fatalf("heartbeat count = %d, want %d at %s", got, want, time.Now())
			}
		}
		start := time.Now()
		checkPings(0) // The first playback sample only establishes a baseline.
		time.Sleep(59 * time.Second)
		checkPings(0)
		time.Sleep(time.Second)
		checkPings(1)
		time.Sleep(59 * time.Second)
		checkPings(1)
		time.Sleep(time.Second)
		checkPings(2)
		probe.unavailable.Store(true)
		time.Sleep(time.Minute)
		checkPings(2)
		probe.unavailable.Store(false)
		time.Sleep(time.Minute)
		checkPings(3)
		for i, want := range []time.Duration{time.Minute, 2 * time.Minute, 4 * time.Minute} {
			if got := (<-pinged).Sub(start); got != want {
				t.Errorf("heartbeat %d at %s, want %s", i, got, want)
			}
		}
		// Use synthetic time for queued mail; real file mtimes are irrelevant.
		if err := store.Update(func(s *State) error {
			s.Outbox = []Mail{{ID: 1, Created: time.Now(), Subject: "queued"}}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Second)
		// Synthetic time: a mail worker that stopped early fails fast instead
		// of waiting for the global test timeout.
		select {
		case <-sender.entered:
		case <-time.After(time.Minute):
			cancel()
			t.Fatal("queued mail never reached the sender")
		}
		cancel()
		synctest.Wait()
		select {
		case err := <-done:
			t.Errorf("Run returned before mail worker cleanup: %v", err)
			time.Sleep(time.Second)
			synctest.Wait()
			return
		default:
		}
		time.Sleep(time.Second)
		if err := <-done; err != nil && !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		select {
		case <-sender.exited:
		default:
			t.Fatal("Run returned before the mail sender exited")
		}
	})
}

func TestRunnerRunStopsWhenStateWriteFails(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg, store := testStore(t)
		// A nonempty transaction directory makes atomicWrite fail before rename.
		path := filepath.Join(cfg.StateDir, transactionName)
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(path, "keep"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		r := Runner{Config: cfg, Store: store, Probe: &readinessProbe{}}
		if err := r.Run(ctx); err == nil || ctx.Err() != nil {
			t.Fatalf("watchdog kept polling without committing state: %v", err)
		}
	})
}

// Run starts the watch before its first probe, so a record logged while that
// probe reads the journal is live, not backfill.
func TestRunnerRecordDuringFirstReadIsLive(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg, store := testStore(t)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var reads uint64
		probe := probeFunc(func(context.Context, Bookmark) (Probe, error) {
			reads++
			at := time.Now()
			p := healthyProbe(at, reads*1920000)
			if reads == 1 {
				p.Records = []Record{impactRecord(at)}
			} else {
				cancel() // stop after the first poll has committed
			}
			return *p, nil
		})
		r := Runner{Config: cfg, Store: store, Probe: probe}
		if err := r.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		s, err := store.Snapshot()
		if err != nil || s.Incident.ID == 0 || s.Incident.Historical {
			t.Fatalf("record logged during the first read became backfill: %+v %v", s.Incident, err)
		}
	})
}
