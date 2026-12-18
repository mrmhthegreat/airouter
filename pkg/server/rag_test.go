package server

import (
	"bytes"
	"encoding/json"
	"hash/fnv"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mrmhthegreat/airouter/v2/pkg/router"
	"github.com/mrmhthegreat/airouter/v2/pkg/store"
)

// ragUpstream answers /embeddings (bag of words) and /chat/completions.
func ragUpstream(t *testing.T) *httptest.Server {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/audio/transcriptions") {
			_ = json.NewEncoder(w).Encode(map[string]any{"text": "How many days of annual leave do employees get?"})
			return
		}
		if strings.HasSuffix(r.URL.Path, "/embeddings") {
			var in struct{ Input []string }
			_ = json.NewDecoder(r.Body).Decode(&in)
			var data []map[string]any
			for i, text := range in.Input {
				v := make([]float32, 32)
				for _, f := range strings.Fields(strings.ToLower(text)) {
					h := fnv.New32a()
					h.Write([]byte(strings.Trim(f, ".,!?")))
					v[h.Sum32()%32]++
				}
				data = append(data, map[string]any{"index": i, "embedding": v})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": "Twenty five days [1]."}}},
			"usage":   map[string]any{"total_tokens": 5}})
	}))
	t.Cleanup(s.Close)
	return s
}

func ragServer(t *testing.T) *httptest.Server {
	r, err := router.New(router.Options{Store: store.NewMemoryStore(), MaxWait: 50 * time.Millisecond, History: router.HistoryOptions{Enabled: true}})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(NewHandler(r, "admin"))
	t.Cleanup(srv.Close)
	up := ragUpstream(t)
	for _, body := range []string{
		`{"preset":"openai","name":"emb","base_url":"` + up.URL + `","api_key":"k","model":"emb-1","category":"embed"}`,
		`{"preset":"openai","name":"ears","base_url":"` + up.URL + `","api_key":"k","model":"stt-1","category":"stt"}`,
		`{"preset":"openai","name":"chat","base_url":"` + up.URL + `","api_key":"k","model":"chat-1"}`,
	} {
		if c, _, b := do(t, srv, "POST", "/v1/providers", "admin", body); c != 201 {
			t.Fatalf("provider: %d %s", c, b)
		}
	}
	return srv
}

