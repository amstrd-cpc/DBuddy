package core

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Bandcamp album and track pages are public, so Go reads them directly (no login needed):
// the ld+json block gives name, artist, tags and tracks; data-tralbum gives preview streams;
// the "you may also like" footer gives recommendations.

type BCTrack struct {
	Title    string  `json:"title"`
	Artist   string  `json:"artist,omitempty"`
	Duration float64 `json:"duration,omitempty"`
	Stream   string  `json:"stream,omitempty"`
}

type BCRec struct {
	URL    string `json:"url"`
	Artist string `json:"artist"`
	Title  string `json:"title"`
	Art    string `json:"art,omitempty"`
}

type BCPage struct {
	URL      string    `json:"url"`
	Artist   string    `json:"artist"`
	Title    string    `json:"title"`
	Label    string    `json:"label,omitempty"`
	Year     int       `json:"year,omitempty"`
	Art      string    `json:"art,omitempty"`
	Tags     []string  `json:"tags"`
	Tracks   []BCTrack `json:"tracks"`
	Recs     []BCRec   `json:"recs"`
	ItemType string    `json:"item_type,omitempty"`
	ItemID   int64     `json:"item_id,omitempty"`
	BandID   int64     `json:"band_id,omitempty"`
}

var (
	ldJSONRE   = regexp.MustCompile(`(?s)<script type="application/ld\+json">\s*(.*?)\s*</script>`)
	tralbumRE  = regexp.MustCompile(`data-tralbum="([^"]*)"`)
	tagRE      = regexp.MustCompile(`(?s)<a class="tag"[^>]*>\s*([^<]+?)\s*</a>`)
	recSplitRE = regexp.MustCompile(`class="recommended-album`)
	recHrefRE  = regexp.MustCompile(`href="(https?://[^"]+?/(?:album|track)/[^"?#]+)`)
	recTitleRE = regexp.MustCompile(`(?s)class="release-title"[^>]*>\s*([^<]+?)\s*<`)
	recByRE    = regexp.MustCompile(`(?s)class="by-artist"[^>]*>\s*(?:by\s+)?([^<]+?)\s*<`)
	recImgRE   = regexp.MustCompile(`<img[^>]+?(?:data-original|data-src|src)="(https?://[^"]+)"`)
	isoDurRE   = regexp.MustCompile(`P(?:(\d+)H)?(?:(\d+)M)?(?:(\d+(?:\.\d+)?)S)?`)
	yearRE     = regexp.MustCompile(`\b(19|20)\d\d\b`)
)

// ld+json fields that are sometimes a string and sometimes a list or an object
type flexStrings []string

func (f *flexStrings) UnmarshalJSON(b []byte) error {
	var one string
	if json.Unmarshal(b, &one) == nil {
		for _, p := range strings.Split(one, ",") {
			if p = strings.TrimSpace(p); p != "" {
				*f = append(*f, p)
			}
		}
		return nil
	}
	var many []string
	if err := json.Unmarshal(b, &many); err == nil {
		*f = many
	}
	return nil
}

type ldName struct {
	Name string `json:"name"`
}

type ldDoc struct {
	Type          string      `json:"@type"`
	Name          string      `json:"name"`
	ByArtist      ldName      `json:"byArtist"`
	Publisher     ldName      `json:"publisher"`
	Keywords      flexStrings `json:"keywords"`
	Image         flexStrings `json:"image"`
	DatePublished string      `json:"datePublished"`
	Duration      string      `json:"duration"`
	Track         struct {
		ItemListElement []struct {
			Position int `json:"position"`
			Item     struct {
				Name     string `json:"name"`
				Duration string `json:"duration"`
				ByArtist ldName `json:"byArtist"`
			} `json:"item"`
		} `json:"itemListElement"`
	} `json:"track"`
}

type tralbum struct {
	ID       int64  `json:"id"`
	ItemType string `json:"item_type"`
	Artist   string `json:"artist"`
	Current  struct {
		BandID int64  `json:"band_id"`
		Title  string `json:"title"`
	} `json:"current"`
	TrackInfo []struct {
		Title    string            `json:"title"`
		Artist   string            `json:"artist"`
		Duration float64           `json:"duration"`
		File     map[string]string `json:"file"`
	} `json:"trackinfo"`
}

func isoSeconds(s string) float64 {
	m := isoDurRE.FindStringSubmatch(s)
	if m == nil {
		return 0
	}
	h, _ := strconv.ParseFloat(m[1], 64)
	mi, _ := strconv.ParseFloat(m[2], 64)
	sec, _ := strconv.ParseFloat(m[3], 64)
	return h*3600 + mi*60 + sec
}

func clean(s string) string { return strings.TrimSpace(html.UnescapeString(s)) }

