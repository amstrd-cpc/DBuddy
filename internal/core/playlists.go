package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"
)

// ---------- playlists ----------
//
// Hand-made lists of tracks (by genre, for an event, ...). Each item keeps what is needed
// to play it and, once chosen, the exact Soulseek file. "Download all" looks every other
// item up on Soulseek: a confident match (lossless, or MP3 320 as a fallback) is queued
// straight away; anything doubtful waits for the user to pick one of a few candidates.

type Playlists struct {
	c    *Core
	wake chan struct{}
}

func newPlaylists(c *Core) *Playlists { return &Playlists{c: c, wake: make(chan struct{}, 1)} }

type Playlist struct {
	ID        int64  `json:"id"`
	Name      string `json:"name"`
	Group     string `json:"group,omitempty"`
	Color     string `json:"color,omitempty"`
	EventDate string `json:"event_date,omitempty"`
	Count     int    `json:"count"`
	Done      int    `json:"done"`
}

type SlskRef struct {
	Username string `json:"username"`
	Filename string `json:"filename"`
	Size     int64  `json:"size"`
}

type PlItem struct {
	ID         int64        `json:"id"`
	PlaylistID int64        `json:"playlist_id"`
	Position   int          `json:"position"`
	Raw        string       `json:"raw"`
	Hit        *Hit         `json:"hit,omitempty"`
	RecKey     string       `json:"rec_key,omitempty"`
	Slsk       *SlskRef     `json:"slsk,omitempty"`
	State      string       `json:"state"`
	Candidates []SlskResult `json:"candidates,omitempty"`
	Note       string       `json:"note,omitempty"`
	Error      string       `json:"error,omitempty"`
	// derived from the download, when there is one
	Phase   string  `json:"phase,omitempty"`
	Percent float64 `json:"percent,omitempty"`
	Local   string  `json:"local,omitempty"`
}

