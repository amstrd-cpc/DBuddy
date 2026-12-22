//go:build darwin || linux

package core

import (
	"errors"
	"log"
	"path/filepath"
	"runtime"
	"sync"

	"github.com/zalando/go-keyring"
)

const keyringService = "DBuddy"

func platformSecrets() secretStore { return &keyringStore{} }

// keyringStore uses the Keychain (macOS) or the Secret Service (Linux). On a Linux
// desktop with no Secret Service running it falls back to a private file for the
// rest of the session, so a missing keyring does not lose the user's keys.
type keyringStore struct {
	once     sync.Once
	fallback *fileStore
}

func (s *keyringStore) fall(err error) secretStore {
	if runtime.GOOS != "linux" {
		return nil
	}
	s.once.Do(func() {
		log.Printf("secrets: no Secret Service (%v); keeping them in a private file instead", err)
		s.fallback = &fileStore{path: filepath.Join(DataDir(), "secrets.json")}
	})
	return s.fallback
}

func (s *keyringStore) get(key string) (string, error) {
	if s.fallback != nil {
		return s.fallback.get(key)
	}
	v, err := keyring.Get(keyringService, secretPrefix+key)
	switch {
	case err == nil:
		return v, nil
	case errors.Is(err, keyring.ErrNotFound):
		return "", nil
	}
	if f := s.fall(err); f != nil {
		return f.get(key)
	}
	return "", err
}

func (s *keyringStore) set(key, value string) error {
	if s.fallback != nil {
		return s.fallback.set(key, value)
	}
	var err error
	if value == "" {
		err = keyring.Delete(keyringService, secretPrefix+key)
		if errors.Is(err, keyring.ErrNotFound) {
			err = nil
		}
	} else {
		err = keyring.Set(keyringService, secretPrefix+key, value)
	}
	if err != nil {
		if f := s.fall(err); f != nil {
			return f.set(key, value)
		}
	}
	return err
}
