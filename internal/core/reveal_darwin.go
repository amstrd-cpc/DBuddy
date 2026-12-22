//go:build darwin

package core

import "os/exec"

// reveal shows p selected in Finder.
func reveal(p string) error { return exec.Command("open", "-R", p).Start() }
