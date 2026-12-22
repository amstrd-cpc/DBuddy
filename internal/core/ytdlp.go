package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

const ytdlpReleases = "https://github.com/yt-dlp/yt-dlp/releases/latest/download/"

// ytdlpAsset is the standalone yt-dlp build for this system ("" where there is none).
func ytdlpAsset() string {
	switch runtime.GOOS + "/" + runtime.GOARCH {
	case "windows/amd64", "windows/386":
		return "yt-dlp.exe"
	case "windows/arm64":
		return "yt-dlp_arm64.exe"
	case "darwin/amd64", "darwin/arm64":
		return "yt-dlp_macos" // universal
	case "linux/amd64":
		return "yt-dlp_linux"
	case "linux/arm64":
		return "yt-dlp_linux_aarch64"
	}
	return ""
}

// YtDlp downloads yt-dlp at startup, self-updates daily and runs searches.
type YtDlp struct {
	path  string
	ready chan struct{}
	once  sync.Once

	mu       sync.Mutex
	state    string // "downloading" | "updating" | "ready" | "error"
	got, all int64
	err      error
	busy     sync.RWMutex // searches hold RLock, self-update holds Lock
}

func NewYtDlp(dir string) *YtDlp {
	name := "yt-dlp"
	if runtime.GOOS == "windows" {
		name = "yt-dlp.exe"
	}
	return &YtDlp{path: filepath.Join(dir, name), ready: make(chan struct{}), state: "downloading"}
}

type YtStatus struct {
	State   string `json:"state"`
	Percent int    `json:"percent"`
	Error   string `json:"error,omitempty"`
}

func (y *YtDlp) Status() YtStatus {
	y.mu.Lock()
	defer y.mu.Unlock()
	st := YtStatus{State: y.state}
	if y.all > 0 {
		st.Percent = int(y.got * 100 / y.all)
	}
	if y.err != nil {
		st.Error = y.err.Error()
	}
	return st
}

// Start runs once, right at application startup.
func (y *YtDlp) Start() {
	y.once.Do(func() { go y.run() })
}

func (y *YtDlp) run() {
	if _, err := os.Stat(y.path); err != nil {
		var err error
		for attempt := 1; attempt <= 3; attempt++ {
			if err = y.download(); err == nil {
				break
			}
			log.Printf("yt-dlp: download attempt %d: %v", attempt, err)
			time.Sleep(time.Duration(attempt*3) * time.Second)
		}
		if err != nil {
			y.set("error", err)
			close(y.ready)
			return
		}
	}
	y.set("ready", nil)
	close(y.ready)
	y.maybeUpdate()
}

func (y *YtDlp) set(state string, err error) {
	y.mu.Lock()
	y.state, y.err = state, err
	y.mu.Unlock()
}

type progress struct {
	y *YtDlp
}

func (p progress) Write(b []byte) (int, error) {
	p.y.mu.Lock()
	p.y.got += int64(len(b))
	p.y.mu.Unlock()
	return len(b), nil
}

func (y *YtDlp) download() error {
	asset := ytdlpAsset()
	if asset == "" {
		return fmt.Errorf("no yt-dlp build for %s/%s; put yt-dlp at %s", runtime.GOOS, runtime.GOARCH, y.path)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", ytdlpReleases+asset, nil)
	req.Header.Set("User-Agent", UA)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("downloading yt-dlp: %s", resp.Status)
	}
	y.mu.Lock()
	y.got, y.all = 0, resp.ContentLength
	y.mu.Unlock()
	tmp := y.path + ".part"
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	_, err = io.Copy(io.MultiWriter(f, progress{y}), resp.Body)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Chmod(tmp, 0o755); err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, y.path)
}

