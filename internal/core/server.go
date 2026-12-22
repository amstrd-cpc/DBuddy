package core

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// Handler serves every /api/* route. It is mounted as Wails asset-server middleware,
// so the UI talks to its own origin (http://wails.localhost) with no loopback port.
func (c *Core) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/settings", c.wrap(c.getSettings))
	mux.HandleFunc("POST /api/settings", c.wrap(c.postSettings))
	mux.HandleFunc("GET /api/ytdlp", c.wrap(func(r *http.Request) (any, error) { return c.YT.Status(), nil }))
	mux.HandleFunc("POST /api/parse", c.wrap(c.parse))
	mux.HandleFunc("POST /api/resolve", c.wrap(c.resolve))
	mux.HandleFunc("POST /api/discogs/release", c.wrap(c.release))
	mux.HandleFunc("POST /api/discogs/add", c.wrap(c.add))
	mux.HandleFunc("POST /api/similar", c.wrap(c.similar))
	mux.HandleFunc("POST /api/export", c.wrap(c.export))
	mux.HandleFunc("POST /api/open", c.wrap(c.open))
	mux.HandleFunc("POST /api/slsk/search", c.wrap(func(r *http.Request) (any, error) {
		var b struct{ Q string }
		if err := body(r, &b); err != nil {
			return nil, err
		}
		id, err := c.SlskSearch(r.Context(), b.Q)
		return map[string]string{"id": id}, err
	}))
	mux.HandleFunc("GET /api/slsk/search", c.wrap(func(r *http.Request) (any, error) {
		return c.SlskResults(r.Context(), r.URL.Query().Get("id"), r.URL.Query().Get("track"))
	}))
	mux.HandleFunc("POST /api/slsk/stop", c.wrap(func(r *http.Request) (any, error) {
		var b struct{ ID string }
		if err := body(r, &b); err != nil {
			return nil, err
		}
		c.SlskStop(r.Context(), b.ID)
		return map[string]bool{"ok": true}, nil
	}))
	mux.HandleFunc("POST /api/slsk/download", c.wrap(func(r *http.Request) (any, error) {
		var b struct{ Files []SlskWant }
		if err := body(r, &b); err != nil {
			return nil, err
		}
		if len(b.Files) == 0 {
			return nil, uerr("no_files_selected")
		}
		return map[string]int{"queued": len(b.Files)}, c.SlskDownload(r.Context(), b.Files)
	}))
	mux.HandleFunc("GET /api/slsk/downloads", c.wrap(func(r *http.Request) (any, error) {
		items, err := c.SlskTransfers(r.Context())
		return map[string]any{"items": items}, err
	}))
	mux.HandleFunc("POST /api/slsk/cancel", c.wrap(func(r *http.Request) (any, error) {
		var b struct {
			Username, ID string
			Remove       bool
		}
		if err := body(r, &b); err != nil {
			return nil, err
		}
		return map[string]bool{"ok": true}, c.SlskCancel(r.Context(), b.Username, b.ID, b.Remove)
	}))
	mux.HandleFunc("POST /api/slsk/clear", c.wrap(func(r *http.Request) (any, error) {
		return map[string]bool{"ok": true}, c.SlskClearCompleted(r.Context())
	}))
	mux.HandleFunc("POST /api/slsk/reveal", c.wrap(func(r *http.Request) (any, error) {
		var b struct{ Path string }
		if err := body(r, &b); err != nil {
			return nil, err
		}
		return map[string]bool{"ok": true}, reveal(b.Path)
	}))
	mux.HandleFunc("GET /api/slsk/file", c.ServeLocal)
	mux.HandleFunc("POST /api/slsk/retry", c.wrap(func(r *http.Request) (any, error) {
		var b struct{ Username, Filename string }
		if err := body(r, &b); err != nil {
			return nil, err
		}
		c.RetryJob(b.Username, b.Filename)
		return map[string]bool{"ok": true}, nil
	}))
	mux.HandleFunc("GET /api/slsk/query", c.wrap(func(r *http.Request) (any, error) {
		return map[string]string{"q": SlskQueryFor(r.URL.Query().Get("track"))}, nil
	}))
	mux.HandleFunc("GET /api/slsk/state", c.wrap(func(r *http.Request) (any, error) { return c.SlskState(r.Context()), nil }))
	mux.HandleFunc("GET /api/slsk/shares", c.wrap(func(r *http.Request) (any, error) { return c.Shares(r.Context()) }))
	mux.HandleFunc("POST /api/slsk/shares", c.wrap(func(r *http.Request) (any, error) {
		var b struct {
			Action string `json:"action"` // add | remove | rescan
			Path   string `json:"path"`
			Alias  string `json:"alias"`
			Raw    string `json:"raw"`
		}
		if err := body(r, &b); err != nil {
			return nil, err
		}
		switch b.Action {
		case "add", "remove", "rescan":
		default:
			return nil, uerr("bad_request")
		}
		return c.EditShares(r.Context(), b.Action, b.Path, b.Alias, b.Raw)
	}))
	mux.HandleFunc("POST /api/pick-folder", c.wrap(func(r *http.Request) (any, error) {
		var b struct {
			Title string `json:"title"`
		}
		body(r, &b)
		if c.PickFolder == nil {
			return nil, uerr("no_folder_picker")
		}
		p, err := c.PickFolder(b.Title)
		if err != nil {
			return nil, uerr("no_folder_picker", err)
		}
		return map[string]string{"path": p}, nil
	}))
	mux.HandleFunc("POST /api/xfer/test", c.wrap(func(r *http.Request) (any, error) { return c.TestXfer(r.Context()) }))
	mux.HandleFunc("POST /api/window", c.wrap(func(r *http.Request) (any, error) {
		var b struct{ Action string }
		if err := body(r, &b); err != nil {
			return nil, err
		}
		if c.WindowAction == nil {
			return nil, uerr("unavailable")
		}
		c.WindowAction(b.Action)
		return map[string]bool{"ok": true}, nil
	}))
	mux.HandleFunc("GET /api/library", c.wrap(func(r *http.Request) (any, error) {
		items, err := c.DB.Library()
		if items == nil {
			items = []LibRelease{}
		}
		return map[string]any{"items": items}, err
	}))
	mux.HandleFunc("GET /api/sync", c.wrap(func(r *http.Request) (any, error) { return c.SyncStatus(), nil }))
	mux.HandleFunc("POST /api/sync/discogs", c.wrap(func(r *http.Request) (any, error) { return c.SyncStatus(), c.StartDiscogsSync() }))
	mux.HandleFunc("POST /api/sync/bandcamp", c.wrap(func(r *http.Request) (any, error) { return c.SyncStatus(), c.Bandcamp.Sync(false) }))
	mux.HandleFunc("POST /api/bandcamp/wish", c.wrap(c.bandcampWish))
	mux.HandleFunc("POST /api/bandcamp/show", c.wrap(func(r *http.Request) (any, error) { c.Bandcamp.Show(); return map[string]bool{"ok": true}, nil }))

	mux.HandleFunc("GET /api/recs", c.wrap(func(r *http.Request) (any, error) {
		var states []string
		if s := r.URL.Query().Get("states"); s != "" {
			states = strings.Split(s, ",")
		}
		items, err := c.Recs.List(states)
		return map[string]any{"items": items}, err
	}))
	mux.HandleFunc("POST /api/recs/state", c.wrap(func(r *http.Request) (any, error) {
		var b struct{ Key, State string }
		if err := body(r, &b); err != nil {
			return nil, err
		}
		return map[string]bool{"ok": true}, c.Recs.SetState(b.Key, b.State)
	}))
	mux.HandleFunc("POST /api/cosine/submit", c.wrap(func(r *http.Request) (any, error) {
		var b struct{ URL string }
		if err := body(r, &b); err != nil {
			return nil, err
		}
		if !submittable(b.URL) {
			return nil, uerr("bad_url")
		}
		res, err := c.CosineSubmit(r.Context(), []string{strings.TrimSpace(b.URL)})
		if err != nil {
			return nil, err
		}
		return map[string]any{"link": res[0], "allowance": c.CosineAllowance()}, nil
	}))
	mux.HandleFunc("GET /api/search", c.wrap(func(r *http.Request) (any, error) {
		q := r.URL.Query()
		page, _ := strconv.Atoi(q.Get("page"))
		return c.SearchDiscogs(r.Context(), q.Get("q"), page, q.Get("vinyl") == "1")
	}))
	mux.HandleFunc("POST /api/search/bandcamp", c.wrap(func(r *http.Request) (any, error) {
		var b struct{ Artist, Title string }
		if err := body(r, &b); err != nil {
			return nil, err
		}
		u, err := c.FindOnBandcamp(r.Context(), b.Artist, b.Title)
		if err != nil {
			return nil, err
		}
		if u == "" {
			return nil, uerr("bc_not_found")
		}
		return map[string]string{"url": u}, nil
	}))
	mux.HandleFunc("POST /api/search/similar", c.wrap(func(r *http.Request) (any, error) {
		var b struct {
			ID int `json:"id"`
		}
		if err := body(r, &b); err != nil {
			return nil, err
		}
		return c.SimilarForRelease(r.Context(), b.ID)
	}))
	mux.HandleFunc("POST /api/recs/refresh", c.wrap(func(r *http.Request) (any, error) {
		c.Recs.Kick()
		return c.SyncStatus(), nil
	}))
	mux.HandleFunc("POST /api/recs/play", c.wrap(func(r *http.Request) (any, error) {
		var b struct{ Key string }
		if err := body(r, &b); err != nil {
			return nil, err
		}
		items, err := c.Recs.Play(r.Context(), b.Key)
		return map[string]any{"items": items}, err
	}))

	mux.HandleFunc("POST /api/library/play-url", c.wrap(func(r *http.Request) (any, error) {
		var b struct{ URL string }
		if err := body(r, &b); err != nil {
			return nil, err
		}
		items, err := bandcampPlayItems(r.Context(), c, normalizeBCURL(b.URL), "")
		if err != nil {
			return nil, uerr("nothing_to_play", err)
		}
		return map[string]any{"items": items}, nil
	}))
	mux.HandleFunc("GET /api/playlists", c.wrap(func(r *http.Request) (any, error) {
		items, err := c.Lists.List()
		return map[string]any{"items": items}, err
	}))
	mux.HandleFunc("POST /api/playlists/save", c.wrap(func(r *http.Request) (any, error) {
		var b Playlist
		if err := body(r, &b); err != nil {
			return nil, err
		}
		id, err := c.Lists.Save(b)
		return map[string]int64{"id": id}, err
	}))
	mux.HandleFunc("POST /api/playlists/delete", c.wrap(func(r *http.Request) (any, error) {
		var b struct{ ID int64 }
		if err := body(r, &b); err != nil {
			return nil, err
		}
		return map[string]bool{"ok": true}, c.Lists.Delete(b.ID)
	}))
	mux.HandleFunc("GET /api/playlists/items", c.wrap(func(r *http.Request) (any, error) {
		id, _ := strconv.ParseInt(r.URL.Query().Get("id"), 10, 64)
		items, err := c.Lists.Items(r.Context(), id)
		return map[string]any{"items": items}, err
	}))
	mux.HandleFunc("POST /api/playlists/add", c.wrap(func(r *http.Request) (any, error) {
		var b struct {
			PlaylistID int64     `json:"playlist_id"`
			Items      []AddItem `json:"items"`
		}
		if err := body(r, &b); err != nil {
			return nil, err
		}
		n, err := c.Lists.Add(b.PlaylistID, b.Items)
		return map[string]int{"added": n}, err
	}))
	mux.HandleFunc("POST /api/playlists/item", c.wrap(func(r *http.Request) (any, error) {
		var b struct {
			ID     int64    `json:"id"`
			Action string   `json:"action"` // delete | note | retry | choose
			Note   string   `json:"note"`
			Slsk   *SlskRef `json:"slsk"`
		}
		if err := body(r, &b); err != nil {
			return nil, err
		}
		switch b.Action {
		case "delete":
			return map[string]bool{"ok": true}, c.Lists.DeleteItem(b.ID)
		case "note":
			return map[string]bool{"ok": true}, c.Lists.SetNote(b.ID, b.Note)
		case "retry":
			c.Lists.Retry(b.ID)
			return map[string]bool{"ok": true}, nil
		case "choose":
			if b.Slsk == nil {
				return nil, uerr("no_files_selected")
			}
			return map[string]bool{"ok": true}, c.Lists.Choose(r.Context(), b.ID, *b.Slsk)
		}
		return nil, uerr("bad_request", "action")
	}))
	mux.HandleFunc("POST /api/playlists/reorder", c.wrap(func(r *http.Request) (any, error) {
		var b struct {
			PlaylistID int64   `json:"playlist_id"`
			IDs        []int64 `json:"ids"`
		}
		if err := body(r, &b); err != nil {
			return nil, err
		}
		return map[string]bool{"ok": true}, c.Lists.Reorder(b.PlaylistID, b.IDs)
	}))
	mux.HandleFunc("POST /api/playlists/download", c.wrap(func(r *http.Request) (any, error) {
		var b struct{ ID int64 }
		if err := body(r, &b); err != nil {
			return nil, err
		}
		return c.Lists.DownloadAll(r.Context(), b.ID)
	}))
	mux.HandleFunc("POST /api/playlists/export", c.wrap(func(r *http.Request) (any, error) {
		var b struct{ ID int64 }
		if err := body(r, &b); err != nil {
			return nil, err
		}
		return c.Lists.Export(r.Context(), b.ID)
	}))
	mux.HandleFunc("POST /api/diag", c.wrap(c.diag))
	mux.HandleFunc("POST /api/library/play", c.wrap(func(r *http.Request) (any, error) {
		var b struct {
			ID int64 `json:"id"`
		}
		if err := body(r, &b); err != nil {
			return nil, err
		}
		items, err := c.PlayRelease(r.Context(), b.ID)
		if err != nil {
			return nil, err
		}
		return map[string]any{"items": items}, nil
	}))
	return mux
}

