package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"log"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// cosine.club can analyse audio it does not know yet: POST /links/batches takes YouTube,
// SoundCloud, Bandcamp and Discogs links, and once a link is "in_catalog" or "analyzed"
// it has similar tracks like any other. The allowance is 300 new links a day per key,
// so manual submissions come first and automatic ones only use what is left.

type LinkState struct {
	URL           string   `json:"url"`
	Status        string   `json:"status"`
	TrackIDs      []string `json:"track_ids,omitempty"`
	SubmissionIDs []string `json:"submission_ids,omitempty"`
	Reason        string   `json:"reason,omitempty"`
	RetryAt       int64    `json:"retry_at,omitempty"`
}

func (l LinkState) Ready() bool { return len(l.TrackIDs) > 0 || len(l.SubmissionIDs) > 0 }

type linkResult2 struct {
	Input        string         `json:"input"`
	URL          string         `json:"url"`
	Status       string         `json:"status"`
	SubmissionID flexString     `json:"submission_id"`
	Reason       string         `json:"reason"`
	RetryAt      string         `json:"retry_at"`
	Tracks       []cosineTrackT `json:"tracks"`
	Items        []struct {
		Status       string         `json:"status"`
		SubmissionID flexString     `json:"submission_id"`
		Tracks       []cosineTrackT `json:"tracks"`
	} `json:"items"`
}

type cosineBatch struct {
	ID        string        `json:"id"`
	Status    string        `json:"status"`
	Results   []linkResult2 `json:"results"`
	Allowance *struct {
		Limit     int    `json:"limit"`
		Remaining int    `json:"remaining"`
		ResetsAt  string `json:"resets_at"`
	} `json:"allowance"`
}

func (r linkResult2) state(input string) LinkState {
	st := LinkState{URL: input, Status: r.Status, Reason: r.Reason}
	if t, err := time.Parse(time.RFC3339, r.RetryAt); err == nil {
		st.RetryAt = t.Unix()
	}
	add := func(tracks []cosineTrackT, sub flexString) {
		for _, t := range tracks {
			if t.ID != "" {
				st.TrackIDs = append(st.TrackIDs, string(t.ID))
			}
		}
		if sub != "" {
			st.SubmissionIDs = append(st.SubmissionIDs, string(sub))
		}
	}
	add(r.Tracks, r.SubmissionID)
	for _, it := range r.Items {
		add(it.Tracks, it.SubmissionID)
		if it.Status == "pending" {
			st.Status = "pending"
		}
	}
	return st
}

func (c *Core) saveLink(st LinkState, batchID string) {
	tj, _ := json.Marshal(st.TrackIDs)
	sj, _ := json.Marshal(st.SubmissionIDs)
	now := time.Now().Unix()
	c.DB.Exec(`INSERT INTO cosine_links(url,batch_id,status,track_ids,submission_ids,reason,retry_at,created_at,updated_at)
		VALUES(?,?,?,?,?,?,?,?,?)
		ON CONFLICT(url) DO UPDATE SET batch_id=COALESCE(excluded.batch_id,cosine_links.batch_id), status=excluded.status,
			track_ids=excluded.track_ids, submission_ids=excluded.submission_ids, reason=excluded.reason,
			retry_at=excluded.retry_at, updated_at=excluded.updated_at`,
		st.URL, nz(batchID), st.Status, string(tj), string(sj), nz(st.Reason), nz(st.RetryAt), now, now)
}

func (c *Core) CosineLink(u string) (LinkState, bool) {
	var st LinkState
	var tj, sj, reason sql.NullString
	var retry sql.NullInt64
	err := c.DB.QueryRow(`SELECT url, status, track_ids, submission_ids, reason, retry_at FROM cosine_links WHERE url=?`, u).
		Scan(&st.URL, &st.Status, &tj, &sj, &reason, &retry)
	if err != nil {
		return st, false
	}
	json.Unmarshal([]byte(tj.String), &st.TrackIDs)
	json.Unmarshal([]byte(sj.String), &st.SubmissionIDs)
	st.Reason, st.RetryAt = reason.String, retry.Int64
	return st, true
}

