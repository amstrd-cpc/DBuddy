package core

import (
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func bcPageHTML(title, artist string, tags []string, recs [][2]string) string {
	ld, _ := json.Marshal(map[string]any{
		"@type": "MusicAlbum", "name": title, "byArtist": map[string]string{"name": artist},
		"keywords": tags, "image": "https://f4.bcbits.com/img/a1_10.jpg", "datePublished": "08 Mar 2005 00:00:00 GMT",
		"publisher": map[string]string{"name": "Botchit"},
		"track": map[string]any{"itemListElement": []any{
			map[string]any{"position": 1, "item": map[string]any{"name": "Side A", "duration": "P00H06M12S"}},
			map[string]any{"position": 2, "item": map[string]any{"name": "Side B", "duration": "P00H05M02S"}},
		}},
	})
	tr, _ := json.Marshal(map[string]any{"id": 42, "item_type": "album", "current": map[string]any{"band_id": 7, "title": title},
		"trackinfo": []any{
			map[string]any{"title": "Side A", "duration": 372.5, "file": map[string]string{"mp3-128": "https://t4.bcbits.com/stream/a"}},
			map[string]any{"title": "Side B", "duration": 302.0, "file": nil},
		}})
	var b strings.Builder
	b.WriteString(`<html><head><script type="application/ld+json">` + string(ld) + `</script></head><body>`)
	b.WriteString(`<script data-tralbum="` + html.EscapeString(string(tr)) + `"></script>`)
	b.WriteString(`<ol class="recommendations">`)
	for _, r := range recs {
		fmt.Fprintf(&b, `<li class="recommended-album footer-aa" data-albumid="1"><a class="album-link" href="%s?from=footer-aa"><img class="album-art" src="https://f4.bcbits.com/img/x.jpg"><div class="release-title">%s</div><div class="by-artist">by %s</div></a></li>`,
			r[0], html.EscapeString(r[1]), "Someone &amp; Co")
	}
	b.WriteString(`</ol></body></html>`)
	return b.String()
}

func TestParseBandcampPage(t *testing.T) {
	page := bcPageHTML("Revolutions", "Meat Katie", []string{"electronic", "breaks", "nu skool breaks", "London"},
		[][2]string{{"https://a.bandcamp.com/album/one", "One <EP>"}, {"https://b.bandcamp.com/track/two", "Two"}})
	p, err := ParseBandcampPage([]byte(page), "https://x.bandcamp.com/album/rev")
	if err != nil {
		t.Fatal(err)
	}
	if p.Title != "Revolutions" || p.Artist != "Meat Katie" || p.Year != 2005 || p.Label != "Botchit" || p.ItemID != 42 || p.BandID != 7 {
		t.Fatalf("%+v", p)
	}
	if len(p.Tracks) != 2 || p.Tracks[0].Stream == "" || p.Tracks[1].Stream != "" || p.Tracks[0].Duration != 372.5 {
		t.Fatalf("tracks %+v", p.Tracks)
	}
	if len(p.Recs) != 2 || p.Recs[0].Title != "One <EP>" || p.Recs[0].Artist != "Someone & Co" || p.Recs[1].URL != "https://b.bandcamp.com/track/two" {
		t.Fatalf("recs %+v", p.Recs)
	}
	g, s := GenresFromTags(p.Tags)
	if len(g) == 0 || g[0] != "Electronic" || !contains(s, "Nu Skool Breaks") || !contains(s, "Breaks") {
		t.Fatalf("genres %v styles %v", g, s)
	}
}

func contains(xs []string, x string) bool {
	for _, y := range xs {
		if y == x {
			return true
		}
	}
	return false
}

func TestGenres(t *testing.T) {
	if g := GenresFromDiscogs([]string{"Rock"}, []string{"Black Metal", "Atmospheric Black Metal"}); g[0] != "Metal" {
		t.Fatal(g)
	}
	if g := GenresFromDiscogs([]string{"Electronic"}, []string{"Breaks", "Progressive House"}); g[0] != "Electronic" {
		t.Fatal(g)
	}
	g, _ := GenresFromTags([]string{"black metal", "atmospheric", "Portland"})
	if g[0] != "Metal" {
		t.Fatal(g)
	}
	g, _ = GenresFromTags([]string{"deep house", "techno", "electronic"})
	if g[0] != "Electronic" {
		t.Fatal(g)
	}
}

// fakeCosine answers /links/lookup and /tracks/match.
func fakeCosine(t *testing.T, matches map[string][]cosineTrackT) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		switch r.URL.Path {
		case "/links/lookup":
			var req struct{ URLs []string }
			json.Unmarshal(b, &req)
			var res []any
			for i, u := range req.URLs {
				res = append(res, map[string]any{"input": u, "status": "in_catalog",
					"tracks": []any{map[string]any{"id": fmt.Sprintf("seed%d", i), "name": fmt.Sprintf("Seed %d - Track", i), "artist": "Seed", "title": "Track"}}})
			}
			json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"results": res}})
		case "/tracks/match":
			var req struct{ Names []string }
			json.Unmarshal(b, &req)
			var res []any
			for _, n := range req.Names {
				var id string
				fmt.Sscanf(strings.SplitN(n, " - ", 2)[0], "Seed %s", &id)
				res = append(res, map[string]any{"name": n, "track": map[string]any{"id": "seed" + id, "name": n},
					"similar_tracks": matches[n]})
			}
			json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"results": res}})
		default:
			w.WriteHeader(404)
		}
	}))
}