func (p *Playlists) List() ([]Playlist, error) {
	rows, err := p.c.DB.Query(`SELECT id, name, COALESCE(grp,''), COALESCE(color,''), COALESCE(event_date,''),
		(SELECT count(*) FROM playlist_items i WHERE i.playlist_id=p.id),
		(SELECT count(*) FROM playlist_items i JOIN slsk_jobs j ON j.username=i.slsk_user AND j.filename=i.slsk_file
			WHERE i.playlist_id=p.id AND j.state='done')
		FROM playlists p ORDER BY COALESCE(grp,''), position, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Playlist{}
	for rows.Next() {
		var pl Playlist
		if rows.Scan(&pl.ID, &pl.Name, &pl.Group, &pl.Color, &pl.EventDate, &pl.Count, &pl.Done) == nil {
			out = append(out, pl)
		}
	}
	return out, rows.Err()
}

func (p *Playlists) Save(pl Playlist) (int64, error) {
	pl.Name = strings.TrimSpace(pl.Name)
	if pl.Name == "" {
		return 0, uerr("bad_request", "name")
	}
	if pl.ID == 0 {
		res, err := p.c.DB.Exec(`INSERT INTO playlists(name,grp,color,event_date,position,created_at) VALUES(?,?,?,?,
			(SELECT COALESCE(MAX(position),0)+1 FROM playlists),?)`, pl.Name, nz(pl.Group), nz(pl.Color), nz(pl.EventDate), time.Now().Unix())
		if err != nil {
			return 0, err
		}
		return res.LastInsertId()
	}
	_, err := p.c.DB.Exec(`UPDATE playlists SET name=?, grp=?, color=?, event_date=? WHERE id=?`,
		pl.Name, nz(pl.Group), nz(pl.Color), nz(pl.EventDate), pl.ID)
	return pl.ID, err
}

func (p *Playlists) Delete(id int64) error {
	_, err := p.c.DB.Exec(`DELETE FROM playlists WHERE id=?`, id)
	return err
}

type AddItem struct {
	Raw    string   `json:"raw"`
	Hit    *Hit     `json:"hit"`
	RecKey string   `json:"rec_key"`
	Slsk   *SlskRef `json:"slsk"`
}

func (p *Playlists) Add(playlistID int64, items []AddItem) (int, error) {
	var ok int
	if err := p.c.DB.QueryRow(`SELECT count(*) FROM playlists WHERE id=?`, playlistID).Scan(&ok); err != nil || ok == 0 {
		return 0, uerr("playlist_not_found")
	}
	tx, err := p.c.DB.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var pos int
	tx.QueryRow(`SELECT COALESCE(MAX(position),0) FROM playlist_items WHERE playlist_id=?`, playlistID).Scan(&pos)
	n := 0
	for _, it := range items {
		raw := strings.TrimSpace(it.Raw)
		if raw == "" {
			continue
		}
		var dup int
		tx.QueryRow(`SELECT count(*) FROM playlist_items WHERE playlist_id=? AND raw=?`, playlistID, raw).Scan(&dup)
		if dup > 0 {
			continue
		}
		var hj any
		if it.Hit != nil {
			b, _ := json.Marshal(it.Hit)
			hj = string(b)
		}
		var user, file any
		var size any
		if it.Slsk != nil && it.Slsk.Filename != "" {
			user, file, size = it.Slsk.Username, it.Slsk.Filename, it.Slsk.Size
		}
		pos++
		if _, err := tx.Exec(`INSERT INTO playlist_items(playlist_id,position,raw,hit,rec_key,slsk_user,slsk_file,slsk_size,state,created_at)
			VALUES(?,?,?,?,?,?,?,?,'saved',?)`, playlistID, pos, raw, hj, nz(it.RecKey), user, file, size, time.Now().Unix()); err != nil {
			return n, err
		}
		if it.RecKey != "" {
			tx.Exec(`UPDATE recs SET state='saved', updated_at=? WHERE key=?`, time.Now().Unix(), it.RecKey)
		}
		n++
	}
	return n, tx.Commit()
}

func (p *Playlists) DeleteItem(id int64) error {
	_, err := p.c.DB.Exec(`DELETE FROM playlist_items WHERE id=?`, id)
	return err
}

func (p *Playlists) SetNote(id int64, note string) error {
	_, err := p.c.DB.Exec(`UPDATE playlist_items SET note=? WHERE id=?`, nz(strings.TrimSpace(note)), id)
	return err
}

func (p *Playlists) Reorder(playlistID int64, ids []int64) error {
	tx, err := p.c.DB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for i, id := range ids {
		tx.Exec(`UPDATE playlist_items SET position=? WHERE id=? AND playlist_id=?`, i+1, id, playlistID)
	}
	return tx.Commit()
}

func scanItems(rows *sql.Rows) ([]PlItem, error) {
	defer rows.Close()
	out := []PlItem{}
	for rows.Next() {
		var it PlItem
		var hit, cands, user, file sql.NullString
		var size sql.NullInt64
		var rec, note, er sql.NullString
		if err := rows.Scan(&it.ID, &it.PlaylistID, &it.Position, &it.Raw, &hit, &rec, &user, &file, &size, &it.State, &cands, &note, &er); err != nil {
			return nil, err
		}
		if hit.Valid {
			var h Hit
			if json.Unmarshal([]byte(hit.String), &h) == nil {
				it.Hit = &h
			}
		}
		if cands.Valid {
			json.Unmarshal([]byte(cands.String), &it.Candidates)
		}
		if file.Valid && file.String != "" {
			it.Slsk = &SlskRef{Username: user.String, Filename: file.String, Size: size.Int64}
		}
		it.RecKey, it.Note, it.Error = rec.String, note.String, er.String
		out = append(out, it)
	}
	return out, rows.Err()
}

const itemCols = `id, playlist_id, position, raw, hit, rec_key, slsk_user, slsk_file, slsk_size, state, candidates, note, error`

// Items returns a playlist with download progress filled in.
func (p *Playlists) Items(ctx context.Context, playlistID int64) ([]PlItem, error) {
	rows, err := p.c.DB.Query(`SELECT `+itemCols+` FROM playlist_items WHERE playlist_id=? ORDER BY position, id`, playlistID)
	if err != nil {
		return nil, err
	}
	items, err := scanItems(rows)
	if err != nil {
		return nil, err
	}
	var transfers map[string]SlskTransfer
	for i := range items {
		it := &items[i]
		if it.Slsk == nil || it.State != "queued" {
			continue
		}
		if transfers == nil {
			transfers = map[string]SlskTransfer{}
			if ts, err := p.c.SlskTransfers(ctx); err == nil {
				for _, t := range ts {
					transfers[jobKey(t.Username, t.Filename)] = t
				}
			}
		}
		if t, ok := transfers[jobKey(it.Slsk.Username, it.Slsk.Filename)]; ok {
			it.Phase, it.Local, it.Percent = t.Phase, t.Local, t.Percent
			if t.Phase == "fetching" && t.Size > 0 {
				it.Percent = round3(float64(t.Copied) * 100 / float64(t.Size))
			}
			if t.Phase == "deliver_failed" || t.Phase == "failed" {
				it.Error = t.Error
			}
		} else if j := p.c.jobs(`WHERE username=? AND filename=?`, it.Slsk.Username, it.Slsk.Filename); len(j) > 0 && j[0].State == "done" {
			it.Phase, it.Local = "done", j[0].LocalPath
		} else {
			it.Phase = "queued"
		}
	}
	return items, nil
}

func (p *Playlists) setItem(id int64, state string, cands []SlskResult, slsk *SlskRef, errText string) {
	var cj any
	if len(cands) > 0 {
		b, _ := json.Marshal(cands)
		cj = string(b)
	}
	if slsk != nil {
		p.c.DB.Exec(`UPDATE playlist_items SET state=?, candidates=?, error=?, slsk_user=?, slsk_file=?, slsk_size=? WHERE id=?`,
			state, cj, nz(errText), slsk.Username, slsk.Filename, slsk.Size, id)
		return
	}
	p.c.DB.Exec(`UPDATE playlist_items SET state=?, candidates=?, error=? WHERE id=?`, state, cj, nz(errText), id)
}

// DownloadAll queues known files and sends everything else to the Soulseek search worker.
func (p *Playlists) DownloadAll(ctx context.Context, playlistID int64) (map[string]int, error) {
	if !p.c.slskReady() {
		return nil, uerr("slskd_not_configured")
	}
	rows, err := p.c.DB.Query(`SELECT `+itemCols+` FROM playlist_items WHERE playlist_id=? ORDER BY position, id`, playlistID)
	if err != nil {
		return nil, err
	}
	items, err := scanItems(rows)
	if err != nil {
		return nil, err
	}
	res := map[string]int{"queued": 0, "searching": 0}
	for _, it := range items {
		switch {
		case it.State == "queued" || it.State == "searching" || it.State == "choose":
			continue
		case it.Slsk != nil:
			if err := p.queue(ctx, it.ID, *it.Slsk); err != nil {
				return res, err
			}
			res["queued"]++
		default:
			p.setItem(it.ID, "searching", nil, nil, "")
			res["searching"]++
		}
	}
	p.Wake()
	return res, nil
}

func (p *Playlists) queue(ctx context.Context, itemID int64, f SlskRef) error {
	if err := p.c.SlskDownload(ctx, []SlskWant{{Username: f.Username, Filename: f.Filename, Size: f.Size}}); err != nil {
		p.setItem(itemID, "failed", nil, &f, err.Error())
		return err
	}
	p.setItem(itemID, "queued", nil, &f, "")
	return nil
}

// Choose is the user's pick among the candidates of a doubtful item.
func (p *Playlists) Choose(ctx context.Context, itemID int64, f SlskRef) error {
	return p.queue(ctx, itemID, f)
}

// Retry sends one item back to the search worker.
func (p *Playlists) Retry(itemID int64) {
	p.c.DB.Exec(`UPDATE playlist_items SET state='searching', candidates=NULL, error=NULL, slsk_user=NULL, slsk_file=NULL, slsk_size=NULL WHERE id=?`, itemID)
	p.Wake()
}

func (p *Playlists) Wake() {
	select {
	case p.wake <- struct{}{}:
	default:
	}
}

func (p *Playlists) Start() {
	go func() {
		for {
			if !p.searchOne() {
				select {
				case <-p.wake:
				case <-time.After(30 * time.Second):
				}
			}
		}
	}()
}

// searchOne looks up the next waiting item; it reports whether there was one.
func (p *Playlists) searchOne() bool {
	rows, err := p.c.DB.Query(`SELECT ` + itemCols + ` FROM playlist_items WHERE state='searching' ORDER BY playlist_id, position LIMIT 1`)
	if err != nil {
		return false
	}
	items, _ := scanItems(rows)
	if len(items) == 0 {
		return false
	}
	it := items[0]
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	t, ok := Parse(it.Raw)
	if !ok {
		p.setItem(it.ID, "notfound", nil, nil, "")
		return true
	}
	results, err := p.c.slskSearchWait(ctx, slskQuery(t), it.Raw)
	if err != nil {
		log.Printf("playlist search %q: %v", it.Raw, err)
		p.setItem(it.ID, "failed", nil, nil, err.Error())
		time.Sleep(5 * time.Second)
		return true
	}
	best, cands, confident := PickSlsk(results)
	switch {
	case confident:
		p.queue(ctx, it.ID, SlskRef{Username: best.Username, Filename: best.Filename, Size: best.Size})
	case len(cands) > 0:
		p.setItem(it.ID, "choose", cands, nil, "")
	default:
		p.setItem(it.ID, "notfound", nil, nil, "")
	}
	return true
}

var mixNoise = set("original", "mix", "remix", "edit", "version", "extended", "radio", "club", "dub", "vocal", "instrumental", "rmx")

// slskQuery is artist + title + the remixer's name. Soulseek only returns files that
// contain every word, so "Original Mix", brackets, "feat." and one-letter leftovers
// (the "s" of "Tarantella's") are left out.
func slskQuery(t Track) string {
	var q []string
	seen := map[string]bool{}
	add := func(s string, noise map[string]bool) {
		for _, w := range slskWords(s) {
			lw := strings.ToLower(w)
			if !noise[lw] && !seen[lw] {
				seen[lw] = true
				q = append(q, w)
			}
		}
	}
	add(t.Artist, slskNoise)
	add(t.Title, slskNoise)
	add(t.Mix, mixNoise)
	return strings.Join(q, " ")
}

var slskNoise = set("feat", "ft", "featuring", "vs")

// slskWords splits on anything that is not a letter or digit, keeping
// accented letters as they are (peers' file names have them).
func slskWords(s string) []string {
	var out []string
	for _, w := range strings.FieldsFunc(s, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }) {
		if len([]rune(w)) > 1 || unicode.IsDigit([]rune(w)[0]) {
			out = append(out, w)
		}
	}
	return out
}

// SlskQueryFor turns a track line into a Soulseek query; a line that does not parse as
// "Artist - Title" is cleaned the same way as a whole.
func SlskQueryFor(line string) string {
	t, ok := Parse(line)
	if !ok || t.Title == "" {
		t = Track{Title: line}
	}
	if q := slskQuery(t); q != "" {
		return q
	}
	return strings.TrimSpace(line)
}

// slskSearchWait runs one search and waits for it to finish.
func (c *Core) slskSearchWait(ctx context.Context, q, track string) ([]SlskResult, error) {
	id, err := c.SlskSearch(ctx, q)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(45 * time.Second)
	for {
		select {
		case <-time.After(2 * time.Second):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		st, err := c.SlskResults(ctx, id, track)
		if err != nil {
			return nil, err
		}
		if st.Done || time.Now().After(deadline) {
			if !st.Done {
				c.SlskStop(ctx, id)
			}
			return st.Results, nil
		}
	}
}

func lossless(ext string) bool { return set("flac", "wav", "aif", "aiff", "alac", "ape", "wv")[ext] }

// acceptable quality: lossless, otherwise 320 kbps (estimated from size when slskd has no bitrate)
func acceptable(r SlskResult) bool {
	if lossless(r.Ext) {
		return true
	}
	br := r.BitRate
	if br == 0 && r.Length > 0 {
		br = int(r.Size * 8 / int64(r.Length) / 1000)
	}
	return br >= 315
}

// PickSlsk ranks search results for a playlist item. confident means best can be queued
// without asking: a clear match, acceptable quality, and a peer that will serve it soon.
func PickSlsk(results []SlskResult) (best SlskResult, cands []SlskResult, confident bool) {
	rs := make([]SlskResult, 0, len(results))
	for _, r := range results {
		if r.Match >= 0.6 {
			rs = append(rs, r)
		}
	}
	if len(rs) == 0 {
		return best, nil, false
	}
	rank := func(r SlskResult) float64 {
		v := 0.0
		if acceptable(r) {
			v += 100
		}
		if lossless(r.Ext) {
			v += 20
		}
		v += float64(int(min(r.Match, 1.2)*10)) * 5 // 0.1 steps of match
		if r.FreeSlot {
			v += 4
		}
		v -= float64(min(r.Queue, 50)) * 0.05
		return v + float64(min(r.Speed, 5<<20))/float64(5<<20)
	}
	sort.SliceStable(rs, func(i, j int) bool { return rank(rs[i]) > rank(rs[j]) })
	best = rs[0]
	confident = best.Match >= 0.9 && acceptable(best) && (best.FreeSlot || best.Queue <= 20)
	// candidates for a manual choice: best matches first, one per peer and file name
	seen := map[string]bool{}
	byMatch := append([]SlskResult(nil), rs...)
	sort.SliceStable(byMatch, func(i, j int) bool {
		if byMatch[i].Match != byMatch[j].Match {
			return byMatch[i].Match > byMatch[j].Match
		}
		return rank(byMatch[i]) > rank(byMatch[j])
	})
	for _, r := range append([]SlskResult{best}, byMatch...) {
		k := r.Username + "\x00" + r.Name
		if seen[k] {
			continue
		}
		seen[k] = true
		cands = append(cands, r)
		if len(cands) == 5 {
			break
		}
	}
	return best, cands, confident
}

// ---------- export ----------

var unsafeName = regexp.MustCompile(`[<>:"/\\|?*\x00-\x1f]+`)

func safeName(s string) string {
	s = strings.Join(strings.Fields(unsafeName.ReplaceAllString(s, " ")), " ")
	s = strings.Trim(s, ". ")
	if s == "" {
		s = "playlist"
	}
	return s
}

type ExportResult struct {
	Folder  string `json:"folder"`
	Files   int    `json:"files"`
	Missing int    `json:"missing"`
}

// Export writes Playlists/<name>/ next to the downloads: numbered links (or copies) of the
// downloaded files, an .m3u for DJ software and a plain text tracklist.
func (p *Playlists) Export(ctx context.Context, playlistID int64) (*ExportResult, error) {
	var name string
	if err := p.c.DB.QueryRow(`SELECT name FROM playlists WHERE id=?`, playlistID).Scan(&name); err != nil {
		return nil, uerr("playlist_not_found")
	}
	items, err := p.Items(ctx, playlistID)
	if err != nil {
		return nil, err
	}
	dir := filepath.Join(p.c.xferConfig().Dest, "Playlists", safeName(name))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	// start clean: old numbered files would keep a stale order
	if old, err := os.ReadDir(dir); err == nil {
		for _, e := range old {
			if !e.IsDir() {
				os.Remove(filepath.Join(dir, e.Name()))
			}
		}
	}
	res := &ExportResult{Folder: dir}
	var m3u, txt strings.Builder
	m3u.WriteString("#EXTM3U\n")
	for i, it := range items {
		fmt.Fprintf(&txt, "%d. %s\n", i+1, it.Raw)
		local := it.Local
		if local == "" {
			res.Missing++
			continue
		}
		fname := fmt.Sprintf("%02d - %s", i+1, safeName(filepath.Base(local)))
		dst := filepath.Join(dir, fname)
		if err := os.Link(local, dst); err != nil {
			if err := copyFile(local, dst); err != nil {
				log.Printf("export: %v", err)
				res.Missing++
				continue
			}
		}
		fmt.Fprintf(&m3u, "#EXTINF:-1,%s\n%s\n", it.Raw, fname)
		res.Files++
	}
	base := safeName(name)
	os.WriteFile(filepath.Join(dir, base+".m3u"), []byte(m3u.String()), 0o644)
	os.WriteFile(filepath.Join(dir, base+".txt"), []byte(txt.String()), 0o644)
	return res, nil
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}