func upload(t *testing.T, srv *httptest.Server, key, kb string, files map[string]string) (int, map[string]any) {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for name, content := range files {
		fw, _ := mw.CreateFormFile("files", name)
		_, _ = fw.Write([]byte(content))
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
	raw, _ := io.ReadAll(resp.Body)
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	return resp.StatusCode, m
}

func TestKnowledgeAPIEndToEnd(t *testing.T) {
	srv := ragServer(t)
	key := mkTenant(t, srv, "acme")
	other := mkTenant(t, srv, "other")

	if c, m, raw := do(t, srv, "POST", "/v1/knowledge", key, `{"name":"HR Docs"}`); c != 201 || m["id"] != "hr-docs" {
		t.Fatalf("%d %s", c, raw)
	}
	if c, _, _ := do(t, srv, "POST", "/v1/knowledge", key, `{"name":"HR Docs"}`); c != 409 {
		t.Fatalf("duplicate: %d", c)
	}
	if c, _, _ := do(t, srv, "POST", "/v1/knowledge", key, `{"name":""}`); c != 400 {
		t.Fatalf("no name: %d", c)
	}
	c, m := upload(t, srv, key, "hr-docs", map[string]string{
		"holiday.md": "# Holidays\nEmployees receive twenty five days of annual leave.",
		"pic.png":    "\x89PNG\x00\x00\x00",
	})
	if c != 200 || m["added"].(float64) != 1 || m["failed"].(float64) != 1 {
		t.Fatalf("%d %v", c, m)
	}
	if c, m = upload(t, srv, key, "nope", map[string]string{"a.md": "hello"}); c != 404 {
		t.Fatalf("unknown kb: %d %v", c, m)
	}
	if c, _ = upload(t, srv, key, "hr-docs", map[string]string{"pic.png": "\x89PNG\x00\x00"}); c != 415 {
		t.Fatalf("one unsupported file must say 415, got %d", c)
	}

	_, kbs, _ := do(t, srv, "GET", "/v1/knowledge", key, "")
	list := kbs["knowledge"].([]any)
	kb := list[0].(map[string]any)
	if len(list) != 1 || kb["documents"].(float64) != 1 || kb["embed_model"] != "emb-1" || kb["dimensions"].(float64) != 32 {
		t.Fatalf("%v", kbs)
	}
	_, docs, _ := do(t, srv, "GET", "/v1/knowledge/hr-docs/documents", key, "")
	docID := docs["documents"].([]any)[0].(map[string]any)["id"].(string)

	c, res, raw := do(t, srv, "POST", "/v1/knowledge/hr-docs/search", key, `{"query":"annual leave days"}`)
	hits, _ := res["hits"].([]any)
	if c != 200 || len(hits) == 0 || hits[0].(map[string]any)["file"] != "holiday.md" {
		t.Fatalf("%d %s", c, raw)
	}

	c, ans, raw := do(t, srv, "POST", "/v1/rag/query", key, `{"kb":"hr-docs","question":"How many days of annual leave?","conversation_id":"q1"}`)
	cites, _ := ans["citations"].([]any)
	if c != 200 || ans["grounded"] != true || !strings.Contains(ans["answer"].(string), "[1]") || len(cites) == 0 || cites[0].(map[string]any)["cited"] != true {
		t.Fatalf("%d %s", c, raw)
	}
	if _, h, _ := do(t, srv, "GET", "/v1/history?conversation_id=q1", key, ""); len(h["entries"].([]any)) != 1 {
		t.Fatalf("the question must be saved in history: %v", h)
	}

	// another tenant sees nothing and can change nothing
	for _, tc := range [][3]string{
		{"GET", "/v1/knowledge/hr-docs", ""},
		{"POST", "/v1/knowledge/hr-docs/search", `{"query":"leave"}`},
		{"POST", "/v1/rag/query", `{"kb":"hr-docs","question":"leave?"}`},
		{"DELETE", "/v1/knowledge/hr-docs/documents/" + docID, ""},
		{"DELETE", "/v1/knowledge/hr-docs", ""},
	} {
		if c, _, raw := do(t, srv, tc[0], tc[1], other, tc[2]); c != 404 {
			t.Errorf("%s %s as another tenant: %d %s", tc[0], tc[1], c, raw)
		}
	}
	if c, _, _ := do(t, srv, "POST", "/v1/knowledge/hr-docs/search", "", `{"query":"x"}`); c != 401 {
		t.Fatalf("no key: %d", c)
	}

	if c, _, raw := do(t, srv, "POST", "/v1/knowledge/hr-docs/reindex", key, ``); c != 200 {
		t.Fatalf("reindex: %d %s", c, raw)
	}
	if c, _, _ := do(t, srv, "DELETE", "/v1/knowledge/hr-docs/documents/"+docID, key, ""); c != 200 {
		t.Fatalf("delete doc: %d", c)
	}
	if c, a, _ := do(t, srv, "POST", "/v1/rag/query", key, `{"kb":"hr-docs","question":"anything"}`); c != 200 || a["grounded"] != false {
		t.Fatalf("%d %v", c, a)
	}
	if c, _, _ := do(t, srv, "DELETE", "/v1/knowledge/hr-docs", key, ""); c != 200 {
		t.Fatalf("delete kb: %d", c)
	}
	if c, _, _ := do(t, srv, "GET", "/v1/knowledge/hr-docs", key, ""); c != 404 {
		t.Fatalf("after delete: %d", c)
	}
}

func TestKnowledgeTextUploadAsJSON(t *testing.T) {
	srv := ragServer(t)
	key := mkTenant(t, srv, "acme")
	do(t, srv, "POST", "/v1/knowledge", key, `{"name":"notes"}`)
	c, m, raw := do(t, srv, "POST", "/v1/knowledge/notes/documents", key, `{"name":"idea.md","text":"# Idea\nBuild a small search tool."}`)
	if c != 200 || m["added"].(float64) != 1 {
		t.Fatalf("%d %s", c, raw)
	}
}

func TestRAGVoiceQuestion(t *testing.T) {
	srv := ragServer(t)
	key := mkTenant(t, srv, "acme")
	do(t, srv, "POST", "/v1/knowledge", key, `{"name":"hr"}`)
	upload(t, srv, key, "hr", map[string]string{"holiday.md": "Employees receive twenty five days of annual leave."})

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, _ := mw.CreateFormFile("audio", "q.wav")
	_, _ = fw.Write([]byte("RIFF....WAVEfmt "))
	_ = mw.WriteField("kb", "hr")
	_ = mw.Close()
	req, _ := http.NewRequest("POST", srv.URL+"/v1/rag/voice", &buf)
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var m map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&m)
	if resp.StatusCode != 200 || !strings.Contains(m["question"].(string), "annual leave") || !strings.Contains(m["answer"].(string), "[1]") {
		t.Fatalf("%d %v", resp.StatusCode, m)
	}
	if m["speech_error"] == nil {
		t.Fatalf("with no text-to-speech provider the answer must still come back as text, with speech_error set: %v", m)
	}
}

func TestKnowledgeCanBeTurnedOff(t *testing.T) {
	t.Setenv("AIROUTER_RAG", "off")
	srv := ragServer(t)
	key := mkTenant(t, srv, "acme")
	c, _, raw := do(t, srv, "GET", "/v1/knowledge", key, "")
	if c != 503 || !strings.Contains(raw, "AIROUTER_RAG") {
		t.Fatalf("with AIROUTER_RAG=off the knowledge routes must answer 503 and say why: %d %s", c, raw)
	}
	if c, _, raw := do(t, srv, "GET", "/v1/providers", "admin", ""); c != 200 {
		t.Fatalf("providers: %d %s", c, raw)
	}
}
