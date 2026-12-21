package core

import (
	"context"
	"crypto/rand"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// slskd REST API (https://github.com/slskd/slskd), API key in X-API-Key.
// Settings: slskd_url (http://host:5030) and slskd_key. Getting finished files onto this
// computer is handled in xfer.go.

func (c *Core) slskd() (*Api, error) {
	switch c.slskMode() {
	case "builtin":
		base, key, err := c.Slskd.endpoint()
		if err != nil {
			return nil, err
		}
		a := NewApi(base+"/api/v0", 0, func() string { return key })
		a.authHeader = "X-API-Key"
		a.client.Timeout = 20 * time.Second
		return a, nil
	case "off":
		return nil, uerr("slskd_not_configured")
	}
	return c.serverSlskd()
}

// serverSlskd is the client for slskd on another machine (settings slskd_url, slskd_key).
func (c *Core) serverSlskd() (*Api, error) {
	base := strings.TrimRight(strings.TrimSpace(c.DB.Cfg("slskd_url")), "/")
	if base == "" {
		return nil, uerr("slskd_not_configured")
	}
	if !strings.HasPrefix(base, "http://") && !strings.HasPrefix(base, "https://") {
		base = "http://" + base
	}
	a := NewApi(base+"/api/v0", 0, func() string { return c.DB.Cfg("slskd_key") })
	a.authHeader = "X-API-Key"
	a.client.Timeout = 20 * time.Second
	return a, nil
}

func uuid4() string {
	var b [16]byte
	rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}

func (c *Core) SlskdCheck(ctx context.Context) error {
	a, err := c.serverSlskd()
	if err != nil {
		return err
	}
	return a.Call(ctx, "GET", "/application", nil, nil)
}

func (c *Core) SlskSearch(ctx context.Context, q string) (string, error) {
	a, err := c.slskd()
	if err != nil {
		return "", err
	}
	q = strings.TrimSpace(q)
	if q == "" {
		return "", uerr("empty_query")
	}
	id := uuid4()
	err = a.CallJSON(ctx, "POST", "/searches", nil, map[string]any{
		"id": id, "searchText": q, "searchTimeout": 20000, "responseLimit": 200, "fileLimit": 5000,
	}, nil)
	return id, err
}

type slskFile struct {
	Filename   string `json:"filename"`
	Size       int64  `json:"size"`
	BitRate    *int   `json:"bitRate"`
	BitDepth   *int   `json:"bitDepth"`
	SampleRate *int   `json:"sampleRate"`
	Length     *int   `json:"length"`
	Extension  string `json:"extension"`
}

type slskResponse struct {
	Username          string     `json:"username"`
	Files             []slskFile `json:"files"`
	HasFreeUploadSlot bool       `json:"hasFreeUploadSlot"`
	QueueLength       int64      `json:"queueLength"`
	UploadSpeed       int64      `json:"uploadSpeed"`
}

// SlskResult is one row of the search results table.
type SlskResult struct {
	Username string  `json:"username"`
	Filename string  `json:"filename"` // full path on the peer (needed to download)
	Name     string  `json:"name"`     // file name
	Folder   string  `json:"folder"`   // parent folder
	Ext      string  `json:"ext"`
	Size     int64   `json:"size"`
	BitRate  int     `json:"bitrate,omitempty"`
	BitDepth int     `json:"bitdepth,omitempty"`
	Length   int     `json:"length,omitempty"`
	FreeSlot bool    `json:"free_slot"`
	Queue    int64   `json:"queue"`
	Speed    int64   `json:"speed"`
	Quality  int     `json:"quality"` // 1-4 stars
	Match    float64 `json:"match"`   // match against the source track (when searching for a track)
}

type SlskSearchState struct {
	State     string       `json:"state"`
	Done      bool         `json:"done"`
	Responses int          `json:"responses"`
	Results   []SlskResult `json:"results"`
}

var audioExt = set("mp3", "flac", "wav", "aif", "aiff", "m4a", "ogg", "opus", "alac", "ape", "wv")

// splitRemote handles Windows-style peer paths (C:\Music\...), which path.Base cannot.
func splitRemote(p string) (folder, name string) {
	p = strings.ReplaceAll(p, "\\", "/")
	dir, name := path.Split(p)
	return path.Base(strings.TrimSuffix(dir, "/")), name
}

func quality(r SlskResult) int {
	q := 1
	switch {
	case r.Ext == "flac" || r.Ext == "wav" || r.Ext == "aiff" || r.Ext == "aif" || r.Ext == "alac":
		q = 4
	case r.BitRate >= 320:
		q = 3
	case r.BitRate >= 256 || (r.BitRate == 0 && r.Ext == "mp3" && r.Length > 0 && r.Size*8/int64(r.Length)/1000 >= 300):
		q = 3
	case r.BitRate >= 192:
		q = 2
	}
	if !r.FreeSlot && r.Queue > 50 && q > 1 {
		q--
	}
	return q
}

func (c *Core) SlskResults(ctx context.Context, id, forTrack string) (*SlskSearchState, error) {
	a, err := c.slskd()
	if err != nil {
		return nil, err
	}
	var s struct {
		State         string `json:"state"`
		IsComplete    bool   `json:"isComplete"`
		ResponseCount int    `json:"responseCount"`
	}
	if err := a.Call(ctx, "GET", "/searches/"+url.PathEscape(id), nil, &s); err != nil {
		return nil, err
	}
	var resp []slskResponse
	if err := a.Call(ctx, "GET", "/searches/"+url.PathEscape(id)+"/responses", nil, &resp); err != nil {
		return nil, err
	}
	var tr Track
	hasTrack := false
	if forTrack != "" {
		tr, hasTrack = Parse(forTrack)
	}
	out := &SlskSearchState{State: s.State, Done: s.IsComplete || strings.Contains(s.State, "Completed"), Responses: s.ResponseCount}
	for _, r := range resp {
		for _, f := range r.Files {
			ext := strings.ToLower(strings.TrimPrefix(f.Extension, "."))
			folder, name := splitRemote(f.Filename)
			if ext == "" {
				ext = strings.ToLower(strings.TrimPrefix(path.Ext(name), "."))
			}
			if !audioExt[ext] {
				continue
			}
			x := SlskResult{Username: r.Username, Filename: f.Filename, Name: name, Folder: folder, Ext: ext,
				Size: f.Size, FreeSlot: r.HasFreeUploadSlot, Queue: r.QueueLength, Speed: r.UploadSpeed}
			if f.BitRate != nil {
				x.BitRate = *f.BitRate
			}
			if f.BitDepth != nil {
				x.BitDepth = *f.BitDepth
			}
			if f.Length != nil {
				x.Length = *f.Length
			}
			x.Quality = quality(x)
			if hasTrack {
				x.Match = round3(Score(tr, folder+" "+strings.TrimSuffix(name, path.Ext(name)), float64(x.Length)))
			}
			out.Results = append(out.Results, x)
		}
	}
	sort.SliceStable(out.Results, func(i, j int) bool {
		a, b := out.Results[i], out.Results[j]
		if a.Match != b.Match {
			return a.Match > b.Match
		}
		if a.Quality != b.Quality {
			return a.Quality > b.Quality
		}
		if a.FreeSlot != b.FreeSlot {
			return a.FreeSlot
		}
		return a.Speed > b.Speed
	})
	if len(out.Results) > 2000 {
		out.Results = out.Results[:2000]
	}
	if out.Results == nil {
		out.Results = []SlskResult{}
	}
	return out, nil
}

func (c *Core) SlskStop(ctx context.Context, id string) {
	if a, err := c.slskd(); err == nil {
		a.Call(ctx, "PUT", "/searches/"+url.PathEscape(id), nil, nil)
	}
}

type SlskWant struct {
	Username string `json:"username"`
	Filename string `json:"filename"`
	Size     int64  `json:"size"`
}

func (c *Core) SlskDownload(ctx context.Context, files []SlskWant) error {
	a, err := c.slskd()
	if err != nil {
		return err
	}
	by := map[string][]map[string]any{}
	for _, f := range files {
		by[f.Username] = append(by[f.Username], map[string]any{"filename": f.Filename, "size": f.Size})
	}
	var queued []SlskWant
	for user, list := range by {
		if err := a.CallJSON(ctx, "POST", "/transfers/downloads/"+url.PathEscape(user), nil, list, nil); err != nil {
			c.addJobs(queued)
			return fmt.Errorf("%s: %w", user, err)
		}
		for _, f := range files {
			if f.Username == user {
				queued = append(queued, f)
			}
		}
	}
	c.addJobs(queued)
	return nil
}

type SlskTransfer struct {
	ID        string  `json:"id"`
	Username  string  `json:"username"`
	Filename  string  `json:"filename"`
	Name      string  `json:"name"`
	Folder    string  `json:"folder"`
	Size      int64   `json:"size"`
	Done      int64   `json:"done"`
	Percent   float64 `json:"percent"`
	Speed     float64 `json:"speed"`
	State     string  `json:"state"`
	Phase     string  `json:"phase"` // queued | active | done | failed
	Place     *int    `json:"place,omitempty"`
	Error     string  `json:"error,omitempty"`
	Local     string  `json:"local,omitempty"`  // file on this computer, once delivered
	Copied    int64   `json:"copied,omitempty"` // bytes copied so far while fetching
	Requested string  `json:"requested"`
}

func phase(state string) string {
	switch {
	case strings.Contains(state, "Succeeded"):
		return "done"
	case strings.Contains(state, "Completed"):
		return "failed"
	case strings.Contains(state, "InProgress") || strings.Contains(state, "Initializing"):
		return "active"
	default:
		return "queued"
	}
}

// SlskTransfers is the downloads list for the UI: slskd transfers merged with delivery jobs.
func (c *Core) SlskTransfers(ctx context.Context) ([]SlskTransfer, error) {
	ts, err := c.slskdTransfers(ctx)
	if err != nil {
		return nil, err
	}
	jobs := map[string]xferJob{}
	for _, j := range c.jobs(`WHERE 1`) {
		jobs[jobKey(j.Username, j.Filename)] = j
	}
	for i := range ts {
		t := &ts[i]
		j, ok := jobs[jobKey(t.Username, t.Filename)]
		if !ok || t.Phase != "done" {
			continue
		}
		switch j.State {
		case "waiting", "fetching":
			t.Phase = "fetching"
			t.Copied, _ = c.Xfer.Progress(t.Username, t.Filename)
		case "done":
			t.Local = j.LocalPath
		case "failed":
			t.Phase, t.Error = "deliver_failed", j.Error
		}
	}
	return ts, nil
}

func (c *Core) slskdTransfers(ctx context.Context) ([]SlskTransfer, error) {
	a, err := c.slskd()
	if err != nil {
		return nil, err
	}
	var users []struct {
		Username    string `json:"username"`
		Directories []struct {
			Files []struct {
				ID               string  `json:"id"`
				Username         string  `json:"username"`
				Filename         string  `json:"filename"`
				Size             int64   `json:"size"`
				State            string  `json:"state"`
				BytesTransferred int64   `json:"bytesTransferred"`
				AverageSpeed     float64 `json:"averageSpeed"`
				PlaceInQueue     *int    `json:"placeInQueue"`
				Exception        string  `json:"exception"`
				RequestedAt      string  `json:"requestedAt"`
			} `json:"files"`
		} `json:"directories"`
	}
	if err := a.Call(ctx, "GET", "/transfers/downloads", nil, &users); err != nil {
		return nil, err
	}
	out := []SlskTransfer{}
	for _, u := range users {
		for _, d := range u.Directories {
			for _, f := range d.Files {
				folder, name := splitRemote(f.Filename)
				t := SlskTransfer{ID: f.ID, Username: u.Username, Filename: f.Filename, Name: name, Folder: folder,
					Size: f.Size, Done: f.BytesTransferred, Speed: f.AverageSpeed, State: f.State, Phase: phase(f.State),
					Place: f.PlaceInQueue, Error: f.Exception, Requested: f.RequestedAt}
				if f.Size > 0 {
					t.Percent = round3(float64(f.BytesTransferred) * 100 / float64(f.Size))
				}
				out = append(out, t)
			}
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Requested > out[j].Requested })
	return out, nil
}

func (c *Core) SlskCancel(ctx context.Context, user, id string, remove bool) error {
	a, err := c.slskd()
	if err != nil {
		return err
	}
	return a.Call(ctx, "DELETE", "/transfers/downloads/"+url.PathEscape(user)+"/"+url.PathEscape(id),
		url.Values{"remove": {fmt.Sprint(remove)}}, nil)
}

func (c *Core) SlskClearCompleted(ctx context.Context) error {
	a, err := c.slskd()
	if err != nil {
		return err
	}
	return a.Call(ctx, "DELETE", "/transfers/downloads/all/completed", nil, nil)
}

// ServeLocal streams a delivered file (with Range support for seeking). Only files inside
// the destination folder, or the slskd folder in "use in place" mode, are served.
func (c *Core) ServeLocal(w http.ResponseWriter, r *http.Request) {
	cfg := c.xferConfig()
	p := filepath.Clean(r.URL.Query().Get("path"))
	allowed := false
	for _, root := range []string{cfg.Dest, cfg.Folder} {
		root = filepath.Clean(strings.TrimSpace(root))
		if root != "." && root != "" && strings.HasPrefix(strings.ToLower(p), strings.ToLower(root+string(os.PathSeparator))) {
			allowed = true
		}
	}
	if !allowed {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	f, err := os.Open(p)
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || st.IsDir() {
		http.Error(w, "not a file", http.StatusNotFound)
		return
	}
	http.ServeContent(w, r, st.Name(), st.ModTime(), f)
}
