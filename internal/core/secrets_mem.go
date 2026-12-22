//go:build !windows && !darwin && !linux

package core

// no credential store known on this system: secrets last until the app quits
func platformSecrets() secretStore { return newMemStore() }
