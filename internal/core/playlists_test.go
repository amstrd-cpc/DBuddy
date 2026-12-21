package core

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// fakeSearchSlskd answers searches from a fixed table and remembers enqueued downloads.
type fakeSearchSlskd struct {
	mu       sync.Mutex
	lastQ    string
	files    map[string][]map[string]any // query -> peer responses
	enqueued []string
}

func (f *fakeSearchSlskd) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	b, _ := io.ReadAll(r.Body)
	switch {
	case r.URL.Path == "/api/v0/searches" && r.Method == "POST":
		var req struct{ SearchText string }
		json.Unmarshal(b, &req)
		f.lastQ = req.SearchText
		w.Write([]byte(`{}`))
	case strings.HasSuffix(r.URL.Path, "/responses"):
		json.NewEncoder(w).Encode(f.files[f.lastQ])
	case strings.HasPrefix(r.URL.Path, "/api/v0/searches/"):
		w.Write([]byte(`{"state":"Completed","isComplete":true,"responseCount":1}`))
	case strings.HasPrefix(r.URL.Path, "/api/v0/transfers/downloads/") && r.Method == "POST":
		var req []struct{ Filename string }
		json.Unmarshal(b, &req)
		for _, x := range req {
			f.enqueued = append(f.enqueued, x.Filename)
		}
		w.WriteHeader(201)
	case r.URL.Path == "/api/v0/transfers/downloads":
		var files []any
		for _, fn := range f.enqueued {
			files = append(files, map[string]any{"id": fn, "filename": fn, "size": 11, "state": "Completed, Succeeded", "bytesTransferred": 11})
		}
		json.NewEncoder(w).Encode([]any{map[string]any{"username": "peer", "directories": []any{map[string]any{"files": files}}}})
	default:
		w.WriteHeader(404)
	}
}

func peer(files ...map[string]any) []map[string]any {
	return []map[string]any{{"username": "peer", "hasFreeUploadSlot": true, "queueLength": 0, "uploadSpeed": 1 << 20, "files": files}}
}

func TestPlaylists(t *testing.T) {
	c := testCore(t)
	fs := &fakeSearchSlskd{files: map[string][]map[string]any{
		"Meat Katie Revolutions Lee Coombs": peer(
			map[string]any{"filename": `Music\Meat Katie - Revolutions\01 Meat Katie - Revolutions (Lee Coombs Remix).flac`, "size": 11, "extension": "flac", "length": 400}),
		"Unknown Artist Thing": peer(
			map[string]any{"filename": `Music\Unknown Artist - Thing.mp3`, "size": 5000000, "extension": "mp3", "bitRate": 192, "length": 300}),
	}}
	srv := httptest.NewServer(fs)
	defer srv.Close()
	c.DB.SetCfg("slskd_url", srv.URL)
	c.DB.SetCfg("slskd_key", "k")

	id, err := c.Lists.Save(Playlist{Name: "Friday: warm-up", Group: "Sets"})
	if err != nil {
		t.Fatal(err)
	}
	n, err := c.Lists.Add(id, []AddItem{
		{Raw: "Meat Katie — Revolutions (Lee Coombs Remix)"},
		{Raw: "Unknown Artist — Thing"},
		{Raw: "Nobody — Nothing"},
		{Raw: "Meat Katie — Revolutions (Lee Coombs Remix)"}, // duplicate
	})
	if err != nil || n != 3 {
		t.Fatalf("add %d %v", n, err)
	}
	if res, err := c.Lists.DownloadAll(t.Context(), id); err != nil || res["searching"] != 3 {
		t.Fatalf("download all %v %v", res, err)
	}
	for c.Lists.searchOne() {
	}
	items, err := c.Lists.Items(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	st := map[string]PlItem{}
	for _, it := range items {
		st[it.Raw] = it
	}
	if it := st["Meat Katie — Revolutions (Lee Coombs Remix)"]; it.State != "queued" || it.Slsk == nil || it.Phase != "done" {
		t.Fatalf("confident pick: %+v", it)
	}
	if it := st["Unknown Artist — Thing"]; it.State != "choose" || len(it.Candidates) != 1 {
		t.Fatalf("doubtful pick: %+v", it)
	}
	if it := st["Nobody — Nothing"]; it.State != "notfound" {
		t.Fatalf("not found: %+v", it)
	}
	// the user picks the 192 kbps file anyway
	cand := st["Unknown Artist — Thing"].Candidates[0]
	if err := c.Lists.Choose(t.Context(), st["Unknown Artist — Thing"].ID, SlskRef{cand.Username, cand.Filename, cand.Size}); err != nil {
		t.Fatal(err)
	}
	if len(fs.enqueued) != 2 {
		t.Fatalf("enqueued %v", fs.enqueued)
	}

	// export: one item has a delivered file
	dest := t.TempDir()
	c.DB.SetCfg("xfer_dest", dest)
	local := filepath.Join(dest, "track.flac")
	os.WriteFile(local, []byte("hello flac!"), 0o644)
	c.DB.Exec(`INSERT INTO slsk_jobs(username,filename,size,state,local_path,created_at,updated_at) VALUES('peer',?,11,'done',?,0,0)`,
		st["Meat Katie — Revolutions (Lee Coombs Remix)"].Slsk.Filename, local)
	res, err := c.Lists.Export(t.Context(), id)
	if err != nil || res.Files != 1 || res.Missing != 2 {
		t.Fatalf("export %+v %v", res, err)
	}
	m3u, _ := os.ReadFile(filepath.Join(res.Folder, "Friday warm-up.m3u"))
	txt, _ := os.ReadFile(filepath.Join(res.Folder, "Friday warm-up.txt"))
	if !strings.Contains(string(m3u), "01 - track.flac") || !strings.Contains(string(txt), "3. Nobody — Nothing") {
		t.Fatalf("m3u %q txt %q", m3u, txt)
	}
	if b, _ := os.ReadFile(filepath.Join(res.Folder, "01 - track.flac")); string(b) != "hello flac!" {
		t.Fatal("exported file content")
	}
	lists, _ := c.Lists.List()
	if len(lists) != 1 || lists[0].Count != 3 || lists[0].Done != 1 {
		t.Fatalf("list %+v", lists)
	}
}
