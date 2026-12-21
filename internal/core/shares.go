package core

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// Shared folders, as in Soulseek clients: a list of folders, each optionally with a name
// other users see instead of the folder name. slskd writes them as "[Name]C:\path" in the
// shares.directories list of slskd.yml and rescans when asked.
//
// Built-in mode: DBuddy keeps the list (setting slsk_shares) and writes slskd.yml itself.
// Server mode: the list is read from the server; editing it needs remote_configuration: true
// in the server's slskd.yml, because slskd only lets API clients change its yaml then.

type Share struct {
	Raw      string `json:"raw"`
	Alias    string `json:"alias,omitempty"`
	Path     string `json:"path"`
	Excluded bool   `json:"excluded,omitempty"`
	Dirs     *int   `json:"dirs,omitempty"`
	Files    *int   `json:"files,omitempty"`
	Missing  bool   `json:"missing,omitempty"`
}

type SharesView struct {
	Mode     string     `json:"mode"`
	Editable bool       `json:"editable"`
	Reason   string     `json:"reason,omitempty"` // why not editable: remote_config_off | slskd_down
	Items    []Share    `json:"items"`
	Scanning bool       `json:"scanning"`
	Pending  bool       `json:"pending"`
	Progress float64    `json:"progress"`
	Dirs     int        `json:"dirs"`
	Files    int        `json:"files"`
	Error    *UserError `json:"error,omitempty"`
}

var shareRaw = regexp.MustCompile(`^\[([^\]]*)\](.*)$`)

func parseShare(raw string) Share {
	s := Share{Raw: raw, Path: raw}
	p := raw
	if strings.HasPrefix(p, "-") || strings.HasPrefix(p, "!") {
		s.Excluded, p = true, p[1:]
	}
	if m := shareRaw.FindStringSubmatch(p); m != nil {
		s.Alias, p = m[1], m[2]
	}
	s.Path = p
	return s
}

func shareRawOf(path, alias string) string {
	alias = strings.Map(func(r rune) rune {
		if r == '[' || r == ']' || r == '\\' || r == '/' {
			return -1
		}
		return r
	}, strings.TrimSpace(alias))
	if alias == "" {
		return path
	}
	return "[" + alias + "]" + path
}

func (c *Core) builtinShares() []string {
	var out []string
	json.Unmarshal([]byte(c.DB.Cfg("slsk_shares")), &out)
	return out
}

func (c *Core) setBuiltinShares(list []string) error {
	b, _ := json.Marshal(list)
	if list == nil {
		b = []byte("[]")
	}
	if err := c.DB.SetCfg("slsk_shares", string(b)); err != nil {
		return err
	}
	return c.writeBuiltinShares()
}