func (c *Core) wrap(h func(*http.Request) (any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		v, err := h(r)
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		if err != nil {
			if ue, ok := asUserError(err); ok {
				w.WriteHeader(http.StatusBadRequest)
				json.NewEncoder(w).Encode(map[string]any{"error": ue.Error(), "code": ue.Code, "args": ue.Args, "detail": ue.Detail})
				return
			}
			log.Printf("%s: %v", r.URL.Path, err)
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
			return
		}
		json.NewEncoder(w).Encode(v)
	}
}

func body(r *http.Request, v any) error {
	if err := json.NewDecoder(r.Body).Decode(v); err != nil {
		return uerr("bad_request", err)
	}
	return nil
}

type payload struct {
	Raw    string      `json:"raw"`
	Hit    *Hit        `json:"hit"`
	Manual [][2]string `json:"manual"`
}

func mkPayload(t Track, hit *Hit, th float64) payload {
	if hit != nil && hit.URL != "" {
		h := *hit
		h.OK = h.Manual || h.Score >= th // the threshold may have changed since caching
		hit = &h
	}
	return payload{t.Raw, hit, ManualLinks(t)}
}

// ---------- settings ----------

// plainSettings are stored in the database and returned to the UI as is.
var plainSettings = []string{
	"slskd_url", "native_frame", "cosine_autosubmit",
	"xfer_mode", "xfer_folder", "xfer_in_place", "xfer_dest", "xfer_delete",
	"xfer_http_url", "xfer_http_user",
	"xfer_sftp_host", "xfer_sftp_port", "xfer_sftp_user", "xfer_sftp_dir", "xfer_sftp_auth", "xfer_sftp_keyfile",
	"xfer_sftp_hostkey_fp",
	"slsk_mode", "slsk_username", "slsk_listen_port", "slsk_downloads", "wizard_done",
}

