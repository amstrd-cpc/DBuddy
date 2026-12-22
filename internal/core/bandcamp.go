package core

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/url"
	"strings"
	"sync"
	"time"
)

// ---------- Bandcamp agent: a hidden, long-lived bandcamp.com window ----------
//
// Everything that needs the user's Bandcamp session runs inside a WebView window that
// stays open in the background: syncing the collection and wishlist, and adding to the
// wishlist. Scripts run on bandcamp.com pages themselves, so the browser attaches the
// session cookie; neither the password nor the cookie ever reaches Go. The window is
// shown only when Bandcamp asks the user to sign in.

// BCWindow is implemented by main on top of a Wails window.
type BCWindow interface {
	Navigate(url string)
	Exec(js string)
	Show()
	Hide()
}

type bcTask struct {
	id     string
	kind   string // sync | wish
	target string // page the task must run on ("" = any bandcamp.com page)
	body   string // JS run once the page is right
	silent bool   // never show the window; fail if a login is needed
	done   chan error
	result json.RawMessage
}

type BandcampAgent struct {
	core *Core

	mu       sync.Mutex
	win      BCWindow
	ready    bool // the window can run scripts
	queue    []*bcTask
	active   *bcTask
	shown    bool
	watchdog *time.Timer
	seq      int

	openWin func() BCWindow

	// state of the running sync
	started int64
	user    string
	got     int
}

const bcMsgPrefix = "dbuddy:bc:"

func newBandcampAgent(c *Core) *BandcampAgent { return &BandcampAgent{core: c} }

// SetWindowFactory is called by main; the window is created lazily on the first task.
func (b *BandcampAgent) SetWindowFactory(f func() BCWindow) { b.openWin = f }

// WindowReady is called by main after the first page of a new window has loaded.
func (b *BandcampAgent) WindowReady() {
	b.mu.Lock()
	b.ready = true
	t := b.active
	w := b.win
	b.mu.Unlock()
	if t != nil && w != nil {
		w.Navigate(taskStartURL(t))
	}
}

// WindowGone is called when the window is destroyed (app exit).
func (b *BandcampAgent) WindowGone() {
	b.mu.Lock()
	b.win, b.ready = nil, false
	b.mu.Unlock()
}

// UserClosed is called when the user closes the (shown) window: it is hidden instead,
// and a task waiting for a login gives up.
func (b *BandcampAgent) UserClosed() {
	b.mu.Lock()
	t, shown := b.active, b.shown
	b.shown = false
	b.mu.Unlock()
	if t != nil && shown {
		b.finish(t, uerr("bc_window_closed"))
	}
}

func taskStartURL(t *bcTask) string {
	if t.target != "" {
		return t.target
	}
	return "https://bandcamp.com/"
}

func (b *BandcampAgent) enqueue(t *bcTask) {
	b.mu.Lock()
	b.seq++
	t.id = fmt.Sprintf("t%d", b.seq)
	t.done = make(chan error, 1)
	b.queue = append(b.queue, t)
	start := b.active == nil
	b.mu.Unlock()
	if start {
		b.next()
	}
}

func (b *BandcampAgent) next() {
	b.mu.Lock()
	if b.active != nil || len(b.queue) == 0 {
		b.mu.Unlock()
		return
	}
	t := b.queue[0]
	b.queue = b.queue[1:]
	b.active = t
	b.kick(2 * time.Minute)
	w, ready := b.win, b.ready
	b.mu.Unlock()
	if w == nil {
		if b.openWin == nil {
			b.finish(t, uerr("bc_window_unavailable"))
			return
		}
		w = b.openWin()
		b.mu.Lock()
		b.win = w
		b.mu.Unlock()
		return // WindowReady navigates once the window can run scripts
	}
	if ready {
		w.Navigate(taskStartURL(t))
	}
}

// kick restarts the watchdog of the active task (call with mu held).
func (b *BandcampAgent) kick(d time.Duration) {
	if b.watchdog != nil {
		b.watchdog.Stop()
	}
	t := b.active
	b.watchdog = time.AfterFunc(d, func() { b.finish(t, uerr("bc_timeout")) })
}

