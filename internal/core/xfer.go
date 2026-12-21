package core

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"log"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// File transfer: slskd downloads to its own machine; when a transfer mode is set, DBuddy
// copies each finished file to this computer and (optionally) deletes it on the server.
//
// Modes (setting xfer_mode):
//   ""       keep files on the slskd machine, do nothing
//   folder   the slskd downloads folder is reachable as a path (same PC, network share, mapped drive)
//   http     the downloads folder is served over HTTP(S) (tailscale serve, Caddy, nginx, a NAS)
//   sftp     the downloads folder is read over SFTP (SSH)
//
// slskd reports where each file ended up through its Files API, so every mode only needs
// "base location + path relative to the downloads folder".

type fetcher interface {
	Stat(ctx context.Context, rel string) (int64, error)
	Fetch(ctx context.Context, rel string, w io.Writer) error
	Close()
}

type xferConfig struct {
	Mode    string
	Folder  string
	InPlace bool
	Dest    string
	Delete  bool
}

func (c *Core) xferConfig() xferConfig {
	if c.slskMode() == "builtin" {
		// the built-in client downloads straight into the folder the user chose
		d := c.slskDownloads()
		return xferConfig{Mode: "folder", Folder: d, InPlace: true, Dest: d}
	}
	x := xferConfig{
		Mode:    c.DB.Cfg("xfer_mode"),
		Folder:  strings.TrimSpace(c.DB.Cfg("xfer_folder")),
		InPlace: c.DB.Cfg("xfer_in_place") == "1",
		Dest:    strings.TrimSpace(c.DB.Cfg("xfer_dest")),
		Delete:  c.DB.Cfg("xfer_delete") != "0", // on by default
	}
	if x.Dest == "" {
		x.Dest = defaultDest()
	}
	if x.Mode != "folder" {
		x.InPlace = false
	}
	if x.InPlace {
		x.Delete = false // the file stays where it is, deleting it would lose it
	}
	return x
}

func defaultDest() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return filepath.Join(DataDir(), "downloads")
	}
	return filepath.Join(home, "Music", "DBuddy")
}

func (c *Core) newFetcher(ctx context.Context, cfg xferConfig) (fetcher, error) {
	switch cfg.Mode {
	case "folder":
		if cfg.Folder == "" {
			return nil, uerr("xfer_not_configured", "folder path is empty")
		}
		return folderFetcher{root: cfg.Folder}, nil
	case "http":
		return c.newHTTPFetcher()
	case "sftp":
		return c.newSFTPFetcher(ctx)
	}
	return nil, uerr("xfer_not_configured")
}

// ---------- folder ----------

type folderFetcher struct{ root string }

func (f folderFetcher) path(rel string) string { return filepath.Join(f.root, filepath.FromSlash(rel)) }

func (f folderFetcher) Stat(_ context.Context, rel string) (int64, error) {
	st, err := os.Stat(f.path(rel))
	if err != nil {
		return 0, err
	}
	return st.Size(), nil
}

func (f folderFetcher) Fetch(ctx context.Context, rel string, w io.Writer) error {
	in, err := os.Open(f.path(rel))
	if err != nil {
		return err
	}
	defer in.Close()
	_, err = io.Copy(w, ctxReader{ctx, in})
	return err
}

func (folderFetcher) Close() {}

// ctxReader stops a copy when the context is cancelled.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

// ---------- locating a finished file through the slskd Files API ----------

type fsFile struct {
	Name       string `json:"name"`
	FullName   string `json:"fullName"`
	Length     int64  `json:"length"`
	ModifiedAt string `json:"modifiedAt"`
}

type fsDir struct {
	FullName    string   `json:"fullName"`
	Files       []fsFile `json:"files"`
	Directories []fsDir  `json:"directories"`
}

func (d fsDir) walk(fn func(fsFile)) {
	for _, f := range d.Files {
		fn(f)
	}
	for _, s := range d.Directories {
		s.walk(fn)
	}
}

func (c *Core) slskdListing(ctx context.Context) (*fsDir, error) {
	a, err := c.slskd()
	if err != nil {
		return nil, err
	}
	var d fsDir
	err = a.Call(ctx, "GET", "/files/downloads/directories", url.Values{"recursive": {"true"}}, &d)
	return &d, err
}

// locate finds the downloaded copy of a peer file: same name and size, preferring one
// inside a folder named like the peer's folder. Returns a slash-separated relative path.
func locate(d *fsDir, remote string, size int64) string {
	folder, name := splitRemote(remote)
	stem := strings.TrimSuffix(name, path.Ext(name))
	best, bestScore := "", -1
	d.walk(func(f fsFile) {
		if f.Length != size {
			return
		}
		score := 0
		switch {
		case strings.EqualFold(f.Name, name):
			score = 2
		case strings.HasPrefix(strings.ToLower(f.Name), strings.ToLower(stem)):
			score = 1 // slskd may add a suffix on a name clash
		default:
			return
		}
		rel := strings.ReplaceAll(f.FullName, "\\", "/")
		if strings.Contains(strings.ToLower(rel), strings.ToLower(folder)+"/") {
			score += 2
		}
		if score > bestScore {
			best, bestScore = rel, score
		}
	})
	return best
}