// changing any of these restarts the built-in Soulseek client
var slskRestartKeys = []string{"slsk_mode", "slsk_username", "slsk_password", "slsk_listen_port", "slsk_downloads"}

func (c *Core) settings() map[string]any {
	out := map[string]any{}
	for _, k := range plainSettings {
		out[k] = c.DB.Cfg(k)
	}
	// secrets are never sent back, only whether they are set
	for k := range secretKeys {
		out[k] = c.DB.Cfg(k) != ""
	}
	user := ""
	if c.DB.Cfg("discogs_token") != "" {
		user = c.DB.Cfg("discogs_user")
	}
	out["discogs_user"] = user
	out["xfer_dest_default"] = defaultDest()
	out["platform"] = runtime.GOOS
	out["slsk_mode"] = c.slskMode()
	out["slsk_ready"] = c.slskReady()
	out["slsk_downloads_default"] = defaultDest()
	out["slsk_listen_port_default"] = defaultListenPort
	// the setup wizard is for new installs; anyone who already set something up skips it
	out["show_wizard"] = c.DB.Cfg("wizard_done") != "1" && c.DB.Cfg("discogs_token") == "" && c.DB.Cfg("slskd_url") == "" &&
		c.DB.Cfg("cosine_key") == "" && c.DB.Cfg("slsk_username") == ""
	return out
}

