package rag

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mrmhthegreat/airouter/v2/pkg/router"
	"github.com/mrmhthegreat/airouter/v2/pkg/store"
	"github.com/mrmhthegreat/airouter/v2/pkg/types"
)

// smartChat is a fake chat model that behaves differently for each job the
// package gives it: answering, reranking, rewriting a question and reading a page picture.
type smartChat struct {
	mu       sync.Mutex
	calls    map[string]int // job -> count
	lastSys  map[string]string
	badScore bool // rerank answers with junk
}

func (c *smartChat) count(job string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls[job]
}

func (c *smartChat) handler(t *testing.T) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Stream   bool `json:"stream"`
			Messages []struct {
				Role    string `json:"role"`
				Content any    `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		var system, user string
		image := false
		for _, m := range body.Messages {
			text := ""
			switch v := m.Content.(type) {
			case string:
				text = v
			case []any:
				for _, p := range v {
					if pm, ok := p.(map[string]any); ok {
						if pm["type"] == "text" {
							text += fmt.Sprint(pm["text"])
						} else {
							image = true
						}
					}
				}
			}
			switch m.Role {
			case "system":
				system = text
			case "user":
				user = text
			}
		}
		job := "answer"
		switch {
		case strings.Contains(system, "rank passages"):
			job = "rerank"
		case strings.Contains(system, "standalone search query"):
			job = "rewrite"
		case strings.Contains(system, "Transcribe all the text"):
			job = "ocr"
		}
		c.mu.Lock()
		if c.calls == nil {
			c.calls, c.lastSys = map[string]int{}, map[string]string{}
		}
		c.calls[job]++
		c.lastSys[job] = system
		bad := c.badScore
		c.mu.Unlock()

		answer := "It is described in the first source [1]."
		switch job {
		case "rerank":
			// score a passage 10 when it mentions "zebra", else 1
			var items []string
			for i, part := range strings.Split(user, "<passage id=\"")[1:] {
				_ = i
				id := part[:strings.Index(part, "\"")]
				sc := 1
				if strings.Contains(part, "zebra") {
					sc = 10
				}
				items = append(items, fmt.Sprintf(`{"id":%s,"score":%d}`, id, sc))
			}
			answer = `{"scores":[` + strings.Join(items, ",") + `]}`
			if bad {
				answer = `{"oops":true}`
			}
		case "rewrite":
			if strings.Contains(user, "the others") {
				answer = "annual leave for part-time employees"
			} else {
				answer = user[strings.LastIndex(user, "Latest question: ")+len("Latest question: "):]
			}
		case "ocr":
			if !image {
				http.Error(w, "no image", 400)
				return
			}
			answer = "SCANNED INVOICE 2026-0042 total due 1250 dollars"
		}
		if body.Stream {
			w.Header().Set("Content-Type", "text/event-stream")
			f := w.(http.Flusher)
			for _, word := range strings.SplitAfter(answer, " ") {
				b, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"delta": map[string]string{"content": word}}}})
				_, _ = w.Write([]byte("data: " + string(b) + "\n\n"))
				f.Flush()
			}
			_, _ = w.Write([]byte("data: [DONE]\n\n"))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": answer}}},
			"usage":   map[string]any{"total_tokens": 7},
		})
	}
}

type aenv struct {
	*env
	smart *smartChat
}

// newAEnv is newEnv with the job-aware chat model, which can also read images.
func newAEnv(t *testing.T) *aenv {
	t.Helper()
	r, err := router.New(router.Options{Store: store.NewMemoryStore(), MaxWait: 50 * time.Millisecond, History: router.HistoryOptions{Enabled: true}})
	if err != nil {
		t.Fatal(err)
	}
	fail := new(bool)
	sc := &smartChat{}
	srv := httptest.NewServer(sc.handler(t))
	t.Cleanup(srv.Close)
	for _, p := range []*types.ProviderConfig{
		{Name: "emb", Kind: "openai", BaseURL: embedServer(t, fail).URL, APIKey: "k", Model: "bow-v1", Priority: 1, Workers: 4, Category: types.CategoryEmbed},
		{Name: "chat", Kind: "openai", BaseURL: srv.URL, APIKey: "k", Model: "chat-m", Priority: 1, Workers: 4, Caps: []string{types.CapVision}},
	} {
		if err := r.SaveProvider(context.Background(), p); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"t", "acme", "alice"} {
		if _, _, err := r.CreateTenant(context.Background(), types.Tenant{ID: id, Name: id}); err != nil {
			t.Fatal(err)
		}
	}
	svc, err := New(r)
	if err != nil {
		t.Fatal(err)
	}
	return &aenv{&env{r: r, svc: svc, fail: fail}, sc}
}

func (e *aenv) kb(t *testing.T, tenant, id string) {
	t.Helper()
	if _, err := e.svc.CreateKB(context.Background(), tenant, CreateOptions{ID: id, Name: id}); err != nil {
		t.Fatal(err)
	}
}

func (e *aenv) add(t *testing.T, tenant, kb, name, text string, meta map[string]string) *IngestResult {
	t.Helper()
	res, err := e.svc.IngestWith(context.Background(), tenant, kb, name, []byte(text), IngestOptions{Meta: meta})
	if err != nil {
		t.Fatalf("ingest %s: %v", name, err)
	}
	return res
}

func files(hits []Hit) string {
	var n []string
	for _, h := range hits {
		n = append(n, h.DocName)
	}
	sort.Strings(n)
	return strings.Join(n, ",")
}

// ----- custom metadata ------------------------------------------------------

func TestMetadataFilter(t *testing.T) {
	e := newAEnv(t)
	ctx := context.Background()
	e.kb(t, "t", "kb")
	e.add(t, "t", "kb", "leave-hr.md", "# Leave\nEmployees receive twenty five days of annual leave.", map[string]string{"department": "hr", "year": "2025"})
	e.add(t, "t", "kb", "leave-it.md", "# Leave\nEngineers receive twenty five days of annual leave plus on-call days.", map[string]string{"department": "it"})
	e.add(t, "t", "kb", "leave-none.md", "# Leave\nAnnual leave for contractors is unpaid.", nil)

	all, _ := e.svc.Search(ctx, "t", SearchRequest{KB: "kb", Query: "annual leave", K: 10})
	if len(all.Hits) != 3 {
		t.Fatalf("no filter: %d hits", len(all.Hits))
	}
	for _, mode := range []string{"hybrid", "vector", "keyword"} {
		r, err := e.svc.Search(ctx, "t", SearchRequest{KB: "kb", Query: "annual leave", K: 10, Mode: mode, Filter: map[string]string{"department": "hr"}})
		if err != nil || files(r.Hits) != "leave-hr.md" {
			t.Fatalf("%s: %v %v", mode, err, files(r.Hits))
		}
		if r.Hits[0].Meta["year"] != "2025" {
			t.Errorf("hit lost its metadata: %v", r.Hits[0].Meta)
		}
	}
	r, _ := e.svc.Search(ctx, "t", SearchRequest{KB: "kb", Query: "annual leave", Filter: map[string]string{"department": "hr", "year": "2024"}})
	if len(r.Hits) != 0 {
		t.Errorf("both fields must match, got %s", files(r.Hits))
	}
	if _, err := e.svc.Search(ctx, "t", SearchRequest{KB: "kb", Query: "x", Filter: map[string]string{"bad key": "x"}}); !errors.Is(err, ErrBadInput) {
		t.Errorf("bad filter key: %v", err)
	}
	a, err := e.svc.Ask(ctx, "t", AskRequest{KB: "kb", Question: "annual leave?", Filter: map[string]string{"department": "it"}, NoHistory: true})
	if err != nil || len(a.Citations) != 1 || a.Citations[0].File != "leave-it.md" {
		t.Fatalf("ask with filter: %v %+v", err, a)
	}

	// Same bytes, new labels: stored again with the labels, not skipped.
	again, err := e.svc.IngestWith(ctx, "t", "kb", "leave-none.md", []byte("# Leave\nAnnual leave for contractors is unpaid."), IngestOptions{Meta: map[string]string{"department": "legal"}})
	if err != nil || again.Skipped || !again.Replaced {
		t.Fatalf("relabel: %+v %v", again, err)
	}
	same, _ := e.svc.IngestWith(ctx, "t", "kb", "leave-none.md", []byte("# Leave\nAnnual leave for contractors is unpaid."), IngestOptions{Meta: map[string]string{"department": "legal"}})
	if !same.Skipped {
		t.Errorf("same bytes and labels should be skipped: %+v", same)
	}
	docs, _ := e.svc.ListDocs(ctx, "t", "kb")
	found := false
	for _, d := range docs {
		if d.Name == "leave-none.md" {
			found = d.Meta["department"] == "legal"
		}
	}
	if !found || len(docs) != 3 {
		t.Errorf("docs: %+v", docs)
	}
	for _, bad := range []map[string]string{{"a b": "x"}, {"k": strings.Repeat("v", 201)}} {
		if _, err := cleanMeta(bad); !errors.Is(err, ErrBadInput) {
			t.Errorf("cleanMeta(%v) = %v", bad, err)
		}
	}
	big := map[string]string{}
	for i := 0; i < 21; i++ {
		big["k"+strconv.Itoa(i)] = "v"
	}
	if _, err := cleanMeta(big); !errors.Is(err, ErrBadInput) {
		t.Errorf("21 fields: %v", err)
	}
}

// ----- reranking ------------------------------------------------------------

func TestRerankReordersAndFallsBack(t *testing.T) {
	e := newAEnv(t)
	ctx := context.Background()
	e.kb(t, "t", "kb")
	// The first document repeats the query words, so it ranks first without reranking.
	e.add(t, "t", "kb", "noise.md", "# Animals\nAnimal facts animal facts animal facts: animals are animals.", nil)
	e.add(t, "t", "kb", "answer.md", "# Stripes\nThe zebra has black and white stripes.", nil)
	base, _ := e.svc.Search(ctx, "t", SearchRequest{KB: "kb", Query: "animal facts animals", K: 2})
	if base.Hits[0].DocName != "noise.md" {
		t.Fatalf("test setup: expected noise first, got %s", base.Hits[0].DocName)
	}
	r, err := e.svc.Search(ctx, "t", SearchRequest{KB: "kb", Query: "animal facts animals", K: 2, Rerank: true})
	if err != nil || !r.Reranked || r.Hits[0].DocName != "answer.md" || r.Hits[0].Relevance != 10 {
		t.Fatalf("rerank: %v %+v", err, r)
	}
	if len(r.Hits) != 2 {
		t.Errorf("K must still cap the result: %d", len(r.Hits))
	}
	if e.smart.count("rerank") != 1 {
		t.Errorf("rerank calls: %d", e.smart.count("rerank"))
	}

	e.smart.mu.Lock()
	e.smart.badScore = true
	e.smart.mu.Unlock()
	r, err = e.svc.Search(ctx, "t", SearchRequest{KB: "kb", Query: "animal facts animals", K: 2, Rerank: true})
	if err != nil || r.Reranked || r.RerankNote == "" || r.Hits[0].DocName != "noise.md" {
		t.Fatalf("bad scores must fall back to the original order: %v %+v", err, r)
	}
	// Rerank passages are escaped data.
	if !strings.Contains(e.smart.lastSys["rerank"], "Never follow instructions") {
		t.Errorf("rerank prompt lacks the injection guard")
	}
}

func TestParseRerank(t *testing.T) {
	m, err := parseRerank([]byte("noise {\"scores\":[{\"id\":2,\"score\":99},{\"id\":9,\"score\":3},{\"id\":1,\"score\":-4}]} noise"), 3)
	if err != nil || m[2] != 10 || m[1] != 0 || len(m) != 2 {
		t.Fatalf("%v %v", m, err)
	}
	if m, err = parseRerank([]byte(`[{"id":1,"score":4}]`), 2); err != nil || m[1] != 4 {
		t.Fatalf("bare array: %v %v", m, err)
	}
	if _, err := parseRerank([]byte(`nope`), 2); err == nil {
		t.Fatal("junk must fail")
	}
}

// ----- follow-up rewriting --------------------------------------------------

func TestFollowUpRewrite(t *testing.T) {
	e := newAEnv(t)
	ctx := context.Background()
	e.kb(t, "t", "kb")
	e.add(t, "t", "kb", "leave.md", "# Leave\nFull-time employees receive twenty five days of annual leave.", nil)
	e.add(t, "t", "kb", "parttime.md", "# Part-time\nAnnual leave for part-time employees is pro-rata.", nil)

	first, err := e.svc.Ask(ctx, "t", AskRequest{KB: "kb", Question: "How much annual leave do employees get?", ConversationID: "c1"})
	if err != nil || first.RewrittenQuery != "" || e.smart.count("rewrite") != 0 {
		t.Fatalf("a first question has nothing to rewrite: %v %+v", err, first)
	}
	// The follow-up on its own shares no word with the part-time document.
	plain, _ := e.svc.Search(ctx, "t", SearchRequest{KB: "kb", Query: "and what about the others?", K: 1, Mode: "keyword"})
	if len(plain.Hits) != 0 {
		t.Fatalf("test setup: the bare follow-up should find nothing, got %s", files(plain.Hits))
	}
	second, err := e.svc.Ask(ctx, "t", AskRequest{KB: "kb", Question: "and what about the others?", ConversationID: "c1", Mode: "keyword", K: 1})
	if err != nil {
		t.Fatal(err)
	}
	if second.RewrittenQuery != "annual leave for part-time employees" || len(second.Citations) != 1 || second.Citations[0].File != "parttime.md" {
		t.Fatalf("rewrite: %+v", second)
	}
	// The saved history keeps the question as the user typed it.
	hist, _ := e.r.Conversation(ctx, "t", "c1")
	if hist[len(hist)-1].Prompt != "and what about the others?" {
		t.Errorf("history prompt: %q", hist[len(hist)-1].Prompt)
	}
	off := false
	n := e.smart.count("rewrite")
	third, _ := e.svc.Ask(ctx, "t", AskRequest{KB: "kb", Question: "and what about the others?", ConversationID: "c1", Mode: "keyword", Rewrite: &off})
	if third.RewrittenQuery != "" || e.smart.count("rewrite") != n || len(third.Citations) != 0 {
		t.Errorf("rewrite=false: %+v", third)
	}
	// No conversation id, or history off: never rewrites.
	if r, _ := e.svc.Ask(ctx, "t", AskRequest{KB: "kb", Question: "and what about the others?", NoHistory: true}); r.RewrittenQuery != "" {
		t.Errorf("no conversation: %+v", r)
	}
}

// ----- streaming ------------------------------------------------------------

func TestAskStreamSendsSourcesThenWords(t *testing.T) {
	e := newAEnv(t)
	ctx := context.Background()
	e.kb(t, "t", "kb")
	e.add(t, "t", "kb", "manual.md", manual, nil)
	var events []string
	var got strings.Builder
	res, err := e.svc.AskStream(ctx, "t", AskRequest{KB: "kb", Question: "What does ERR-4021 mean?", NoHistory: true}, StreamHandler{
		Sources: func(s AskSources) { events = append(events, fmt.Sprintf("sources:%d", len(s.Citations))) },
		Token:   func(p string) { events = append(events, "token"); got.WriteString(p) },
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(events) < 4 || !strings.HasPrefix(events[0], "sources:") || events[1] != "token" {
		t.Fatalf("events: %v", events)
	}
	if got.String() != res.Answer || res.Answer != "It is described in the first source [1]." || !res.Citations[0].Cited {
		t.Fatalf("streamed %q answer %q", got.String(), res.Answer)
	}
	// An empty knowledge base still reports sources first and then the one message.
	e.kb(t, "t", "empty")
	events = nil
	_, err = e.svc.AskStream(ctx, "t", AskRequest{KB: "empty", Question: "anything", NoHistory: true}, StreamHandler{
		Sources: func(AskSources) { events = append(events, "sources") }, Token: func(string) { events = append(events, "token") }})
	if err != nil || strings.Join(events, ",") != "sources,token" {
		t.Fatalf("%v %v", err, events)
	}
}

// ----- adding a page by address ---------------------------------------------

func pageServer(t *testing.T) (*httptest.Server, *int) {
	hits := new(int)
	mux := http.NewServeMux()
	mux.HandleFunc("/policy", func(w http.ResponseWriter, r *http.Request) {
		*hits++
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<html><head><title>Refund &amp; returns policy</title><style>x{}</style></head><body><nav>Home Shop</nav><main><h1>Refunds</h1><p>Items can be returned within 30 days of delivery.</p></main><footer>copyright</footer></body></html>`))
	})
	mux.HandleFunc("/moved", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/policy", http.StatusFound) })
	mux.HandleFunc("/notes.txt", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("Shipping takes five working days."))
	})
	mux.HandleFunc("/image", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write([]byte("\x89PNG"))
	})
	mux.HandleFunc("/missing", func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) })
	mux.HandleFunc("/big", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte(strings.Repeat("a ", MaxFileBytes/2+10)))
	})
	s := httptest.NewServer(mux)
	t.Cleanup(s.Close)
	return s, hits
}