func (c *Core) slskdDeleteFile(ctx context.Context, rel string) error {
	a, err := c.slskd()
	if err != nil {
		return err
	}
	enc := base64.StdEncoding.EncodeToString([]byte(rel))
	return a.Call(ctx, "DELETE", "/files/downloads/files/"+url.PathEscape(enc), nil, nil)
}

// ---------- jobs ----------

type xferJob struct {
	Username, Filename string
	Size               int64
	State              string
	RelPath, LocalPath string
	Error              string
	Created            int64
}

func (c *Core) addJobs(files []SlskWant) {
	if c.xferConfig().Mode == "" {
		return
	}
	now := time.Now().Unix()
	for _, f := range files {
		c.DB.Exec(`INSERT INTO slsk_jobs(username,filename,size,state,created_at,updated_at) VALUES(?,?,?,'waiting',?,?)
			ON CONFLICT(username,filename) DO UPDATE SET size=excluded.size, state='waiting', error=NULL, local_path=NULL, updated_at=excluded.updated_at`,
			f.Username, f.Filename, f.Size, now, now)
	}
	c.Xfer.Wake()
}

func (c *Core) jobs(where string, args ...any) []xferJob {
	rows, err := c.DB.Query(`SELECT username, filename, size, state, COALESCE(rel_path,''), COALESCE(local_path,''), COALESCE(error,''), created_at
		FROM slsk_jobs `+where, args...)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []xferJob
	for rows.Next() {
		var j xferJob
		if rows.Scan(&j.Username, &j.Filename, &j.Size, &j.State, &j.RelPath, &j.LocalPath, &j.Error, &j.Created) == nil {
			out = append(out, j)
		}
	}
	return out
}

func (c *Core) setJob(j xferJob, state, rel, local string, err error) {
	var e any
	if err != nil {
		e = err.Error()
		if ue, ok := asUserError(err); ok {
			e = ue.Code + "|" + ue.Detail
		}
	}
	c.DB.Exec(`UPDATE slsk_jobs SET state=?, rel_path=COALESCE(NULLIF(?,''),rel_path), local_path=NULLIF(?,''), error=?, updated_at=?
		WHERE username=? AND filename=?`, state, rel, local, e, time.Now().Unix(), j.Username, j.Filename)
}

func (c *Core) RetryJob(user, filename string) {
	c.DB.Exec(`UPDATE slsk_jobs SET state='waiting', error=NULL, updated_at=? WHERE username=? AND filename=?`,
		time.Now().Unix(), user, filename)
	c.Xfer.Wake()
}

// ---------- worker ----------

type Xfer struct {
	c    *Core
	wake chan struct{}

	mu       sync.Mutex
	progress map[string]int64 // job key -> bytes copied
}

func newXfer(c *Core) *Xfer {
	return &Xfer{c: c, wake: make(chan struct{}, 1), progress: map[string]int64{}}
}

func jobKey(user, filename string) string { return user + "\x00" + filename }

func (x *Xfer) Wake() {
	select {
	case x.wake <- struct{}{}:
	default:
	}
}

func (x *Xfer) Progress(user, filename string) (int64, bool) {
	x.mu.Lock()
	defer x.mu.Unlock()
	n, ok := x.progress[jobKey(user, filename)]
	return n, ok
}

func (x *Xfer) Start() {
	// a copy interrupted by closing the app starts over
	x.c.DB.Exec(`UPDATE slsk_jobs SET state='waiting' WHERE state='fetching'`)
	go func() {
		for {
			pending := x.tick()
			wait := 20 * time.Second
			if pending {
				wait = 4 * time.Second
			}
			select {
			case <-x.wake:
			case <-time.After(wait):
			}
		}
	}()
}

