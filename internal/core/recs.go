package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"sort"
	"strings"
	"sync"
	"time"
)

// ---------- recommendation engine ----------
//
// Seeds are the releases in the library. Wantlist and wishlist entries weigh more than
// collection entries: they are closer to what the user is hunting right now.
//
// Sources:
//   cosine.club  POST /links/lookup maps Discogs and Bandcamp release links to cosine tracks,
//                POST /tracks/match returns similar tracks for up to 50 of them per request.
//   Bandcamp     the "you may also like" footer of each Bandcamp release page.
//
// Every recommendation inherits the genre and style of the seeds that point to it, so a
// metal wishlist and a house wantlist never get mixed.

const (
	weightWant       = 2.0
	weightCollection = 1.0
	seedLimit        = 400
	tracksPerSeed    = 3
	bcPagesPerRun    = 150
	bcWorkers        = 4
)

type RecEngine struct {
	c    *Core
	kick chan struct{}
	mu   sync.Mutex
}

func newRecEngine(c *Core) *RecEngine { return &RecEngine{c: c, kick: make(chan struct{}, 1)} }

// Kick asks for a new run soon (after a sync, or from the Refresh button).
func (e *RecEngine) Kick() {
	select {
	case e.kick <- struct{}{}:
	default:
	}
}

func (e *RecEngine) Start() {
	go func() {
		time.Sleep(40 * time.Second)
		e.Kick()
		for {
			select {
			case <-e.kick:
			case <-time.After(12 * time.Hour):
			}
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Hour)
			if err := e.Run(ctx); err != nil {
				log.Printf("recs: %v", err)
				e.c.sync.fail("recs", err)
			} else {
				e.c.sync.set("recs", "idle", "")
			}
			cancel()
		}
	}()
}

type seed struct {
	ID          int64
	Artist      string
	Title       string
	Weight      float64
	DiscogsID   int
	BandcampURL string
	Genre       string
	Style       string
}

