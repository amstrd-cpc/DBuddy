package core

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

// fakeSlskd serves the slskd endpoints the transfer worker uses, backed by a real folder.
type fakeSlskd struct {
	root    string
	mu      sync.Mutex
	deleted []string
}

func (f *fakeSlskd) handler(t *testing.T) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v0/application":
			w.Write([]byte(`{}`))
		case r.URL.Path == "/api/v0/transfers/downloads" && r.Method == "GET":
			json.NewEncoder(w).Encode([]any{map[string]any{"username": "peer", "directories": []any{map[string]any{"files": []any{
				map[string]any{"id": "1", "filename": `@@music\Album\01 Track.flac`, "size": 11, "state": "Completed, Succeeded", "bytesTransferred": 11},
			}}}}})
		case r.URL.Path == "/api/v0/transfers/downloads/peer" && r.Method == "POST":
			w.WriteHeader(201)
		case r.URL.Path == "/api/v0/files/downloads/directories":
			var files []map[string]any
			filepath.Walk(f.root, func(p string, info os.FileInfo, err error) error {
				if err == nil && !info.IsDir() {
					rel, _ := filepath.Rel(f.root, p)
					files = append(files, map[string]any{"name": info.Name(), "fullName": filepath.ToSlash(rel), "length": info.Size()})
				}
				return nil
			})
			json.NewEncoder(w).Encode(map[string]any{"fullName": "", "files": files})
		case strings.HasPrefix(r.URL.Path, "/api/v0/files/downloads/files/") && r.Method == "DELETE":
			enc := strings.TrimPrefix(r.URL.Path, "/api/v0/files/downloads/files/")
			b, err := base64.StdEncoding.DecodeString(enc)
			if err != nil {
				t.Errorf("bad base64 %q", enc)
			}
			f.mu.Lock()
			f.deleted = append(f.deleted, string(b))
			f.mu.Unlock()
			os.Remove(filepath.Join(f.root, filepath.FromSlash(string(b))))
			w.WriteHeader(204)
		default:
			t.Logf("unhandled %s %s", r.Method, r.URL.Path)
			w.WriteHeader(404)
		}
	})
}

func setupXfer(t *testing.T) (*Core, *fakeSlskd) {
	c := testCore(t)
	c.Xfer = newXfer(c)
	remote := t.TempDir()
	os.MkdirAll(filepath.Join(remote, "Album"), 0o755)
	os.WriteFile(filepath.Join(remote, "Album", "01 Track.flac"), []byte("hello flac!"), 0o644)
	fs := &fakeSlskd{root: remote}
	srv := httptest.NewServer(fs.handler(t))
	t.Cleanup(srv.Close)
	c.DB.SetCfg("slskd_url", srv.URL)
	c.DB.SetCfg("slskd_key", "k")
	c.DB.SetCfg("xfer_dest", t.TempDir())
	return c, fs
}

func runDelivery(t *testing.T, c *Core) SlskTransfer {
	if err := c.SlskDownload(t.Context(), []SlskWant{{Username: "peer", Filename: `@@music\Album\01 Track.flac`, Size: 11}}); err != nil {
		t.Fatal(err)
	}
	c.Xfer.tick()
	ts, err := c.SlskTransfers(t.Context())
	if err != nil || len(ts) != 1 {
		t.Fatalf("transfers: %v %v", ts, err)
	}
	return ts[0]
}

func checkCopied(t *testing.T, tr SlskTransfer) {
	if tr.Phase != "done" || tr.Local == "" {
		t.Fatalf("not delivered: %+v", tr)
	}
	b, err := os.ReadFile(tr.Local)
	if err != nil || string(b) != "hello flac!" {
		t.Fatalf("content %q %v", b, err)
	}
}

func TestXferHTTP(t *testing.T) {
	c, fs := setupXfer(t)
	files := httptest.NewServer(http.StripPrefix("/downloads", http.FileServer(http.Dir(fs.root))))
	defer files.Close()
	c.DB.SetCfg("xfer_mode", "http")
	c.DB.SetCfg("xfer_http_url", files.URL+"/downloads/")
	if res, err := c.TestXfer(t.Context()); err != nil || res.Checked != "Album/01 Track.flac" {
		t.Fatalf("test: %+v %v", res, err)
	}
	tr := runDelivery(t, c)
	checkCopied(t, tr)
	if len(fs.deleted) != 1 || fs.deleted[0] != "Album/01 Track.flac" {
		t.Fatalf("server copy not deleted: %v", fs.deleted)
	}
}

func TestXferFolderKeep(t *testing.T) {
	c, fs := setupXfer(t)
	c.DB.SetCfg("xfer_mode", "folder")
	c.DB.SetCfg("xfer_folder", fs.root)
	c.DB.SetCfg("xfer_delete", "0")
	checkCopied(t, runDelivery(t, c))
	if len(fs.deleted) != 0 {
		t.Fatal("deleted although delete is off")
	}
}