// tick delivers every finished download once; it reports whether jobs are still pending.
func (x *Xfer) tick() bool {
	c := x.c
	cfg := c.xferConfig()
	if cfg.Mode == "" {
		return false
	}
	jobs := c.jobs(`WHERE state='waiting'`)
	if len(jobs) == 0 {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	transfers, err := c.slskdTransfers(ctx)
	if err != nil {
		log.Printf("xfer: %v", err)
		return true
	}
	byKey := map[string]SlskTransfer{}
	for _, t := range transfers {
		byKey[jobKey(t.Username, t.Filename)] = t
	}
	var (
		listing *fsDir
		f       fetcher
	)
	defer func() {
		if f != nil {
			f.Close()
		}
	}()
	pending := false
	for _, j := range jobs {
		t, ok := byKey[jobKey(j.Username, j.Filename)]
		switch {
		case !ok || t.Phase == "queued" || t.Phase == "active":
			pending = true
			continue
		case t.Phase == "failed":
			c.setJob(j, "failed", "", "", uerr("xfer_remote_failed", t.Error))
			continue
		}
		if listing == nil {
			if listing, err = c.slskdListing(ctx); err != nil {
				log.Printf("xfer: listing: %v", err)
				return true
			}
		}
		if f == nil && !cfg.InPlace {
			if f, err = c.newFetcher(ctx, cfg); err != nil {
				c.setJob(j, "failed", "", "", err)
				continue
			}
		}
		x.deliver(ctx, cfg, f, listing, j)
	}
	return pending
}

func (x *Xfer) deliver(ctx context.Context, cfg xferConfig, f fetcher, listing *fsDir, j xferJob) {
	c := x.c
	rel := locate(listing, j.Filename, j.Size)
	if rel == "" {
		c.setJob(j, "failed", "", "", uerr("xfer_not_found", j.Filename))
		return
	}
	if cfg.InPlace {
		local := filepath.Join(cfg.Folder, filepath.FromSlash(rel))
		if st, err := os.Stat(local); err != nil {
			c.setJob(j, "failed", rel, "", err)
		} else if st.Size() != j.Size {
			c.setJob(j, "failed", rel, "", uerr("xfer_size_mismatch"))
		} else {
			c.setJob(j, "done", rel, local, nil)
		}
		return
	}
	c.setJob(j, "fetching", rel, "", nil)
	local, err := x.copyTo(ctx, cfg, f, j, rel)
	if err != nil {
		c.setJob(j, "failed", rel, "", err)
		return
	}
	if cfg.Delete {
		if err := c.slskdDeleteFile(ctx, rel); err != nil {
			log.Printf("xfer: delete %s on server: %v", rel, err)
		}
	}
	c.setJob(j, "done", rel, local, nil)
}

type countingWriter struct {
	w   io.Writer
	x   *Xfer
	key string
}

func (cw countingWriter) Write(p []byte) (int, error) {
	n, err := cw.w.Write(p)
	cw.x.mu.Lock()
	cw.x.progress[cw.key] += int64(n)
	cw.x.mu.Unlock()
	return n, err
}

func (x *Xfer) copyTo(ctx context.Context, cfg xferConfig, f fetcher, j xferJob, rel string) (string, error) {
	dest := filepath.Clean(cfg.Dest)
	local := filepath.Join(dest, filepath.FromSlash(rel))
	if !strings.HasPrefix(local, dest+string(os.PathSeparator)) {
		return "", fmt.Errorf("unsafe path %q", rel)
	}
	if err := os.MkdirAll(filepath.Dir(local), 0o755); err != nil {
		return "", err
	}
	tmp := local + ".part"
	out, err := os.Create(tmp)
	if err != nil {
		return "", err
	}
	key := jobKey(j.Username, j.Filename)
	x.mu.Lock()
	x.progress[key] = 0
	x.mu.Unlock()
	defer func() {
		x.mu.Lock()
		delete(x.progress, key)
		x.mu.Unlock()
	}()
	err = f.Fetch(ctx, rel, countingWriter{out, x, key})
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		if st, serr := os.Stat(tmp); serr != nil || st.Size() != j.Size {
			err = uerr("xfer_size_mismatch")
		}
	}
	if err != nil {
		os.Remove(tmp)
		return "", err
	}
	if _, err := os.Stat(local); err == nil {
		ext := filepath.Ext(local)
		local = strings.TrimSuffix(local, ext) + fmt.Sprintf(" (%d)", time.Now().Unix()) + ext
	}
	return local, os.Rename(tmp, local)
}

// ---------- settings check ----------

type XferTest struct {
	OK          bool   `json:"ok"`
	Checked     string `json:"checked,omitempty"` // file used for the check
	Fingerprint string `json:"fingerprint,omitempty"`
}

// TestXfer reads one file from the slskd downloads folder with the saved settings.
func (c *Core) TestXfer(ctx context.Context) (*XferTest, error) {
	cfg := c.xferConfig()
	if cfg.Mode == "" {
		return nil, uerr("xfer_not_configured")
	}
	listing, err := c.slskdListing(ctx)
	if err != nil {
		return nil, uerr("slskd_rejected", err)
	}
	var sample fsFile
	listing.walk(func(f fsFile) {
		if sample.FullName == "" {
			sample = f
		}
	})
	f, err := c.newFetcher(ctx, cfg)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	res := &XferTest{OK: true, Fingerprint: c.DB.Cfg("xfer_sftp_hostkey_fp")}
	if sample.FullName == "" {
		return res, nil // connected, but nothing downloaded yet to read
	}
	rel := strings.ReplaceAll(sample.FullName, "\\", "/")
	size, err := f.Stat(ctx, rel)
	if err != nil {
		return nil, err
	}
	if size != sample.Length {
		return nil, uerr("xfer_size_mismatch", rel)
	}
	res.Checked = rel
	return res, nil
}
