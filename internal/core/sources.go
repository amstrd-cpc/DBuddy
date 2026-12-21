package core

import (
	"context"
	"fmt"
	"log"
	"math"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Hit is the search result for a track (cached as is).
type Hit struct {
	Title            string  `json:"title"`
	URL              string  `json:"url"`
	ID               string  `json:"id"`
	Source           string  `json:"source"`
	Score            float64 `json:"score"`
	OK               bool    `json:"ok"`
	Manual           bool    `json:"manual,omitempty"`
	Duration         float64 `json:"duration,omitempty"`
	CosineID         string  `json:"cosine_id,omitempty"`
	DiscogsReleaseID int     `json:"discogs_release_id,omitempty"`
	Stream           string  `json:"stream,omitempty"` // direct audio stream (Bandcamp, local file)
	Artist           string  `json:"artist,omitempty"`
}

type Core struct {
	DB           *DB
	Discogs      *Api
	Cosine       *Api
	YT           *YtDlp
	Bandcamp     *BandcampAgent
	Recs         *RecEngine
	CosinePoller *cosinePoller
	Lists        *Playlists
	Xfer         *Xfer
	Slskd        *SlskdRunner // built-in Soulseek client
	sync         *syncTracker
	OpenURL      func(string) error
	// WindowAction handles minimise | maximise | close for the frameless window
	WindowAction func(string)
	// PickFolder shows the system folder picker; nil where there is no window
	PickFolder func(title string) (string, error)
}

func New() (*Core, error) {
	dir := DataDir()
	db, err := OpenDB(filepath.Join(dir, "dbuddy.db"))
	if err != nil {
		return nil, err
	}
	db.ImportLegacy(dir)
	c := &Core{DB: db, YT: NewYtDlp(dir), sync: newSyncTracker()}
	c.Bandcamp = newBandcampAgent(c)
	c.Recs = newRecEngine(c)
	c.CosinePoller = &cosinePoller{c: c, wake: make(chan struct{}, 1)}
	c.Lists = newPlaylists(c)
	c.Xfer = newXfer(c)
	c.Slskd = newSlskdRunner(c, filepath.Join(dir, "slskd"))
	// older versions had "slskd downloads folder" for local playback: that is folder mode, in place
	if dir := db.Cfg("slskd_dir"); dir != "" && db.Cfg("xfer_mode") == "" {
		db.SetCfg("xfer_mode", "folder")
		db.SetCfg("xfer_folder", dir)
		db.SetCfg("xfer_in_place", "1")
		db.SetCfg("slskd_dir", "")
	}
	// Discogs: 60 requests/min with a token; cosine: 120/min
	c.Discogs = NewApi("https://api.discogs.com", 1100*time.Millisecond,
		func() string { return "Discogs token=" + c.DB.Cfg("discogs_token") })
	c.Cosine = NewApi("https://cosine.club/api/v1", 500*time.Millisecond,
		func() string { return "Bearer " + c.DB.Cfg("cosine_key") })
	return c, nil
}

// ---------- cosine.club ----------

type cosineSource struct {
	Platform          string  `json:"platform"`
	PlatformReleaseID FlexInt `json:"platform_release_id"`
	URL               string  `json:"url"`
}

type cosineTrack struct {
	ID      flexString     `json:"id"`
	Name    string         `json:"name"`
	VideoID string         `json:"video_id"`
	Score   *float64       `json:"score"`
	Sources []cosineSource `json:"sources"`
}

func (x cosineTrack) discogs() cosineSource {
	for _, s := range x.Sources {
		if s.Platform == "discogs" {
			return s
		}
	}
	return cosineSource{}
}

// flexString accepts an id as a string or a number.
type flexString string

func (f *flexString) UnmarshalJSON(b []byte) error {
	s := string(b)
	if s == "null" {
		*f = ""
		return nil
	}
	if uq, err := strconv.Unquote(s); err == nil {
		s = uq
	}
	*f = flexString(s)
	return nil
}

func ytURL(id string) string {
	if id == "" {
		return ""
	}
	return "https://www.youtube.com/watch?v=" + id
}

func (c *Core) cosineSearch(ctx context.Context, t Track) ([]Hit, error) {
	q := t.Short()
	if r := []rune(q); len(r) > 200 {
		q = string(r[:200])
	}
	var res struct {
		Data []cosineTrack `json:"data"`
	}
	if err := c.Cosine.Call(ctx, "GET", "/search", url.Values{"q": {q}, "limit": {"10"}}, &res); err != nil {
		return nil, err
	}
	out := make([]Hit, 0, len(res.Data))
	for _, x := range res.Data {
		out = append(out, Hit{Title: x.Name, ID: x.VideoID, URL: ytURL(x.VideoID),
			CosineID: string(x.ID), DiscogsReleaseID: int(x.discogs().PlatformReleaseID)})
	}
	return out, nil
}

// ---------- Discogs ----------

type discogsSearch struct {
	Results []struct {
		ID int `json:"id"`
	} `json:"results"`
}

type discogsRelease struct {
	ID          int      `json:"id"`
	Title       string   `json:"title"`
	ArtistsSort string   `json:"artists_sort"`
	Year        int      `json:"year"`
	URI         string   `json:"uri"`
	Thumb       string   `json:"thumb"`
	Genres      []string `json:"genres"`
	Styles      []string `json:"styles"`
	Labels      []struct {
		Name  string `json:"name"`
		Catno string `json:"catno"`
	} `json:"labels"`
	Videos []struct {
		URI      string  `json:"uri"`
		Title    string  `json:"title"`
		Duration float64 `json:"duration"`
	} `json:"videos"`
}

func (c *Core) discogsFind(ctx context.Context, t Track, fallback bool) ([]int, error) {
	var res discogsSearch
	err := c.Discogs.Call(ctx, "GET", "/database/search", url.Values{
		"artist": {t.Artist}, "track": {t.Title}, "type": {"release"}, "per_page": {"5"}}, &res)
	if err != nil {
		return nil, err
	}
	if len(res.Results) == 0 && fallback {
		err = c.Discogs.Call(ctx, "GET", "/database/search", url.Values{
			"q": {t.Short()}, "type": {"release"}, "per_page": {"5"}}, &res)
		if err != nil {
			return nil, err
		}
	}
	ids := make([]int, 0, len(res.Results))
	for _, r := range res.Results {
		ids = append(ids, r.ID)
	}
	return ids, nil
}

func (c *Core) discogsSearch(ctx context.Context, t Track) ([]Hit, error) {
	ids, err := c.discogsFind(ctx, t, false)
	if err != nil {
		return nil, err
	}
	var out []Hit
	for i, id := range ids {
		if i == 3 {
			break
		}
		var rel discogsRelease
		if err := c.Discogs.Call(ctx, "GET", fmt.Sprintf("/releases/%d", id), nil, &rel); err != nil {
			return out, err
		}
		for _, v := range rel.Videos {
			if m := YTID.FindStringSubmatch(v.URI); m != nil {
				out = append(out, Hit{Title: v.Title, URL: v.URI, ID: m[1], Duration: v.Duration, DiscogsReleaseID: id})
			}
		}
	}
	if len(ids) > 0 && len(out) == 0 { // no videos, but keep the release for the wantlist
		out = append(out, Hit{Title: t.Raw, DiscogsReleaseID: ids[0]})
	}
	return out, nil
}

type Release struct {
	ID     int      `json:"id"`
	Artist string   `json:"artist"`
	Name   string   `json:"name"`
	Thumb  string   `json:"thumb,omitempty"`
	Genres []string `json:"genres,omitempty"`
	Styles []string `json:"styles,omitempty"`
	Title  string   `json:"title"`
	Year   int      `json:"year,omitempty"`
	Labels string   `json:"labels"`
	URL    string   `json:"url"`
}

func (c *Core) DiscogsRelease(ctx context.Context, t Track, rid int) (*Release, error) {
	if rid == 0 {
		ids, err := c.discogsFind(ctx, t, true)
		if err != nil {
			return nil, err
		}
		if len(ids) == 0 {
			return nil, nil
		}
		rid = ids[0]
	}
	var r discogsRelease
	if err := c.Discogs.Call(ctx, "GET", fmt.Sprintf("/releases/%d", rid), nil, &r); err != nil {
		return nil, err
	}
	var labels []string
	for _, l := range r.Labels {
		labels = append(labels, strings.TrimSpace(l.Name+" "+l.Catno))
	}
	return &Release{ID: r.ID, Artist: discogsSuffix.ReplaceAllString(r.ArtistsSort, ""), Name: r.Title, Thumb: r.Thumb,
		Genres: GenresFromDiscogs(r.Genres, r.Styles), Styles: r.Styles,
		Title: r.ArtistsSort + " – " + r.Title, Year: r.Year,
		Labels: strings.Join(labels, ", "), URL: r.URI}, nil
}

func (c *Core) DiscogsInCollection(ctx context.Context, user string, rid int) (int, error) {
	var res struct {
		Releases []any `json:"releases"`
	}
	err := c.Discogs.Call(ctx, "GET", fmt.Sprintf("/users/%s/collection/releases/%d", url.PathEscape(user), rid), nil, &res)
	if IsStatus(err, 404) {
		return 0, nil
	}
	return len(res.Releases), err
}

// ---------- search chain ----------

type provider struct {
	name   string
	search func(context.Context, Track) ([]Hit, error)
}

func (c *Core) ytProvider(prefix string, q func(Track) string) func(context.Context, Track) ([]Hit, error) {
	return func(ctx context.Context, t Track) ([]Hit, error) {
		es, err := c.YT.Search(ctx, prefix, q(t), 6)
		if err != nil {
			return nil, err
		}
		out := make([]Hit, 0, len(es))
		for _, e := range es {
			u := e.WebpageURL
			if u == "" {
				u = e.URL
			}
			if u == "" && prefix == "ytsearch" {
				u = ytURL(e.ID)
			}
			h := Hit{Title: e.Title, URL: u, Duration: e.Duration}
			if prefix == "ytsearch" {
				h.ID = e.ID
			}
			out = append(out, h)
		}
		return out, nil
	}
}

func (c *Core) providers() []provider {
	var p []provider
	if c.DB.Cfg("cosine_key") != "" {
		p = append(p, provider{"cosine", c.cosineSearch})
	}
	if c.DB.Cfg("discogs_token") != "" {
		p = append(p, provider{"discogs", c.discogsSearch})
	}
	return append(p,
		provider{"youtube", c.ytProvider("ytsearch", Track.Query)},
		provider{"youtube-short", c.ytProvider("ytsearch", Track.Short)},
		provider{"soundcloud", c.ytProvider("scsearch", Track.Query)},
	)
}

func round3(x float64) float64 { return math.Round(x*1000) / 1000 }

// Resolve walks the chain until a match clears the threshold. nil means nothing was found.
func (c *Core) Resolve(ctx context.Context, t Track, th float64) *Hit {
	var best *Hit
	cosineID, releaseID := "", 0
	for _, p := range c.providers() {
		if ctx.Err() != nil {
			break
		}
		cands, err := p.search(ctx, t)
		if err != nil {
			log.Printf("%s: %v", p.name, err)
		}
		for _, h := range cands {
			s := Score(t, h.Title, h.Duration)
			if s >= th {
				if cosineID == "" {
					cosineID = h.CosineID
				}
				if releaseID == 0 {
					releaseID = h.DiscogsReleaseID
				}
			}
			if h.URL != "" && (best == nil || s > best.Score) {
				h.Source, h.Score = p.name, round3(s)
				hh := h
				best = &hh
			}
		}
		if best != nil && best.Score >= th {
			break
		}
	}
	if best != nil {
		best.OK = best.Score >= th
		if cosineID != "" {
			best.CosineID = cosineID
		}
		if releaseID != 0 {
			best.DiscogsReleaseID = releaseID
		}
		return best
	}
	if cosineID != "" || releaseID != 0 {
		return &Hit{Source: "meta", CosineID: cosineID, DiscogsReleaseID: releaseID}
	}
	return nil
}

// ---------- cosine: similar tracks ----------

type Similar struct {
	Name     string      `json:"name"`
	Score    *float64    `json:"score"`
	ID       string      `json:"id"`
	URL      string      `json:"url"`
	CosineID string      `json:"cosine_id"`
	Manual   [][2]string `json:"manual"`
}

func (c *Core) Similar(ctx context.Context, t Track, cid string, limit int) ([]Similar, error) {
	if cid == "" {
		hits, err := c.cosineSearch(ctx, t)
		if err != nil {
			return nil, err
		}
		for _, h := range hits {
			if Score(t, h.Title, 0) >= 0.8 {
				cid = h.CosineID
				break
			}
		}
	}
	if cid == "" {
		return []Similar{}, nil
	}
	return c.similarByTrack(ctx, cid, limit)
}