func TestRecEngine(t *testing.T) {
	bcFetchInterval = 0
	c := testCore(t)
	// library: a Discogs house want, a Bandcamp metal wish, and an owned Discogs release
	started := time.Now().UnixMilli()
	c.storeItems("discogs", "want", started, 2, func(i int) (ReleaseIn, bool, time.Time) {
		return []ReleaseIn{
			{Artist: "Lee Coombs", Title: "Shiver", DiscogsID: 100, Genres: []string{"Electronic"}, Styles: []string{"Breaks"}},
			{Artist: "Owned", Title: "Thing", DiscogsID: 300, Genres: []string{"Electronic"}},
		}[i], false, time.Now()
	})
	pages := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, bcPageHTML("Wolves", "Panopticon", []string{"black metal", "atmospheric black metal"},
			[][2]string{{"http://" + r.Host + "/album/other", "Other Metal"}, {"http://" + r.Host + "/album/wolves", "Wolves"}}))
	}))
	defer pages.Close()
	c.storeItems("bandcamp", "want", started, 1, func(int) (ReleaseIn, bool, time.Time) {
		return ReleaseIn{Artist: "Panopticon", Title: "Wolves", BandcampKey: "a1", BandcampURL: pages.URL + "/album/wolves"}, false, time.Now()
	})

	cos := fakeCosine(t, map[string][]cosineTrackT{
		"Seed 0 - Track": {
			{ID: "r1", Name: "Hybrid - Finished Symphony", Artist: "Hybrid", Title: "Finished Symphony", Score: 0.9, VideoID: "vid12345678"},
			{ID: "r2", Name: "Owned - Thing", Artist: "Owned", Title: "Thing", Score: 0.8, Sources: []cosineSourceT{{Platform: "discogs", PlatformReleaseID: 300}}},
		},
	})
	defer cos.Close()
	c.Cosine = NewApi(cos.URL, 0, func() string { return "Bearer k" })
	c.Discogs = NewApi("http://127.0.0.1:1", 0, func() string { return "" })
	c.DB.SetCfg("cosine_key", "k")
	c.DB.SetCfg("genres_backfill", "1")

	if err := c.Recs.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	recs, err := c.Recs.List(nil)
	if err != nil {
		t.Fatal(err)
	}
	byKey := map[string]Rec{}
	for _, r := range recs {
		byKey[r.Key] = r
	}
	hy, ok := byKey["c:r1"]
	if !ok || hy.Genre != "Electronic" || hy.Style != "Breaks" || len(hy.Reasons) == 0 || hy.Reasons[0].Title != "Shiver" {
		t.Fatalf("cosine rec: %+v (all %v)", hy, recs)
	}
	if _, ok := byKey["c:r2"]; ok {
		t.Fatal("owned release recommended")
	}
	other, ok := byKey["b:"+pages.URL+"/album/other"]
	if !ok || other.Genre != "Metal" || other.Title != "Other Metal" {
		t.Fatalf("bandcamp rec: %+v", other)
	}
	if _, ok := byKey["b:"+pages.URL+"/album/wolves"]; ok {
		t.Fatal("seed itself recommended")
	}
	// feedback survives a rerun; dismissed items stay hidden from the default list
	c.Recs.SetState("c:r1", "dismissed")
	c.Recs.SetState("c:r1", "seen") // must not undo the dismissal
	if err := c.Recs.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	recs, _ = c.Recs.List(nil)
	for _, r := range recs {
		if r.Key == "c:r1" {
			t.Fatal("dismissed rec came back")
		}
	}
	items, err := c.Recs.Play(t.Context(), other.Key)
	if err != nil || len(items) != 1 || items[0].Hit.Stream == "" {
		t.Fatalf("play: %v %v", items, err)
	}
}

func TestPickSlsk(t *testing.T) {
	rs := []SlskResult{
		{Username: "a", Name: "x.mp3", Ext: "mp3", BitRate: 192, Match: 1.0, FreeSlot: true},
		{Username: "b", Name: "x.flac", Ext: "flac", Match: 1.0, Queue: 3},
		{Username: "c", Name: "x 320.mp3", Ext: "mp3", BitRate: 320, Match: 1.0, FreeSlot: true},
	}
	best, cands, ok := PickSlsk(rs)
	if !ok || best.Username != "b" || len(cands) != 3 {
		t.Fatalf("%+v %v %v", best, cands, ok)
	}
	// only a 192 kbps file: doubtful, ask the user
	_, cands, ok = PickSlsk(rs[:1])
	if ok || len(cands) != 1 {
		t.Fatal("192 kbps should not be confident")
	}
	// weak match: ask
	_, _, ok = PickSlsk([]SlskResult{{Username: "b", Ext: "flac", Match: 0.7, FreeSlot: true}})
	if ok {
		t.Fatal("weak match should not be confident")
	}
	for in, want := range map[string]string{
		"Whoosh Whoosh (Tarantella's Myobadobe Mix)":               "Whoosh Tarantella Myobadobe",
		"Abdul Raeva — Hydra (Tiempo Mix)":                         "Abdul Raeva Hydra Tiempo",
		"3. D. Ramirez — Slave (Original Mix)":                     "Ramirez Slave",
		"Röyksopp feat. Robyn - The Girl And The Robot (Extended)": "Röyksopp Robyn The Girl And Robot",
		"Ebop Cruzing": "Ebop Cruzing",
	} {
		if q := SlskQueryFor(in); q != want {
			t.Errorf("%q -> %q, want %q", in, q, want)
		}
	}
	if q := slskQuery(Track{Artist: "Meat Katie", Title: "Revolutions", Mix: "Lee Coombs Remix"}); q != "Meat Katie Revolutions Lee Coombs" {
		t.Fatal(q)
	}
}
