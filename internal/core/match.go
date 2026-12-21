package core

import (
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"unicode"
)

// ---------- tracklist line parsing ----------

var (
	numRE   = regexp.MustCompile(`^\s*\d+[.)]\s*`)
	splitRE = regexp.MustCompile(`\s+[—–-]\s+`)
	mixRE   = regexp.MustCompile(`^(.*?)\s*\(([^)]*)\)\s*$`)
	featRE  = regexp.MustCompile(`(?i)\s+(feat|ft)\.?\s+`)
	YTID    = regexp.MustCompile(`(?:v=|youtu\.be/|shorts/|embed/)([\w-]{11})`)
)

var generic = set("remix", "mix", "original", "edit", "version", "feat", "ft")
var bad = []string{"live", "podcast", "megamix", "boiler", "dj set", "full album", "minimix"}

type Track struct {
	Raw, Artist, Title, Mix string
}

func (t Track) Query() string { return joinNonEmpty(t.Artist, t.Title, t.Mix) }
func (t Track) Short() string { return joinNonEmpty(t.Artist, t.Title) }

func Parse(line string) (Track, bool) {
	line = strings.TrimSpace(numRE.ReplaceAllString(line, ""))
	line = strings.TrimSpace(strings.TrimRight(line, "*"))
	if line == "" {
		return Track{}, false
	}
	artist, rest := "", line
	if loc := splitRE.FindStringIndex(line); loc != nil {
		artist, rest = line[:loc[0]], line[loc[1]:]
	}
	artist = featRE.ReplaceAllString(artist, " ")
	title, mix := rest, ""
	if m := mixRE.FindStringSubmatch(rest); m != nil {
		title, mix = m[1], m[2]
	}
	if n := Norm(mix); n == "original mix" || n == "original" {
		mix = ""
	}
	return Track{line, strings.TrimSpace(artist), strings.TrimSpace(title), strings.TrimSpace(mix)}, true
}

// ---------- normalisation and scoring ----------

// fold strips Latin diacritics (an NFKD replacement without extra dependencies).
var fold = func() map[rune]string {
	m := map[rune]string{}
	add := func(to string, from string) {
		for _, r := range from {
			m[r] = to
		}
	}
	add("a", "àáâãäåāăąǎ")
	add("c", "çćĉċč")
	add("d", "ďđ")
	add("e", "èéêëēĕėęě")
	add("g", "ĝğġģ")
	add("h", "ĥħ")
	add("i", "ìíîïĩīĭįı")
	add("j", "ĵ")
	add("k", "ķ")
	add("l", "ĺļľŀł")
	add("n", "ñńņňŉ")
	add("o", "òóôõöøōŏőǒ")
	add("r", "ŕŗř")
	add("s", "śŝşšș")
	add("t", "ţťŧț")
	add("u", "ùúûüũūŭůűųǔ")
	add("w", "ŵ")
	add("y", "ýÿŷ")
	add("z", "źżž")
	add("ae", "æ")
	add("oe", "œ")
	add("ss", "ß")
	add("th", "þ")
	return m
}()

func Norm(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if f, ok := fold[r]; ok {
			b.WriteString(f)
		} else if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' {
			b.WriteRune(r)
		} else if unicode.Is(unicode.Mn, r) {
			// combining mark: skip
		} else {
			b.WriteByte(' ')
		}
	}
	return strings.Join(strings.Fields(b.String()), " ")
}

func toks(s string) map[string]bool { return set(strings.Fields(Norm(s))...) }

// Score rates how well a candidate title matches the track. duration is in seconds (0 = unknown).
func Score(t Track, cand string, duration float64) float64 {
	ct := toks(cand)
	title := toks(t.Title)
	need := union(toks(t.Artist), title)
	if len(need) == 0 {
		return 0
	}
	s := float64(countIn(need, ct)) / float64(len(need))
	if countIn(title, ct) < len(title) {
		s *= 0.5
	}
	mix := toks(t.Mix)
	for g := range generic {
		delete(mix, g)
	}
	if len(mix) > 0 {
		if countIn(mix, ct) > 0 {
			s += 0.2
		} else {
			s -= 0.15
			if ct["original"] { // a remix was asked for, this is clearly the original
				s -= 0.25
			}
		}
	}
	if hasBad(Norm(cand)) && !hasBad(Norm(t.Raw)) {
		s -= 0.4
	}
	if duration > 15*60 {
		s -= 0.5
	}
	return s
}

func hasBad(n string) bool {
	n = " " + n + " "
	for _, w := range bad {
		if strings.Contains(n, " "+w+" ") {
			return true
		}
	}
	return false
}

// ---------- manual search links ----------

var manualOrder = []string{"YouTube", "SoundCloud", "Discogs", "Beatport", "Bandcamp"}
var manualURL = map[string]string{
	"YouTube":    "https://www.youtube.com/results?search_query=%s",
	"SoundCloud": "https://soundcloud.com/search?q=%s",
	"Discogs":    "https://www.discogs.com/search/?type=all&q=%s",
	"Beatport":   "https://www.beatport.com/search?q=%s",
	"Bandcamp":   "https://bandcamp.com/search?q=%s",
}

// ManualLinks returns ordered [name, url] pairs (the UI relies on the order).
func ManualLinks(t Track) [][2]string {
	out := make([][2]string, 0, len(manualOrder))
	for _, n := range manualOrder {
		q := t.Short()
		if n == "YouTube" || n == "SoundCloud" {
			q = t.Query()
		}
		out = append(out, [2]string{n, fmt.Sprintf(manualURL[n], url.QueryEscape(q))})
	}
	return out
}

// ---------- helpers ----------

func set(xs ...string) map[string]bool {
	m := make(map[string]bool, len(xs))
	for _, x := range xs {
		m[x] = true
	}
	return m
}

func union(a, b map[string]bool) map[string]bool {
	m := make(map[string]bool, len(a)+len(b))
	for k := range a {
		m[k] = true
	}
	for k := range b {
		m[k] = true
	}
	return m
}

func countIn(a, b map[string]bool) int {
	n := 0
	for k := range a {
		if b[k] {
			n++
		}
	}
	return n
}

func joinNonEmpty(xs ...string) string {
	var out []string
	for _, x := range xs {
		if x != "" {
			out = append(out, x)
		}
	}
	return strings.Join(out, " ")
}
