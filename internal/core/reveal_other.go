//go:build !windows && !darwin

package core

import (
	"os/exec"
	"path/filepath"
)

// reveal opens the folder that holds p (file managers on Linux cannot select a file portably).
func reveal(p string) error { return exec.Command("xdg-open", filepath.Dir(p)).Start() }
