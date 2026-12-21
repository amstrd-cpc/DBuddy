//go:build windows

package core

import "os/exec"

// reveal opens Explorer with the file selected.
func reveal(p string) error { return exec.Command("explorer", "/select,", p).Start() }