// writeBuiltinShares puts the list into the built-in slskd.yml, keeping anything else in it.
func (c *Core) writeBuiltinShares() error {
	p := filepath.Join(c.Slskd.appDir(), "slskd.yml")
	old, err := os.ReadFile(p)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	src := string(old)
	if strings.TrimSpace(src) == "" {
		src = "# Written by DBuddy. Shared folders are edited in DBuddy settings.\n"
	}
	out := setYAMLShares(src, c.builtinShares())
	if out == string(old) {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, []byte(out), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

// yamlQuote writes a single-quoted YAML scalar: no escapes apart from doubling quotes,
// so Windows paths stay as they are.
func yamlQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }

func indentOf(l string) int { return len(l) - len(strings.TrimLeft(l, " ")) }

func isTopKey(l, key string) bool {
	if !strings.HasPrefix(l, key+":") {
		return false
	}
	rest := strings.TrimSpace(l[len(key)+1:])
	return rest == "" || strings.HasPrefix(rest, "#")
}

// setYAMLShares replaces shares.directories in a slskd.yml text with dirs and leaves the
// rest of the file (comments included) alone. It handles the block form slskd documents;
// a flow form ("directories: [a, b]") on one line is replaced as a whole.
func setYAMLShares(src string, dirs []string) string {
	nl := "\n"
	if strings.Contains(src, "\r\n") {
		nl = "\r\n"
	}
	lines := strings.Split(strings.ReplaceAll(src, "\r\n", "\n"), "\n")
	if n := len(lines); n > 0 && lines[n-1] == "" {
		lines = lines[:n-1]
	}
	items := func(ind int) []string {
		pad := strings.Repeat(" ", ind)
		out := make([]string, 0, len(dirs))
		for _, d := range dirs {
			out = append(out, pad+"- "+yamlQuote(d))
		}
		return out
	}
	key := func(ind int) string {
		if len(dirs) == 0 {
			return strings.Repeat(" ", ind) + "directories: []"
		}
		return strings.Repeat(" ", ind) + "directories:"
	}

	top := -1
	for i, l := range lines {
		if isTopKey(l, "shares") {
			top = i
			break
		}
	}
	if top < 0 {
		lines = append(lines, "shares:", key(2))
		lines = append(lines, items(4)...)
		return strings.Join(lines, nl) + nl
	}
	// the shares block runs to the next top-level line that is not blank or a comment
	end := len(lines)
	child := 0
	for i := top + 1; i < len(lines); i++ {
		t := strings.TrimSpace(lines[i])
		if t == "" || strings.HasPrefix(t, "#") {
			continue
		}
		if indentOf(lines[i]) == 0 {
			end = i
			break
		}
		if child == 0 {
			child = indentOf(lines[i])
		}
	}
	if child == 0 {
		child = 2
	}
	dir := -1
	for i := top + 1; i < end; i++ {
		t := strings.TrimSpace(lines[i])
		if indentOf(lines[i]) == child && (strings.HasPrefix(t, "directories:")) {
			dir = i
			break
		}
	}
	var repl []string
	if dir < 0 {
		repl = append([]string{key(child)}, items(child+2)...)
		lines = append(lines[:top+1], append(repl, lines[top+1:]...)...)
		return strings.Join(lines, nl) + nl
	}
	// drop the old list: lines indented deeper than the key, or "- " items at its level
	k := dir + 1
	var keep []string // comments and blanks inside the old list stay, after the new one
	for ; k < end; k++ {
		l := lines[k]
		t := strings.TrimSpace(l)
		if t == "" || strings.HasPrefix(t, "#") {
			keep = append(keep, l)
			continue
		}
		if ind := indentOf(l); ind > child || (ind == child && strings.HasPrefix(t, "- ")) {
			continue
		}
		break
	}
	// blank lines right before the next key belong to whatever follows
	tail := 0
	for j := k - 1; j > dir && strings.TrimSpace(lines[j]) == ""; j-- {
		tail++
	}
	keep = keep[:len(keep)-tail]
	repl = append([]string{key(child)}, items(child+2)...)
	repl = append(repl, keep...)
	rest := append([]string{}, lines[k-tail:]...)
	lines = append(append(lines[:dir], repl...), rest...)
	return strings.Join(lines, nl) + nl
}

// ---------- reading and editing ----------

type slskShareStats struct {
	Raw   string `json:"raw"`
	Dirs  *int   `json:"directories"`
	Files *int   `json:"files"`
}

type slskAppShares struct {
	Shares struct {
		ScanPending  bool    `json:"scanPending"`
		Scanning     bool    `json:"scanning"`
		ScanProgress float64 `json:"scanProgress"`
		Directories  int     `json:"directories"`
		Files        int     `json:"files"`
	} `json:"shares"`
}

func (c *Core) Shares(ctx context.Context) (*SharesView, error) {
	v := &SharesView{Mode: c.slskMode(), Items: []Share{}}
	if v.Mode == "off" {
		return v, nil
	}
	a, aerr := c.slskd()
	var stats map[string][]slskShareStats
	if aerr == nil {
		var app slskAppShares
		if err := a.Call(ctx, "GET", "/application", nil, &app); err != nil {
			aerr = err
		} else {
			v.Scanning, v.Pending, v.Progress = app.Shares.Scanning, app.Shares.ScanPending, app.Shares.ScanProgress
			v.Dirs, v.Files = app.Shares.Directories, app.Shares.Files
			a.Call(ctx, "GET", "/shares", nil, &stats)
		}
	}
	byRaw := map[string]slskShareStats{}
	var serverList []string
	for _, list := range stats {
		for _, s := range list {
			byRaw[s.Raw] = s
			serverList = append(serverList, s.Raw)
		}
	}
	if v.Mode == "builtin" {
		v.Editable = true
		for _, raw := range c.builtinShares() {
			sh := parseShare(raw)
			if st, ok := byRaw[raw]; ok {
				sh.Dirs, sh.Files = st.Dirs, st.Files
			}
			if fi, err := os.Stat(sh.Path); err != nil || !fi.IsDir() {
				sh.Missing = true
			}
			v.Items = append(v.Items, sh)
		}
		return v, nil
	}
	// server
	if aerr != nil {
		v.Reason, v.Error = "slskd_down", asUserErrorCode(aerr, "slskd_rejected")
		return v, nil
	}
	var yaml string
	if err := a.Call(ctx, "GET", "/options/yaml", nil, &yaml); err != nil {
		v.Reason = "remote_config_off"
		for _, raw := range serverList {
			sh := parseShare(raw)
			sh.Dirs, sh.Files = byRaw[raw].Dirs, byRaw[raw].Files
			v.Items = append(v.Items, sh)
		}
		return v, nil
	}
	v.Editable = true
	for _, raw := range yamlShares(yaml) {
		sh := parseShare(raw)
		if st, ok := byRaw[raw]; ok {
			sh.Dirs, sh.Files = st.Dirs, st.Files
		}
		v.Items = append(v.Items, sh)
	}
	return v, nil
}

// yamlShares reads shares.directories back out of a slskd.yml (block or flow form).
func yamlShares(src string) []string {
	lines := strings.Split(strings.ReplaceAll(src, "\r\n", "\n"), "\n")
	var out []string
	in, inDirs, child := false, false, -1
	for _, l := range lines {
		t := strings.TrimSpace(l)
		if t == "" || strings.HasPrefix(t, "#") {
			continue
		}
		ind := indentOf(l)
		if ind == 0 {
			in, inDirs = isTopKey(l, "shares"), false
			continue
		}
		if !in {
			continue
		}
		if child < 0 {
			child = ind
		}
		if ind == child && !strings.HasPrefix(t, "- ") {
			inDirs = strings.HasPrefix(t, "directories:")
			if inDirs {
				rest := strings.TrimSpace(strings.TrimPrefix(t, "directories:"))
				if strings.HasPrefix(rest, "[") {
					for _, x := range strings.Split(strings.Trim(rest, "[]"), ",") {
						if x = yamlScalar(x); x != "" {
							out = append(out, x)
						}
					}
					inDirs = false
				}
			}
			continue
		}
		if inDirs && strings.HasPrefix(t, "- ") {
			if x := yamlScalar(t[2:]); x != "" {
				out = append(out, x)
			}
		}
	}
	return out
}

func yamlScalar(s string) string {
	s = strings.TrimSpace(s)
	switch {
	case strings.HasPrefix(s, "'") && strings.HasSuffix(s, "'") && len(s) >= 2:
		return strings.ReplaceAll(s[1:len(s)-1], "''", "'")
	case strings.HasPrefix(s, `"`) && strings.HasSuffix(s, `"`) && len(s) >= 2:
		var x string
		if json.Unmarshal([]byte(s), &x) == nil {
			return x
		}
		return s[1 : len(s)-1]
	}
	if i := strings.Index(s, " #"); i >= 0 {
		s = strings.TrimSpace(s[:i])
	}
	if s == "~" || s == "null" {
		return ""
	}
	return s
}

// EditShares adds or removes one shared folder and starts a rescan.
func (c *Core) EditShares(ctx context.Context, action, path, alias, raw string) (*SharesView, error) {
	mode := c.slskMode()
	path = strings.TrimSpace(path)
	switch mode {
	case "builtin":
		list := c.builtinShares()
		switch action {
		case "add":
			if path == "" {
				return nil, uerr("share_bad_path")
			}
			abs, err := filepath.Abs(path)
			if err != nil {
				return nil, uerr("share_bad_path", err)
			}
			if fi, err := os.Stat(abs); err != nil || !fi.IsDir() {
				return nil, uerr("share_not_folder", "path", abs)
			}
			for _, x := range list {
				if strings.EqualFold(filepath.Clean(parseShare(x).Path), filepath.Clean(abs)) {
					return nil, uerr("share_exists", "path", abs)
				}
			}
			list = append(list, shareRawOf(abs, alias))
		case "remove":
			out := list[:0]
			for _, x := range list {
				if x != raw {
					out = append(out, x)
				}
			}
			list = out
		}
		if action != "rescan" {
			if err := c.setBuiltinShares(list); err != nil {
				return nil, err
			}
		}
	case "server":
		a, err := c.slskd()
		if err != nil {
			return nil, err
		}
		if action != "rescan" {
			var yaml string
			if err := a.Call(ctx, "GET", "/options/yaml", nil, &yaml); err != nil {
				return nil, uerr("share_remote_config_off", err)
			}
			list := yamlShares(yaml)
			switch action {
			case "add":
				if path == "" {
					return nil, uerr("share_bad_path")
				}
				list = append(list, shareRawOf(path, alias))
			case "remove":
				out := list[:0]
				for _, x := range list {
					if x != raw {
						out = append(out, x)
					}
				}
				list = out
			}
			if err := a.CallJSON(ctx, "PUT", "/options/yaml", nil, setYAMLShares(yaml, list), nil); err != nil {
				return nil, uerr("share_save_failed", err)
			}
		}
	default:
		return nil, uerr("slskd_not_configured")
	}
	if a, err := c.slskd(); err == nil {
		c.rescanShares(ctx, a, action != "rescan")
	}
	return c.Shares(ctx)
}

// rescanShares starts a scan. After an edit it first waits (briefly) for slskd to notice
// the changed yaml, otherwise the scan would run on the old list.
func (c *Core) rescanShares(ctx context.Context, a *Api, afterEdit bool) {
	if afterEdit {
		for i := 0; i < 20; i++ {
			var app slskAppShares
			if a.Call(ctx, "GET", "/application", nil, &app) == nil && app.Shares.ScanPending {
				break
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(300 * time.Millisecond):
			}
		}
	}
	a.Call(ctx, "PUT", "/shares", nil, nil) // 409: a scan is already running, fine
}