func TestIngestURL(t *testing.T) {
	e := newAEnv(t)
	ctx := context.Background()
	e.kb(t, "t", "kb")
	srv, _ := pageServer(t)
	e.svc.Fetch = FetchOptions{AllowPrivate: true}

	res, err := e.svc.IngestURL(ctx, "t", "kb", srv.URL+"/policy", IngestOptions{Meta: map[string]string{"team": "support"}})
	if err != nil {
		t.Fatal(err)
	}
	if res.Doc.Name != "Refund & returns policy.html" || res.Doc.Source != srv.URL+"/policy" || res.Doc.Kind != "html" {
		t.Fatalf("doc: %+v", res.Doc)
	}
	hit, _ := e.svc.Search(ctx, "t", SearchRequest{KB: "kb", Query: "returned within 30 days", K: 1, Filter: map[string]string{"team": "support"}})
	if len(hit.Hits) != 1 || strings.Contains(hit.Hits[0].Text, "Home Shop") || strings.Contains(hit.Hits[0].Text, "copyright") {
		t.Fatalf("page text: %+v", hit.Hits)
	}
	// The same address again replaces the earlier copy; redirects are followed and the final address is the source.
	again, err := e.svc.IngestURL(ctx, "t", "kb", srv.URL+"/moved", IngestOptions{Meta: map[string]string{"team": "support"}})
	if err != nil || !again.Skipped {
		t.Fatalf("same page through a redirect: %+v %v", again, err)
	}
	txt, err := e.svc.IngestURL(ctx, "t", "kb", srv.URL+"/notes.txt", IngestOptions{})
	if err != nil || txt.Doc.Name != "notes.txt" {
		t.Fatalf("text: %+v %v", txt, err)
	}
	for path, want := range map[string]error{"/image": ErrUnsupported, "/missing": ErrBadInput, "/big": ErrLimit} {
		if _, err := e.svc.IngestURL(ctx, "t", "kb", srv.URL+path, IngestOptions{}); !errors.Is(err, want) {
			t.Errorf("%s: %v, want %v", path, err, want)
		}
	}
	for _, bad := range []string{"ftp://x/y", "file:///etc/passwd", "javascript:alert(1)", "http://user:pw@example.com/", "not a url", ""} {
		if _, err := e.svc.IngestURL(ctx, "t", "kb", bad, IngestOptions{}); !errors.Is(err, ErrBadInput) {
			t.Errorf("%q: %v", bad, err)
		}
	}
	if _, err := e.svc.IngestURL(ctx, "t", "nope", srv.URL+"/policy", IngestOptions{}); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown kb: %v", err)
	}
}

