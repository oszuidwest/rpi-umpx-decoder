package decodermonitor

import (
	"bytes"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"syscall"
)

// transactionName is the in-progress state.json write. The exclusive
// lock and mu make the watchdog its only writer, so a leftover from a crash is
// removed and recreated.
const transactionName = ".watchdog.tmp"

// Store commits cursor, incident and outbox together, using fsync + atomic rename.
type Store struct {
	mu     sync.Mutex
	root   *os.Root
	lock   *os.File
	loaded bool   // false after a failed write: disk is authoritative again
	state  State  // last committed state, including fields kept only in memory
	saved  []byte // durably committed encoding of state; nil forces a rewrite
}

// OpenStore exclusively owns a dedicated private state directory for one site.
func OpenStore(cfg *Config) (*Store, error) {
	if err := os.MkdirAll(cfg.StateDir, 0o700); err != nil {
		return nil, fmt.Errorf("create watchdog state directory: %w", err)
	}
	root, err := os.OpenRoot(cfg.StateDir)
	if err != nil {
		return nil, fmt.Errorf("open watchdog state directory: %w", err)
	}
	s := &Store{root: root}
	ok := false
	defer func() {
		if !ok {
			_ = s.Close()
		}
	}()
	info, err := root.Stat(".")
	if err != nil || !info.IsDir() || info.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("state directory must be private (mode 0700)")
	}
	s.lock, err = root.OpenFile("watchdog.lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open watchdog lock: %w", err)
	}
	if err := lockState(s.lock); err != nil {
		return nil, fmt.Errorf("another watchdog owns this state directory: %w", err)
	}
	if err := syncRoot(root); err != nil {
		return nil, err
	}
	if _, err := s.current(); err != nil {
		return nil, err
	}
	ok = true
	return s, nil
}

// Close releases the lock and directory handles.
func (s *Store) Close() error {
	var result error
	if s.lock != nil {
		result = errors.Join(result, s.lock.Close())
	}
	if s.root != nil {
		result = errors.Join(result, s.root.Close())
	}
	return result
}

func (s *Store) load() (State, error) {
	f, err := s.root.OpenFile("state.json", os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) {
		return State{Version: 1}, nil
	}
	if err != nil {
		return State{}, fmt.Errorf("open watchdog state: %w", err)
	}
	defer func() { _ = f.Close() }()
	data, err := readPrivate(f, maxDocument)
	if err != nil {
		return State{}, fmt.Errorf("watchdog state: %w", err)
	}
	var state State
	err = jsonv2.Unmarshal(data, &state, jsonv2.RejectUnknownMembers(true))
	if err != nil {
		// Decoder errors can quote queued mail bodies, which hold site details.
		err = errors.New("not one JSON object without duplicate or unknown fields")
	} else {
		err = state.validate()
	}
	if err != nil {
		return State{}, fmt.Errorf("watchdog state %s is corrupt or unsupported (%w); refusing to discard it: move the file aside to start fresh", filepath.Join(s.root.Name(), "state.json"), err)
	}
	return state, nil
}

// validate rejects a state that deliver or nextID would mishandle: a negative
// attempt count breaks the retry backoff, and a reused mail ID makes delivery
// remove the wrong mail.
func (s *State) validate() error {
	switch {
	case s.Version != 1:
		return fmt.Errorf("unsupported version %d", s.Version)
	case len(s.Outbox) > 2*maxOutbox:
		return fmt.Errorf("outbox holds more than %d mails", 2*maxOutbox)
	case len(s.DeadLetters) > maxDeadLetters:
		return fmt.Errorf("more than %d dead letters", maxDeadLetters)
	case s.Incident.ID > s.NextID:
		return fmt.Errorf("next_id %d is below incident id %d", s.NextID, s.Incident.ID)
	}
	seen := make(map[uint64]bool, len(s.Outbox))
	for _, m := range s.Outbox {
		if seen[m.ID] {
			return fmt.Errorf("outbox mail id %d appears twice", m.ID)
		}
		seen[m.ID] = true
		if err := s.validMail(&m); err != nil {
			return err
		}
	}
	for i := range s.DeadLetters {
		if err := s.validMail(&s.DeadLetters[i].Mail); err != nil {
			return err
		}
	}
	return nil
}

func (s *State) validMail(m *Mail) error {
	if m.Attempts < 0 {
		return fmt.Errorf("mail %d has negative attempts", m.ID)
	}
	if m.ID > s.NextID {
		return fmt.Errorf("next_id %d is below mail id %d", s.NextID, m.ID)
	}
	return nil
}

// current returns a copy of the committed state. After a failed write it
// re-reads disk, because the rename may have succeeded before the error. The
// next Update then rewrites the file, re-establishing its durability.
func (s *Store) current() (State, error) {
	if !s.loaded {
		state, err := s.load()
		if err != nil {
			return State{}, err
		}
		s.state, s.saved, s.loaded = state, nil, true
	}
	return s.state.clone(), nil
}

// clone copies every slice: a rejected change must not alter committed state.
func (s *State) clone() State {
	c := *s
	c.Recent, c.Outbox = slices.Clone(s.Recent), slices.Clone(s.Outbox)
	c.DeadLetters = slices.Clone(s.DeadLetters)
	c.Restarts = slices.Clone(s.Restarts)
	return c
}

// Snapshot returns the committed state.
func (s *Store) Snapshot() (State, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.current()
}

// Update persists one transition and its notifications without network I/O.
// The file is rewritten only when its durable fields changed.
func (s *Store) Update(change func(*State) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	state, err := s.current()
	if err != nil {
		return err
	}
	if err := change(&state); err != nil {
		return err
	}
	data, err := jsonv2.Marshal(state)
	if err != nil {
		return fmt.Errorf("encode watchdog state: %w", err)
	}
	if len(data) > maxDocument {
		return fmt.Errorf("watchdog state exceeds size limit")
	}
	if !bytes.Equal(data, s.saved) {
		if err := atomicWrite(s.root, "state.json", data); err != nil {
			s.loaded = false
			return err
		}
	}
	s.state, s.saved = state, data
	return nil
}

func atomicWrite(root *os.Root, name string, data []byte) (retErr error) {
	// Never reuse a leftover: its mode or a symlink would carry over.
	if err := root.Remove(transactionName); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove interrupted watchdog transaction: %w", err)
	}
	tmp, err := root.OpenFile(transactionName, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("create watchdog transaction: %w", err)
	}
	defer func() {
		_ = tmp.Close()
		if retErr != nil {
			_ = root.Remove(transactionName)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		return fmt.Errorf("write watchdog transaction: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		return fmt.Errorf("sync watchdog transaction: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close watchdog transaction: %w", err)
	}
	if err := root.Rename(transactionName, name); err != nil {
		return fmt.Errorf("commit watchdog transaction: %w", err)
	}
	return syncRoot(root)
}

func syncRoot(root *os.Root) error {
	f, err := root.Open(".")
	if err != nil {
		return fmt.Errorf("open watchdog directory for sync: %w", err)
	}
	defer func() { _ = f.Close() }()
	if err := f.Sync(); err != nil {
		return fmt.Errorf("sync watchdog directory: %w", err)
	}
	return nil
}
