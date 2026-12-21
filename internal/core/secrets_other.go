//go:build !windows

package core

import "sync"

// Development fallback for non-Windows builds: secrets live in memory only.
var (
	memSecretsMu sync.Mutex
	memSecrets   = map[string]string{}
)

func secretGet(key string) (string, error) {
	memSecretsMu.Lock()
	defer memSecretsMu.Unlock()
	return memSecrets[key], nil
}

func secretSet(key, value string) error {
	memSecretsMu.Lock()
	defer memSecretsMu.Unlock()
	if value == "" {
		delete(memSecrets, key)
	} else {
		memSecrets[key] = value
	}
	return nil
}
