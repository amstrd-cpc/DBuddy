//go:build !windows

package core

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// bindToParent remembers slskd's pid, so a DBuddy that crashed can stop the
// slskd it left behind on its next start (Windows uses a job object instead).
func bindToParent(p *os.Process) {
	if pidFile != "" {
		os.WriteFile(pidFile, []byte(strconv.Itoa(p.Pid)), 0o644)
	}
}

var pidFile string

// stopStale ends a slskd left running by an earlier DBuddy in the same app folder.
func stopStale(appDir string) {
	pidFile = filepath.Join(appDir, "slskd.pid")
	b, err := os.ReadFile(pidFile)
	if err != nil {
		return
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || pid <= 1 {
		return
	}
	// only if that pid is still an slskd, never some other program that got the number
	out, err := exec.Command("ps", "-p", strconv.Itoa(pid), "-o", "comm=").Output()
	if err != nil || !strings.Contains(string(out), "slskd") {
		return
	}
	if p, err := os.FindProcess(pid); err == nil {
		p.Signal(syscall.SIGTERM)
	}
}

func stopProcess(p *os.Process) { p.Signal(syscall.SIGTERM) }