func (c *Core) getSettings(r *http.Request) (any, error) { return c.settings(), nil }

// postSettings applies only the keys present in the body. Secrets are written when
// non-empty; "clear" lists secrets to remove.
func (c *Core) postSettings(r *http.Request) (any, error) {
	var b map[string]any
	if err := body(r, &b); err != nil {
		return nil, err
	}
	str := func(k string) (string, bool) {
		v, ok := b[k]
		if !ok {
			return "", false
		}
		switch x := v.(type) {
		case string:
			return strings.TrimSpace(x), true
		case bool:
			if x {
				return "1", true
			}
			return "", true
		case nil:
			return "", true
		}
		return strings.TrimSpace(fmt.Sprint(v)), true
	}
	ctx := r.Context()
	before := map[string]string{}
	for _, k := range slskRestartKeys {
		before[k] = c.DB.Cfg(k)
	}
	if v, ok := str("slsk_listen_port"); ok && v != "" {
		if p, err := strconv.Atoi(v); err != nil || p < 1024 || p > 65535 {
			return nil, uerr("bad_port")
		}
	}

	if list, ok := b["clear"].([]any); ok {
		for _, k := range list {
			if ks, _ := k.(string); secretKeys[ks] {
				if err := c.DB.SetCfg(ks, ""); err != nil {
					return nil, err
				}
				if ks == "discogs_token" {
					c.DB.SetCfg("discogs_user", "")
				}
			}
		}
	}
	if v, _ := b["forget_hostkey"].(bool); v {
		c.DB.SetCfg("xfer_sftp_hostkey", "")
		c.DB.SetCfg("xfer_sftp_hostkey_fp", "")
	}

	if tok, ok := str("discogs_token"); ok && tok != "" {
		old := c.DB.Cfg("discogs_token")
		if err := c.DB.SetCfg("discogs_token", tok); err != nil {
			return nil, err
		}
		var id struct {
			Username string `json:"username"`
		}
		if err := c.Discogs.Call(ctx, "GET", "/oauth/identity", nil, &id); err != nil {
			c.DB.SetCfg("discogs_token", old)
			return nil, uerr("discogs_token_rejected", err)
		}
		c.DB.SetCfg("discogs_user", id.Username)
	}
	if key, ok := str("cosine_key"); ok && key != "" {
		old := c.DB.Cfg("cosine_key")
		if err := c.DB.SetCfg("cosine_key", key); err != nil {
			return nil, err
		}
		if err := c.Cosine.Call(ctx, "GET", "/search", url.Values{"q": {"test"}, "limit": {"1"}}, nil); err != nil {
			c.DB.SetCfg("cosine_key", old)
			return nil, uerr("cosine_key_rejected", err)
		}
	}

	slskdURL, urlSet := str("slskd_url")
	slskdKey, keySet := str("slskd_key")
	if urlSet || (keySet && slskdKey != "") {
		oldURL, oldKey := c.DB.Cfg("slskd_url"), c.DB.Cfg("slskd_key")
		if urlSet {
			c.DB.SetCfg("slskd_url", slskdURL)
		}
		if keySet && slskdKey != "" {
			if err := c.DB.SetCfg("slskd_key", slskdKey); err != nil {
				return nil, err
			}
		}
		if c.DB.Cfg("slskd_url") != "" && (c.DB.Cfg("slskd_url") != oldURL || c.DB.Cfg("slskd_key") != oldKey) {
			if err := c.SlskdCheck(ctx); err != nil {
				c.DB.SetCfg("slskd_url", oldURL)
				c.DB.SetCfg("slskd_key", oldKey)
				return nil, uerr("slskd_rejected", err)
			}
		}
	}

	for _, k := range plainSettings {
		if k == "slskd_url" || k == "xfer_sftp_hostkey_fp" {
			continue
		}
		v, ok := str(k)
		if !ok {
			continue
		}
		if (k == "xfer_delete" || k == "cosine_autosubmit") && v == "" {
			v = "0" // explicit off; empty means the default (on)
		}
		c.DB.SetCfg(k, v)
	}
	for _, k := range []string{"xfer_http_pass", "xfer_sftp_secret", "slsk_password"} {
		if v, ok := str(k); ok && v != "" {
			if err := c.DB.SetCfg(k, v); err != nil {
				return nil, err
			}
		}
	}
	// a different SFTP host means a different host key
	if _, ok := b["xfer_sftp_host"]; ok && c.DB.Cfg("xfer_sftp_host") != c.DB.Cfg("xfer_sftp_hostkey_host") {
		c.DB.SetCfg("xfer_sftp_hostkey", "")
		c.DB.SetCfg("xfer_sftp_hostkey_fp", "")
		c.DB.SetCfg("xfer_sftp_hostkey_host", c.DB.Cfg("xfer_sftp_host"))
	}
	for _, k := range slskRestartKeys {
		if c.DB.Cfg(k) != before[k] {
			if c.slskMode() == "builtin" {
				c.writeBuiltinShares()
			}
			c.Slskd.Restart()
			break
		}
	}
	c.Xfer.Wake()
	return c.settings(), nil
}

