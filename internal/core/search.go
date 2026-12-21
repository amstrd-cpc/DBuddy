package core

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

// ---------- search: releases on Discogs ----------

type SearchRelease struct {
	ID       int      `json:"id"`
	Artist   string   `json:"artist"`
	Title    string   `json:"title"`
	Year     string   `json:"year,omitempty"`
	Label    string   `json:"label,omitempty"`
	Catno    string   `json:"catno,omitempty"`
	Country  string   `json:"country,omitempty"`
	Formats  string   `json:"formats,omitempty"`
	Genres   []string `json:"genres,omitempty"`
	Styles   []string `json:"styles,omitempty"`
	Thumb    string   `json:"thumb,omitempty"`
	InLib    []string `json:"in_lib,omitempty"` // "discogs:want", "bandcamp:collection", ...
	Bandcamp string   `json:"bandcamp,omitempty"`
}

type SearchPage struct {
	Items []SearchRelease `json:"items"`
	Page  int             `json:"page"`
	Pages int             `json:"pages"`
	Total int             `json:"total"`
}

// SearchDiscogs looks releases up on Discogs (a token is required by Discogs for search).
func (c *Core) SearchDiscogs(ctx context.Context, q string, page int, vinyl bool) (*SearchPage, error) {
	if c.DB.Cfg("discogs_token") == "" {
		return nil, uerr("discogs_not_connected")
	}
	q = strings.TrimSpace(q)
	if q == "" {
		return nil, uerr("empty_query")
	}
	if page < 1 {
		page = 1
	}
	params := url.Values{"q": {q}, "type": {"release"}, "per_page": {"50"}, "page": {strconv.Itoa(page)}}
	if vinyl {
		params.Set("format", "Vinyl")
	}
	var res struct {
		Pagination struct {
			Page  int `json:"page"`
			Pages int `json:"pages"`
			Items int `json:"items"`
		} `json:"pagination"`
		Results []struct {
			ID         int      `json:"id"`
			Title      string   `json:"title"`
			Year       string   `json:"year"`
			Label      []string `json:"label"`
			Catno      string   `json:"catno"`
			Country    string   `json:"country"`
			Format     []string `json:"format"`
			Genre      []string `json:"genre"`
			Style      []string `json:"style"`
			Thumb      string   `json:"thumb"`
			CoverImage string   `json:"cover_image"`
		} `json:"results"`
	}
	if err := c.Discogs.Call(ctx, "GET", "/database/search", params, &res); err != nil {
		return nil, err
	}
	out := &SearchPage{Items: []SearchRelease{}, Page: res.Pagination.Page, Pages: res.Pagination.Pages, Total: res.Pagination.Items}
	lib := c.libraryIndex()
	for _, r := range res.Results {
		artist, title := "", r.Title
		if a, t, ok := strings.Cut(r.Title, " - "); ok {
			artist, title = discogsSuffix.ReplaceAllString(a, ""), t
		}
		sr := SearchRelease{ID: r.ID, Artist: artist, Title: title, Year: r.Year, Catno: r.Catno, Country: r.Country,
			Genres: GenresFromDiscogs(r.Genre, r.Style), Styles: r.Style, Thumb: r.Thumb}
		if len(r.Label) > 0 {
			sr.Label = r.Label[0]
		}
		seen := map[string]bool{}
		var fm []string
		for _, f := range r.Format {
			if !seen[f] {
				seen[f] = true
				fm = append(fm, f)
			}
		}
		sr.Formats = strings.Join(fm, ", ")
		if e, ok := lib.byDiscogs[r.ID]; ok {
			sr.InLib, sr.Bandcamp = e.entries, e.bandcamp
		} else if e, ok := lib.byKey[MatchKey(artist, title)]; ok {
			sr.InLib, sr.Bandcamp = e.entries, e.bandcamp
		}
		out.Items = append(out.Items, sr)
	}
	return out, nil
}

type libEntry struct {
	entries  []string
	bandcamp string
}

type libIndex struct {
	byDiscogs map[int]libEntry
	byKey     map[string]libEntry
}

func (c *Core) libraryIndex() libIndex {
	idx := libIndex{byDiscogs: map[int]libEntry{}, byKey: map[string]libEntry{}}
	rows, err := c.DB.Query(`SELECT COALESCE(r.discogs_id,0), r.match_key, COALESCE(r.bandcamp_url,''), e.source, e.list
		FROM releases r JOIN entries e ON e.release_id=r.id`)
	if err != nil {
		return idx
	}
	defer rows.Close()
	for rows.Next() {
		var id int
		var key, bc, src, list string
		if rows.Scan(&id, &key, &bc, &src, &list) != nil {
			continue
		}
		add := func(m libEntry) libEntry {
			m.entries = append(m.entries, src+":"+list)
			if bc != "" {
				m.bandcamp = bc
			}
			return m
		}
		if id != 0 {
			idx.byDiscogs[id] = add(idx.byDiscogs[id])
		}
		idx.byKey[key] = add(idx.byKey[key])
	}
	return idx
}

// ---------- finding a release on Bandcamp ----------

var (
	bcSearchHeadRE = regexp.MustCompile(`(?s)<div class="heading">\s*<a href="(https?://[^"?]+/(?:album|track)/[^"?]+)[^"]*"[^>]*>\s*([^<]+?)\s*</a>`)
	bcSearchByRE   = regexp.MustCompile(`(?s)<div class="subhead">\s*(?:from [^<]*?)?\s*by\s+([^<]+?)\s*</div>`)
)

type bcCandidate struct{ url, artist, title string }