// LookupLink asks cosine.club about a link without using the allowance.
func (c *Core) LookupLink(ctx context.Context, u string) (LinkState, error) {
	var res struct {
		Data struct {
			Results []linkResult2 `json:"results"`
		} `json:"data"`
	}
	if err := c.Cosine.CallJSON(ctx, "POST", "/links/lookup", nil, map[string]any{"urls": []string{u}}, &res); err != nil {
		return LinkState{}, err
	}
	if len(res.Data.Results) == 0 {
		return LinkState{URL: u, Status: "unknown"}, nil
	}
	st := res.Data.Results[0].state(u)
	if st.Ready() {
		c.saveLink(st, "")
	}
	return st, nil
}

type Allowance struct {
	Limit     int    `json:"limit"`
	Remaining int    `json:"remaining"`
	ResetsAt  string `json:"resets_at,omitempty"`
}

func (c *Core) CosineAllowance() *Allowance {
	var a Allowance
	if json.Unmarshal([]byte(c.DB.Cfg("cosine_allowance")), &a) != nil || a.Limit == 0 {
		return nil
	}
	if t, err := time.Parse(time.RFC3339, a.ResetsAt); err == nil && time.Now().After(t) {
		return nil // reset since we last heard
	}
	return &a
}

// CosineSubmit sends links for analysis (up to 100 per request). Links already known
// or pending are not sent again.
func (c *Core) CosineSubmit(ctx context.Context, urls []string) ([]LinkState, error) {
	var todo []string
	var out []LinkState
	for _, u := range urls {
		if st, ok := c.CosineLink(u); ok && (st.Status == "pending" || st.Ready() ||
			(st.Status == "failed" && st.RetryAt == 0) || st.Status == "invalid" || (st.RetryAt > time.Now().Unix())) {
			out = append(out, st)
			continue
		}
		todo = append(todo, u)
	}
	for i := 0; i < len(todo); i += 100 {
		batch := todo[i:min(i+100, len(todo))]
		var res struct {
			Data cosineBatch `json:"data"`
		}
		if err := c.Cosine.CallJSON(ctx, "POST", "/links/batches", nil, map[string]any{"urls": batch}, &res); err != nil {
			return out, uerr("cosine_failed", err)
		}
		b := res.Data
		if b.Allowance != nil {
			aj, _ := json.Marshal(Allowance{b.Allowance.Limit, b.Allowance.Remaining, b.Allowance.ResetsAt})
			c.DB.SetCfg("cosine_allowance", string(aj))
		}
		for j, r := range b.Results {
			in := r.Input
			if in == "" && j < len(batch) {
				in = batch[j]
			}
			st := r.state(in)
			c.saveLink(st, b.ID)
			out = append(out, st)
		}
	}
	c.CosinePoller.Wake()
	return out, nil
}

// ---------- polling pending batches ----------

type cosinePoller struct {
	c    *Core
	wake chan struct{}
}

func (p *cosinePoller) Wake() {
	select {
	case p.wake <- struct{}{}:
	default:
	}
}

func (p *cosinePoller) Start() {
	go func() {
		for {
			pending := p.poll()
			wait := 10 * time.Minute
			if pending {
				wait = 60 * time.Second
			}
			select {
			case <-p.wake:
				time.Sleep(20 * time.Second) // give cosine a moment after a submit
			case <-time.After(wait):
			}
		}
	}()
}