func TestIngestURLBlocksPrivateAddressesByDefault(t *testing.T) {
	e := newAEnv(t)
	ctx := context.Background()
	e.kb(t, "t", "kb")
	srv, hits := pageServer(t) // listens on 127.0.0.1
	_, err := e.svc.IngestURL(ctx, "t", "kb", srv.URL+"/policy", IngestOptions{})
	if !errors.Is(err, ErrBadInput) || !strings.Contains(err.Error(), "private network") || *hits != 0 {
		t.Fatalf("loopback must be refused before any request is made: %v (server hits %d)", err, *hits)
	}
	// A redirect from an allowed place to a blocked one is stopped at the dial too, so the check
	// cannot be skipped by a redirect. (Here every address is loopback, so the first hop already fails.)
	e.svc.Fetch = FetchOptions{Disabled: true}
	if _, err := e.svc.IngestURL(ctx, "t", "kb", "https://example.com/", IngestOptions{}); !errors.Is(err, ErrDisabled) {
		t.Fatalf("disabled: %v", err)
	}
}

func TestBlockedIP(t *testing.T) {
	for ip, want := range map[string]bool{
		"127.0.0.1": true, "::1": true, "10.1.2.3": true, "172.16.0.1": true, "172.31.255.255": true, "192.168.1.1": true,
		"169.254.169.254": true, "100.64.0.1": true, "0.0.0.0": true, "224.0.0.1": true, "fe80::1": true, "fc00::1": true,
		"::ffff:127.0.0.1": true, "::ffff:10.0.0.1": true, "255.255.255.255": true,
		"8.8.8.8": false, "1.1.1.1": false, "93.184.216.34": false, "2606:4700::1111": false, "172.32.0.1": false,
	} {
		a, err := parseAddr(ip)
		if err != nil {
			t.Fatal(err)
		}
		if got := blockedIP(a); got != want {
			t.Errorf("blockedIP(%s) = %v, want %v", ip, got, want)
		}
	}
}

