package core

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

type httpFetcher struct {
	base       string
	user, pass string
	client     *http.Client
}

func (c *Core) newHTTPFetcher() (fetcher, error) {
	base := strings.TrimRight(strings.TrimSpace(c.DB.Cfg("xfer_http_url")), "/")
	if base == "" {
		return nil, uerr("xfer_not_configured", "HTTP address is empty")
	}
	if _, err := url.Parse(base); err != nil {
		return nil, uerr("bad_url", err)
	}
	return &httpFetcher{base: base, user: c.DB.Cfg("xfer_http_user"), pass: c.DB.Cfg("xfer_http_pass"), client: &http.Client{}}, nil
}

func (h *httpFetcher) url(rel string) string {
	parts := strings.Split(rel, "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	return h.base + "/" + strings.Join(parts, "/")
}

func (h *httpFetcher) do(ctx context.Context, method, rel string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, h.url(rel), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", UA)
	if h.user != "" || h.pass != "" {
		req.SetBasicAuth(h.user, h.pass)
	}
	resp, err := h.client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, fmt.Errorf("%s %s: %s", method, h.url(rel), resp.Status)
	}
	return resp, nil
}

func (h *httpFetcher) Stat(ctx context.Context, rel string) (int64, error) {
	resp, err := h.do(ctx, http.MethodHead, rel)
	if err != nil {
		return 0, err
	}
	resp.Body.Close()
	if resp.ContentLength >= 0 {
		return resp.ContentLength, nil
	}
	return strconv.ParseInt(resp.Header.Get("Content-Length"), 10, 64)
}

func (h *httpFetcher) Fetch(ctx context.Context, rel string, w io.Writer) error {
	resp, err := h.do(ctx, http.MethodGet, rel)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, err = io.Copy(w, resp.Body)
	return err
}

func (h *httpFetcher) Close() {}
