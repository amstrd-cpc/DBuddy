//go:build !windows

package core

import (
	"os"
	"syscall"
)

func bindToParent(*os.Process) {}

func stopProcess(p *os.Process) { p.Signal(syscall.SIGTERM) }