func (b *BandcampAgent) finish(t *bcTask, err error) {
	b.mu.Lock()
	if b.active != t || t == nil {
		b.mu.Unlock()
		return
	}
	b.active = nil
	if b.watchdog != nil {
		b.watchdog.Stop()
	}
	w, shown := b.win, b.shown
	b.shown = false
	b.mu.Unlock()
	if shown && w != nil {
		w.Hide()
	}
	if t.kind == "sync" {
		if err != nil {
			log.Printf("bandcamp sync: %v", err)
			b.core.DB.SyncFailed("bandcamp", err)
			b.core.sync.fail("bandcamp", err)
		}
	}
	t.done <- err
	b.next()
}

// OnNavigated is called by main after every page load in the window.
func (b *BandcampAgent) OnNavigated() {
	b.mu.Lock()
	t, w, ready := b.active, b.win, b.ready
	b.mu.Unlock()
	if t == nil || w == nil || !ready {
		return
	}
	w.Exec(wrapTask(t))
}

// wrapTask builds the script for the current page: wait on login pages, go to the target
// page if needed, otherwise run the task body once per document.
func wrapTask(t *bcTask) string {
	target, _ := json.Marshal(t.target)
	return `(async () => {
  const TASK = '` + t.id + `', TARGET = ` + string(target) + `;
  const send = s => window.chrome && window.chrome.webview ? window.chrome.webview.postMessage(s) : window.webkit.messageHandlers.external.postMessage(s);
  const post = m => send('` + bcMsgPrefix + `' + JSON.stringify(Object.assign({task: TASK}, m)));
  if (!/(^|\.)bandcamp\.com$/.test(location.hostname) && !TARGET) return;
  if (/^\/(login|signup|oauth|forgot)/.test(location.pathname)) { post({type: 'on_login'}); return; }
  const here = location.origin + location.pathname.replace(/\/$/, '');
  if (TARGET && here !== TARGET.replace(/\?.*$/, '').replace(/\/$/, '')) { location.href = TARGET; return; }
  if (window.__dbuddyTask === TASK) return;
  window.__dbuddyTask = TASK;
  const needLogin = () => { post({type: 'need_login'}); location.href = 'https://bandcamp.com/login'; };
  try {
` + t.body + `
  } catch (e) {
    post({type: 'error', error: String(e && e.message || e)});
  }
})();`
}

// ---------- sync ----------

const bcSyncJS = `
    const r = await fetch('/api/fan/2/collection_summary', {credentials: 'include'});
    const s = r.ok ? await r.json() : {};
    const fan = s.fan_id || (s.collection_summary && s.collection_summary.fan_id);
    if (!fan) { needLogin(); return; }
    post({type: 'start', fan_id: fan, username: (s.collection_summary && s.collection_summary.username) || ''});
    for (const kind of ['collection', 'wishlist', 'hidden']) {
      let token = Math.floor(Date.now() / 1000) + '::a::';
      for (let guard = 0; guard < 500; guard++) {
        const rr = await fetch('/api/fancollection/1/' + kind + '_items', {
          method: 'POST', credentials: 'include', headers: {'Content-Type': 'application/json'},
          body: JSON.stringify({fan_id: fan, older_than_token: token, count: 100})});
        if (!rr.ok) { if (kind === 'hidden') break; throw new Error(kind + ': HTTP ' + rr.status); }
        const j = await rr.json();
        if (j.error) { if (kind === 'hidden') break; throw new Error(kind + ': ' + (j.error_message || j.error)); }
        post({type: 'items', kind, items: j.items || []});
        if (!j.more_available || !j.last_token || j.last_token === token) break;
        token = j.last_token;
      }
    }
    post({type: 'done'});`

