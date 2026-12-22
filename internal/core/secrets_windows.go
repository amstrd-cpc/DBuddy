//go:build windows

package core

import (
	"errors"

	"github.com/danieljoos/wincred"
)

type winStore struct{}

func platformSecrets() secretStore { return winStore{} }

func (winStore) get(key string) (string, error) {
	c, err := wincred.GetGenericCredential(secretPrefix + key)
	if err != nil {
		if errors.Is(err, wincred.ErrElementNotFound) {
			return "", nil
		}
		return "", err
	}
	return string(c.CredentialBlob), nil
}

func (winStore) set(key, value string) error {
	if value == "" {
		c, err := wincred.GetGenericCredential(secretPrefix + key)
		if err != nil {
			if errors.Is(err, wincred.ErrElementNotFound) {
				return nil
			}
			return err
		}
		return c.Delete()
	}
	c := wincred.NewGenericCredential(secretPrefix + key)
	c.UserName = "DBuddy"
	c.CredentialBlob = []byte(value)
	c.Persist = wincred.PersistLocalMachine
	return c.Write()
}