// maybeUpdate runs `yt-dlp -U` at most once a day; YouTube often breaks old versions.
func (y *YtDlp) maybeUpdate() {
	stamp := y.path + ".updated"
	if fi, err := os.Stat(stamp); err == nil && time.Since(fi.ModTime()) < 24*time.Hour {
		return
	}
	y.busy.Lock()
	defer y.busy.Unlock()
	y.set("updating", nil)
	defer y.set("ready", nil)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, y.path, "-U")
	hideWindow(cmd)
	out, err := cmd.CombinedOutput()
	if err != nil {
		log.Printf("yt-dlp -U: %v: %s", err, out)
		return
	}
	_ = os.WriteFile(stamp, []byte(time.Now().Format(time.RFC3339)), 0o644)
}

type YTEntry struct {
	ID         string  `json:"id"`
	Title      string  `json:"title"`
	URL        string  `json:"url"`
	WebpageURL string  `json:"webpage_url"`
	Duration   float64 `json:"duration"`
}

// Run executes yt-dlp and returns stdout (waits for the startup download first).
func (y *YtDlp) Run(ctx context.Context, timeout time.Duration, args ...string) ([]byte, error) {
	select {
	case <-y.ready:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if st := y.Status(); st.State == "error" {
		return nil, fmt.Errorf("yt-dlp unavailable: %s", st.Error)
	}
	y.busy.RLock()
	defer y.busy.RUnlock()
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, y.path, append([]string{"--no-warnings", "--encoding", "utf-8"}, args...)...)
	hideWindow(cmd)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("yt-dlp: %v: %s", err, bytes.TrimSpace(stderr.Bytes()))
	}
	return out, nil
}

// Search uses prefix "ytsearch" or "scsearch".
func (y *YtDlp) Search(ctx context.Context, prefix, q string, n int) ([]YTEntry, error) {
	out, err := y.Run(ctx, 60*time.Second, "--flat-playlist", "-J", fmt.Sprintf("%s%d:%s", prefix, n, q))
	if err != nil {
		return nil, err
	}
	var res struct {
		Entries []YTEntry `json:"entries"`
	}
	if err := json.Unmarshal(out, &res); err != nil {
		return nil, err
	}
	return res.Entries, nil
}

type bcFormat struct {
	URL      string `json:"url"`
	FormatID string `json:"format_id"`
}

type bcEntry struct {
	Title      string     `json:"title"`
	Track      string     `json:"track"`
	Artist     string     `json:"artist"`
	Duration   float64    `json:"duration"`
	URL        string     `json:"url"`
	WebpageURL string     `json:"webpage_url"`
	Formats    []bcFormat `json:"formats"`
	Entries    []bcEntry  `json:"entries"`
}

func (e bcEntry) stream() string {
	if e.URL != "" {
		return e.URL
	}
	for _, f := range e.Formats {
		if f.URL != "" && strings.HasPrefix(f.FormatID, "mp3") {
			return f.URL
		}
	}
	if len(e.Formats) > 0 {
		return e.Formats[len(e.Formats)-1].URL
	}
	return ""
}

// BandcampTracks returns the tracks of a release (or a single track) with direct mp3-128 URLs.
// The URLs expire, so they are fetched at play time.
func (y *YtDlp) BandcampTracks(ctx context.Context, pageURL string) ([]Hit, error) {
	out, err := y.Run(ctx, 90*time.Second, "-J", pageURL)
	if err != nil {
		return nil, err
	}
	var root bcEntry
	if err := json.Unmarshal(out, &root); err != nil {
		return nil, err
	}
	list := root.Entries
	if len(list) == 0 {
		list = []bcEntry{root}
	}
	var hits []Hit
	for _, e := range list {
		s := e.stream()
		if s == "" {
			continue // track without a preview (buyers only)
		}
		title := e.Track
		if title == "" {
			title = e.Title
		}
		page := e.WebpageURL
		if page == "" {
			page = pageURL
		}
		hits = append(hits, Hit{Title: title, Artist: e.Artist, URL: page, Stream: s,
			Duration: e.Duration, Source: "bandcamp", Score: 1, OK: true})
	}
	if len(hits) == 0 {
		return nil, errors.New("no playable tracks on the page")
	}
	return hits, nil
}