func TestXferFolderInPlace(t *testing.T) {
	c, fs := setupXfer(t)
	c.DB.SetCfg("xfer_mode", "folder")
	c.DB.SetCfg("xfer_folder", fs.root)
	c.DB.SetCfg("xfer_in_place", "1")
	tr := runDelivery(t, c)
	checkCopied(t, tr)
	if !strings.HasPrefix(tr.Local, fs.root) || len(fs.deleted) != 0 {
		t.Fatalf("in place: %s deleted=%v", tr.Local, fs.deleted)
	}
}

func TestXferNotFound(t *testing.T) {
	c, fs := setupXfer(t)
	os.Remove(filepath.Join(fs.root, "Album", "01 Track.flac"))
	c.DB.SetCfg("xfer_mode", "folder")
	c.DB.SetCfg("xfer_folder", fs.root)
	tr := runDelivery(t, c)
	if tr.Phase != "deliver_failed" || !strings.HasPrefix(tr.Error, "xfer_not_found") {
		t.Fatalf("%+v", tr)
	}
	// file appears, retry delivers it
	os.WriteFile(filepath.Join(fs.root, "Album", "01 Track.flac"), []byte("hello flac!"), 0o644)
	c.RetryJob("peer", `@@music\Album\01 Track.flac`)
	c.Xfer.tick()
	ts, _ := c.SlskTransfers(t.Context())
	checkCopied(t, ts[0])
}

// startSFTP runs a minimal SSH server with the SFTP subsystem rooted at root.
func startSFTP(t *testing.T, root, password string) (string, ssh.PublicKey) {
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	signer, _ := ssh.NewSignerFromKey(priv)
	cfg := &ssh.ServerConfig{PasswordCallback: func(_ ssh.ConnMetadata, p []byte) (*ssh.Permissions, error) {
		if string(p) == password {
			return nil, nil
		}
		return nil, io.EOF
	}}
	cfg.AddHostKey(signer)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			nc, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				_, chans, reqs, err := ssh.NewServerConn(nc, cfg)
				if err != nil {
					return
				}
				go ssh.DiscardRequests(reqs)
				for nch := range chans {
					ch, creqs, _ := nch.Accept()
					go func() {
						for req := range creqs {
							ok := req.Type == "subsystem" && string(req.Payload[4:]) == "sftp"
							req.Reply(ok, nil)
							if ok {
								srv, _ := sftp.NewServer(ch, sftp.WithServerWorkingDirectory(root))
								srv.Serve()
								ch.Close()
							}
						}
					}()
				}
			}()
		}
	}()
	return ln.Addr().String(), signer.PublicKey()
}

func TestXferSFTP(t *testing.T) {
	c, fs := setupXfer(t)
	addr, hostKey := startSFTP(t, fs.root, "pw")
	host, port, _ := net.SplitHostPort(addr)
	c.DB.SetCfg("xfer_mode", "sftp")
	c.DB.SetCfg("xfer_sftp_host", host)
	c.DB.SetCfg("xfer_sftp_port", port)
	c.DB.SetCfg("xfer_sftp_user", "me")
	c.DB.SetCfg("xfer_sftp_auth", "password")
	c.DB.SetCfg("xfer_sftp_secret", "pw")
	c.DB.SetCfg("xfer_sftp_dir", fs.root)
	res, err := c.TestXfer(t.Context())
	if err != nil || res.Checked == "" {
		t.Fatalf("test: %+v %v", res, err)
	}
	if res.Fingerprint != ssh.FingerprintSHA256(hostKey) {
		t.Fatalf("host key not pinned: %q", res.Fingerprint)
	}
	checkCopied(t, runDelivery(t, c))

	// a different host key must be refused
	c.DB.SetCfg("xfer_sftp_hostkey", base64.StdEncoding.EncodeToString([]byte("other")))
	if _, err := c.TestXfer(t.Context()); err == nil || !strings.Contains(err.Error(), "key changed") {
		t.Fatalf("expected host key error, got %v", err)
	}
}

func TestLocate(t *testing.T) {
	d := &fsDir{Files: []fsFile{
		{Name: "01 Track.flac", FullName: "Other/01 Track.flac", Length: 5},
		{Name: "01 Track.flac", FullName: "Album/01 Track.flac", Length: 5},
		{Name: "01 Track_6371.flac", FullName: "Album2/01 Track_6371.flac", Length: 9},
	}}
	if got := locate(d, `C:\x\Album\01 Track.flac`, 5); got != "Album/01 Track.flac" {
		t.Fatal(got)
	}
	if got := locate(d, `x/Album2/01 Track.flac`, 9); got != "Album2/01 Track_6371.flac" {
		t.Fatal(got)
	}
	if got := locate(d, `x/01 Track.flac`, 6); got != "" {
		t.Fatal(got)
	}
}