// ---------- search ----------

func (c *Core) parse(r *http.Request) (any, error) {
	var b struct {
		Text string `json:"text"`
	}
	if err := body(r, &b); err != nil {
		return nil, err
	}
	out := []string{}
	for _, line := range strings.Split(strings.ReplaceAll(b.Text, "\r\n", "\n"), "\n") {
		if t, ok := Parse(line); ok {
			out = append(out, t.Raw)
		}
	}
	return map[string]any{"tracks": out}, nil
}

// resolve handles one track: from cache, freshly searched, or a user-supplied link.
// WebView2 cannot stream responses from the asset server, so the UI walks
// the list itself and asks for one track at a time.
func (c *Core) resolve(r *http.Request) (any, error) {
	var b struct {
		Raw       string  `json:"raw"`
		Threshold float64 `json:"threshold"`
		Fresh     bool    `json:"fresh"`
		URL       string  `json:"url"`
	}
	if err := body(r, &b); err != nil {
		return nil, err
	}
	if b.Threshold == 0 {
		b.Threshold = 0.8
	}
	t, ok := Parse(b.Raw)
	if !ok {
		return nil, uerr("empty_line")
	}
	var hit *Hit
	switch {
	case strings.TrimSpace(b.URL) != "":
		hit = manualHit(strings.TrimSpace(b.URL))
		c.DB.SetCachedHit(t.Raw, hit)
	default:
		var found bool
		if !b.Fresh {
			hit, found = c.DB.CachedHit(t.Raw)
		}
		if !found {
			hit = c.Resolve(r.Context(), t, b.Threshold)
			if r.Context().Err() == nil {
				c.DB.SetCachedHit(t.Raw, hit)
			}
		}
	}
	return mkPayload(t, hit, b.Threshold), nil
}

