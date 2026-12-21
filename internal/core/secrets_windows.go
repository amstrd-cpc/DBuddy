//go:build windows

package core

import (
	"errors"

	"github.com/danieljoos/wincred"
)

func secretGet(key string) (string, error) {
	c, err := wincred.GetGenericCredential(secretPrefix + key)
	if err != nil {
		if errors.Is(err, wincred.ErrElementNotFound) {
			return "", nil
		}
		return "", err
	}
	return string(c.CredentialBlob), nil
}

func secretSet(key, value string) error {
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
