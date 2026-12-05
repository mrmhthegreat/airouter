package server

import (
	"bufio"
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func uploadWith(t *testing.T, srv *httptest.Server, key, kb string, files map[string]string, fields map[string]string) (int, map[string]any) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for name, content := range files {
		fw, _ := mw.CreateFormFile("files", name)
		_, _ = fw.Write([]byte(content))
	}
	for k, v := range fields {
		_ = mw.WriteField(k, v)
	}
	_ = mw.Close()
	req, _ := http.NewRequest("POST", srv.URL+"/v1/knowledge/"+kb+"/documents", &buf)
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var m map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&m)
	return resp.StatusCode, m
}

func TestKnowledgeMetadataAndFilterAPI(t *testing.T) {
	srv := ragServer(t)
	key := mkTenant(t, srv, "acme")
	do(t, srv, "POST", "/v1/knowledge", key, `{"name":"docs"}`)

	if c, m := uploadWith(t, srv, key, "docs", map[string]string{"hr.md": "# Leave\nEmployees receive twenty five days of annual leave."},
		map[string]string{"meta": `{"department":"hr"}`, "meta.year": "2025"}); c != 200 || m["added"].(float64) != 1 {
		t.Fatalf("%d %v", c, m)
	}
	if c, _, raw := do(t, srv, "POST", "/v1/knowledge/docs/documents", key,
		`{"name":"it.md","text":"# Leave\nEngineers receive annual leave and on-call days.","meta":{"department":"it"}}`); c != 200 {
		t.Fatalf("%d %s", c, raw)
	}
	if c, _ := uploadWith(t, srv, key, "docs", map[string]string{"x.md": "hello there"}, map[string]string{"meta": `{"bad key":"x"}`}); c != 400 {
		t.Fatalf("bad metadata must be 400, got %d", c)
	}
	if c, _ := uploadWith(t, srv, key, "docs", map[string]string{"x.md": "hello there"}, map[string]string{"meta": `not json`}); c != 400 {
		t.Fatalf("unparsable metadata must be 400, got %d", c)
	}

	_, docs, _ := do(t, srv, "GET", "/v1/knowledge/docs/documents", key, "")
	found := 0
	for _, d := range docs["documents"].([]any) {
		dm := d.(map[string]any)
		if dm["name"] == "hr.md" && dm["meta"].(map[string]any)["department"] == "hr" && dm["meta"].(map[string]any)["year"] == "2025" {
			found++
		}
	}
	if found != 1 {
		t.Fatalf("metadata missing from the document list: %v", docs)
	}
	c, m, raw := do(t, srv, "POST", "/v1/knowledge/docs/search", key, `{"query":"annual leave","k":5,"filter":{"department":"it"}}`)
	hits := m["hits"].([]any)
	if c != 200 || len(hits) != 1 || hits[0].(map[string]any)["file"] != "it.md" {
		t.Fatalf("filtered search: %d %s", c, raw)
	}
	c, m, raw = do(t, srv, "POST", "/v1/rag/query", key, `{"kb":"docs","question":"annual leave?","filter":{"department":"hr"},"no_history":true}`)
	cits := m["citations"].([]any)
	if c != 200 || len(cits) != 1 || cits[0].(map[string]any)["file"] != "hr.md" {
		t.Fatalf("filtered answer: %d %s", c, raw)
	}
	if c, _, _ := do(t, srv, "POST", "/v1/knowledge/docs/search", key, `{"query":"x","filter":{"bad key":"x"}}`); c != 400 {
		t.Fatalf("bad filter key: %d", c)
	}
}