// endpoints, variables so tests can point them elsewhere
var (
	bcSearchAPI  = "https://bandcamp.com/api/bcsearch_public_api/1/autocomplete_elastic"
	bcSearchPage = "https://bandcamp.com/search?item_type=a&q="
)

// FindOnBandcamp returns the Bandcamp page of a release, or "" when there is none that
// clearly matches. The library is checked first, then Bandcamp's own search.
func (c *Core) FindOnBandcamp(ctx context.Context, artist, title string) (string, error) {
	lib := c.libraryIndex()
	if e, ok := lib.byKey[MatchKey(artist, title)]; ok && e.bandcamp != "" {
		return e.bandcamp, nil
	}
	cands, err := bandcampSearch(ctx, artist+" "+title)
	if err != nil {
		return "", err
	}
	t := Track{Raw: artist + " — " + title, Artist: artist, Title: title}
	best, bestScore := "", 0.0
	for _, cd := range cands {
		s := Score(t, cd.artist+" "+cd.title, 0)
		if s > bestScore {
			best, bestScore = cd.url, s
		}
	}
	if bestScore < 0.8 {
		return "", nil
	}
	return normalizeBCURL(best), nil
}

func bandcampSearch(ctx context.Context, q string) ([]bcCandidate, error) {
	// 1. the autocomplete API the site itself uses
	body, _ := json.Marshal(map[string]any{"search_text": q, "search_filter": "a", "full_page": false, "fan_id": nil})
	req, _ := http.NewRequestWithContext(ctx, "POST", bcSearchAPI, strings.NewReader(string(body)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", browserUA)
	var out []bcCandidate
	if resp, err := bcClient.Do(req); err == nil {
		var res struct {
			Auto struct {
				Results []struct {
					Type     string `json:"type"`
					Name     string `json:"name"`
					BandName string `json:"band_name"`
					URL      string `json:"item_url_path"`
				} `json:"results"`
			} `json:"auto"`
		}
		if resp.StatusCode == 200 && json.NewDecoder(resp.Body).Decode(&res) == nil {
			for _, r := range res.Auto.Results {
				if (r.Type == "a" || r.Type == "t") && r.URL != "" {
					out = append(out, bcCandidate{r.URL, r.BandName, r.Name})
				}
			}
		}
		resp.Body.Close()
	}
	if len(out) > 0 {
		return out, nil
	}
	// 2. the HTML search page
	req, _ = http.NewRequestWithContext(ctx, "GET", bcSearchPage+url.QueryEscape(q), nil)
	req.Header.Set("User-Agent", browserUA)
	resp, err := bcClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("bandcamp search: %s", resp.Status)
	}
	page, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	s := string(page)
	heads := bcSearchHeadRE.FindAllStringSubmatchIndex(s, -1)
	for i, h := range heads {
		end := len(s)
		if i+1 < len(heads) {
			end = heads[i+1][0]
		}
		cd := bcCandidate{url: s[h[2]:h[3]], title: clean(s[h[4]:h[5]])}
		if m := bcSearchByRE.FindStringSubmatch(s[h[1]:end]); m != nil {
			cd.artist = clean(m[1])
		}
		out = append(out, cd)
	}
	return out, nil
}

// ---------- similar tracks for a Discogs release ----------

// SimilarForRelease asks cosine.club about the release link; known releases return
// similar tracks of their first tracks, unknown ones can be sent for analysis.
func (c *Core) SimilarForRelease(ctx context.Context, discogsID int) (map[string]any, error) {
	if c.DB.Cfg("cosine_key") == "" {
		return nil, uerr("cosine_not_connected")
	}
	u := fmt.Sprintf("https://www.discogs.com/release/%d", discogsID)
	st, known := c.CosineLink(u)
	if !known || (!st.Ready() && st.Status != "pending") {
		look, err := c.LookupLink(ctx, u)
		if err != nil {
			return nil, uerr("cosine_failed", err)
		}
		st, known = look, true
	}
	out := map[string]any{"items": []Similar{}, "link": st, "url": u, "allowance": c.CosineAllowance()}
	if !st.Ready() {
		out["submittable"] = st.Status != "pending" && st.Status != "invalid"
		return out, nil
	}
	// merge the similar tracks of up to three tracks of the release, best score first
	best := map[string]Similar{}
	var order []string
	ids := st.TrackIDs
	if len(ids) > 3 {
		ids = ids[:3]
	}
	collect := func(sims []Similar) {
		for _, s := range sims {
			k := s.CosineID
			if k == "" {
				k = s.Name
			}
			if old, ok := best[k]; ok {
				if s.Score != nil && (old.Score == nil || *s.Score > *old.Score) {
					best[k] = s
				}
				continue
			}
			best[k] = s
			order = append(order, k)
		}
	}
	for _, id := range ids {
		sims, err := c.similarByTrack(ctx, id, 12)
		if err != nil {
			return nil, uerr("cosine_failed", err)
		}
		collect(sims)
	}
	if len(ids) == 0 {
		sims, err := c.similarForLink(ctx, st, 20)
		if err != nil {
			return nil, uerr("cosine_failed", err)
		}
		collect(sims)
	}
	items := make([]Similar, 0, len(order))
	for _, k := range order {
		items = append(items, best[k])
	}
	sortSimilar(items)
	if len(items) > 25 {
		items = items[:25]
	}
	out["items"] = items
	return out, nil
}

func sortSimilar(xs []Similar) {
	score := func(s Similar) float64 {
		if s.Score == nil {
			return 0
		}
		return *s.Score
	}
	for i := 1; i < len(xs); i++ {
		for j := i; j > 0 && score(xs[j]) > score(xs[j-1]); j-- {
			xs[j], xs[j-1] = xs[j-1], xs[j]
		}
	}
}