// ParseBandcampPage reads an album or track page. Missing parts are left empty.
func ParseBandcampPage(page []byte, pageURL string) (*BCPage, error) {
	s := string(page)
	p := &BCPage{URL: pageURL, Tags: []string{}, Tracks: []BCTrack{}, Recs: []BCRec{}}
	if m := ldJSONRE.FindStringSubmatch(s); m != nil {
		var d ldDoc
		if err := json.Unmarshal([]byte(m[1]), &d); err == nil {
			p.Title, p.Artist, p.Label = d.Name, d.ByArtist.Name, d.Publisher.Name
			p.Tags = append(p.Tags, d.Keywords...)
			if len(d.Image) > 0 {
				p.Art = d.Image[0]
			}
			if y := yearRE.FindString(d.DatePublished); y != "" {
				p.Year, _ = strconv.Atoi(y)
			}
			for _, e := range d.Track.ItemListElement {
				p.Tracks = append(p.Tracks, BCTrack{Title: e.Item.Name, Artist: e.Item.ByArtist.Name, Duration: isoSeconds(e.Item.Duration)})
			}
			if d.Type == "MusicRecording" && len(p.Tracks) == 0 {
				p.Tracks = append(p.Tracks, BCTrack{Title: d.Name, Duration: isoSeconds(d.Duration)})
			}
		}
	}
	if m := tralbumRE.FindStringSubmatch(s); m != nil {
		var t tralbum
		if err := json.Unmarshal([]byte(html.UnescapeString(m[1])), &t); err == nil {
			p.ItemID, p.ItemType, p.BandID = t.ID, t.ItemType, t.Current.BandID
			if p.Artist == "" {
				p.Artist = t.Artist
			}
			if p.Title == "" {
				p.Title = t.Current.Title
			}
			// tralbum has the streams; merge by position, it is the more reliable track list
			tracks := make([]BCTrack, 0, len(t.TrackInfo))
			for i, ti := range t.TrackInfo {
				tr := BCTrack{Title: ti.Title, Artist: ti.Artist, Duration: ti.Duration, Stream: ti.File["mp3-128"]}
				if tr.Title == "" && i < len(p.Tracks) {
					tr.Title = p.Tracks[i].Title
				}
				tracks = append(tracks, tr)
			}
			if len(tracks) > 0 {
				p.Tracks = tracks
			}
		}
	}
	if len(p.Tags) == 0 {
		for _, m := range tagRE.FindAllStringSubmatch(s, -1) {
			p.Tags = append(p.Tags, clean(m[1]))
		}
	}
	for i, t := range p.Tags {
		p.Tags[i] = clean(t)
	}
	parts := recSplitRE.Split(s, -1)
	seen := map[string]bool{}
	for _, chunk := range parts[1:] {
		if len(chunk) > 4000 {
			chunk = chunk[:4000]
		}
		h := recHrefRE.FindStringSubmatch(chunk)
		if h == nil || seen[h[1]] {
			continue
		}
		seen[h[1]] = true
		r := BCRec{URL: h[1]}
		if m := recTitleRE.FindStringSubmatch(chunk); m != nil {
			r.Title = clean(m[1])
		}
		if m := recByRE.FindStringSubmatch(chunk); m != nil {
			r.Artist = clean(m[1])
		}
		if m := recImgRE.FindStringSubmatch(chunk); m != nil {
			r.Art = m[1]
		}
		p.Recs = append(p.Recs, r)
	}
	if p.Title == "" && len(p.Tracks) == 0 {
		return p, fmt.Errorf("not a Bandcamp album or track page")
	}
	return p, nil
}

// normalizeBCURL drops the query (?from=...) and the trailing slash so the same release
// always gets the same key.
func normalizeBCURL(u string) string {
	pu, err := url.Parse(strings.TrimSpace(u))
	if err != nil {
		return u
	}
	pu.RawQuery, pu.Fragment = "", ""
	return strings.TrimRight(pu.String(), "/")
}

// one request at a time, politely spaced
var (
	bcFetchMu       sync.Mutex
	bcFetchLast     time.Time
	bcFetchInterval = 400 * time.Millisecond // between request starts; requests overlap
	bcClient        = &http.Client{Timeout: 25 * time.Second}
)

const browserUA = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0 Safari/537.36"

func FetchBandcampPage(ctx context.Context, pageURL string) (*BCPage, error) {
	bcFetchMu.Lock()
	if wait := time.Until(bcFetchLast.Add(bcFetchInterval)); wait > 0 {
		time.Sleep(wait)
	}
	bcFetchLast = time.Now()
	bcFetchMu.Unlock()
	req, err := http.NewRequestWithContext(ctx, "GET", pageURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", browserUA)
	req.Header.Set("Accept-Language", "en")
	resp, err := bcClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, &HTTPError{Status: resp.StatusCode}
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	return ParseBandcampPage(b, pageURL)
}