func manualHit(u string) *Hit {
	h := &Hit{Title: u, URL: u, Source: "link", Score: 1, OK: true, Manual: true}
	if m := YTID.FindStringSubmatch(u); m != nil {
		h.ID, h.Source = m[1], "youtube"
	} else if strings.Contains(u, "soundcloud.com") {
		h.Source = "soundcloud"
	}
	return h
}

// ---------- Discogs ----------

var digitsRE = regexp.MustCompile(`\d+`)

func (c *Core) release(r *http.Request) (any, error) {
	if c.DB.Cfg("discogs_token") == "" {
		return nil, uerr("discogs_not_connected")
	}
	var b struct {
		Raw       string  `json:"raw"`
		ReleaseID FlexInt `json:"release_id"`
		Release   string  `json:"release"`
	}
	if err := body(r, &b); err != nil {
		return nil, err
	}
	t, _ := Parse(b.Raw)
	rid := int(b.ReleaseID)
	if s := strings.TrimSpace(b.Release); s != "" {
		if strings.Contains(s, "/master/") {
			return nil, uerr("master_release_link")
		}
		parts := strings.Split(s, "/release/")
		m := digitsRE.FindString(parts[len(parts)-1])
		if m == "" {
			return nil, uerr("bad_release_link")
		}
		rid, _ = strconv.Atoi(m)
	}
	cached, _ := c.DB.CachedHit(t.Raw)
	if rid == 0 && cached != nil {
		rid = cached.DiscogsReleaseID
	}
	rel, err := c.DiscogsRelease(r.Context(), t, rid)
	if err != nil {
		return nil, err
	}
	if rel == nil {
		return map[string]any{}, nil
	}
	if cached != nil {
		cached.DiscogsReleaseID = rel.ID
		c.DB.SetCachedHit(t.Raw, cached)
	}
	return rel, nil
}

