package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// State is everything the bridge remembers. Which orders were queued is not in
// here: Bambuddy holds that, keyed on the Etsy order line.
type State struct {
	RefreshToken string    `json:"refresh_token"`
	ShopID       int64     `json:"shop_id"`
	Since        time.Time `json:"since"` // older orders are ignored
}

type Store struct {
	mu   sync.Mutex
	path string
	cur  State
}

func openStore(dir string) (*Store, error) {
	s := &Store{path: filepath.Join(dir, "state.json")}
	b, err := os.ReadFile(s.path)
	if errors.Is(err, fs.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, &s.cur); err != nil {
		return nil, fmt.Errorf("parse %s: %w", s.path, err)
	}
	return s, nil
}

func (s *Store) Get() State {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cur
}

// Update changes the state and writes it atomically. The change stays in memory
// even if the write fails: a refresh token that Etsy just rotated is then still
// usable, and the next update retries the write.
func (s *Store) Update(change func(*State)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	change(&s.cur)
	b, err := json.Marshal(s.cur)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(s.path), ".state-*") // mode 0600
	if err != nil {
		return err
	}
	defer os.Remove(f.Name()) // no-op after the rename
	_, err = f.Write(b)
	err = errors.Join(err, f.Sync(), f.Close())
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), s.path)
}