// Sync reads the collection, wishlist and hidden items. silent syncs (automatic ones)
// never pop the window up.
func (b *BandcampAgent) Sync(silent bool) error {
	b.mu.Lock()
	for _, q := range append([]*bcTask{b.active}, b.queue...) {
		if q != nil && q.kind == "sync" {
			b.mu.Unlock()
			if !silent {
				b.Show()
			}
			return nil
		}
	}
	b.started, b.got, b.user = time.Now().UnixMilli(), 0, ""
	b.mu.Unlock()
	b.core.sync.set("bandcamp", "running", "bc_opening")
	t := &bcTask{kind: "sync", body: bcSyncJS, silent: silent}
	b.enqueue(t)
	go func() { <-t.done }()
	return nil
}

// Show brings the window up (for a pending login).
func (b *BandcampAgent) Show() {
	b.mu.Lock()
	w := b.win
	if w != nil {
		b.shown = true
	}
	b.mu.Unlock()
	if w != nil {
		w.Show()
	}
}

// AutoSync syncs at startup (if Bandcamp was ever synced) and then every few hours.
func (b *BandcampAgent) AutoSync() {
	go func() {
		time.Sleep(20 * time.Second)
		for {
			if b.core.DB.SyncInfo("bandcamp").SyncedAt > 0 {
				b.Sync(true)
			}
			time.Sleep(6 * time.Hour)
		}
	}()
}

// ---------- wishlist ----------

const bcWishJS = `
    const pd = document.getElementById('pagedata');
    const blob = pd ? JSON.parse(pd.getAttribute('data-blob') || '{}') : {};
    const fan = blob.identities && blob.identities.fan;
    if (!fan || !fan.id) { needLogin(); return; }
    const te = document.querySelector('[data-tralbum]');
    const tr = te ? JSON.parse(te.getAttribute('data-tralbum')) : null;
    if (!tr) throw new Error('no release data on the page');
    const ce = document.getElementById('js-crumbs-data');
    const crumbs = ce ? JSON.parse(ce.getAttribute('data-crumbs') || '{}') : {};
    const form = new URLSearchParams({fan_id: fan.id, item_id: tr.id, item_type: tr.item_type,
      band_id: (tr.current && tr.current.band_id) || tr.band_id || '', crumb: crumbs['collect_item_cb'] || ''});
    const send = async () => { const r = await fetch('/collect_item_cb', {method: 'POST', credentials: 'include', body: form}); return r.json(); };
    let j = await send();
    if (j && j.error === 'invalid_crumb' && j.crumb) { form.set('crumb', j.crumb); j = await send(); }
    post({type: 'result', ok: !!(j && j.ok), data: j});`