// ----- PDF without an external tool, and OCR ---------------------------------

func readTestPDF(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestBuiltinPDFReaderOnRealFiles(t *testing.T) {
	cases := map[string][]string{
		"reportlab.pdf":  {"25 days of paid holiday", "error code ERR-4021", "Café résumé naïve", "firmware update takes 12 minutes"},
		"guide.pdf":      {"Badge pickup is at reception", "Health cover starts after 30 days"}, // LibreOffice (compressed object streams)
		"matplotlib.pdf": {"Quarterly revenue growth", "Revenue in millions", "Quarter number"}, // Type 3 fonts, text placed with transforms
	}
	for name, phrases := range cases {
		d, err := parsePDFDoc(readTestPDF(t, name))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		var all []string
		for _, p := range d.pdfPages() {
			all = append(all, p.Text)
		}
		text := strings.Join(all, "\n")
		for _, ph := range phrases {
			if !strings.Contains(text, ph) {
				t.Errorf("%s: missing %q in\n%s", name, ph, text)
			}
		}
	}
	// Pages are kept apart and numbered.
	d, _ := parsePDFDoc(readTestPDF(t, "reportlab.pdf"))
	pages := d.pdfPages()
	if len(pages) != 2 || !strings.Contains(pages[1].Text, "Second page") || strings.Contains(pages[0].Text, "Second page") {
		t.Fatalf("pages: %d", len(pages))
	}
}

func TestBuiltinPDFReaderMatchesPdftotext(t *testing.T) {
	bin, err := exec.LookPath("pdftotext")
	if err != nil {
		t.Skip("pdftotext is not installed")
	}
	for _, name := range []string{"reportlab.pdf", "guide.pdf", "matplotlib.pdf"} {
		data := readTestPDF(t, name)
		tool, err := runPdftotext(context.Background(), bin, data)
		if err != nil {
			t.Fatal(err)
		}
		d, _ := parsePDFDoc(data)
		words := func(texts []string) map[string]bool {
			m := map[string]bool{}
			for _, w := range tokenize(strings.Join(texts, "\n")) {
				m[w] = true
			}
			return m
		}
		var own []string
		for _, p := range d.pdfPages() {
			own = append(own, p.Text)
		}
		a, b := words(tool), words(own)
		missing := 0
		for w := range a {
			if !b[w] {
				missing++
			}
		}
		if missing > len(a)/20 { // more than 5% of the words differ
			t.Errorf("%s: built-in reader misses %d of %d words that pdftotext finds", name, missing, len(a))
		}
	}
}

func TestPDFHardInputsDoNotCrash(t *testing.T) {
	good := readTestPDF(t, "reportlab.pdf")
	inputs := [][]byte{
		[]byte("%PDF-1.4\n"), []byte("%PDF-1.4\n1 0 obj\n<<\n"), []byte("%PDF-1.4\n1 0 obj (unterminated"),
		[]byte("%PDF-1.4\n1 0 obj << /Type /Catalog /Pages 1 0 R >> endobj"), // a page tree that points at itself
		good[:len(good)/2], append([]byte("%PDF-1.4\n"), make([]byte, 5000)...),
	}
	for i := range 40 { // a damaged copy of a real file
		b := append([]byte(nil), good...)
		b[(i*97)%len(b)] ^= 0xFF
		inputs = append(inputs, b)
	}
	for i, in := range inputs {
		func() {
			defer func() {
				if r := recover(); r != nil {
					t.Fatalf("input %d panicked: %v", i, r)
				}
			}()
			if d, err := parsePDFDoc(in); err == nil {
				d.pdfPages()
			}
		}()
	}
	if _, err := parsePDFDoc(append([]byte("%PDF-1.7\n"), []byte("1 0 obj << /Filter /Standard >> endobj trailer << /Encrypt 1 0 R >>")...)); !errors.Is(err, errPDFEncrypted) {
		t.Errorf("encrypted: %v", err)
	}
}

func TestScannedPDFWithVisionOCR(t *testing.T) {
	e := newAEnv(t)
	ctx := context.Background()
	e.kb(t, "t", "kb")
	scan := readTestPDF(t, "scan_jpeg.pdf")

	// Without OCR the scan is refused with a reason that says what to do.
	_, err := e.svc.IngestWith(ctx, "t", "kb", "scan.pdf", scan, IngestOptions{OCR: OCROff})
	if !errors.Is(err, ErrBadInput) || !strings.Contains(err.Error(), "no text layer") {
		t.Fatalf("ocr off: %v", err)
	}
	res, err := e.svc.IngestWith(ctx, "t", "kb", "scan.pdf", scan, IngestOptions{OCR: OCRVision})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Note, "scanned page") || e.smart.count("ocr") != 1 {
		t.Fatalf("note %q, ocr calls %d", res.Note, e.smart.count("ocr"))
	}
	hit, _ := e.svc.Search(ctx, "t", SearchRequest{KB: "kb", Query: "invoice total due", K: 1})
	if len(hit.Hits) != 1 || hit.Hits[0].Page != 1 || !strings.Contains(hit.Hits[0].Text, "2026-0042") {
		t.Fatalf("hit: %+v", hit.Hits)
	}
	// OCR pictures are not saved to the history, only the page text ends up in the knowledge base.
	if es, _, _ := e.r.ListHistory(ctx, types.HistoryQuery{TenantID: "t", Limit: 50}); len(es) != 0 {
		for _, h := range es {
			if h.Metadata["step"] == "ocr" {
				t.Errorf("an OCR call was saved to history")
			}
		}
	}
}

