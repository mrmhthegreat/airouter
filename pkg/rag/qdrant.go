package rag

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Qdrant is a VectorBackend for a Qdrant server, talking to its REST API.
//
// One collection per vector size (<Prefix>_d<dims>) holds every tenant and
// knowledge base; each point carries the tenant/knowledge-base key, the document id
// and the document metadata as its payload, and every query filters on that key.
// Give each airouter database its own Prefix when several share one Qdrant.
type Qdrant struct {
	URL    string // e.g. http://localhost:6333
	APIKey string
	Prefix string // collection name prefix (default "airouter_rag")
	Client *http.Client

	mu    sync.Mutex
	ready map[string]bool
}

// NewQdrant makes a backend for the server at url.
func NewQdrant(url, apiKey, prefix string) *Qdrant {
	if prefix == "" {
		prefix = "airouter_rag"
	}
	return &Qdrant{URL: strings.TrimRight(url, "/"), APIKey: apiKey, Prefix: prefix,
		Client: &http.Client{Timeout: 45 * time.Second}, ready: map[string]bool{}}
}

func (q *Qdrant) Name() string { return "qdrant" }

func (q *Qdrant) coll(dims int) string { return fmt.Sprintf("%s_d%d", q.Prefix, dims) }

func kbKey(tenant, kb string) string { return tenant + "/" + kb }

func (q *Qdrant) do(ctx context.Context, method, path string, body any, out any) (int, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, q.URL+path, rd)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	if q.APIKey != "" {
		req.Header.Set("api-key", q.APIKey)
	}
	resp, err := q.Client.Do(req)
	if err != nil {
		return 0, fmt.Errorf("qdrant: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if resp.StatusCode/100 != 2 {
		msg := strings.TrimSpace(string(data))
		if len(msg) > 300 {
			msg = msg[:300]
		}
		return resp.StatusCode, fmt.Errorf("qdrant: %s %s: status %d: %s", method, path, resp.StatusCode, msg)
	}
	if out != nil {
		if err := json.Unmarshal(data, out); err != nil {
			return resp.StatusCode, fmt.Errorf("qdrant: bad answer: %w", err)
		}
	}
	return resp.StatusCode, nil
}

// ensure creates the collection and its payload indexes once.
func (q *Qdrant) ensure(ctx context.Context, dims int) error {
	c := q.coll(dims)
	q.mu.Lock()
	ok := q.ready[c]
	q.mu.Unlock()
	if ok {
		return nil
	}
	code, err := q.do(ctx, http.MethodPut, "/collections/"+c, map[string]any{"vectors": map[string]any{"size": dims, "distance": "Cosine"}}, nil)
	if err != nil && code != http.StatusConflict { // 409: it exists already
		return err
	}
	for _, f := range []string{"kb_key", "doc_id"} {
		if _, err := q.do(ctx, http.MethodPut, "/collections/"+c+"/index?wait=true", map[string]any{"field_name": f, "field_schema": "keyword"}, nil); err != nil {
			return err
		}
	}
	q.mu.Lock()
	q.ready[c] = true
	q.mu.Unlock()
	return nil
}

func (q *Qdrant) Upsert(ctx context.Context, tenant, kb string, dims int, pts []VectorPoint) error {
	if len(pts) == 0 {
		return nil
	}
	if err := q.ensure(ctx, dims); err != nil {
		return err
	}
	const batch = 200
	for from := 0; from < len(pts); from += batch {
		to := from + batch
		if to > len(pts) {
			to = len(pts)
		}
		type point struct {
			ID      int64          `json:"id"`
			Vector  []float32      `json:"vector"`
			Payload map[string]any `json:"payload"`
		}
		var ps []point
		for _, p := range pts[from:to] {
			pl := map[string]any{"kb_key": kbKey(tenant, kb), "doc_id": p.DocID}
			if len(p.Meta) > 0 {
				pl["meta"] = p.Meta
			}
			ps = append(ps, point{p.ID, p.Vec, pl})
		}
		if _, err := q.do(ctx, http.MethodPut, "/collections/"+q.coll(dims)+"/points?wait=true", map[string]any{"points": ps}, nil); err != nil {
			return err
		}
	}
	return nil
}

func (q *Qdrant) filter(tenant, kb string, extra map[string]string) map[string]any {
	must := []any{map[string]any{"key": "kb_key", "match": map[string]any{"value": kbKey(tenant, kb)}}}
	for k, v := range extra {
		must = append(must, map[string]any{"key": "meta." + k, "match": map[string]any{"value": v}})
	}
	return map[string]any{"must": must}
}

func (q *Qdrant) Search(ctx context.Context, tenant, kb string, dims int, vec []float32, n int, filter map[string]string) ([]VectorHit, error) {
	var out struct {
		Result []struct {
			ID    json.Number `json:"id"`
			Score float64     `json:"score"`
		} `json:"result"`
	}
	code, err := q.do(ctx, http.MethodPost, "/collections/"+q.coll(dims)+"/points/search",
		map[string]any{"vector": vec, "limit": n, "filter": q.filter(tenant, kb, filter), "with_payload": false, "with_vector": false}, &out)
	if code == http.StatusNotFound { // no collection of this size yet: nothing was ever stored
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	hits := make([]VectorHit, 0, len(out.Result))
	for _, r := range out.Result {
		id, err := r.ID.Int64()
		if err != nil {
			continue
		}
		hits = append(hits, VectorHit{ID: id, Score: r.Score})
	}
	return hits, nil
}

func (q *Qdrant) deleteBy(ctx context.Context, dims int, filter map[string]any) error {
	code, err := q.do(ctx, http.MethodPost, "/collections/"+q.coll(dims)+"/points/delete?wait=true", map[string]any{"filter": filter}, nil)
	if code == http.StatusNotFound {
		return nil
	}
	return err
}

func (q *Qdrant) DeleteDoc(ctx context.Context, tenant, kb string, dims int, doc string) error {
	f := q.filter(tenant, kb, nil)
	f["must"] = append(f["must"].([]any), map[string]any{"key": "doc_id", "match": map[string]any{"value": doc}})
	return q.deleteBy(ctx, dims, f)
}

func (q *Qdrant) DeleteKB(ctx context.Context, tenant, kb string, dims int) error {
	return q.deleteBy(ctx, dims, q.filter(tenant, kb, nil))
}