func (p *cosinePoller) poll() bool {
	c := p.c
	if c.DB.Cfg("cosine_key") == "" {
		return false
	}
	rows, err := c.DB.Query(`SELECT DISTINCT batch_id FROM cosine_links WHERE status='pending' AND batch_id IS NOT NULL`)
	if err != nil {
		return false
	}
	var ids []string
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil {
			ids = append(ids, id)
		}
	}
	rows.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	pending := false
	changed := false
	for _, id := range ids {
		var res struct {
			Data cosineBatch `json:"data"`
		}
		err := c.Cosine.Call(ctx, "GET", "/links/batches/"+url.PathEscape(id), nil, &res)
		if IsStatus(err, 404) {
			// expired: whatever is still pending will not finish
			c.DB.Exec(`UPDATE cosine_links SET status='failed', reason='expired' WHERE batch_id=? AND status='pending'`, id)
			continue
		}
		if err != nil {
			log.Printf("cosine batch %s: %v", id, err)
			pending = true
			continue
		}
		for _, r := range res.Data.Results {
			in := r.Input
			if in == "" {
				in = r.URL
			}
			st := r.state(in)
			if st.Status == "pending" {
				pending = true
			}
			if old, ok := c.CosineLink(in); ok && old.Status != st.Status {
				changed = true
			}
			c.saveLink(st, id)
		}
	}
	if changed {
		c.Recs.Kick() // newly analysed releases can seed recommendations
	}
	return pending
}

// ---------- similar tracks for a link ----------

func toSimilar(tracks []cosineTrack) []Similar {
	out := []Similar{}
	for _, x := range tracks {
		st, ok := Parse(x.Name)
		if !ok {
			st = Track{Raw: x.Name, Title: x.Name}
		}
		u := ytURL(x.VideoID)
		if u == "" {
			u = x.discogs().URL
		}
		out = append(out, Similar{Name: x.Name, Score: x.Score, ID: x.VideoID, URL: u, CosineID: string(x.ID), Manual: ManualLinks(st)})
	}
	return out
}

func (c *Core) similarByTrack(ctx context.Context, id string, limit int) ([]Similar, error) {
	var res struct {
		Data struct {
			SimilarTracks []cosineTrack `json:"similar_tracks"`
		} `json:"data"`
	}
	err := c.Cosine.Call(ctx, "GET", "/tracks/"+url.PathEscape(id)+"/similar", url.Values{"limit": {strconv.Itoa(limit)}}, &res)
	return toSimilar(res.Data.SimilarTracks), err
}

// similarBySubmission: the API reference documents the response but not the route, so
// the likely paths are tried in turn.
func (c *Core) similarBySubmission(ctx context.Context, id string, limit int) ([]Similar, error) {
	var lastErr error
	for _, p := range []string{"/submissions/%s/similar", "/links/submissions/%s/similar", "/tracks/%s/similar"} {
		var res struct {
			Data struct {
				SimilarTracks []cosineTrack `json:"similar_tracks"`
			} `json:"data"`
		}
		err := c.Cosine.Call(ctx, "GET", strings.Replace(p, "%s", url.PathEscape(id), 1), url.Values{"limit": {strconv.Itoa(limit)}}, &res)
		if err == nil {
			return toSimilar(res.Data.SimilarTracks), nil
		}
		lastErr = err
		if !IsStatus(err, 404) {
			break
		}
	}
	return nil, lastErr
}

func (c *Core) similarForLink(ctx context.Context, st LinkState, limit int) ([]Similar, error) {
	if len(st.TrackIDs) > 0 {
		return c.similarByTrack(ctx, st.TrackIDs[0], limit)
	}
	if len(st.SubmissionIDs) > 0 {
		return c.similarBySubmission(ctx, st.SubmissionIDs[0], limit)
	}
	return []Similar{}, nil
}

// submittable links: what cosine.club accepts for analysis
func submittable(u string) bool {
	pu, err := url.Parse(u)
	if err != nil {
		return false
	}
	h := strings.TrimPrefix(pu.Hostname(), "www.")
	return h == "youtube.com" || h == "youtu.be" || h == "m.youtube.com" || h == "music.youtube.com" ||
		h == "soundcloud.com" || h == "discogs.com" || h == "bandcamp.com" || strings.HasSuffix(h, ".bandcamp.com")
}