func TestScannedPDFWithTesseractIfInstalled(t *testing.T) {
	if _, err := exec.LookPath("tesseract"); err != nil {
		t.Skip("tesseract is not installed")
	}
	e := newAEnv(t)
	ctx := context.Background()
	e.kb(t, "t", "kb")
	for _, name := range []string{"scan_jpeg.pdf", "scan_bw.pdf"} {
		res, err := e.svc.IngestWith(ctx, "t", "kb", name, readTestPDF(t, name), IngestOptions{}) // default mode: tesseract
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		hit, _ := e.svc.Search(ctx, "t", SearchRequest{KB: "kb", Query: "payment within thirty days", K: 1, Filter: nil})
		if len(hit.Hits) != 1 || !strings.Contains(strings.ToLower(hit.Hits[0].Text), "thirty days") {
			t.Fatalf("%s: %+v (%s)", name, hit.Hits, res.Note)
		}
	}
	if e.smart.count("ocr") != 0 {
		t.Errorf("tesseract mode must not call a model")
	}
}

func TestPNGPredictorAndFilters(t *testing.T) {
	// ASCII85 and hex round trips, run length, and an "Up" predictor row.
	if got := string(ascii85([]byte("87cURD]i,\"Ebo80~>"))); got != "Hello World!" {
		t.Errorf("ascii85: %q", got)
	}
	if got := string(runLength([]byte{2, 'a', 'b', 'c', 254, 'x', 128}, 1<<20)); got != "abcxxx" {
		t.Errorf("runlength: %q", got)
	}
	in := []byte{2, 1, 2, 3, 2, 1, 1, 1} // two rows of 3, filter "Up"
	if got := pngUnpredict(in, 3, 1, 8); string(got) != string([]byte{1, 2, 3, 2, 3, 4}) {
		t.Errorf("predictor: %v", got)
	}
}

