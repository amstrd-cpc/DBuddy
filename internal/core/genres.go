package core

import (
	"encoding/json"
	"sort"
	"strings"
)

// Genres are DBuddy's own top level groups. They follow the Discogs genres, except that
// metal is pulled out of Rock: in a collection with both house and black metal, "Rock"
// would otherwise swallow half of it.
var genreOrder = []string{"Electronic", "Metal", "Rock", "Hip Hop", "Jazz", "Funk / Soul", "Pop",
	"Reggae", "Latin", "Folk, World & Country", "Blues", "Classical", "Stage & Screen", "Other"}

var metalWords = []string{"metal", "grind", "sludge", "doom", "deathcore", "metalcore", "djent", "thrash", "crust"}

func isMetal(style string) bool {
	s := strings.ToLower(style)
	for _, w := range metalWords {
		if strings.Contains(s, w) {
			return true
		}
	}
	return false
}

// GenresFromDiscogs maps Discogs genres and styles to DBuddy genres; styles are kept as is.
func GenresFromDiscogs(genres, styles []string) (out []string) {
	seen := map[string]bool{}
	add := func(g string) {
		if g != "" && !seen[g] {
			seen[g] = true
			out = append(out, g)
		}
	}
	metal := false
	for _, s := range styles {
		if isMetal(s) {
			metal = true
		}
	}
	for _, g := range genres {
		switch {
		case g == "Rock" && metal:
			add("Metal")
		case g == "Folk, World, & Country":
			add("Folk, World & Country")
		case g == "Non-Music" || g == "Children's" || g == "Brass & Military":
			add("Other")
		default:
			add(g)
		}
	}
	return out
}

// Bandcamp tags are free text. These map the common ones to a genre and, where it is
// clearly a style, to the Discogs style name.
var tagGenre = []struct {
	words []string
	genre string
}{
	{metalWords, "Metal"},
	{[]string{"house", "techno", "breaks", "breakbeat", "electro", "electronic", "edm", "trance", "drum and bass", "drum & bass", "dnb", "jungle",
		"dubstep", "garage", "idm", "ambient", "synth", "acid", "minimal", "downtempo", "disco", "electronica", "footwork", "bass music", "hardcore techno",
		"gabber", "industrial", "ebm", "leftfield", "trip hop", "trip-hop", "chillout", "big beat", "progressive", "dance"}, "Electronic"},
	{[]string{"hip hop", "hip-hop", "rap", "boom bap", "trap", "grime", "beats"}, "Hip Hop"},
	{[]string{"jazz", "bebop", "fusion", "free jazz"}, "Jazz"},
	{[]string{"funk", "soul", "r&b", "rnb", "boogie", "gospel"}, "Funk / Soul"},
	{[]string{"reggae", "dub", "dancehall", "ska", "rocksteady"}, "Reggae"},
	{[]string{"rock", "punk", "hardcore", "post-rock", "shoegaze", "indie", "grunge", "noise rock", "emo", "garage rock", "psych", "stoner"}, "Rock"},
	{[]string{"pop", "synthpop", "dream pop"}, "Pop"},
	{[]string{"folk", "country", "world", "americana", "bluegrass"}, "Folk, World & Country"},
	{[]string{"latin", "cumbia", "salsa", "bossa"}, "Latin"},
	{[]string{"blues"}, "Blues"},
	{[]string{"classical", "contemporary classical", "modern classical", "orchestral"}, "Classical"},
	{[]string{"soundtrack", "score"}, "Stage & Screen"},
}

// genre words that say nothing about the music
var tagNoise = set("bandcamp", "new", "music", "album", "ep", "single", "vinyl", "cassette", "free", "digital", "lp", "various artists",
	"compilation", "remix", "remixes", "instrumental", "experimental", "underground", "alternative")

// GenresFromTags maps Bandcamp tags to DBuddy genres, and returns the tags that look like styles.
func GenresFromTags(tags []string) (genres, styles []string) {
	score := map[string]int{}
	seenStyle := map[string]bool{}
	for i, raw := range tags {
		t := strings.ToLower(strings.TrimSpace(raw))
		if t == "" || tagNoise[t] {
			continue
		}
		weight := len(tags) - i // earlier tags are the artist's main ones
		matched := false
		for _, tg := range tagGenre {
			for _, w := range tg.words {
				if t == w || strings.Contains(t, w) {
					score[tg.genre] += weight
					matched = true
					break
				}
			}
			if matched {
				break
			}
		}
		if matched && !seenStyle[t] && looksLikeStyle(t) {
			seenStyle[t] = true
			styles = append(styles, titleCase(t))
		}
	}
	for g := range score {
		genres = append(genres, g)
	}
	sort.Slice(genres, func(i, j int) bool { return score[genres[i]] > score[genres[j]] })
	if len(genres) > 2 {
		genres = genres[:2]
	}
	return genres, styles
}

// a style is a genre word plus a qualifier ("black metal", "deep house"), or a known style word
func looksLikeStyle(t string) bool {
	if strings.Contains(t, " ") || strings.Contains(t, "-") {
		return true
	}
	return set("breaks", "breakbeat", "techno", "house", "trance", "jungle", "dubstep", "garage", "idm", "ambient", "electro",
		"footwork", "disco", "doom", "sludge", "grindcore", "thrash", "shoegaze", "dnb", "acid", "minimal", "downtempo", "dub", "grime")[t]
}

func titleCase(s string) string {
	parts := strings.Fields(s)
	for i, p := range parts {
		if p == "and" || p == "&" {
			continue
		}
		if len(p) <= 3 && (p == "dnb" || p == "idm" || p == "ebm") {
			parts[i] = strings.ToUpper(p)
			continue
		}
		parts[i] = strings.ToUpper(p[:1]) + p[1:]
	}
	return strings.Join(parts, " ")
}

func jsonList(xs []string) any {
	if len(xs) == 0 {
		return nil
	}
	b, _ := json.Marshal(xs)
	return string(b)
}

func parseList(s string) []string {
	var xs []string
	if s != "" {
		json.Unmarshal([]byte(s), &xs)
	}
	return xs
}

func genreRank(g string) int {
	for i, x := range genreOrder {
		if x == g {
			return i
		}
	}
	return len(genreOrder)
}