func TestKnowledgeAddByURLAPI(t *testing.T) {
	page := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(`<html><head><title>Shipping</title></head><body><main><p>Parcels ship within five working days.</p></main></body></html>`))
	}))
	defer page.Close()

	// Default: the page is on 127.0.0.1, which is inside the machine, so it is refused.
	srv := ragServer(t)
	key := mkTenant(t, srv, "acme")
	do(t, srv, "POST", "/v1/knowledge", key, `{"name":"docs"}`)
	c, _, raw := do(t, srv, "POST", "/v1/knowledge/docs/documents", key, `{"url":"`+page.URL+`"}`)
	if c != 400 || !strings.Contains(raw, "private network") {
		t.Fatalf("default must block private addresses: %d %s", c, raw)
	}
	c, _, _ = do(t, srv, "POST", "/v1/knowledge/docs/documents", key, `{"url":"file:///etc/passwd"}`)
	if c != 400 {
		t.Fatalf("file url: %d", c)
	}

	// Operator allows private addresses.
	t.Setenv("AIROUTER_RAG_URLS", "private")
	srv2 := ragServer(t)
	key2 := mkTenant(t, srv2, "acme")
	do(t, srv2, "POST", "/v1/knowledge", key2, `{"name":"docs"}`)
	c, m, raw := do(t, srv2, "POST", "/v1/knowledge/docs/documents", key2, `{"urls":["`+page.URL+`/a"],"meta":{"team":"ops"}}`)
	if c != 200 || m["added"].(float64) != 1 {
		t.Fatalf("%d %s", c, raw)
	}
	_, docs, _ := do(t, srv2, "GET", "/v1/knowledge/docs/documents", key2, "")
	d := docs["documents"].([]any)[0].(map[string]any)
	if d["name"] != "Shipping.html" || d["source"] != page.URL+"/a" || d["meta"].(map[string]any)["team"] != "ops" {
		t.Fatalf("doc: %v", d)
	}

	// Operator turns it off.
	t.Setenv("AIROUTER_RAG_URLS", "off")
	srv3 := ragServer(t)
	key3 := mkTenant(t, srv3, "acme")
	do(t, srv3, "POST", "/v1/knowledge", key3, `{"name":"docs"}`)
	if c, _, _ := do(t, srv3, "POST", "/v1/knowledge/docs/documents", key3, `{"url":"https://example.com/"}`); c != 403 {
		t.Fatalf("off: %d", c)
	}
}

type sseEvent struct {
	name string
	data map[string]any
}

func readSSE(t *testing.T, body *bufio.Scanner) []sseEvent {
	var out []sseEvent
	var cur sseEvent
	for body.Scan() {
		line := body.Text()
		switch {
		case strings.HasPrefix(line, "event: "):
			cur = sseEvent{name: strings.TrimPrefix(line, "event: ")}
		case strings.HasPrefix(line, "data: "):
			_ = json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &cur.data)
			out = append(out, cur)
		}
	}
	return out
}

func TestKnowledgeStreamedAnswer(t *testing.T) {
	srv := ragServer(t)
	key := mkTenant(t, srv, "acme")
	do(t, srv, "POST", "/v1/knowledge", key, `{"name":"docs"}`)
	upload(t, srv, key, "docs", map[string]string{"holiday.md": "# Holidays\nEmployees receive twenty five days of annual leave."})

	req, _ := http.NewRequest("POST", srv.URL+"/v1/rag/query", strings.NewReader(`{"kb":"docs","question":"annual leave?","stream":true,"no_history":true}`))
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("content type %q", ct)
	}
	ev := readSSE(t, bufio.NewScanner(resp.Body))
	if len(ev) < 3 || ev[0].name != "sources" || ev[len(ev)-1].name != "done" {
		t.Fatalf("events: %+v", ev)
	}
	var text strings.Builder
	for _, e := range ev[1 : len(ev)-1] {
		if e.name != "token" {
			t.Fatalf("unexpected event %s", e.name)
		}
		text.WriteString(e.data["text"].(string))
	}
	done := ev[len(ev)-1].data
	if text.String() != done["answer"] || done["answer"] != "Twenty five days [1]." {
		t.Fatalf("streamed %q, answer %v", text.String(), done["answer"])
	}
	if len(ev[0].data["citations"].([]any)) != 1 {
		t.Fatalf("sources: %v", ev[0].data)
	}

	// Errors before the answer starts are ordinary HTTP errors, not an event stream.
	req, _ = http.NewRequest("POST", srv.URL+"/v1/rag/query", strings.NewReader(`{"kb":"nope","question":"x","stream":true}`))
	req.Header.Set("Authorization", "Bearer "+key)
	resp2, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp2.Body.Close()
	if resp2.StatusCode != 404 || strings.HasPrefix(resp2.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("unknown kb while streaming: %d %s", resp2.StatusCode, resp2.Header.Get("Content-Type"))
	}
}

func TestKnowledgeRerankFlagAPI(t *testing.T) {
	srv := ragServer(t)
	key := mkTenant(t, srv, "acme")
	do(t, srv, "POST", "/v1/knowledge", key, `{"name":"docs"}`)
	upload(t, srv, key, "docs", map[string]string{"a.md": "# A\nannual leave rules", "b.md": "# B\nannual leave policy"})
	// The test upstream answers every chat call with prose, not scores, so reranking is
	// skipped with a note and the search still works.
	c, m, raw := do(t, srv, "POST", "/v1/knowledge/docs/search", key, `{"query":"annual leave","rerank":true}`)
	if c != 200 || m["reranked"] == true || m["rerank_note"] == nil || len(m["hits"].([]any)) != 2 {
		t.Fatalf("%d %s", c, raw)
	}
}
