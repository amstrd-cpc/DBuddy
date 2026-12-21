package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// HTTPError is a non-2xx response.
type HTTPError struct {
	Status int
	Body   string
}

func (e *HTTPError) Error() string {
	b := strings.TrimSpace(e.Body)
	if len(b) > 200 {
		b = b[:200] + "..."
	}
	return fmt.Sprintf("HTTP %d %s", e.Status, b)
}

func IsStatus(err error, code int) bool {
	var he *HTTPError
	return errors.As(err, &he) && he.Status == code
}

// Api is a rate-limited JSON client that retries on 429.
type Api struct {
	base       string
	interval   time.Duration
	auth       func() string
	authHeader string // defaults to Authorization
	client     *http.Client

	mu   sync.Mutex
	last time.Time
}

func NewApi(base string, interval time.Duration, auth func() string) *Api {
	return &Api{base: base, interval: interval, auth: auth, client: &http.Client{Timeout: 30 * time.Second}}
}

func (a *Api) throttle(ctx context.Context) error {
	a.mu.Lock()
	wait := time.Until(a.last.Add(a.interval))
	if wait < 0 {
		wait = 0
	}
	a.last = time.Now().Add(wait)
	a.mu.Unlock()
	if wait == 0 {
		return nil
	}
	select {
	case <-time.After(wait):
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Call performs a request and decodes the JSON response into out (out may be nil).
func (a *Api) Call(ctx context.Context, method, path string, params url.Values, out any) error {
	return a.CallJSON(ctx, method, path, params, nil, out)
}

// CallJSON is Call with a JSON request body (in == nil sends no body).
func (a *Api) CallJSON(ctx context.Context, method, path string, params url.Values, in, out any) error {
	var payload []byte
	if in != nil {
		var err error
		if payload, err = json.Marshal(in); err != nil {
			return err
		}
	}
	u := a.base + path
	if len(params) > 0 {
		u += "?" + params.Encode()
	}
	for attempt := 0; attempt < 3; attempt++ {
		if err := a.throttle(ctx); err != nil {
			return err
		}
		var rb io.Reader = http.NoBody
		if payload != nil {
			rb = bytes.NewReader(payload)
		}
		req, err := http.NewRequestWithContext(ctx, method, u, rb)
		if err != nil {
			return err
		}
		if payload != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		req.Header.Set("User-Agent", UA)
		h := a.authHeader
		if h == "" {
			h = "Authorization"
		}
		req.Header.Set(h, a.auth())
		req.Header.Set("Accept", "application/json")
		resp, err := a.client.Do(req)
		if err != nil {
			return err
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode == http.StatusTooManyRequests {
			sec, _ := strconv.ParseFloat(resp.Header.Get("Retry-After"), 64)
			if sec <= 0 {
				sec = 5
			}
			select {
			case <-time.After(time.Duration(sec * float64(time.Second))):
			case <-ctx.Done():
				return ctx.Err()
			}
			continue
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return &HTTPError{resp.StatusCode, string(body)}
		}
		if out == nil || len(bytes.TrimSpace(body)) == 0 {
			return nil
		}
		return json.Unmarshal(body, out)
	}
	return errors.New("too many requests, try again later")
}

// FlexInt accepts a JSON number or a numeric string.
type FlexInt int

func (f *FlexInt) UnmarshalJSON(b []byte) error {
	s := strings.Trim(string(b), `"`)
	if s == "" || s == "null" {
		*f = 0
		return nil
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		*f = 0 // not a number: ignore
		return nil
	}
	*f = FlexInt(n)
	return nil
}
