package core

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestSearchDiscogs(t *testing.T) {
	c := testCore(t)
	dg := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("q") != "revolutions" || r.URL.Query().Get("format") != "Vinyl" {
			t.Errorf("params %v", r.URL.Query())
		}
		json.NewEncoder(w).Encode(map[string]any{"pagination": map[string]any{"page": 1, "pages": 2, "items": 60},
			"results": []any{
				map[string]any{"id": 100, "title": "Meat Katie (2) - Revolutions", "year": "2005", "label": []string{"Botchit & Scarper", "Other"},
					"catno": "BOS2CD", "format": []string{"Vinyl", "12\"", "Vinyl"}, "genre": []string{"Electronic"}, "style": []string{"Breaks"}},
				map[string]any{"id": 101, "title": "Someone - Else", "genre": []string{"Rock"}, "style": []string{"Black Metal"}},
			}})
	}))
	defer dg.Close()
	c.Discogs = NewApi(dg.URL, 0, func() string { return "" })
	c.DB.SetCfg("discogs_token", "t")
	c.AddEntry(ReleaseIn{Artist: "Meat Katie", Title: "Revolutions", DiscogsID: 100, BandcampKey: "a1", BandcampURL: "https://x.bandcamp.com/album/rev"}, 0, "discogs", "want")
	p, err := c.SearchDiscogs(t.Context(), "revolutions", 1, true)
	if err != nil {
		t.Fatal(err)
	}
	if p.Total != 60 || len(p.Items) != 2 {
		t.Fatalf("%+v", p)
	}
	a := p.Items[0]
	if a.Artist != "Meat Katie" || a.Title != "Revolutions" || a.Label != "Botchit & Scarper" || a.Formats != "Vinyl, 12\"" ||
		len(a.InLib) != 1 || a.InLib[0] != "discogs:want" || a.Bandcamp == "" {
		t.Fatalf("%+v", a)
	}
	if p.Items[1].Genres[0] != "Metal" {
		t.Fatalf("%+v", p.Items[1])
	}
}

func TestFindOnBandcamp(t *testing.T) {
	c := testCore(t)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(500) }))
	defer api.Close()
	page := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `<li class="searchresult"><div class="heading">
			<a href="https://wrong.bandcamp.com/album/other?from=search">Other Record</a></div>
			<div class="subhead">by Wrong Artist</div></li>
			<li class="searchresult"><div class="heading">
			<a href="https://panopticon.bandcamp.com/album/revisionist?from=search&amp;search_item_id=1">Revisionist</a></div>
			<div class="subhead">
				by Panopticon
			</div></li>`)
	}))
	defer page.Close()
	bcSearchAPI, bcSearchPage = api.URL, page.URL+"/?q="
	u, err := c.FindOnBandcamp(t.Context(), "Panopticon", "Revisionist")
	if err != nil || u != "https://panopticon.bandcamp.com/album/revisionist" {
		t.Fatalf("%q %v", u, err)
	}
	if u, _ := c.FindOnBandcamp(t.Context(), "Nobody", "Nothing"); u != "" {
		t.Fatalf("false match %q", u)
	}
	_ = time.Now
}
