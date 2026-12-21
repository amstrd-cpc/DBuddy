package core

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/url"
	"strings"
	"sync"
	"time"
)

// ---------- sync state ----------

type SyncStatus struct {
	State   string         `json:"state"` // idle | running | error
	Code    string         `json:"code,omitempty"`
	Args    map[string]any `json:"args,omitempty"`
	Message string         `json:"message,omitempty"` // raw error text when there is no code
	Info    SyncInfo       `json:"info"`
}

type syncTracker struct {
	mu sync.Mutex
	st map[string]SyncStatus
}

func newSyncTracker() *syncTracker { return &syncTracker{st: map[string]SyncStatus{}} }

func (t *syncTracker) set(source, state, code string, kv ...any) {
	s := SyncStatus{State: state, Code: code}
	if code != "" && len(kv) > 0 {
		s.Args = uerr(code, kv...).Args
	}
	t.mu.Lock()
	t.st[source] = s
	t.mu.Unlock()
}

func (t *syncTracker) fail(source string, err error) {
	s := SyncStatus{State: "error", Message: err.Error()}
	if ue, ok := asUserError(err); ok {
		s.Code, s.Args, s.Message = ue.Code, ue.Args, ue.Detail
	}
	t.mu.Lock()
	t.st[source] = s
	t.mu.Unlock()
}

func (t *syncTracker) get(source string) SyncStatus {
	t.mu.Lock()
	defer t.mu.Unlock()
	s, ok := t.st[source]
	if !ok {
		s.State = "idle"
	}
	return s
}

func (c *Core) SyncStatus() map[string]SyncStatus {
	out := map[string]SyncStatus{}
	for _, src := range []string{"discogs", "bandcamp", "recs"} {
		s := c.sync.get(src)
		s.Info = c.DB.SyncInfo(src)
		out[src] = s
	}
	return out
}

// ---------- Discogs: wantlist and collection ----------

type discogsListItem struct {
	ID        int    `json:"id"`
	DateAdded string `json:"date_added"`
	Basic     struct {
		ID      int      `json:"id"`
		Title   string   `json:"title"`
		Year    int      `json:"year"`
		Thumb   string   `json:"thumb"`
		Genres  []string `json:"genres"`
		Styles  []string `json:"styles"`
		Artists []struct {
			Name string `json:"name"`
		} `json:"artists"`
		Labels []struct {
			Name  string `json:"name"`
			Catno string `json:"catno"`
		} `json:"labels"`
	} `json:"basic_information"`
}

func (d discogsListItem) release() ReleaseIn {
	var artists []string
	for _, a := range d.Basic.Artists {
		artists = append(artists, discogsSuffix.ReplaceAllString(a.Name, ""))
	}
	label := ""
	if len(d.Basic.Labels) > 0 {
		label = strings.TrimSpace(d.Basic.Labels[0].Name + " " + d.Basic.Labels[0].Catno)
	}
	id := d.Basic.ID
	if id == 0 {
		id = d.ID
	}
	return ReleaseIn{Artist: strings.Join(artists, ", "), Title: d.Basic.Title, Year: d.Basic.Year,
		Label: label, ArtURL: d.Basic.Thumb, DiscogsID: id,
		Genres: GenresFromDiscogs(d.Basic.Genres, d.Basic.Styles), Styles: d.Basic.Styles}
}

func (c *Core) StartDiscogsSync() error {
	user := c.DB.Cfg("discogs_user")
	if user == "" || c.DB.Cfg("discogs_token") == "" {
		return uerr("discogs_not_connected")
	}
	if c.sync.get("discogs").State == "running" {
		return nil
	}
	c.sync.set("discogs", "running", "sync_starting")
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
		defer cancel()
		started := time.Now().UnixMilli()
		err := c.discogsSync(ctx, user, started)
		if err == nil {
			_, err = c.DB.FinishSync("discogs", started, user)
		}
		if err != nil {
			log.Printf("discogs sync: %v", err)
			c.DB.SyncFailed("discogs", err)
			c.sync.fail("discogs", err)
			return
		}
		c.sync.set("discogs", "idle", "")
		c.Recs.Kick()
	}()
	return nil
}