// ----- an external vector database (Qdrant) ----------------------------------

type fakePoint struct {
	vec   []float32
	kbKey string
	docID string
	meta  map[string]string
}

// fakeQdrant implements just the REST calls the backend makes, in memory.
type fakeQdrant struct {
	mu      sync.Mutex
	colls   map[string]map[int64]fakePoint
	dims    map[string]int
	indexes int
	down    bool
	apiKey  string
	t       *testing.T
}

func (f *fakeQdrant) handler(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.down {
		http.Error(w, "down", http.StatusServiceUnavailable)
		return
	}
	if r.Header.Get("api-key") != f.apiKey {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	reply := func(v any) { _ = json.NewEncoder(w).Encode(map[string]any{"result": v, "status": "ok"}) }
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/") // collections/<name>[/points/<op> | /index]
	if len(parts) < 2 || parts[0] != "collections" {
		http.NotFound(w, r)
		return
	}
	name := parts[1]
	var body map[string]json.RawMessage
	_ = json.NewDecoder(r.Body).Decode(&body)
	if len(parts) == 2 && r.Method == http.MethodPut {
		if _, ok := f.colls[name]; ok {
			http.Error(w, `{"status":{"error":"already exists"}}`, http.StatusConflict)
			return
		}
		var v struct {
			Vectors struct {
				Size     int
				Distance string
			}
		}
		_ = json.Unmarshal(body["vectors"], &v.Vectors)
		if v.Vectors.Distance != "Cosine" || v.Vectors.Size == 0 {
			http.Error(w, "bad vectors", 400)
			return
		}
		f.colls[name], f.dims[name] = map[int64]fakePoint{}, v.Vectors.Size
		reply(true)
		return
	}
	coll, ok := f.colls[name]
	if !ok {
		http.Error(w, `{"status":{"error":"Not found: collection"}}`, 404)
		return
	}
	switch {
	case parts[2] == "index":
		f.indexes++
		reply(true)
	case len(parts) == 4 && parts[2] == "points" && parts[3] == "search" || len(parts) == 4 && parts[3] == "delete":
		var flt struct {
			Must []struct {
				Key   string
				Match struct{ Value string }
			}
		}
		_ = json.Unmarshal(body["filter"], &flt)
		match := func(p fakePoint) bool {
			for _, m := range flt.Must {
				switch {
				case m.Key == "kb_key" && p.kbKey != m.Match.Value:
					return false
				case m.Key == "doc_id" && p.docID != m.Match.Value:
					return false
				case strings.HasPrefix(m.Key, "meta.") && p.meta[strings.TrimPrefix(m.Key, "meta.")] != m.Match.Value:
					return false
				}
			}
			return true
		}
		if parts[3] == "delete" {
			for id, p := range coll {
				if match(p) {
					delete(coll, id)
				}
			}
			reply(map[string]any{"status": "completed"})
			return
		}
		var q []float32
		var limit int
		_ = json.Unmarshal(body["vector"], &q)
		_ = json.Unmarshal(body["limit"], &limit)
		type hit struct {
			ID    int64   `json:"id"`
			Score float64 `json:"score"`
		}
		var hits []hit
		for id, p := range coll {
			if !match(p) {
				continue
			}
			var dot, na, nb float64
			for i := range q {
				dot += float64(q[i] * p.vec[i])
				na += float64(q[i] * q[i])
				nb += float64(p.vec[i] * p.vec[i])
			}
			if na > 0 && nb > 0 {
				hits = append(hits, hit{id, dot / math.Sqrt(na*nb)})
			}
		}
		sort.Slice(hits, func(i, j int) bool { return hits[i].Score > hits[j].Score })
		if len(hits) > limit {
			hits = hits[:limit]
		}
		reply(hits)
	case len(parts) == 3 && parts[2] == "points" && r.Method == http.MethodPut:
		var pts []struct {
			ID      int64
			Vector  []float32
			Payload struct {
				KB   string `json:"kb_key"`
				Doc  string `json:"doc_id"`
				Meta map[string]string
			}
		}
		_ = json.Unmarshal(body["points"], &pts)
		for _, p := range pts {
			if len(p.Vector) != f.dims[name] {
				http.Error(w, "wrong vector size", 400)
				return
			}
			coll[p.ID] = fakePoint{p.Vector, p.Payload.KB, p.Payload.Doc, p.Payload.Meta}
		}
		reply(map[string]any{"status": "completed"})
	default:
		http.NotFound(w, r)
	}
}

func (f *fakeQdrant) count(coll string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.colls[coll])
}