func (e *RecEngine) seeds() ([]seed, error) {
	rows, err := e.c.DB.Query(`SELECT r.id, r.artist, r.title, COALESCE(r.discogs_id,0), COALESCE(r.bandcamp_url,''),
		COALESCE(r.genres,''), COALESCE(r.styles,''),
		MAX(CASE WHEN e.list='want' THEN 1 ELSE 0 END), MAX(COALESCE(e.added_at,0))
		FROM releases r JOIN entries e ON e.release_id=r.id
		GROUP BY r.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	now := time.Now().Unix()
	var out []seed
	for rows.Next() {
		var s seed
		var g, st string
		var want int
		var added int64
		if err := rows.Scan(&s.ID, &s.Artist, &s.Title, &s.DiscogsID, &s.BandcampURL, &g, &st, &want, &added); err != nil {
			return nil, err
		}
		s.Weight = weightCollection
		if want == 1 {
			s.Weight = weightWant
		}
		if added > 0 && now-added < 90*24*3600 {
			s.Weight *= 1.3 // recent additions say more about current taste
		}
		if gs := parseList(g); len(gs) > 0 {
			s.Genre = gs[0]
		}
		if ss := parseList(st); len(ss) > 0 {
			s.Style = ss[0]
		}
		out = append(out, s)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Weight > out[j].Weight })
	if len(out) > seedLimit {
		out = out[:seedLimit]
	}
	return out, rows.Err()
}

// feedback: wanted/saved recommendations strengthen their seeds, dismissed ones weaken them
func (e *RecEngine) feedback() map[int64]float64 {
	rows, err := e.c.DB.Query(`SELECT s.release_id,
		SUM(CASE WHEN r.state IN ('wanted','saved') THEN 1 ELSE 0 END),
		SUM(CASE WHEN r.state='dismissed' THEN 1 ELSE 0 END)
		FROM rec_seeds s JOIN recs r ON r.key=s.rec_key GROUP BY s.release_id`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	out := map[int64]float64{}
	for rows.Next() {
		var id int64
		var w, d float64
		if rows.Scan(&id, &w, &d) == nil {
			out[id] = (1 + 0.3*w) / (1 + 0.2*d)
		}
	}
	return out
}

type candidate struct {
	key, kind, source      string
	artist, title, name    string
	videoID, url, art      string
	discogsID              int
	bandcampURL            string
	score                  float64
	contrib                map[int64]float64
	genreVotes, styleVotes map[string]float64
}

type candidates map[string]*candidate

// clone copies candidates deeply, so adding to the copy never changes the original.
func (cs candidates) clone() candidates {
	out := make(candidates, len(cs))
	for k, c := range cs {
		x := *c
		x.contrib, x.genreVotes, x.styleVotes = map[int64]float64{}, map[string]float64{}, map[string]float64{}
		for a, b := range c.contrib {
			x.contrib[a] = b
		}
		for a, b := range c.genreVotes {
			x.genreVotes[a] = b
		}
		for a, b := range c.styleVotes {
			x.styleVotes[a] = b
		}
		out[k] = &x
	}
	return out
}

func (cs candidates) add(c *candidate, s seed, w float64) {
	x, ok := cs[c.key]
	if !ok {
		c.contrib, c.genreVotes, c.styleVotes = map[int64]float64{}, map[string]float64{}, map[string]float64{}
		cs[c.key] = c
		x = c
	}
	x.score += w
	x.contrib[s.ID] += w
	if s.Genre != "" {
		x.genreVotes[s.Genre] += w
	}
	if s.Style != "" {
		x.styleVotes[s.Style] += w
	}
}

func top(votes map[string]float64) string {
	best, bw := "", 0.0
	for k, v := range votes {
		if v > bw || (v == bw && k < best) {
			best, bw = k, v
		}
	}
	return best
}

// Run rebuilds the recommendation list.
func (e *RecEngine) Run(ctx context.Context) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	c := e.c
	c.sync.set("recs", "running", "rec_seeds")
	e.backfillGenres()
	seeds, err := e.seeds()
	if err != nil {
		return err
	}
	if len(seeds) == 0 {
		return nil
	}
	fb := e.feedback()
	for i := range seeds {
		if f, ok := fb[seeds[i].ID]; ok {
			seeds[i].Weight *= f
		}
	}
	// Results are published as they come in: after cosine, then every few Bandcamp
	// pages, so the feed fills up while a long first run is still going.
	runAt := time.Now().UnixMilli()
	cosine := candidates{}
	var errs []string
	if c.DB.Cfg("cosine_key") != "" {
		if err := e.cosine(ctx, seeds, cosine); err != nil {
			errs = append(errs, "cosine: "+err.Error())
		}
	}
	var pubMu sync.Mutex
	publish := func(final bool) (int, error) {
		pubMu.Lock()
		defer pubMu.Unlock()
		all := cosine.clone()
		if err := e.bcCandidates(seeds, all); err != nil {
			return 0, err
		}
		e.dropOwned(all)
		return len(all), e.store(seeds, all, runAt, final)
	}
	if _, err := publish(false); err != nil {
		return err
	}
	if err := e.fetchPages(ctx, seeds, func() { publish(false) }); err != nil {
		errs = append(errs, "bandcamp: "+err.Error())
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	n, err := publish(true)
	if err != nil {
		return err
	}
	if n == 0 && len(errs) > 0 {
		return fmt.Errorf("%s", joinErrs(errs))
	}
	if len(errs) > 0 {
		log.Printf("recs: partial: %s", joinErrs(errs))
	}
	return nil
}

// backfillGenres asks for one Discogs sync when releases synced by an older version
// have no genres yet.
func (e *RecEngine) backfillGenres() {
	c := e.c
	if c.DB.Cfg("genres_backfill") == "1" || c.DB.Cfg("discogs_token") == "" {
		return
	}
	var n int
	c.DB.QueryRow(`SELECT count(*) FROM releases WHERE discogs_id IS NOT NULL AND genres IS NULL`).Scan(&n)
	c.DB.SetCfg("genres_backfill", "1")
	if n > 0 {
		c.StartDiscogsSync()
	}
}

// ---------- cosine.club ----------

type cosineSourceT struct {
	Platform          string  `json:"platform"`
	PlatformReleaseID FlexInt `json:"platform_release_id"`
	URL               string  `json:"url"`
}

type cosineTrackT struct {
	ID       flexString      `json:"id"`
	Name     string          `json:"name"`
	Artist   string          `json:"artist"`
	Title    string          `json:"title"`
	Score    float64         `json:"score"`
	VideoID  string          `json:"video_id"`
	VideoURL string          `json:"video_url"`
	Sources  []cosineSourceT `json:"sources"`
}

func (t cosineTrackT) displayName() string {
	if t.Name != "" {
		return t.Name
	}
	return strings.TrimSpace(t.Artist + " - " + t.Title)
}

type linkResult struct {
	Input  string         `json:"input"`
	Status string         `json:"status"`
	Tracks []cosineTrackT `json:"tracks"`
	Items  []struct {
		Status string         `json:"status"`
		Tracks []cosineTrackT `json:"tracks"`
	} `json:"items"`
}

func seedURL(s seed) string {
	if s.DiscogsID != 0 {
		return fmt.Sprintf("https://www.discogs.com/release/%d", s.DiscogsID)
	}
	return s.BandcampURL
}

// lookupTracks fills release_tracks for seeds that were never looked up (or long ago),
// and returns the seeds cosine.club does not know.
func (e *RecEngine) lookupTracks(ctx context.Context, seeds []seed) ([]seed, error) {
	var unknown []seed
	c := e.c
	stale := time.Now().Add(-30 * 24 * time.Hour).Unix()
	byURL := map[string]seed{}
	var urls []string
	for _, s := range seeds {
		u := seedURL(s)
		if u == "" {
			continue
		}
		var at sql.NullInt64
		c.DB.QueryRow(`SELECT cosine_at FROM releases WHERE id=?`, s.ID).Scan(&at)
		if at.Valid && at.Int64 > stale {
			continue
		}
		byURL[u] = s
		urls = append(urls, u)
	}
	for i := 0; i < len(urls); i += 200 {
		if ctx.Err() != nil {
			return unknown, ctx.Err()
		}
		batch := urls[i:min(i+200, len(urls))]
		c.sync.set("recs", "running", "rec_lookup", "n", i, "total", len(urls))
		var res struct {
			Data struct {
				Results []linkResult `json:"results"`
			} `json:"data"`
		}
		if err := c.Cosine.CallJSON(ctx, "POST", "/links/lookup", nil, map[string]any{"urls": batch}, &res); err != nil {
			return unknown, err
		}
		now := time.Now().Unix()
		for j, r := range res.Data.Results {
			in := r.Input
			if in == "" && j < len(batch) {
				in = batch[j]
			}
			s, ok := byURL[in]
			if !ok {
				continue
			}
			tracks := r.Tracks
			pending := r.Status == "pending"
			for _, it := range r.Items {
				tracks = append(tracks, it.Tracks...)
				if it.Status == "pending" {
					pending = true
				}
			}
			for k, t := range tracks {
				if k >= 8 || t.ID == "" {
					break
				}
				c.DB.Exec(`INSERT OR REPLACE INTO release_tracks(release_id,cosine_id,name) VALUES(?,?,?)`, s.ID, string(t.ID), t.displayName())
			}
			if len(tracks) == 0 && !pending {
				unknown = append(unknown, s)
			}
			at := now
			if pending {
				at = now - 27*24*3600 // cosine is still analysing: look again in a few days
			}
			c.DB.Exec(`UPDATE releases SET cosine_at=? WHERE id=?`, at, s.ID)
		}
	}
	return unknown, nil
}

// autoSubmit sends releases cosine.club does not know for analysis, wanted ones first,
// keeping part of the daily allowance free for manual submissions.
func (e *RecEngine) autoSubmit(ctx context.Context, unknown []seed) {
	c := e.c
	if c.DB.Cfg("cosine_autosubmit") == "0" || len(unknown) == 0 {
		return
	}
	budget := 50
	if a := c.CosineAllowance(); a != nil {
		budget = min(budget, a.Remaining-30)
	}
	var urls []string
	for _, s := range unknown { // seeds come sorted by weight, wanted first
		if len(urls) >= budget {
			break
		}
		if u := seedURL(s); u != "" && submittable(u) {
			urls = append(urls, u)
		}
	}
	if len(urls) == 0 {
		return
	}
	if _, err := c.CosineSubmit(ctx, urls); err != nil {
		log.Printf("recs: submit to cosine: %v", err)
	}
}

func (e *RecEngine) cosine(ctx context.Context, seeds []seed, cands candidates) error {
	c := e.c
	unknown, err := e.lookupTracks(ctx, seeds)
	if err != nil {
		return err
	}
	e.autoSubmit(ctx, unknown)
	// seeds cosine knows only through an analysed link (no catalog tracks)
	for _, s := range seeds {
		var n int
		c.DB.QueryRow(`SELECT count(*) FROM release_tracks WHERE release_id=?`, s.ID).Scan(&n)
		if n > 0 {
			continue
		}
		st, ok := c.CosineLink(seedURL(s))
		if !ok || !st.Ready() {
			continue
		}
		sims, err := c.similarForLink(ctx, st, 10)
		if err != nil {
			continue
		}
		for _, x := range sims {
			if x.CosineID == "" {
				continue
			}
			t, _ := Parse(x.Name)
			cd := &candidate{key: "c:" + x.CosineID, kind: "track", source: "cosine", artist: t.Artist, title: t.Title,
				name: x.Name, videoID: x.ID, url: x.URL}
			sc := 0.5
			if x.Score != nil && *x.Score > 0 {
				sc = *x.Score
			}
			cands.add(cd, s, s.Weight*sc)
		}
	}
	type seedTrack struct {
		s        seed
		id, name string
	}
	var sts []seedTrack
	for _, s := range seeds {
		rows, err := c.DB.Query(`SELECT cosine_id, name FROM release_tracks WHERE release_id=? LIMIT ?`, s.ID, tracksPerSeed)
		if err != nil {
			return err
		}
		for rows.Next() {
			var st seedTrack
			st.s = s
			if rows.Scan(&st.id, &st.name) == nil && st.name != "" {
				sts = append(sts, st)
			}
		}
		rows.Close()
	}
	for i := 0; i < len(sts); i += 50 {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		batch := sts[i:min(i+50, len(sts))]
		c.sync.set("recs", "running", "rec_similar", "n", i, "total", len(sts))
		names := make([]string, len(batch))
		for k, st := range batch {
			names[k] = st.name
		}
		var res struct {
			Data struct {
				Results []struct {
					Name          string         `json:"name"`
					Track         *cosineTrackT  `json:"track"`
					SimilarTracks []cosineTrackT `json:"similar_tracks"`
				} `json:"results"`
			} `json:"data"`
		}
		if err := c.Cosine.CallJSON(ctx, "POST", "/tracks/match", nil, map[string]any{"names": names, "similar_limit": 10}, &res); err != nil {
			return err
		}
		for k, r := range res.Data.Results {
			if k >= len(batch) || r.Track == nil {
				continue
			}
			st := batch[k]
			if string(r.Track.ID) != st.id {
				continue // matched a different recording with the same name
			}
			for _, t := range r.SimilarTracks {
				if t.ID == "" {
					continue
				}
				cd := &candidate{key: "c:" + string(t.ID), kind: "track", source: "cosine",
					artist: t.Artist, title: t.Title, name: t.displayName(), videoID: t.VideoID, url: t.VideoURL}
				if cd.url == "" && t.VideoID != "" {
					cd.url = ytURL(t.VideoID)
				}
				for _, src := range t.Sources {
					switch src.Platform {
					case "discogs":
						cd.discogsID = int(src.PlatformReleaseID)
					case "bandcamp":
						cd.bandcampURL = normalizeBCURL(src.URL)
					}
				}
				sc := t.Score
				if sc <= 0 {
					sc = 0.5
				}
				cands.add(cd, st.s, st.s.Weight*sc)
			}
		}
	}
	return nil
}

// ---------- Bandcamp "you may also like" ----------

// fetchPages reads the Bandcamp pages of seeds that were never read (or long ago),
// a few at a time; onBatch is called every few pages so results can be published early.
func (e *RecEngine) fetchPages(ctx context.Context, seeds []seed, onBatch func()) error {
	c := e.c
	stale := time.Now().Add(-14 * 24 * time.Hour).Unix()
	var todo []seed
	for _, s := range seeds {
		if s.BandcampURL == "" {
			continue
		}
		var at sql.NullInt64
		c.DB.QueryRow(`SELECT bc_page_at FROM releases WHERE id=?`, s.ID).Scan(&at)
		if !at.Valid || at.Int64 < stale {
			todo = append(todo, s)
		}
	}
	if len(todo) > bcPagesPerRun {
		todo = todo[:bcPagesPerRun]
	}
	if len(todo) == 0 {
		return nil
	}
	var (
		mu       sync.Mutex
		done     int
		failures int
		lastErr  error
	)
	jobs := make(chan seed)
	var wg sync.WaitGroup
	for w := 0; w < bcWorkers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for s := range jobs {
				p, err := FetchBandcampPage(ctx, s.BandcampURL)
				if err == nil {
					e.savePage(s.ID, p)
				}
				mu.Lock()
				done++
				if err != nil {
					failures++
					lastErr = err
				}
				n := done
				mu.Unlock()
				c.sync.set("recs", "running", "rec_bandcamp", "n", n, "total", len(todo))
				if n%20 == 0 {
					onBatch()
				}
			}
		}()
	}
feed:
	for i, s := range todo {
		mu.Lock()
		refused := failures >= 8 && failures > i/2 // Bandcamp is refusing us; try again next run
		mu.Unlock()
		if refused || ctx.Err() != nil {
			break
		}
		select {
		case jobs <- s:
		case <-ctx.Done():
			break feed
		}
	}
	close(jobs)
	wg.Wait()
	if failures == len(todo) && lastErr != nil {
		return lastErr
	}
	return nil
}

// bcCandidates adds the "you may also like" picks of every cached Bandcamp page.
func (e *RecEngine) bcCandidates(seeds []seed, cands candidates) error {
	c := e.c
	idx := map[int64]seed{}
	for _, s := range seeds {
		idx[s.ID] = s
	}
	rows, err := c.DB.Query(`SELECT release_id, url, COALESCE(artist,''), COALESCE(title,''), COALESCE(art_url,''), position FROM bc_page_recs`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var u, artist, title, art string
		var pos int
		if rows.Scan(&id, &u, &artist, &title, &art, &pos) != nil {
			continue
		}
		s, ok := idx[id]
		if !ok {
			continue
		}
		// seeds may have just got their genre and style from this page
		if s.Genre == "" || s.Style == "" {
			var g, st string
			c.DB.QueryRow(`SELECT COALESCE(genres,''), COALESCE(styles,'') FROM releases WHERE id=?`, id).Scan(&g, &st)
			if gs := parseList(g); len(gs) > 0 && s.Genre == "" {
				s.Genre = gs[0]
			}
			if ss := parseList(st); len(ss) > 0 && s.Style == "" {
				s.Style = ss[0]
			}
			idx[id] = s
		}
		w := s.Weight * 0.7 * (1 - 0.05*float64(min(pos, 10)))
		cands.add(&candidate{key: "b:" + u, kind: "release", source: "bandcamp", artist: artist, title: title,
			url: u, bandcampURL: u, art: art}, s, w)
	}
	return rows.Err()
}

// savePage stores what a Bandcamp page says about one of our releases.
func (e *RecEngine) savePage(id int64, p *BCPage) {
	db := e.c.DB
	genres, styles := GenresFromTags(p.Tags)
	db.Exec(`UPDATE releases SET bc_page_at=?, tags=?, genres=COALESCE(genres,?), styles=COALESCE(styles,?),
		year=COALESCE(year,?), label=COALESCE(label,?), art_url=COALESCE(art_url,?) WHERE id=?`,
		time.Now().Unix(), jsonList(p.Tags), jsonList(genres), jsonList(styles), nz(p.Year), nz(p.Label), nz(p.Art), id)
	db.Exec(`DELETE FROM bc_page_recs WHERE release_id=?`, id)
	for i, r := range p.Recs {
		db.Exec(`INSERT OR IGNORE INTO bc_page_recs(release_id,url,artist,title,art_url,position) VALUES(?,?,?,?,?,?)`,
			id, normalizeBCURL(r.URL), r.Artist, r.Title, r.Art, i)
	}
}

// dropOwned removes candidates that are already in the library.
func (e *RecEngine) dropOwned(cands candidates) {
	db := e.c.DB
	discogs, bc, keys, tracks := map[int]bool{}, map[string]bool{}, map[string]bool{}, map[string]bool{}
	rows, err := db.Query(`SELECT COALESCE(discogs_id,0), COALESCE(bandcamp_url,''), match_key FROM releases`)
	if err == nil {
		for rows.Next() {
			var d int
			var u, k string
			if rows.Scan(&d, &u, &k) == nil {
				discogs[d], bc[normalizeBCURL(u)], keys[k] = true, true, true
			}
		}
		rows.Close()
	}
	if rows, err := db.Query(`SELECT cosine_id FROM release_tracks`); err == nil {
		for rows.Next() {
			var id string
			if rows.Scan(&id) == nil {
				tracks[id] = true
			}
		}
		rows.Close()
	}
	for k, cd := range cands {
		owned := (cd.discogsID != 0 && discogs[cd.discogsID]) || (cd.bandcampURL != "" && bc[cd.bandcampURL]) ||
			(cd.kind == "release" && keys[MatchKey(cd.artist, cd.title)]) || tracks[strings.TrimPrefix(k, "c:")]
		if owned {
			delete(cands, k)
		}
	}
}

type recReason struct {
	ID     int64  `json:"id"`
	Artist string `json:"artist"`
	Title  string `json:"title"`
}

func (e *RecEngine) store(seeds []seed, cands candidates, now int64, final bool) error {
	idx := map[int64]seed{}
	for _, s := range seeds {
		idx[s.ID] = s
	}
	tx, err := e.c.DB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, cd := range cands {
		type kv struct {
			id int64
			w  float64
		}
		var cs []kv
		for id, w := range cd.contrib {
			cs = append(cs, kv{id, w})
		}
		sort.Slice(cs, func(i, j int) bool { return cs[i].w > cs[j].w })
		var reasons []recReason
		for i, x := range cs {
			if i == 3 {
				break
			}
			s := idx[x.id]
			reasons = append(reasons, recReason{x.id, s.Artist, s.Title})
		}
		rj, _ := json.Marshal(reasons)
		// several seeds agreeing count more than one strong seed
		score := cd.score * (1 + 0.15*float64(len(cs)-1))
		genre := top(cd.genreVotes)
		if genre == "" {
			genre = "Other"
		}
		if _, err := tx.Exec(`INSERT INTO recs(key,kind,source,artist,title,name,video_id,url,art_url,discogs_id,bandcamp_url,genre,style,score,reasons,state,run_at,created_at,updated_at)
			VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,'new',?,?,?)
			ON CONFLICT(key) DO UPDATE SET artist=excluded.artist, title=excluded.title, name=excluded.name,
				video_id=COALESCE(excluded.video_id,recs.video_id), url=excluded.url, art_url=COALESCE(excluded.art_url,recs.art_url),
				discogs_id=COALESCE(excluded.discogs_id,recs.discogs_id), bandcamp_url=COALESCE(excluded.bandcamp_url,recs.bandcamp_url),
				genre=excluded.genre, style=excluded.style, score=excluded.score, reasons=excluded.reasons, run_at=excluded.run_at`,
			cd.key, cd.kind, cd.source, cd.artist, cd.title, cd.name, nz(cd.videoID), cd.url, nz(cd.art), nz(cd.discogsID), nz(cd.bandcampURL),
			genre, nz(top(cd.styleVotes)), score, string(rj), now, now/1000, now/1000); err != nil {
			return err
		}
		tx.Exec(`DELETE FROM rec_seeds WHERE rec_key=?`, cd.key)
		for _, x := range cs {
			tx.Exec(`INSERT OR IGNORE INTO rec_seeds(rec_key,release_id) VALUES(?,?)`, cd.key, x.id)
		}
	}
	// recommendations the user never touched and that no longer come up are dropped
	if final {
		tx.Exec(`DELETE FROM rec_seeds WHERE rec_key IN (SELECT key FROM recs WHERE state='new' AND run_at<?)`, now)
		tx.Exec(`DELETE FROM recs WHERE state='new' AND run_at<?`, now)
	}
	return tx.Commit()
}

// ---------- reading ----------

type Rec struct {
	Key         string      `json:"key"`
	Kind        string      `json:"kind"`
	Source      string      `json:"source"`
	Artist      string      `json:"artist"`
	Title       string      `json:"title"`
	Name        string      `json:"name"`
	VideoID     string      `json:"video_id,omitempty"`
	URL         string      `json:"url,omitempty"`
	ArtURL      string      `json:"art_url,omitempty"`
	DiscogsID   int         `json:"discogs_id,omitempty"`
	BandcampURL string      `json:"bandcamp_url,omitempty"`
	Genre       string      `json:"genre"`
	Style       string      `json:"style,omitempty"`
	Score       float64     `json:"score"`
	Reasons     []recReason `json:"reasons"`
	State       string      `json:"state"`
}

func (e *RecEngine) List(states []string) ([]Rec, error) {
	if len(states) == 0 {
		states = []string{"new", "seen"}
	}
	q := `SELECT key, kind, source, COALESCE(artist,''), COALESCE(title,''), COALESCE(name,''), COALESCE(video_id,''), COALESCE(url,''),
		COALESCE(art_url,''), COALESCE(discogs_id,0), COALESCE(bandcamp_url,''), COALESCE(genre,''), COALESCE(style,''), score,
		COALESCE(reasons,'[]'), state FROM recs WHERE state IN (?` + strings.Repeat(",?", len(states)-1) + `) ORDER BY score DESC LIMIT 3000`
	args := make([]any, len(states))
	for i, s := range states {
		args[i] = s
	}
	rows, err := e.c.DB.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Rec{}
	for rows.Next() {
		var r Rec
		var rj string
		if err := rows.Scan(&r.Key, &r.Kind, &r.Source, &r.Artist, &r.Title, &r.Name, &r.VideoID, &r.URL, &r.ArtURL,
			&r.DiscogsID, &r.BandcampURL, &r.Genre, &r.Style, &r.Score, &rj, &r.State); err != nil {
			return nil, err
		}
		json.Unmarshal([]byte(rj), &r.Reasons)
		if r.Reasons == nil {
			r.Reasons = []recReason{}
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (e *RecEngine) SetState(key, state string) error {
	if !set("new", "seen", "dismissed", "wanted", "saved")[state] {
		return uerr("bad_request", "state")
	}
	// never downgrade wanted/saved to seen just because it was played again
	_, err := e.c.DB.Exec(`UPDATE recs SET state=?, updated_at=? WHERE key=? AND NOT (?='seen' AND state IN ('wanted','saved','dismissed'))`,
		state, time.Now().Unix(), key, state)
	return err
}

func (e *RecEngine) get(key string) (*Rec, error) {
	list, err := e.List([]string{"new", "seen", "dismissed", "wanted", "saved"})
	if err != nil {
		return nil, err
	}
	for i := range list {
		if list[i].Key == key {
			return &list[i], nil
		}
	}
	return nil, uerr("bad_request", "unknown recommendation")
}

// Play returns what to play for a recommendation.
func (e *RecEngine) Play(ctx context.Context, key string) ([]PlayItem, error) {
	r, err := e.get(key)
	if err != nil {
		return nil, err
	}
	label := strings.TrimSpace(r.Artist + " — " + r.Title)
	if r.Kind == "track" && r.VideoID != "" {
		return []PlayItem{{Title: label, Hit: &Hit{Title: label, URL: ytURL(r.VideoID), ID: r.VideoID, Source: "cosine", Score: 1, OK: true}}}, nil
	}
	if r.BandcampURL != "" {
		if items, err := bandcampPlayItems(ctx, e.c, r.BandcampURL, r.Artist); err == nil {
			return items, nil
		}
	}
	t := Track{Raw: label, Artist: r.Artist, Title: r.Title}
	es, err := e.c.YT.Search(ctx, "ytsearch", t.Short(), 5)
	if err == nil {
		for _, x := range es {
			if s := Score(t, x.Title, x.Duration); s >= 0.6 && x.ID != "" {
				return []PlayItem{{Title: label, Hit: &Hit{Title: x.Title, URL: ytURL(x.ID), ID: x.ID, Source: "youtube", Score: round3(s), OK: true}}}, nil
			}
		}
	}
	return nil, uerr("nothing_to_play")
}

// bandcampPlayItems reads streams from the page itself, falling back to yt-dlp.
func bandcampPlayItems(ctx context.Context, c *Core, pageURL, artist string) ([]PlayItem, error) {
	var hits []Hit
	if p, err := FetchBandcampPage(ctx, pageURL); err == nil {
		for _, t := range p.Tracks {
			if t.Stream == "" {
				continue
			}
			a := t.Artist
			if a == "" {
				a = p.Artist
			}
			hits = append(hits, Hit{Title: t.Title, Artist: a, URL: pageURL, Stream: t.Stream, Duration: t.Duration, Source: "bandcamp", Score: 1, OK: true})
		}
	}
	if len(hits) == 0 {
		var err error
		if hits, err = c.YT.BandcampTracks(ctx, pageURL); err != nil {
			return nil, err
		}
	}
	out := make([]PlayItem, 0, len(hits))
	for i := range hits {
		h := hits[i]
		a := h.Artist
		if a == "" {
			a = artist
		}
		out = append(out, PlayItem{Title: a + " — " + h.Title, Hit: &h})
	}
	return out, nil
}