func (c *Core) discogsSync(ctx context.Context, user string, started int64) error {
	lists := []struct{ list, path, field string }{
		{"want", "/users/%s/wants", "wants"},
		{"collection", "/users/%s/collection/folders/0/releases", "releases"},
	}
	for _, l := range lists {
		for page, pages := 1, 1; page <= pages; page++ {
			c.sync.set("discogs", "running", "sync_page", "list", l.list, "page", page, "pages", pages)
			var raw map[string]json.RawMessage
			err := c.Discogs.Call(ctx, "GET", fmt.Sprintf(l.path, url.PathEscape(user)),
				url.Values{"per_page": {"100"}, "page": {fmt.Sprint(page)}}, &raw)
			if err != nil {
				return fmt.Errorf("%s: %w", l.list, err)
			}
			var pg struct {
				Pages int `json:"pages"`
			}
			json.Unmarshal(raw["pagination"], &pg)
			pages = max(pg.Pages, 1)
			var items []discogsListItem
			if err := json.Unmarshal(raw[l.field], &items); err != nil {
				return fmt.Errorf("%s: %w", l.list, err)
			}
			if err := c.storeItems("discogs", l.list, started, len(items), func(i int) (ReleaseIn, bool, time.Time) {
				t, _ := time.Parse(time.RFC3339, items[i].DateAdded)
				return items[i].release(), false, t
			}); err != nil {
				return err
			}
		}
	}
	return nil
}

func (c *Core) storeItems(source, list string, started int64, n int, item func(int) (ReleaseIn, bool, time.Time)) error {
	tx, err := c.DB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for i := 0; i < n; i++ {
		r, hidden, added := item(i)
		if r.Title == "" && r.Artist == "" {
			continue
		}
		id, err := UpsertRelease(tx, r)
		if err != nil {
			return err
		}
		if err := PutEntry(tx, id, source, list, hidden, added, started); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// AddEntry records a single addition (after "Add to wantlist" in the UI).
func (c *Core) AddEntry(r ReleaseIn, libID int64, source, list string) error {
	if libID != 0 && r.DiscogsID != 0 {
		id, err := c.DB.LinkDiscogs(libID, r.DiscogsID)
		if err != nil {
			return err
		}
		libID = id
	}
	tx, err := c.DB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	id := libID
	if id == 0 {
		if id, err = UpsertRelease(tx, r); err != nil {
			return err
		}
	}
	if err := PutEntry(tx, id, source, list, false, time.Now(), time.Now().UnixMilli()); err != nil {
		return err
	}
	return tx.Commit()
}

// ---------- playing a library release ----------

type PlayItem struct {
	Title string `json:"title"`
	Hit   *Hit   `json:"hit"`
}

func (c *Core) PlayRelease(ctx context.Context, id int64) ([]PlayItem, error) {
	r, err := c.DB.ReleaseByID(id)
	if err != nil {
		return nil, err
	}
	label := strings.TrimSpace(r.Artist + " — " + r.Title)
	var errs []string
	if r.BandcampURL != "" {
		items, err := bandcampPlayItems(ctx, c, r.BandcampURL, r.Artist)
		if err == nil {
			return items, nil
		}
		errs = append(errs, "bandcamp: "+err.Error())
	}
	if r.DiscogsID != 0 && c.DB.Cfg("discogs_token") != "" {
		var rel discogsRelease
		err := c.Discogs.Call(ctx, "GET", fmt.Sprintf("/releases/%d", r.DiscogsID), nil, &rel)
		if err == nil {
			var out []PlayItem
			for _, v := range rel.Videos {
				if m := YTID.FindStringSubmatch(v.URI); m != nil {
					out = append(out, PlayItem{Title: v.Title, Hit: &Hit{Title: v.Title, URL: v.URI, ID: m[1],
						Duration: v.Duration, Source: "discogs", Score: 1, OK: true}})
				}
			}
			if len(out) > 0 {
				return out, nil
			}
			errs = append(errs, "discogs: release has no videos")
		} else {
			errs = append(errs, "discogs: "+err.Error())
		}
	}
	// last resort: search YouTube for "artist title"
	t := Track{Raw: label, Artist: r.Artist, Title: r.Title}
	es, err := c.YT.Search(ctx, "ytsearch", t.Short(), 5)
	if err == nil {
		for _, e := range es {
			if s := Score(t, e.Title, 0); s >= 0.6 && e.ID != "" {
				return []PlayItem{{Title: label + " (YouTube)", Hit: &Hit{Title: e.Title, URL: ytURL(e.ID), ID: e.ID,
					Source: "youtube", Score: round3(s), OK: true}}}, nil
			}
		}
		errs = append(errs, "youtube: nothing similar")
	} else {
		errs = append(errs, "youtube: "+err.Error())
	}
	return nil, uerr("nothing_to_play", joinErrs(errs))
}
