package core

import (
	"archive/zip"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestYAMLShares(t *testing.T) {
	cases := []struct{ in, want string }{
		{"", "shares:\n  directories:\n    - 'D:\\Music'\n"},
		{"web:\n  port: 5030\n", "web:\n  port: 5030\nshares:\n  directories:\n    - 'D:\\Music'\n"},
		{"shares:\n  directories:\n    - /old\n    - '[X]/older'\n  filters:\n    - \\.ini$\nweb:\n  port: 1\n",
			"shares:\n  directories:\n    - 'D:\\Music'\n  filters:\n    - \\.ini$\nweb:\n  port: 1\n"},
		{"shares:\n  directories:\n  - /old\n\n# next\nsoulseek:\n  x: 1\n",
			"shares:\n  directories:\n    - 'D:\\Music'\n\n# next\nsoulseek:\n  x: 1\n"},
		{"shares:\n    cache:\n        workers: 4\n", "shares:\n    directories:\n      - 'D:\\Music'\n    cache:\n        workers: 4\n"},
		{"shares:\n  directories: [/a, '/b']\n", "shares:\n  directories:\n    - 'D:\\Music'\n"},
		{"# shares:\n#   directories:\n", "# shares:\n#   directories:\nshares:\n  directories:\n    - 'D:\\Music'\n"},
	}
	for i, tc := range cases {
		if got := setYAMLShares(tc.in, []string{`D:\Music`}); got != tc.want {
			t.Errorf("case %d:\n%q\nwant\n%q", i, got, tc.want)
		}
	}
	if got := setYAMLShares("shares:\n  directories:\n    - /a\n", nil); got != "shares:\n  directories: []\n" {
		t.Errorf("empty: %q", got)
	}
	if got := setYAMLShares("a: 1\r\nshares:\r\n  directories:\r\n    - /a\r\n", []string{"/b"}); got != "a: 1\r\nshares:\r\n  directories:\r\n    - '/b'\r\n" {
		t.Errorf("crlf: %q", got)
	}
	list := []string{`[Vinyl rips]D:\Music\Rips`, `E:\It's mine`, "/srv/x"}
	if got := yamlShares(setYAMLShares("web:\n  port: 1\n", list)); !reflect.DeepEqual(got, list) {
		t.Errorf("roundtrip %q", got)
	}
	if got := yamlShares("shares:\n  directories:\n    - \"C:\\\\a\"\n    - b # note\n  filters: []\n"); !reflect.DeepEqual(got, []string{`C:\a`, "b"}) {
		t.Errorf("read %q", got)
	}
	sh := parseShare(`-[Name]D:\x`)
	if !sh.Excluded || sh.Alias != "Name" || sh.Path != `D:\x` {
		t.Errorf("%+v", sh)
	}
	if shareRawOf(`D:\x`, " [My] ") != `[My]D:\x` || shareRawOf("/x", "") != "/x" {
		t.Error("shareRawOf")
	}
}

func TestVersionNewer(t *testing.T) {
	if !versionNewer("0.26.10", "0.26.2") || versionNewer("0.26.2", "0.26.2") || versionNewer("0.25.9", "0.26.0") {
		t.Fatal("versionNewer")
	}
}

// fakeSlskdSrc is a tiny stand-in for slskd: it reads the same environment variables and
// slskd.yml and answers the API calls DBuddy makes.
const fakeSlskdSrc = `package main

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

func main() {
	app := ""
	for i, a := range os.Args {
		if a == "--app-dir" {
			app = os.Args[i+1]
		}
	}
	key := strings.Split(os.Getenv("SLSKD_API_KEY"), ";")[0]
	if os.Getenv("SLSKD_HTTP_IP_ADDRESS") != "127.0.0.1" || os.Getenv("SLSKD_SLSK_USERNAME") == "" || os.Getenv("SLSKD_SLSK_PASSWORD") == "" {
		os.Exit(3)
	}
	os.WriteFile(filepath.Join(app, "seen-env"), []byte(os.Getenv("SLSKD_SLSK_USERNAME")+"|"+os.Getenv("SLSKD_SLSK_LISTEN_PORT")+"|"+os.Getenv("SLSKD_DOWNLOADS_DIR")), 0o644)
	scans := 0
	http.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-API-Key") != key {
			w.WriteHeader(401)
			return
		}
		yml, _ := os.ReadFile(filepath.Join(app, "slskd.yml"))
		var dirs []string
		for _, l := range strings.Split(string(yml), "\n") {
			if t := strings.TrimSpace(l); strings.HasPrefix(t, "- '") {
				dirs = append(dirs, strings.ReplaceAll(strings.TrimSuffix(strings.TrimPrefix(t, "- '"), "'"), "''", "'"))
			}
		}
		switch r.Method + " " + r.URL.Path {
		case "GET /api/v0/application":
			json.NewEncoder(w).Encode(map[string]any{
				"server": map[string]any{"isConnected": true, "isLoggedIn": true},
				"user":   map[string]any{"username": os.Getenv("SLSKD_SLSK_USERNAME")},
				"shares": map[string]any{"scanPending": len(dirs) > 0 && scans == 0, "directories": 3, "files": 42},
			})
		case "GET /api/v0/shares":
			var list []map[string]any
			for _, d := range dirs {
				list = append(list, map[string]any{"raw": d, "directories": 3, "files": 42})
			}
			json.NewEncoder(w).Encode(map[string]any{"local": list})
		case "PUT /api/v0/shares":
			scans++
			os.WriteFile(filepath.Join(app, "scans"), []byte(strings.Repeat("x", scans)), 0o644)
		default:
			w.WriteHeader(404)
		}
	})
	http.ListenAndServe("127.0.0.1:"+os.Getenv("SLSKD_HTTP_PORT"), nil)
}
`

func TestBuiltinSlskd(t *testing.T) {
	plat := slskdPlatform()
	if plat == "" {
		t.Skip("platform")
	}
	// build the fake slskd and pack it like a release
	src := t.TempDir()
	os.WriteFile(filepath.Join(src, "main.go"), []byte(fakeSlskdSrc), 0o644)
	os.WriteFile(filepath.Join(src, "go.mod"), []byte("module fake\n\ngo 1.22\n"), 0o644)
	exe := filepath.Join(src, slskdExeName())
	cmd := exec.Command("go", "build", "-o", exe, ".")
	cmd.Dir = src
	cmd.Env = append(os.Environ(), "GOFLAGS=", "GOPROXY=off")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build fake: %v %s", err, out)
	}
	zipPath := filepath.Join(src, "rel.zip")
	zf, _ := os.Create(zipPath)
	zw := zip.NewWriter(zf)
	for _, name := range []string{slskdExeName(), "wwwroot/index.html"} {
		w, _ := zw.Create(name)
		if name == slskdExeName() {
			b, _ := os.ReadFile(exe)
			w.Write(b)
		} else {
			w.Write([]byte("<html>"))
		}
	}
	zw.Close()
	zf.Close()

	var downloads atomic.Int32
	rel := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/latest":
			http.Redirect(w, r, "/tag/0.99.1", http.StatusFound)
		case "/download/0.99.1/slskd-0.99.1-" + plat + ".zip":
			downloads.Add(1)
			http.ServeFile(w, r, zipPath)
		default:
			http.NotFound(w, r)
		}
	}))
	defer rel.Close()
	old := slskdReleases
	slskdReleases = rel.URL
	defer func() { slskdReleases = old }()

	c := testCore(t)
	dl := t.TempDir()
	c.DB.SetCfg("slsk_mode", "builtin")
	c.DB.SetCfg("slsk_downloads", dl)
	if c.slskReady() {
		t.Fatal("ready without login")
	}
	c.Slskd.Start()
	defer c.Slskd.Stop()
	waitState := func(want string) {
		t.Helper()
		for i := 0; i < 300; i++ {
			if c.Slskd.Status().State == want {
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatalf("state %s, want %s", c.Slskd.String(), want)
	}
	waitState("no_login")
	if _, err := c.slskd(); err == nil || asUserErrorCode(err, "").Code != "slsk_no_login" {
		t.Fatalf("slskd() without login: %v", err)
	}

	c.DB.SetCfg("slsk_username", "digger")
	c.DB.SetCfg("slsk_password", "pw")
	c.DB.SetCfg("slsk_listen_port", "50444")
	c.Slskd.Restart()
	waitState("running")
	if downloads.Load() != 1 || c.Slskd.Status().Version != "0.99.1" || c.DB.Cfg("slskd_version") != "0.99.1" {
		t.Fatalf("install: %d %s", downloads.Load(), c.Slskd.String())
	}
	env, _ := os.ReadFile(filepath.Join(c.Slskd.appDir(), "seen-env"))
	if string(env) != "digger|50444|"+dl {
		t.Fatalf("env %q", env)
	}
	if b, _ := os.ReadFile(filepath.Join(c.Slskd.appDir(), "slskd.yml")); strings.Contains(string(b), "pw") {
		t.Fatal("password in yaml")
	}
	ctx := context.Background()
	st := c.SlskState(ctx)
	if !st.Reached || !st.LoggedIn || st.Username != "digger" {
		t.Fatalf("%+v", st)
	}
	// downloads land in the chosen folder, no transfer needed
	if x := c.xferConfig(); x.Mode != "folder" || !x.InPlace || x.Folder != dl {
		t.Fatalf("%+v", x)
	}

	// shares
	music := t.TempDir()
	if _, err := c.EditShares(ctx, "add", filepath.Join(music, "nope"), "", ""); err == nil {
		t.Fatal("missing folder accepted")
	}
	v, err := c.EditShares(ctx, "add", music, "Vinyl rips", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(v.Items) != 1 || v.Items[0].Alias != "Vinyl rips" || v.Items[0].Path != music || v.Items[0].Files == nil || *v.Items[0].Files != 42 {
		t.Fatalf("%s", msg(t, v))
	}
	if _, err := c.EditShares(ctx, "add", music, "", ""); err == nil {
		t.Fatal("duplicate accepted")
	}
	if b, _ := os.ReadFile(filepath.Join(c.Slskd.appDir(), "scans")); len(b) != 1 {
		t.Fatalf("scans %q", b)
	}
	v, err = c.EditShares(ctx, "remove", "", "", v.Items[0].Raw)
	if err != nil || len(v.Items) != 0 {
		t.Fatalf("%v %s", err, msg(t, v))
	}
	if b, _ := os.ReadFile(filepath.Join(c.Slskd.appDir(), "slskd.yml")); !strings.Contains(string(b), "directories: []") {
		t.Fatalf("yaml %s", b)
	}

	// the version check runs at most once a day: a restart does not download again
	c.Slskd.Restart()
	waitState("running")
	if downloads.Load() != 1 {
		t.Fatal("downloaded again")
	}
	// switching off stops the process
	c.DB.SetCfg("slsk_mode", "off")
	c.Slskd.Restart()
	waitState("off")
	if _, err := c.slskd(); err == nil {
		t.Fatal("slskd() while off")
	}
	_ = runtime.GOOS
}

func TestServerShares(t *testing.T) {
	yaml := "web:\n  port: 5030\nshares:\n  directories:\n    - /music\n"
	var puts []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /api/v0/application":
			w.Write([]byte(`{"shares":{"scanPending":true}}`))
		case "GET /api/v0/shares":
			w.Write([]byte(`{"local":[{"raw":"/music","directories":1,"files":5}]}`))
		case "GET /api/v0/options/yaml":
			if r.Header.Get("X-API-Key") == "ro" {
				w.WriteHeader(403)
				return
			}
			b, _ := jsonMarshal(yaml)
			w.Write(b)
		case "PUT /api/v0/options/yaml":
			var s string
			jsonDecode(r, &s)
			yaml = s
		case "PUT /api/v0/shares":
			puts = append(puts, "scan")
		}
	}))
	defer srv.Close()
	c := testCore(t)
	c.DB.SetCfg("slskd_url", srv.URL)
	c.DB.SetCfg("slskd_key", "k")
	ctx := context.Background()
	v, err := c.Shares(ctx)
	if err != nil || !v.Editable || len(v.Items) != 1 || v.Items[0].Path != "/music" || *v.Items[0].Files != 5 {
		t.Fatalf("%v %s", err, msg(t, v))
	}
	if _, err := c.EditShares(ctx, "add", "/srv/pc-albums", "Albums", ""); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(yaml, "- '[Albums]/srv/pc-albums'") || !strings.Contains(yaml, "port: 5030") || len(puts) != 1 {
		t.Fatalf("%q %v", yaml, puts)
	}
	c.DB.SetCfg("slskd_key", "ro")
	v, _ = c.Shares(ctx)
	if v.Editable || v.Reason != "remote_config_off" || len(v.Items) != 1 {
		t.Fatalf("%s", msg(t, v))
	}
	if _, err := c.EditShares(ctx, "add", "/x", "", ""); err == nil || asUserErrorCode(err, "").Code != "share_remote_config_off" {
		t.Fatalf("%v", err)
	}
}

func jsonMarshal(v any) ([]byte, error)       { return json.Marshal(v) }
func jsonDecode(r *http.Request, v any) error { return json.NewDecoder(r.Body).Decode(v) }
