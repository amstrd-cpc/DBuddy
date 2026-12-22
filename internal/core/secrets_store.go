package core

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
)

// Secrets (tokens, API keys, passwords) live in the system's credential store:
// Credential Manager on Windows, the Keychain on macOS, the Secret Service
// (GNOME Keyring, KWallet) on Linux. Each one is stored under "DBuddy/<key>".
type secretStore interface {
	get(key string) (string, error)
	set(key, value string) error // "" deletes
}

var secrets secretStore = platformSecrets()

func secretGet(key string) (string, error) { return secrets.get(key) }
func secretSet(key, value string) error    { return secrets.set(key, value) }

// memStore keeps secrets in memory only (tests, and systems with no store at all).
type memStore struct {
	mu sync.Mutex
	m  map[string]string
}

func newMemStore() *memStore { return &memStore{m: map[string]string{}} }

func (s *memStore) get(key string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.m[key], nil
}

func (s *memStore) set(key, value string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if value == "" {
		delete(s.m, key)
	} else {
		s.m[key] = value
	}
	return nil
}

// fileStore is the last resort on Linux desktops without a Secret Service:
// a file only this user can read, next to the database.
type fileStore struct {
	mu   sync.Mutex
	path string
}

func (s *fileStore) load() map[string]string {
	m := map[string]string{}
	if b, err := os.ReadFile(s.path); err == nil {
		json.Unmarshal(b, &m)
	}
	return m
}

func (s *fileStore) get(key string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.load()[key], nil
}

func (s *fileStore) set(key, value string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.load()
	if value == "" {
		delete(m, key)
	} else {
		m[key] = value
	}
	b, _ := json.MarshalIndent(m, "", "  ")
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}
