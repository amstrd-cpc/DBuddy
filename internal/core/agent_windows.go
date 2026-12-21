//go:build windows

package core

import (
	"io"
	"os"
)

// dialAgent connects to the OpenSSH agent named pipe (or SSH_AUTH_SOCK when set, which
// KeePassXC and other agents can provide).
func dialAgent() (io.ReadWriteCloser, error) {
	p := os.Getenv("SSH_AUTH_SOCK")
	if p == "" {
		p = `\\.\pipe\openssh-ssh-agent`
	}
	return os.OpenFile(p, os.O_RDWR, 0)
}
