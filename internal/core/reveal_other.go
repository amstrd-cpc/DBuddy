//go:build !windows

package core

import (
	"os/exec"
	"path/filepath"
)

func reveal(p string) error { return exec.Command("xdg-open", filepath.Dir(p)).Start() }