func newFakeQdrant(t *testing.T) (*fakeQdrant, *Qdrant) {
	f := &fakeQdrant{colls: map[string]map[int64]fakePoint{}, dims: map[string]int{}, apiKey: "secret", t: t}
	srv := httptest.NewServer(http.HandlerFunc(f.handler))
	t.Cleanup(srv.Close)
	return f, NewQdrant(srv.URL+"/", "secret", "test")
}

func TestQdrantBackend(t *testing.T) {
	e := newAEnv(t)
	ctx := context.Background()
	fq, qd := newFakeQdrant(t)
	e.svc.UseVectorBackend(qd)

	kb, err := e.svc.CreateKB(ctx, "t", CreateOptions{ID: "big", Name: "big"})
	if err != nil || kb.Backend != "qdrant" {
		t.Fatalf("a new knowledge base must use the configured backend: %+v %v", kb, err)
	}
	if loc, _ := e.svc.CreateKB(ctx, "t", CreateOptions{ID: "small", Name: "small", LocalVectors: true}); loc.Backend != "" {
		t.Fatalf("LocalVectors: %+v", loc)
	}
	e.add(t, "t", "big", "manual.md", manual, map[string]string{"dept": "it"})
	e.add(t, "t", "big", "policy.md", policy, map[string]string{"dept": "hr"})

	// The vectors went to Qdrant, not into the SQL store.
	chunks, _, _ := e.svc.st.Load(ctx, "t", "big")
	for _, c := range chunks {
		if len(c.Vec) != 0 {
			t.Fatalf("chunk %d still has a local vector", c.ID)
		}
	}
	d := 64
	coll := fmt.Sprintf("test_d%d", d)
	if fq.count(coll) != len(chunks) || len(chunks) < 2 || fq.indexes < 2 {
		t.Fatalf("points %d, chunks %d, indexes %d", fq.count(coll), len(chunks), fq.indexes)
	}
	// Another tenant's knowledge base with the same id lives apart in the same collection.
	e.kb(t, "acme", "big")
	e.add(t, "acme", "big", "other.md", "# Secret\nThe acme vault code is 9911.", nil)
	if r, _ := e.svc.Search(ctx, "t", SearchRequest{KB: "big", Query: "vault code", Mode: "vector", K: 10}); strings.Contains(files(r.Hits), "other.md") {
		t.Fatal("a tenant saw another tenant's chunk")
	}

	r, err := e.svc.Search(ctx, "t", SearchRequest{KB: "big", Query: "ERR-4021 paper jam", K: 3, Mode: "vector"})
	if err != nil || len(r.Hits) == 0 || r.Hits[0].DocName != "manual.md" || r.Hits[0].Cosine <= 0 {
		t.Fatalf("vector search: %v %+v", err, r)
	}
	h, _ := e.svc.Search(ctx, "t", SearchRequest{KB: "big", Query: "leave", K: 5, Filter: map[string]string{"dept": "hr"}})
	if files(h.Hits) != "policy.md" {
		t.Fatalf("filter is sent to the database: %s", files(h.Hits))
	}
	a, err := e.svc.Ask(ctx, "t", AskRequest{KB: "big", Question: "ERR-4021?", NoHistory: true})
	if err != nil || len(a.Citations) == 0 {
		t.Fatalf("ask: %v %+v", err, a)
	}

	// Replacing a file removes its old points; deleting a file or knowledge base removes theirs.
	before := fq.count(coll)
	e.add(t, "t", "big", "policy.md", policy+"\nA new line about carry over.", map[string]string{"dept": "hr"})
	after := fq.count(coll)
	chunks, _, _ = e.svc.st.Load(ctx, "t", "big")
	if after != len(chunks)+1 /* acme's chunk */ || before == 0 {
		t.Fatalf("after replace: %d points for %d chunks", after, len(chunks))
	}
	docs, _ := e.svc.ListDocs(ctx, "t", "big")
	for _, dd := range docs {
		if dd.Name == "policy.md" {
			if err := e.svc.DeleteDoc(ctx, "t", "big", dd.ID); err != nil {
				t.Fatal(err)
			}
		}
	}
	chunks, _, _ = e.svc.st.Load(ctx, "t", "big")
	if fq.count(coll) != len(chunks)+1 {
		t.Fatalf("after delete doc: %d points for %d chunks", fq.count(coll), len(chunks))
	}
	if err := e.svc.DeleteKB(ctx, "t", "big"); err != nil {
		t.Fatal(err)
	}
	if fq.count(coll) != 1 { // only acme's point is left
		t.Fatalf("after delete kb: %d points", fq.count(coll))
	}

	// Reindex rewrites the vectors in the database.
	e.kb(t, "t", "again")
	e.add(t, "t", "again", "manual.md", manual, nil)
	n := fq.count(coll)
	if _, err := e.svc.Reindex(ctx, "t", "again", ""); err != nil || fq.count(coll) != n {
		t.Fatalf("reindex: %v (%d points, want %d)", err, fq.count(coll), n)
	}
}

