package core

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// tests never touch the real credential store
func init() { secrets = newMemStore() }

func testCore(t *testing.T) *Core {
	db, err := OpenDB(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	c := &Core{DB: db, sync: newSyncTracker()}
	c.Bandcamp = newBandcampAgent(c)
	c.Recs = newRecEngine(c)
	c.Lists = newPlaylists(c)
	c.Xfer = newXfer(c)
	c.Slskd = newSlskdRunner(c, t.TempDir())
	return c
}

func msg(t *testing.T, v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func TestLibraryFlow(t *testing.T) {
	c := testCore(t)
	db := c.DB

	// cfg + cache
	db.SetCfg("discogs_user", "erik")
	if db.Cfg("discogs_user") != "erik" {
		t.Fatal("cfg")
	}
	if _, found := db.CachedHit("x"); found {
		t.Fatal("cache should be empty")
	}
	db.SetCachedHit("x", nil)
	if h, found := db.CachedHit("x"); !found || h != nil {
		t.Fatal("cached miss")
	}
	db.SetCachedHit("y", &Hit{Title: "T", URL: "u", Score: 0.9})
	if h, _ := db.CachedHit("y"); h == nil || h.Score != 0.9 {
		t.Fatal("cached hit")
	}

	// Discogs sync: wantlist item
	started := time.Now().UnixMilli()
	err := c.storeItems("discogs", "want", started, 2, func(i int) (ReleaseIn, bool, time.Time) {
		return []ReleaseIn{
			{Artist: "Meat Katie (2)", Title: "Revolutions", DiscogsID: 100, Year: 2005},
			{Artist: "Lee Coombs", Title: "Shiver", DiscogsID: 200},
		}[i], false, time.Now()
	})
	if err != nil {
		t.Fatal(err)
	}
	db.FinishSync("discogs", started, "erik")

	// Bandcamp sync through the agent and a fake window
	bc := c.Bandcamp
	w := &fakeWin{}
	bc.SetWindowFactory(func() BCWindow { return w })
	if err := bc.Sync(false); err != nil {
		t.Fatal(err)
	}
	bc.WindowReady()
	bc.OnNavigated()
	if len(w.execs) != 1 || !strings.Contains(w.execs[0], "collection_summary") {
		t.Fatalf("probe not run: %v", w.nav)
	}
	task := bc.active.id
	send := func(m map[string]any) { m["task"] = task; bc.Handle(msg(t, m)) }
	send(map[string]any{"type": "start", "fan_id": "123", "username": "erik"})
	send(map[string]any{"type": "items", "kind": "wishlist", "items": []map[string]any{
		{"item_type": "album", "tralbum_type": "a", "tralbum_id": 555, "band_name": "Meat Katie",
			"item_title": "Revolutions", "item_url": "https://x.bandcamp.com/album/rev", "added": "14 Feb 2020 10:00:00 GMT"},
		{"item_type": "track", "tralbum_type": "t", "tralbum_id": "777", "band_name": "Someone",
			"item_title": "Other", "item_url": "https://y.bandcamp.com/track/o"},
	}})
	send(map[string]any{"type": "items", "kind": "hidden", "items": []map[string]any{
		{"item_type": "album", "tralbum_type": "a", "tralbum_id": 999, "band_name": "Hid", "item_title": "Den"},
	}})
	send(map[string]any{"type": "done"})
	if st := c.sync.get("bandcamp"); st.State != "idle" {
		t.Fatalf("state %+v", st)
	}
	if bc.active != nil {
		t.Fatal("task still active")
	}

	lib, err := db.Library()
	if err != nil {
		t.Fatal(err)
	}
	byTitle := map[string]LibRelease{}
	for _, r := range lib {
		byTitle[r.Title] = r
	}
	rev := byTitle["Revolutions"]
	if len(lib) != 4 || len(rev.Entries) != 2 || rev.DiscogsID != 100 || rev.BandcampURL == "" {
		t.Fatalf("merge failed: %d releases, rev=%+v", len(lib), rev)
	}
	if !byTitle["Den"].Entries[0].Hidden {
		t.Fatal("hidden flag")
	}

	// Link Bandcamp-only "Other" to Discogs 200 (= Shiver row) -> merge into one row
	other := byTitle["Other"]
	newID, err := db.LinkDiscogs(other.ID, 200)
	if err != nil {
		t.Fatal(err)
	}
	if newID != byTitle["Shiver"].ID {
		t.Fatal("should merge into existing discogs row")
	}
	lib, _ = db.Library()
	if len(lib) != 3 {
		t.Fatalf("after merge %d", len(lib))
	}

	// Second Bandcamp sync without the "Den" item -> entry & orphan release removed
	time.Sleep(5 * time.Millisecond)
	bc.Sync(false)
	bc.OnNavigated()
	task = bc.active.id
	send(map[string]any{"type": "start", "fan_id": 123})
	send(map[string]any{"type": "items", "kind": "wishlist", "items": []map[string]any{
		{"item_type": "album", "tralbum_type": "a", "tralbum_id": 555, "band_name": "Meat Katie", "item_title": "Revolutions", "item_url": "https://x.bandcamp.com/album/rev"},
	}})
	send(map[string]any{"type": "done"})
	lib, _ = db.Library()
	for _, r := range lib {
		if r.Title == "Den" {
			t.Fatal("stale bandcamp item kept")
		}
	}
	info := db.SyncInfo("bandcamp")
	if info.Count != 1 {
		t.Fatalf("sync info %+v", info)
	}
	t.Logf("library: %d releases, bandcamp %+v", len(lib), info)
}

func TestOrigin(t *testing.T) {
	for o, want := range map[string]bool{
		"https://bandcamp.com/login": true, "https://erik.bandcamp.com/x": true,
		"http://bandcamp.com/": false, "https://evilbandcamp.com/": false, "https://bandcamp.com.evil.io/": false,
	} {
		if IsBandcampOrigin(o) != want {
			t.Errorf("%s", o)
		}
	}
}

type fakeWin struct {
	nav, execs    []string
	shown, hidden int
}

func (f *fakeWin) Navigate(u string) { f.nav = append(f.nav, u) }
func (f *fakeWin) Exec(js string)    { f.execs = append(f.execs, js) }
func (f *fakeWin) Show()             { f.shown++ }
func (f *fakeWin) Hide()             { f.hidden++ }

func TestBandcampLoginFlow(t *testing.T) {
	c := testCore(t)
	w := &fakeWin{}
	c.Bandcamp.SetWindowFactory(func() BCWindow { return w })
	c.Bandcamp.Sync(true) // silent: a login request must fail the task, not show the window
	c.Bandcamp.WindowReady()
	id := c.Bandcamp.active.id
	c.Bandcamp.Handle(`{"task":"` + id + `","type":"need_login"}`)
	if w.shown != 0 || c.Bandcamp.active != nil || c.sync.get("bandcamp").Code != "bc_login_needed" {
		t.Fatalf("silent sync: shown=%d active=%v st=%+v", w.shown, c.Bandcamp.active, c.sync.get("bandcamp"))
	}
	c.Bandcamp.Sync(false)
	id = c.Bandcamp.active.id
	c.Bandcamp.Handle(`{"task":"` + id + `","type":"need_login"}`)
	if w.shown != 1 {
		t.Fatal("window not shown for login")
	}
	c.Bandcamp.Handle(`{"task":"other","type":"done"}`) // stale task id is ignored
	if c.Bandcamp.active == nil {
		t.Fatal("stale message finished the task")
	}
	c.Bandcamp.Handle(`{"task":"` + id + `","type":"start"}`)
	c.Bandcamp.Handle(`{"task":"` + id + `","type":"done"}`)
	if w.hidden != 1 {
		t.Fatal("window not hidden after login")
	}
}
