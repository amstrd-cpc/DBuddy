package core

import (
	"archive/zip"
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Built-in Soulseek: DBuddy downloads slskd (github.com/slskd/slskd, AGPL-3.0) from its
// GitHub releases on first use and runs it as a child process that listens on 127.0.0.1
// only, with a fresh API key on every start. The Soulseek login comes from DBuddy settings
// (the password lives in the credential store) and reaches slskd through environment
// variables, so it is never written to slskd.yml. Shared folders are written to slskd.yml,
// which slskd watches for changes (see shares.go).
//
// Settings: slsk_mode = builtin | server | off, slsk_username, slsk_password (secret),
// slsk_listen_port (default 50300), slsk_downloads (default ~/Music/DBuddy).

var (
	slskdReleases     = "https://github.com/slskd/slskd/releases" // tests point this at a fake server
	slskdCheckEvery   = 24 * time.Hour
	slskdReadyTimeout = 90 * time.Second
)

const defaultListenPort = 50300

type SlskdRunner struct {
	c   *Core
	dir string // <data>/slskd: bin/<version>/ and app/

	mu       sync.Mutex
	state    string // off | no_login | installing | starting | running | failed
	progress float64
	version  string
	err      *UserError
	port     int
	key      string
	cmd      *exec.Cmd
	done     chan struct{} // closed when cmd has exited
	gen      int           // bumped on every stop, so watchers of an old process stand down
	fails    int
	lastFail time.Time
	wake     chan struct{}
	started  bool
}

func newSlskdRunner(c *Core, dir string) *SlskdRunner {
	return &SlskdRunner{c: c, dir: dir, state: "off", wake: make(chan struct{}, 1)}
}

// SlskdStatus is what the UI shows for the built-in client.
type SlskdStatus struct {
	State    string     `json:"state"`
	Progress float64    `json:"progress,omitempty"`
	Version  string     `json:"version,omitempty"`
	Error    *UserError `json:"error,omitempty"`
}

func (r *SlskdRunner) Status() SlskdStatus {
	r.mu.Lock()
	defer r.mu.Unlock()
	return SlskdStatus{State: r.state, Progress: r.progress, Version: r.version, Error: r.err}
}

// Start begins managing the process. It is safe to call once at startup.
func (r *SlskdRunner) Start() {
	r.mu.Lock()
	if r.started {
		r.mu.Unlock()
		return
	}
	r.started = true
	r.mu.Unlock()
	go r.loop()
	r.Kick()
}

// Kick asks the manager to look at the settings again (after they changed).
func (r *SlskdRunner) Kick() {
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

// Restart stops the process (if any) and lets the manager start it with fresh settings.
func (r *SlskdRunner) Restart() {
	r.stop()
	r.mu.Lock()
	r.fails = 0
	r.mu.Unlock()
	r.Kick()
}

// Stop ends the process for good (application exit).
func (r *SlskdRunner) Stop() { r.stop() }

func (r *SlskdRunner) stop() {
	r.mu.Lock()
	cmd, done := r.cmd, r.done
	r.cmd, r.done = nil, nil
	r.gen++
	r.port, r.key = 0, ""
	if r.state == "running" || r.state == "starting" {
		r.state = "off"
	}
	r.mu.Unlock()
	if cmd != nil && cmd.Process != nil {
		stopProcess(cmd.Process)
		select {
		case <-done:
		case <-time.After(8 * time.Second):
			cmd.Process.Kill()
		}
	}
}

func (r *SlskdRunner) setState(state string, err *UserError) {
	r.mu.Lock()
	r.state, r.err = state, err
	if state != "installing" {
		r.progress = 0
	}
	r.mu.Unlock()
}

func (r *SlskdRunner) loop() {
	for {
		r.reconcile()
		r.mu.Lock()
		wait := 30 * time.Second
		if r.state == "failed" {
			wait = time.Until(r.lastFail.Add(backoff(r.fails))) + 100*time.Millisecond
		}
		r.mu.Unlock()
		select {
		case <-r.wake:
		case <-time.After(wait):
		}
	}
}

// backoff after n failures in a row: 5 s, 15 s, 45 s ... up to 10 min
func backoff(n int) time.Duration {
	if n <= 0 {
		return 0
	}
	d := 5 * time.Second
	for i := 1; i < n && d < 10*time.Minute; i++ {
		d *= 3
	}
	return min(d, 10*time.Minute)
}

func (r *SlskdRunner) wanted() (bool, string) {
	if r.c.slskMode() != "builtin" {
		return false, "off"
	}
	if r.c.DB.Cfg("slsk_username") == "" || r.c.DB.Cfg("slsk_password") == "" {
		return false, "no_login"
	}
	return true, ""
}

func (r *SlskdRunner) reconcile() {
	want, why := r.wanted()
	r.mu.Lock()
	running := r.cmd != nil
	state := r.state
	waiting := state == "failed" && time.Since(r.lastFail) < backoff(r.fails)
	r.mu.Unlock()
	if !want {
		if running {
			r.stop()
		}
		r.setState(why, nil)
		return
	}
	if running || waiting || state == "installing" || state == "starting" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	exe, err := r.ensureInstalled(ctx)
	if err != nil {
		r.fail(asUserErrorCode(err, "slskd_install_failed"))
		return
	}
	if err := r.launch(ctx, exe); err != nil {
		r.fail(asUserErrorCode(err, "slskd_start_failed"))
	}
}

func (r *SlskdRunner) fail(e *UserError) {
	r.mu.Lock()
	r.fails++
	r.lastFail = time.Now()
	r.mu.Unlock()
	r.setState("failed", e)
}

func asUserErrorCode(err error, code string) *UserError {
	var ue *UserError
	if errors.As(err, &ue) {
		return ue
	}
	return uerr(code, err)
}

// ---------- installing ----------

func slskdPlatform() string {
	arch := map[string]string{"amd64": "x64", "arm64": "arm64", "arm": "arm"}[runtime.GOARCH]
	osName := map[string]string{"windows": "win", "linux": "linux", "darwin": "osx"}[runtime.GOOS]
	if arch == "" || osName == "" {
		return ""
	}
	return osName + "-" + arch
}

func slskdExeName() string {
	if runtime.GOOS == "windows" {
		return "slskd.exe"
	}
	return "slskd"
}

// latestSlskd finds the newest release tag. github.com/.../releases/latest redirects to
// .../releases/tag/<tag>, which needs no API quota.
func latestSlskd(ctx context.Context) (string, error) {
	client := &http.Client{Timeout: 20 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	req, _ := http.NewRequestWithContext(ctx, "GET", slskdReleases+"/latest", nil)
	req.Header.Set("User-Agent", UA)
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	resp.Body.Close()
	loc := resp.Header.Get("Location")
	i := strings.LastIndex(loc, "/tag/")
	if i < 0 {
		return "", fmt.Errorf("no release found (HTTP %d)", resp.StatusCode)
	}
	tag := strings.Trim(loc[i+5:], "/")
	if tag == "" || strings.ContainsAny(tag, `/\ `) || strings.Contains(tag, "..") {
		return "", fmt.Errorf("odd release tag %q", tag)
	}
	return tag, nil
}

// versionNewer reports whether a is a newer dotted version than b ("0.26.10" > "0.26.2").
func versionNewer(a, b string) bool {
	pa, pb := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < len(pa) || i < len(pb); i++ {
		var x, y int
		if i < len(pa) {
			x, _ = strconv.Atoi(strings.TrimLeft(pa[i], "v"))
		}
		if i < len(pb) {
			y, _ = strconv.Atoi(strings.TrimLeft(pb[i], "v"))
		}
		if x != y {
			return x > y
		}
	}
	return false
}

func (r *SlskdRunner) binDir(version string) string { return filepath.Join(r.dir, "bin", version) }

// ensureInstalled returns the slskd executable, downloading it first if needed and
// updating it at most once a day. An update failure keeps the installed version.
func (r *SlskdRunner) ensureInstalled(ctx context.Context) (string, error) {
	have := r.c.DB.Cfg("slskd_version")
	exe := filepath.Join(r.binDir(have), slskdExeName())
	if have != "" {
		if _, err := os.Stat(exe); err != nil {
			have = ""
		}
	}
	checked, _ := strconv.ParseInt(r.c.DB.Cfg("slskd_checked"), 10, 64)
	if have != "" && time.Since(time.Unix(checked, 0)) < slskdCheckEvery {
		r.setVersion(have)
		return exe, nil
	}
	plat := slskdPlatform()
	if plat == "" {
		return "", uerr("slskd_unsupported", "os", runtime.GOOS+"/"+runtime.GOARCH)
	}
	tag, err := latestSlskd(ctx)
	if err != nil {
		if have != "" {
			r.setVersion(have)
			return exe, nil
		}
		return "", uerr("slskd_install_failed", err)
	}
	r.c.DB.SetCfg("slskd_checked", strconv.FormatInt(time.Now().Unix(), 10))
	if have != "" && !versionNewer(tag, have) {
		r.setVersion(have)
		return exe, nil
	}
	r.setState("installing", nil)
	if err := r.download(ctx, tag, plat); err != nil {
		if have != "" {
			r.setVersion(have)
			return exe, nil
		}
		return "", uerr("slskd_install_failed", err)
	}
	r.c.DB.SetCfg("slskd_version", tag)
	r.setVersion(tag)
	// older versions are not running (the manager only installs while stopped)
	if entries, err := os.ReadDir(filepath.Join(r.dir, "bin")); err == nil {
		for _, e := range entries {
			if e.Name() != tag {
				os.RemoveAll(filepath.Join(r.dir, "bin", e.Name()))
			}
		}
	}
	return filepath.Join(r.binDir(tag), slskdExeName()), nil
}

func (r *SlskdRunner) setVersion(v string) {
	r.mu.Lock()
	r.version = v
	r.mu.Unlock()
}

func (r *SlskdRunner) download(ctx context.Context, tag, plat string) error {
	u := fmt.Sprintf("%s/download/%s/slskd-%s-%s.zip", slskdReleases, tag, tag, plat)
	req, _ := http.NewRequestWithContext(ctx, "GET", u, nil)
	req.Header.Set("User-Agent", UA)
	resp, err := (&http.Client{}).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("%s: HTTP %d", u, resp.StatusCode)
	}
	if err := os.MkdirAll(r.dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(r.dir, "slskd-*.zip")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	total := resp.ContentLength
	var done int64
	buf := make([]byte, 256<<10)
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			if _, err := tmp.Write(buf[:n]); err != nil {
				return err
			}
			done += int64(n)
			if total > 0 {
				r.mu.Lock()
				r.progress = float64(done) / float64(total)
				r.mu.Unlock()
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return rerr
		}
	}
	if total > 0 && done != total {
		return fmt.Errorf("download cut short (%d of %d bytes)", done, total)
	}
	stage := r.binDir(tag) + ".tmp"
	os.RemoveAll(stage)
	if err := unzipTo(tmp.Name(), stage); err != nil {
		os.RemoveAll(stage)
		return err
	}
	exe := filepath.Join(stage, slskdExeName())
	if _, err := os.Stat(exe); err != nil {
		os.RemoveAll(stage)
		return fmt.Errorf("%s not in the archive", slskdExeName())
	}
	os.Chmod(exe, 0o755)
	os.RemoveAll(r.binDir(tag))
	return os.Rename(stage, r.binDir(tag))
}

func unzipTo(src, dst string) error {
	zr, err := zip.OpenReader(src)
	if err != nil {
		return err
	}
	defer zr.Close()
	root, _ := filepath.Abs(dst)
	for _, f := range zr.File {
		p := filepath.Join(root, filepath.FromSlash(f.Name))
		if p != root && !strings.HasPrefix(p, root+string(filepath.Separator)) {
			return fmt.Errorf("bad path in archive: %s", f.Name)
		}
		if f.FileInfo().IsDir() {
			if err := os.MkdirAll(p, 0o755); err != nil {
				return err
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return err
		}
		in, err := f.Open()
		if err != nil {
			return err
		}
		out, err := os.OpenFile(p, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
		if err != nil {
			in.Close()
			return err
		}
		_, err = io.Copy(out, in)
		in.Close()
		if cerr := out.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// ---------- running ----------

func freePort() (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port, nil
}

func randHex(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func (r *SlskdRunner) appDir() string { return filepath.Join(r.dir, "app") }

func (c *Core) slskDownloads() string {
	if d := strings.TrimSpace(c.DB.Cfg("slsk_downloads")); d != "" {
		return d
	}
	return defaultDest()
}

func (c *Core) slskListenPort() int {
	p, err := strconv.Atoi(c.DB.Cfg("slsk_listen_port"))
	if err != nil || p < 1024 || p > 65535 {
		return defaultListenPort
	}
	return p
}

func (r *SlskdRunner) launch(ctx context.Context, exe string) error {
	r.setState("starting", nil)
	app := r.appDir()
	downloads := r.c.slskDownloads()
	for _, d := range []string{app, downloads} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return uerr("slskd_start_failed", err)
		}
	}
	if err := r.c.writeBuiltinShares(); err != nil {
		return uerr("slskd_start_failed", err)
	}
	port, err := freePort()
	if err != nil {
		return err
	}
	key := randHex(24)
	env := []string{}
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(strings.ToUpper(kv), "SLSKD_") {
			env = append(env, kv)
		}
	}
	env = append(env,
		"SLSKD_HTTP_PORT="+strconv.Itoa(port),
		"SLSKD_HTTP_IP_ADDRESS=127.0.0.1",
		"SLSKD_NO_HTTPS=true",
		"SLSKD_API_KEY="+key+";cidr=127.0.0.1/32,::1/128",
		"SLSKD_USERNAME=dbuddy",
		"SLSKD_PASSWORD="+randHex(16), // web UI login, nobody needs it
		"SLSKD_NO_VERSION_CHECK=true",
		"SLSKD_SLSK_USERNAME="+r.c.DB.Cfg("slsk_username"),
		"SLSKD_SLSK_PASSWORD="+r.c.DB.Cfg("slsk_password"),
		"SLSKD_SLSK_LISTEN_PORT="+strconv.Itoa(r.c.slskListenPort()),
		"SLSKD_SLSK_DESCRIPTION=DBuddy (slskd)",
		"SLSKD_DOWNLOADS_DIR="+downloads,
		"SLSKD_INCOMPLETE_DIR="+filepath.Join(app, "incomplete"),
	)
	cmd := exec.Command(exe, "--app-dir", app, "--no-logo")
	cmd.Dir = app
	cmd.Env = env
	logf, err := os.Create(filepath.Join(app, "dbuddy-slskd.log"))
	if err == nil {
		cmd.Stdout, cmd.Stderr = logf, logf
	}
	hideWindow(cmd)
	stopStale(app)
	if err := cmd.Start(); err != nil {
		if logf != nil {
			logf.Close()
		}
		return uerr("slskd_start_failed", err)
	}
	bindToParent(cmd.Process)

	r.mu.Lock()
	r.gen++
	gen := r.gen
	done := make(chan struct{})
	r.cmd, r.done, r.port, r.key = cmd, done, port, key
	r.mu.Unlock()

	exited := make(chan error, 1)
	go func() {
		err := cmd.Wait() // the only Wait on this process; stop() waits on done
		if logf != nil {
			logf.Close()
		}
		close(done)
		exited <- err
		r.mu.Lock()
		mine := r.gen == gen
		if mine {
			r.cmd, r.done, r.port, r.key = nil, nil, 0, ""
		}
		r.mu.Unlock()
		if mine {
			r.fail(uerr("slskd_exited", logTail(filepath.Join(app, "dbuddy-slskd.log"))))
			r.Kick()
		}
	}()

	// wait until the API answers
	deadline := time.Now().Add(slskdReadyTimeout)
	client := &http.Client{Timeout: 3 * time.Second}
	for time.Now().Before(deadline) {
		select {
		case <-exited:
			return nil // the watcher above already reported it
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(700 * time.Millisecond):
		}
		req, _ := http.NewRequest("GET", fmt.Sprintf("http://127.0.0.1:%d/api/v0/application", port), nil)
		req.Header.Set("X-API-Key", key)
		resp, err := client.Do(req)
		if err != nil {
			continue
		}
		resp.Body.Close()
		if resp.StatusCode == 200 {
			r.mu.Lock()
			if r.gen == gen {
				r.state, r.err, r.fails = "running", nil, 0
			}
			r.mu.Unlock()
			r.c.Xfer.Wake()
			return nil
		}
	}
	r.stop()
	return uerr("slskd_start_failed", "the slskd API did not come up in time")
}

// endpoint is the base URL and key of the running process.
func (r *SlskdRunner) endpoint() (string, string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.state != "running" || r.port == 0 {
		switch r.state {
		case "no_login":
			return "", "", uerr("slsk_no_login")
		case "failed":
			if r.err != nil {
				return "", "", r.err
			}
		}
		return "", "", uerr("slskd_builtin_starting")
	}
	return fmt.Sprintf("http://127.0.0.1:%d", r.port), r.key, nil
}

func logTail(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	var lines []string
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		if l := strings.TrimSpace(sc.Text()); l != "" {
			lines = append(lines, l)
			if len(lines) > 4 {
				lines = lines[1:]
			}
		}
	}
	return strings.Join(lines, " | ")
}

// ---------- mode and status ----------

// slskMode is builtin, server or off. Installs from before the built-in client existed
// that have an slskd address keep using it.
func (c *Core) slskMode() string {
	switch m := c.DB.Cfg("slsk_mode"); m {
	case "builtin", "server", "off":
		return m
	}
	if c.DB.Cfg("slskd_url") != "" {
		return "server"
	}
	return "off"
}

func (c *Core) slskReady() bool {
	switch c.slskMode() {
	case "builtin":
		return c.DB.Cfg("slsk_username") != "" && c.DB.Cfg("slsk_password") != ""
	case "server":
		return c.DB.Cfg("slskd_url") != ""
	}
	return false
}

// SlskState is the status-bar view of Soulseek in either mode.
type SlskState struct {
	Mode     string       `json:"mode"`
	Builtin  *SlskdStatus `json:"builtin,omitempty"`
	Reached  bool         `json:"reached"`
	LoggedIn bool         `json:"logged_in"`
	Username string       `json:"username,omitempty"`
	Error    *UserError   `json:"error,omitempty"`
}

func (c *Core) SlskState(ctx context.Context) SlskState {
	st := SlskState{Mode: c.slskMode()}
	if st.Mode == "builtin" {
		b := c.Slskd.Status()
		st.Builtin = &b
	}
	if st.Mode == "off" {
		return st
	}
	a, err := c.slskd()
	if err != nil {
		st.Error = asUserErrorCode(err, "slskd_rejected")
		return st
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var app struct {
		Server struct {
			IsConnected bool `json:"isConnected"`
			IsLoggedIn  bool `json:"isLoggedIn"`
		} `json:"server"`
		User struct {
			Username string `json:"username"`
		} `json:"user"`
	}
	if err := a.Call(ctx, "GET", "/application", nil, &app); err != nil {
		st.Error = uerr("slskd_rejected", err)
		return st
	}
	st.Reached, st.LoggedIn, st.Username = true, app.Server.IsLoggedIn, app.User.Username
	return st
}

// for tests and diagnostics
func (r *SlskdRunner) String() string {
	b, _ := json.Marshal(r.Status())
	return string(b)
}

// tailLines returns the last n lines of a text file (empty when it does not exist).
func tailLines(path string, n int) []string {
	f, err := os.Open(path)
	if err != nil {
		return []string{}
	}
	defer f.Close()
	lines := []string{}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		lines = append(lines, sc.Text())
		if len(lines) > n {
			lines = lines[1:]
		}
	}
	return lines
}
