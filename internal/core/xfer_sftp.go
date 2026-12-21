package core

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net"
	"os"
	"path"
	"strings"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
)

type sftpFetcher struct {
	ssh  *ssh.Client
	sftp *sftp.Client
	dir  string
	ag   io.Closer
}

// Host keys are trusted on first use: the first successful connection stores the key,
// later connections must present the same one.
func (c *Core) hostKeyCallback() ssh.HostKeyCallback {
	return func(_ string, _ net.Addr, key ssh.PublicKey) error {
		got := base64.StdEncoding.EncodeToString(key.Marshal())
		saved := c.DB.Cfg("xfer_sftp_hostkey")
		if saved == "" {
			c.DB.SetCfg("xfer_sftp_hostkey", got)
			c.DB.SetCfg("xfer_sftp_hostkey_fp", ssh.FingerprintSHA256(key))
			return nil
		}
		if saved != got {
			return uerr("sftp_hostkey_changed", "fingerprint", ssh.FingerprintSHA256(key))
		}
		return nil
	}
}

func (c *Core) newSFTPFetcher(ctx context.Context) (fetcher, error) {
	host := strings.TrimSpace(c.DB.Cfg("xfer_sftp_host"))
	if host == "" {
		return nil, uerr("xfer_not_configured", "SFTP host is empty")
	}
	port := strings.TrimSpace(c.DB.Cfg("xfer_sftp_port"))
	if port == "" {
		port = "22"
	}
	user := strings.TrimSpace(c.DB.Cfg("xfer_sftp_user"))
	secret := c.DB.Cfg("xfer_sftp_secret")
	f := &sftpFetcher{dir: strings.TrimRight(strings.TrimSpace(c.DB.Cfg("xfer_sftp_dir")), "/")}

	var auth []ssh.AuthMethod
	switch c.DB.Cfg("xfer_sftp_auth") {
	case "password":
		auth = append(auth, ssh.Password(secret))
	case "key":
		pem, err := os.ReadFile(strings.TrimSpace(c.DB.Cfg("xfer_sftp_keyfile")))
		if err != nil {
			return nil, err
		}
		var signer ssh.Signer
		if secret != "" {
			signer, err = ssh.ParsePrivateKeyWithPassphrase(pem, []byte(secret))
		} else {
			signer, err = ssh.ParsePrivateKey(pem)
		}
		if err != nil {
			return nil, err
		}
		auth = append(auth, ssh.PublicKeys(signer))
	default: // agent
		conn, err := dialAgent()
		if err != nil {
			return nil, uerr("sftp_no_agent", err)
		}
		f.ag = conn
		auth = append(auth, ssh.PublicKeysCallback(agent.NewClient(conn).Signers))
	}

	cfg := &ssh.ClientConfig{User: user, Auth: auth, HostKeyCallback: c.hostKeyCallback(), Timeout: 15 * time.Second}
	d := net.Dialer{Timeout: 15 * time.Second}
	raw, err := d.DialContext(ctx, "tcp", net.JoinHostPort(host, port))
	if err != nil {
		f.Close()
		return nil, err
	}
	sc, chans, reqs, err := ssh.NewClientConn(raw, net.JoinHostPort(host, port), cfg)
	if err != nil {
		raw.Close()
		f.Close()
		var ue *UserError
		if errors.As(err, &ue) {
			return nil, ue
		}
		return nil, err
	}
	f.ssh = ssh.NewClient(sc, chans, reqs)
	if f.sftp, err = sftp.NewClient(f.ssh); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

func (f *sftpFetcher) path(rel string) string { return path.Join(f.dir, rel) }

func (f *sftpFetcher) Stat(_ context.Context, rel string) (int64, error) {
	st, err := f.sftp.Stat(f.path(rel))
	if err != nil {
		return 0, err
	}
	return st.Size(), nil
}

func (f *sftpFetcher) Fetch(ctx context.Context, rel string, w io.Writer) error {
	in, err := f.sftp.Open(f.path(rel))
	if err != nil {
		return err
	}
	defer in.Close()
	_, err = io.Copy(w, ctxReader{ctx, in})
	return err
}

func (f *sftpFetcher) Close() {
	if f.sftp != nil {
		f.sftp.Close()
	}
	if f.ssh != nil {
		f.ssh.Close()
	}
	if f.ag != nil {
		f.ag.Close()
	}
}