// AddToWishlist opens the release page in the hidden window and presses "wishlist" there.
func (b *BandcampAgent) AddToWishlist(ctx context.Context, pageURL string) error {
	u := normalizeBCURL(pageURL)
	if _, err := url.Parse(u); err != nil || !strings.Contains(u, "/") {
		return uerr("bad_url")
	}
	t := &bcTask{kind: "wish", target: u, body: bcWishJS}
	b.enqueue(t)
	select {
	case err := <-t.done:
		if err != nil {
			return err
		}
		var res struct {
			OK   bool            `json:"ok"`
			Data json.RawMessage `json:"data"`
		}
		json.Unmarshal(t.result, &res)
		if !res.OK {
			return uerr("bc_wish_failed", string(res.Data))
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// ---------- messages from the page ----------

type bcItem struct {
	ItemType    string  `json:"item_type"`
	TralbumType string  `json:"tralbum_type"`
	TralbumID   FlexInt `json:"tralbum_id"`
	BandName    string  `json:"band_name"`
	ItemTitle   string  `json:"item_title"`
	ItemURL     string  `json:"item_url"`
	ItemArtURL  string  `json:"item_art_url"`
	Added       string  `json:"added"`
}

func (it bcItem) release() ReleaseIn {
	t := it.TralbumType
	if t == "" {
		t = "a"
	}
	return ReleaseIn{Artist: it.BandName, Title: it.ItemTitle, ArtURL: it.ItemArtURL,
		BandcampKey: fmt.Sprintf("%s%d", t, it.TralbumID), BandcampURL: normalizeBCURL(it.ItemURL), BandcampType: it.ItemType}
}

type bcMessage struct {
	Task     string          `json:"task"`
	Type     string          `json:"type"`
	FanID    FlexInt         `json:"fan_id"`
	Username string          `json:"username"`
	Kind     string          `json:"kind"`
	Items    []bcItem        `json:"items"`
	Error    string          `json:"error"`
	OK       bool            `json:"ok"`
	Data     json.RawMessage `json:"data"`
}

// Handle processes a message from a bandcamp.com page (prefix stripped, origin checked in main).
func (b *BandcampAgent) Handle(raw string) {
	var m bcMessage
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		log.Printf("bandcamp: bad message: %v", err)
		return
	}
	b.mu.Lock()
	t := b.active
	if t == nil || t.id != m.Task {
		b.mu.Unlock()
		return
	}
	b.kick(2 * time.Minute)
	started := b.started
	b.mu.Unlock()

	switch m.Type {
	case "need_login", "on_login":
		if t.silent {
			b.finish(t, uerr("bc_login_needed"))
			return
		}
		b.mu.Lock()
		b.kick(15 * time.Minute) // a person is typing a password, 2FA, etc.
		b.mu.Unlock()
		if t.kind == "sync" {
			b.core.sync.set("bandcamp", "running", "bc_login")
		}
		b.Show()
	case "start":
		b.mu.Lock()
		b.user = m.Username
		b.mu.Unlock()
		b.core.sync.set("bandcamp", "running", "bc_reading")
	case "items":
		list, hidden := "collection", false
		switch m.Kind {
		case "wishlist":
			list = "want"
		case "hidden":
			hidden = true
		}
		err := b.core.storeItems("bandcamp", list, started, len(m.Items), func(i int) (ReleaseIn, bool, time.Time) {
			at, _ := time.Parse("02 Jan 2006 15:04:05 MST", m.Items[i].Added)
			return m.Items[i].release(), hidden, at
		})
		if err != nil {
			b.finish(t, err)
			return
		}
		b.mu.Lock()
		b.got += len(m.Items)
		n := b.got
		b.mu.Unlock()
		b.core.sync.set("bandcamp", "running", "bc_received", "n", n)
	case "done":
		b.mu.Lock()
		user := b.user
		b.mu.Unlock()
		if _, err := b.core.DB.FinishSync("bandcamp", started, user); err != nil {
			b.finish(t, err)
			return
		}
		b.core.sync.set("bandcamp", "idle", "")
		b.core.Recs.Kick()
		b.finish(t, nil)
	case "result":
		b.mu.Lock()
		t.result, _ = json.Marshal(map[string]any{"ok": m.OK, "data": m.Data})
		b.mu.Unlock()
		b.finish(t, nil)
	case "error":
		b.finish(t, fmt.Errorf("%s", m.Error))
	}
}

// IsBandcampOrigin accepts messages from bandcamp.com pages and artist pages on it.
// Artist pages can also live on custom domains; those are accepted only for the page the
// active task targets.
func (b *BandcampAgent) IsAllowedOrigin(origin string) bool {
	if IsBandcampOrigin(origin) {
		return true
	}
	b.mu.Lock()
	t := b.active
	b.mu.Unlock()
	if t == nil || t.target == "" {
		return false
	}
	o, err1 := url.Parse(origin)
	tg, err2 := url.Parse(t.target)
	return err1 == nil && err2 == nil && o.Scheme == "https" && o.Host == tg.Host
}

func IsBandcampOrigin(origin string) bool {
	u, err := url.Parse(origin)
	if err != nil || u.Scheme != "https" {
		return false
	}
	h := u.Hostname()
	return h == "bandcamp.com" || strings.HasSuffix(h, ".bandcamp.com")
}

func BandcampMessage(msg string) (string, bool) {
	return strings.CutPrefix(msg, bcMsgPrefix)
}