func (c *Core) add(r *http.Request) (any, error) {
	user := c.DB.Cfg("discogs_user")
	if user == "" || c.DB.Cfg("discogs_token") == "" {
		return nil, uerr("discogs_not_connected")
	}
	var b struct {
		ReleaseID FlexInt `json:"release_id"`
		Where     string  `json:"where"`
		LibraryID int64   `json:"library_id"` // library row to link the release to
		RecKey    string  `json:"rec_key"`    // recommendation this came from
	}
	if err := body(r, &b); err != nil {
		return nil, err
	}
	rid := int(b.ReleaseID)
	if rid == 0 {
		return nil, uerr("no_release_id")
	}
	ctx := r.Context()
	if b.Where == "want" {
		if err := c.Discogs.Call(ctx, "PUT", fmt.Sprintf("/users/%s/wants/%d", user, rid), nil, nil); err != nil {
			return nil, err
		}
		c.rememberDiscogs(ctx, rid, b.LibraryID, "want")
		if b.RecKey != "" {
			c.Recs.SetState(b.RecKey, "wanted")
		}
		return map[string]any{"code": "added_want"}, nil
	}
	have, err := c.DiscogsInCollection(ctx, user, rid)
	if err != nil {
		return nil, err
	}
	if have > 0 {
		c.rememberDiscogs(ctx, rid, b.LibraryID, "collection")
		return map[string]any{"code": "already_in_collection", "args": map[string]any{"n": have}}, nil
	}
	if err := c.Discogs.Call(ctx, "POST", fmt.Sprintf("/users/%s/collection/folders/1/releases/%d", user, rid), nil, nil); err != nil {
		return nil, err
	}
	c.rememberDiscogs(ctx, rid, b.LibraryID, "collection")
	return map[string]any{"code": "added_collection"}, nil
}

// ---------- cosine ----------

func (c *Core) similar(r *http.Request) (any, error) {
	if c.DB.Cfg("cosine_key") == "" {
		return nil, uerr("cosine_not_connected")
	}
	var b struct {
		Raw      string     `json:"raw"`
		CosineID flexString `json:"cosine_id"`
		URL      string     `json:"url"` // where the track plays: used when the text search finds nothing
	}
	if err := body(r, &b); err != nil {
		return nil, err
	}
	ctx := r.Context()
	t, _ := Parse(b.Raw)
	cid := string(b.CosineID)
	if cid == "" {
		if h, _ := c.DB.CachedHit(t.Raw); h != nil {
			cid = h.CosineID
		}
	}
	items, err := c.Similar(ctx, t, cid, 15)
	if err != nil {
		return nil, err
	}
	out := map[string]any{"items": items}
	u := strings.TrimSpace(b.URL)
	if len(items) > 0 || u == "" || !submittable(u) {
		return out, nil
	}
	// not found by name: ask cosine about the link itself, then offer analysis
	st, known := c.CosineLink(u)
	if !known || (!st.Ready() && st.Status != "pending") {
		if look, err := c.LookupLink(ctx, u); err == nil && look.Ready() {
			st, known = look, true
		}
	}
	if known && st.Ready() {
		if items, err = c.similarForLink(ctx, st, 15); err != nil {
			return nil, uerr("cosine_failed", err)
		}
		out["items"] = items
	}
	out["link"] = st
	out["submittable"] = !known || (!st.Ready() && st.Status != "pending" && st.Status != "invalid")
	out["allowance"] = c.CosineAllowance()
	return out, nil
}

// ---------- export and external links ----------

