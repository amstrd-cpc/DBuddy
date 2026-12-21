package core

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// fakeCosineSubmit knows nothing by name; links become "analyzed" after one poll.
type fakeCosineSubmit struct {
	mu        sync.Mutex
	submitted []string
	polls     int
}

func (f *fakeCosineSubmit) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	b, _ := io.ReadAll(r.Body)
	switch {
	case r.URL.Path == "/search":
		w.Write([]byte(`{"data":[]}`))
	case r.URL.Path == "/links/lookup":
		var req struct{ URLs []string }
		json.Unmarshal(b, &req)
		var res []any
		for _, u := range req.URLs {
			res = append(res, map[string]any{"input": u, "status": "unknown", "tracks": []any{}})
		}
		json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"results": res}})
	case r.URL.Path == "/links/batches" && r.Method == "POST":
		var req struct{ URLs []string }
		json.Unmarshal(b, &req)
		f.submitted = append(f.submitted, req.URLs...)
		var res []any
		for _, u := range req.URLs {
			res = append(res, map[string]any{"input": u, "url": u, "status": "pending"})
		}
		w.WriteHeader(201)
		json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"id": "batch_1", "status": "pending", "results": res,
			"allowance": map[string]any{"limit": 300, "remaining": 299, "resets_at": "2099-01-01T00:00:00Z"}}})
	case strings.HasPrefix(r.URL.Path, "/links/batches/"):
		f.polls++
		var res []any
		for _, u := range f.submitted {
			res = append(res, map[string]any{"input": u, "url": u, "status": "analyzed", "submission_id": "sub_1"})
		}
		json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"id": "batch_1", "status": "done", "results": res}})
	case r.URL.Path == "/submissions/sub_1/similar":
		w.Write([]byte(`{"data":{"submission":{"id":"sub_1"},"similar_tracks":[{"id":"x1","name":"Hybrid - Formula","score":0.87,"video_id":"vvvvvvvvvvv"}]}}`))
	default:
		w.WriteHeader(404)
	}
}

func TestCosineSubmitFlow(t *testing.T) {
	c := testCore(t)
	c.CosinePoller = &cosinePoller{c: c, wake: make(chan struct{}, 1)}
	fc := &fakeCosineSubmit{}
	srv := httptest.NewServer(fc)
	defer srv.Close()
	c.Cosine = NewApi(srv.URL, 0, func() string { return "Bearer k" })
	c.DB.SetCfg("cosine_key", "k")
	u := "https://www.youtube.com/watch?v=abcdefghijk"

	st, err := c.LookupLink(t.Context(), u)
	if err != nil || st.Ready() {
		t.Fatalf("lookup %+v %v", st, err)
	}
	res, err := c.CosineSubmit(t.Context(), []string{u})
	if err != nil || len(res) != 1 || res[0].Status != "pending" {
		t.Fatalf("submit %+v %v", res, err)
	}
	if a := c.CosineAllowance(); a == nil || a.Remaining != 299 {
		t.Fatalf("allowance %+v", a)
	}
	// submitting again while pending does not use the allowance
	c.CosineSubmit(t.Context(), []string{u})
	if len(fc.submitted) != 1 {
		t.Fatalf("resubmitted: %v", fc.submitted)
	}
	if pending := c.CosinePoller.poll(); pending {
		t.Fatal("still pending after the batch finished")
	}
	st, _ = c.CosineLink(u)
	if st.Status != "analyzed" || !st.Ready() {
		t.Fatalf("after poll %+v", st)
	}
	sims, err := c.similarForLink(t.Context(), st, 10)
	if err != nil || len(sims) != 1 || sims[0].Name != "Hybrid - Formula" {
		t.Fatalf("similar %+v %v", sims, err)
	}
	if !submittable("https://artist.bandcamp.com/album/x") || submittable("https://example.com/x") {
		t.Fatal("submittable")
	}
}