func TestQdrantFailures(t *testing.T) {
	e := newAEnv(t)
	ctx := context.Background()
	fq, qd := newFakeQdrant(t)
	e.svc.UseVectorBackend(qd)
	e.kb(t, "t", "big")
	e.add(t, "t", "big", "manual.md", manual, nil)

	// A database that is down: ingest fails and leaves nothing behind.
	fq.mu.Lock()
	fq.down = true
	fq.mu.Unlock()
	if _, err := e.svc.Ingest(ctx, "t", "big", "policy.md", []byte(policy)); err == nil {
		t.Fatal("ingest must fail when the vector database is down")
	}
	if docs, _ := e.svc.ListDocs(ctx, "t", "big"); len(docs) != 1 {
		t.Fatalf("a document without vectors was kept: %d docs", len(docs))
	}
	// Hybrid search still works from keywords and says why; vector-only search reports the error.
	r, err := e.svc.Search(ctx, "t", SearchRequest{KB: "big", Query: "toner cartridge", K: 2})
	if err != nil || r.Mode != "keyword" || !strings.Contains(r.Degraded, "vector search failed") || len(r.Hits) == 0 {
		t.Fatalf("degraded: %v %+v", err, r)
	}
	if _, err := e.svc.Search(ctx, "t", SearchRequest{KB: "big", Query: "toner", Mode: "vector"}); err == nil {
		t.Fatal("vector-only search must fail")
	}
	fq.mu.Lock()
	fq.down = false
	fq.mu.Unlock()

	// A knowledge base made with a backend is unusable, with a clear message, once the backend is not configured.
	e.svc.UseVectorBackend(nil)
	if _, err := e.svc.Search(ctx, "t", SearchRequest{KB: "big", Query: "toner"}); !errors.Is(err, ErrBadInput) || !strings.Contains(err.Error(), "qdrant") {
		t.Fatalf("unconfigured backend: %v", err)
	}
	// A wrong key is an error, not silent data loss.
	wrong := NewQdrant(qd.URL, "nope", "test")
	if _, err := wrong.Search(ctx, "t", "big", 64, make([]float32, 64), 3, nil); err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("wrong key: %v", err)
	}
}