func (c *Core) export(r *http.Request) (any, error) {
	var b struct {
		Items []struct{ Raw, URL string } `json:"items"`
	}
	if err := body(r, &b); err != nil {
		return nil, err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	dir := filepath.Join(home, "Downloads")
	os.MkdirAll(dir, 0o755)
	path := filepath.Join(dir, "dbuddy-"+time.Now().Format("20060102-150405")+".m3u")
	var sb strings.Builder
	sb.WriteString("#EXTM3U\n")
	for _, it := range b.Items {
		fmt.Fprintf(&sb, "#EXTINF:-1,%s\n%s\n", it.Raw, it.URL)
	}
	if err := os.WriteFile(path, []byte(sb.String()), 0o644); err != nil {
		return nil, err
	}
	return map[string]string{"path": path}, nil
}

func (c *Core) open(r *http.Request) (any, error) {
	var b struct {
		URL string `json:"url"`
	}
	if err := body(r, &b); err != nil {
		return nil, err
	}
	if !strings.HasPrefix(b.URL, "http://") && !strings.HasPrefix(b.URL, "https://") {
		return nil, uerr("bad_url")
	}
	if c.OpenURL == nil {
		return nil, uerr("unavailable")
	}
	return map[string]bool{"ok": true}, c.OpenURL(b.URL)
}

// rememberDiscogs mirrors a wantlist/collection addition in the local library.
func (c *Core) rememberDiscogs(ctx context.Context, rid int, libID int64, list string) {
	r := ReleaseIn{DiscogsID: rid}
	if libID == 0 {
		rel, err := c.DiscogsRelease(ctx, Track{}, rid)
		if err != nil || rel == nil {
			log.Printf("library: could not fetch release %d: %v", rid, err)
			return
		}
		r.Artist, r.Title, r.Year, r.Label, r.ArtURL = rel.Artist, rel.Name, rel.Year, rel.Labels, rel.Thumb
		r.Genres, r.Styles = rel.Genres, rel.Styles
	}
	if err := c.AddEntry(r, libID, "discogs", list); err != nil {
		log.Printf("library: %v", err)
	}
}

// bandcampWish adds a release to the Bandcamp wishlist through the background window and
// mirrors it in the library.
func (c *Core) bandcampWish(r *http.Request) (any, error) {
	var b struct {
		URL    string `json:"url"`
		RecKey string `json:"rec_key"`
	}
	if err := body(r, &b); err != nil {
		return nil, err
	}
	if err := c.Bandcamp.AddToWishlist(r.Context(), b.URL); err != nil {
		return nil, err
	}
	if b.RecKey != "" {
		c.Recs.SetState(b.RecKey, "wanted")
	}
	if p, err := FetchBandcampPage(r.Context(), normalizeBCURL(b.URL)); err == nil && p.ItemID != 0 {
		t := "a"
		if p.ItemType == "track" {
			t = "t"
		}
		genres, styles := GenresFromTags(p.Tags)
		c.AddEntry(ReleaseIn{Artist: p.Artist, Title: p.Title, Year: p.Year, Label: p.Label, ArtURL: p.Art,
			BandcampKey: fmt.Sprintf("%s%d", t, p.ItemID), BandcampURL: normalizeBCURL(b.URL), BandcampType: p.ItemType,
			Genres: genres, Styles: styles}, 0, "bandcamp", "want")
	}
	return map[string]any{"code": "added_bc_wish"}, nil
}

// diag shows what the outside services really answer, for the Diagnostics screen.
func (c *Core) diag(r *http.Request) (any, error) {
	var b struct {
		What  string `json:"what"`
		Input string `json:"input"`
	}
	if err := body(r, &b); err != nil {
		return nil, err
	}
	in := strings.TrimSpace(b.Input)
	ctx := r.Context()
	var raw json.RawMessage
	switch b.What {
	case "bandcamp_page":
		return FetchBandcampPage(ctx, in)
	case "cosine_lookup":
		err := c.Cosine.CallJSON(ctx, "POST", "/links/lookup", nil, map[string]any{"urls": []string{in}}, &raw)
		return raw, err
	case "cosine_match":
		err := c.Cosine.CallJSON(ctx, "POST", "/tracks/match", nil, map[string]any{"names": []string{in}, "similar_limit": 10}, &raw)
		return raw, err
	case "slskd_files":
		return c.slskdListing(ctx)
	case "slskd_log":
		return map[string]any{"status": c.SlskState(ctx), "log": tailLines(filepath.Join(c.Slskd.appDir(), "dbuddy-slskd.log"), 150)}, nil
	case "genres":
		g, s := GenresFromTags(strings.Split(in, ","))
		return map[string]any{"genres": g, "styles": s}, nil
	}
	return nil, uerr("bad_request", "what")
}
