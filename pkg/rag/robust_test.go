package rag

import (
	"bytes"
	"compress/zlib"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/mrmhthegreat/airouter/v2/pkg/router"
	"github.com/mrmhthegreat/airouter/v2/pkg/store"
	"github.com/mrmhthegreat/airouter/v2/pkg/types"
)

// envWith is newEnv with your own embedding and chat handlers.
func envWith(t *testing.T, embed, chat http.HandlerFunc) *env {
	t.Helper()
	r, err := router.New(router.Options{Store: store.NewMemoryStore(), MaxWait: 50 * time.Millisecond, History: router.HistoryOptions{Enabled: true}})
	if err != nil {
		t.Fatal(err)
	}
	es, cs := httptest.NewServer(embed), httptest.NewServer(chat)
	t.Cleanup(es.Close)
	t.Cleanup(cs.Close)
	for _, p := range []*types.ProviderConfig{
		{Name: "emb", Kind: "openai", BaseURL: es.URL, APIKey: "k", Model: "bow-v1", Priority: 1, Workers: 4, Category: types.CategoryEmbed},
		{Name: "chat", Kind: "openai", BaseURL: cs.URL, APIKey: "k", Model: "chat-m", Priority: 1, Workers: 4},
	} {
		if err := r.SaveProvider(context.Background(), p); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := r.CreateTenant(context.Background(), types.Tenant{ID: "t", Name: "t"}); err != nil {
		t.Fatal(err)
	}
	svc, err := New(r)
	if err != nil {
		t.Fatal(err)
	}
	return &env{r: r, svc: svc}
}

func bowHandler(mutate func(call int, i int, v []float32) []float32) (http.HandlerFunc, *int32) {
	var calls int32
	return func(w http.ResponseWriter, r *http.Request) {
		call := int(atomic.AddInt32(&calls, 1))
		var body struct{ Input []string }
		_ = json.NewDecoder(r.Body).Decode(&body)
		type item struct {
			Index     int       `json:"index"`
			Embedding []float32 `json:"embedding"`
		}
		var out struct {
			Data []item `json:"data"`
		}
		for i, in := range body.Input {
			v := bowVec(in)
			if mutate != nil {
				v = mutate(call, i, v)
			}
			out.Data = append(out.Data, item{i, v})
		}
		_ = json.NewEncoder(w).Encode(out)
	}, &calls
}

func chatReply(text string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": text}}},
			"usage":   map[string]any{"total_tokens": 3},
		})
	}
}

// ----- cache ----------------------------------------------------------------

func fakeIndex(rev int64, chunks, dims int) *index {
	cs := make([]Chunk, chunks)
	for i := range cs {
		cs[i] = Chunk{Text: "text", Vec: make([]float32, dims)}
	}
	return buildIndex(KB{}, cs, rev)
}

func TestCacheEvictsLeastRecentlyUsedNotEverything(t *testing.T) {
	c := newIndexCache(3, 1<<40)
	ctx := context.Background()
	for _, k := range []string{"a", "b", "c"} {
		if _, err := c.build(ctx, k, 1, func() (*index, error) { return fakeIndex(1, 2, 4), nil }); err != nil {
			t.Fatal(err)
		}
	}
	if c.get("a", 1) == nil { // touch a: b is now the oldest
		t.Fatal("a should be cached")
	}
	if _, err := c.build(ctx, "d", 1, func() (*index, error) { return fakeIndex(1, 2, 4), nil }); err != nil {
		t.Fatal(err)
	}
	if c.get("b", 1) != nil {
		t.Error("b was the least recently used and should be gone")
	}
	for _, k := range []string{"a", "c", "d"} {
		if c.get(k, 1) == nil {
			t.Errorf("%s should still be cached; the old behaviour dropped every entry", k)
		}
	}
}

func TestCacheMemoryBudgetKeepsTheNewestIndex(t *testing.T) {
	one := fakeIndex(1, 100, 64).sizeOf()
	c := newIndexCache(100, one*2+one/2) // room for two
	ctx := context.Background()
	for _, k := range []string{"a", "b", "c"} {
		if _, err := c.build(ctx, k, 1, func() (*index, error) { return fakeIndex(1, 100, 64), nil }); err != nil {
			t.Fatal(err)
		}
	}
	if n, _ := c.stats(); n != 2 || c.get("a", 1) != nil || c.get("c", 1) == nil {
		t.Fatalf("expected a evicted and b, c kept; entries=%d", n)
	}
	// an index bigger than the whole budget is served, and kept alone
	big := newIndexCache(100, one/4)
	ix, err := big.build(ctx, "x", 1, func() (*index, error) { return fakeIndex(1, 100, 64), nil })
	if err != nil || ix == nil || big.get("x", 1) == nil {
		t.Fatalf("an oversized index must still be served: %v", err)
	}
}

func TestCacheStaleRevisionIsRebuilt(t *testing.T) {
	c := newIndexCache(4, 1<<40)
	ctx := context.Background()
	_, _ = c.build(ctx, "a", 1, func() (*index, error) { return fakeIndex(1, 1, 2), nil })
	if c.get("a", 2) != nil {
		t.Fatal("a newer revision must not be answered from the old index")
	}
	ix, _ := c.build(ctx, "a", 2, func() (*index, error) { return fakeIndex(2, 1, 2), nil })
	if ix.rev != 2 || c.get("a", 2) == nil {
		t.Fatal("rebuild did not replace the old index")
	}
}

func TestCacheBuildsOncePerKnowledgeBase(t *testing.T) {
	c := newIndexCache(4, 1<<40)
	var builds int32
	var wg sync.WaitGroup
	for i := 0; i < 25; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := c.build(context.Background(), "k", 1, func() (*index, error) {
				atomic.AddInt32(&builds, 1)
				time.Sleep(30 * time.Millisecond)
				return fakeIndex(1, 3, 4), nil
			}); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if builds != 1 {
		t.Fatalf("25 searches of a cold knowledge base ran %d builds, want 1", builds)
	}
}

func TestCacheWaiterCanGiveUp(t *testing.T) {
	c := newIndexCache(4, 1<<40)
	release := make(chan struct{})
	started := make(chan struct{})
	go func() {
		_, _ = c.build(context.Background(), "k", 1, func() (*index, error) {
			close(started)
			<-release
			return fakeIndex(1, 1, 2), nil
		})
	}()
	<-started
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := c.build(ctx, "k", 1, nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a waiting search must stop when its context ends, got %v", err)
	}
	close(release)
}

// ----- text handling --------------------------------------------------------

func TestTruncRunesNeverSplitsACharacter(t *testing.T) {
	s := strings.Repeat("ا", 50) // 2 bytes each
	for n := 0; n < 20; n++ {
		if got := truncRunes(s, n); !utf8.ValidString(got) || len(got) > n {
			t.Fatalf("truncRunes(%d) = %q (valid=%v)", n, got, utf8.ValidString(got))
		}
	}
	if truncRunes("short", 100) != "short" {
		t.Fatal("short text must be unchanged")
	}
}

func TestTokenizerNonLatinScripts(t *testing.T) {
	has := func(toks []string, w string) bool {
		for _, t := range toks {
			if t == w {
				return true
			}
		}
		return false
	}
	if hi := tokenize("हिन्दी भाषा"); !has(hi, "हिन्दी") || !has(hi, "भाषा") {
		t.Errorf("Hindi words were split at their vowel signs: %q", hi)
	}
	if !reflect.DeepEqual(tokenize("كِتَابٌ"), tokenize("كتاب")) {
		t.Errorf("Arabic/Urdu vowel marks must not change the token: %q vs %q", tokenize("كِتَابٌ"), tokenize("كتاب"))
	}
	if got := tokenize("机器学习"); !reflect.DeepEqual(got, []string{"机器", "器学", "学习"}) {
		t.Errorf("Chinese should be overlapping pairs, got %q", got)
	}
	if got := tokenize("see 机器 now"); !reflect.DeepEqual(got, []string{"see", "机器", "now"}) {
		t.Errorf("mixed text: %q", got)
	}
	if got := tokenize("café ERR-4021"); !has(got, "café") || !has(got, "err-4021") {
		t.Errorf("Latin text changed: %q", got)
	}
}

func TestChineseKeywordSearchFindsTheRightFile(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	if _, err := e.svc.CreateKB(ctx, "t", CreateOptions{Name: "zh"}); err != nil {
		t.Fatal(err)
	}
	mustIngest(t, e, "t", "zh", "a.txt", []byte("机器学习是人工智能的一个分支。"))
	mustIngest(t, e, "t", "zh", "b.txt", []byte("今天的天气很好,适合散步。"))
	res, err := e.svc.Search(ctx, "t", SearchRequest{KB: "zh", Query: "人工智能", Mode: "keyword", K: 1})
	if err != nil || len(res.Hits) != 1 || res.Hits[0].DocName != "a.txt" {
		t.Fatalf("%+v %v", res, err)
	}
}

// ----- embedding checks and retries -----------------------------------------

func TestWrongLengthVectorsAreRefusedNotStored(t *testing.T) {
	var short int32
	h, _ := bowHandler(func(call, i int, v []float32) []float32 {
		if atomic.LoadInt32(&short) == 1 {
			return v[:10] // a provider that ignores the pinned size
		}
		return v
	})
	e := envWith(t, h, chatReply("x"))
	ctx := context.Background()
	_, _ = e.svc.CreateKB(ctx, "t", CreateOptions{Name: "kb"})
	mustIngest(t, e, "t", "kb", "policy.md", []byte(policy)) // pins 64 dimensions
	atomic.StoreInt32(&short, 1)
	if _, err := e.svc.Ingest(ctx, "t", "kb", "manual.md", []byte(manual)); err == nil {
		t.Fatal("a vector of the wrong size must fail the ingest")
	}
	if kb, _ := e.svc.GetKB(ctx, "t", "kb"); kb.Docs != 1 {
		t.Fatalf("the failed file must not be stored: %+v", kb)
	}
}

// A rate-limited batch used to lose the whole upload; now the ingest waits for the
// time the provider named and carries on.
func TestRateLimitedBatchIsWaitedFor(t *testing.T) {
	inner, _ := bowHandler(nil)
	var limited int32 = 1
	h := func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&limited, -1) >= 0 {
			w.Header().Set("Retry-After", "1")
			http.Error(w, "slow down", http.StatusTooManyRequests)
			return
		}
		inner(w, r)
	}
	e := envWith(t, h, chatReply("x"))
	ctx := context.Background()
	_, _ = e.svc.CreateKB(ctx, "t", CreateOptions{Name: "kb"})
	start := time.Now()
	if _, err := e.svc.Ingest(ctx, "t", "kb", "policy.md", []byte(policy)); err != nil {
		t.Fatalf("one rate-limited batch should be waited for, not fatal: %v", err)
	}
	if d := time.Since(start); d < 900*time.Millisecond || d > 10*time.Second {
		t.Fatalf("expected to wait about the 1s the provider asked for, waited %v", d)
	}
}

func TestRetryWaitRules(t *testing.T) {
	if _, ok := retryWait(ErrModelChanged, time.Second); ok {
		t.Error("a changed model must not be retried")
	}
	if _, ok := retryWait(types.ErrBadRequest, time.Second); ok {
		t.Error("a bad request must not be retried")
	}
	if w, ok := retryWait(errors.New("boom"), 2*time.Second); !ok || w != 2*time.Second {
		t.Errorf("plain errors use the back-off: %v %v", w, ok)
	}
	if w, ok := retryWait(&types.ExhaustedError{RetryAfter: 5 * time.Second}, time.Second); !ok || w < 5*time.Second {
		t.Errorf("a provider that says when it is back is waited for: %v %v", w, ok)
	}
	if _, ok := retryWait(&types.ExhaustedError{RetryAfter: time.Hour}, time.Second); ok {
		t.Error("an hour is too long to wait inside an upload")
	}
}

func TestSearchDoesNotRetryAndStillDegrades(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	_, _ = e.svc.CreateKB(ctx, "t", CreateOptions{Name: "kb"})
	mustIngest(t, e, "t", "kb", "m.md", []byte(manual))
	*e.fail = true
	start := time.Now()
	res, err := e.svc.Search(ctx, "t", SearchRequest{KB: "kb", Query: "ERR-4021"})
	if err != nil || res.Mode != "keyword" || res.Degraded == "" || len(res.Hits) == 0 {
		t.Fatalf("%+v %v", res, err)
	}
	if time.Since(start) > 1500*time.Millisecond {
		t.Fatal("a search must not sit in retry back-off")
	}
}

func TestCancelledSearchIsNotReportedAsDegraded(t *testing.T) {
	e := newEnv(t)
	_, _ = e.svc.CreateKB(context.Background(), "t", CreateOptions{Name: "kb"})
	mustIngest(t, e, "t", "kb", "m.md", []byte(manual))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := e.svc.Search(ctx, "t", SearchRequest{KB: "kb", Query: "toner"}); err == nil {
		t.Fatal("a cancelled request must return an error, not a quiet keyword-only answer")
	}
}

func TestInstructionsAreCapped(t *testing.T) {
	e := newEnv(t)
	_, _ = e.svc.CreateKB(context.Background(), "t", CreateOptions{Name: "kb"})
	_, err := e.svc.Ask(context.Background(), "t", AskRequest{KB: "kb", Question: "q", Instructions: strings.Repeat("x", maxInstructionChars+1)})
	if !errors.Is(err, ErrBadInput) {
		t.Fatalf("got %v", err)
	}
}

// ----- fixes to the vector database, PDF and fetch code ---------------------

// Replacing a file used to delete the earlier copy before the new vectors were safe in
// the vector database, so a failure there lost the file altogether.
func TestFailedReplaceKeepsTheEarlierCopy(t *testing.T) {
	e := newAEnv(t)
	ctx := context.Background()
	fq, qd := newFakeQdrant(t)
	e.svc.UseVectorBackend(qd)
	e.kb(t, "t", "docs")
	e.add(t, "t", "docs", "policy.md", policy, nil)
	before := fq.count("test_d64")
	if before == 0 {
		t.Fatal("the first copy should be in the vector database")
	}

	fq.down = true
	_, err := e.svc.Ingest(ctx, "t", "docs", "policy.md", []byte(policy+"\nA changed sentence about carry over."))
	fq.down = false
	if err == nil {
		t.Fatal("the replace should fail while the vector database is down")
	}
	docs, _ := e.svc.ListDocs(ctx, "t", "docs")
	if len(docs) != 1 || docs[0].Name != "policy.md" {
		t.Fatalf("the earlier copy must still be there: %+v", docs)
	}
	if got := fq.count("test_d64"); got != before {
		t.Fatalf("vector points changed from %d to %d", before, got)
	}
	r, err := e.svc.Search(ctx, "t", SearchRequest{KB: "docs", Query: "annual leave", Mode: "vector", K: 3})
	if err != nil || len(r.Hits) == 0 || strings.Contains(r.Hits[0].Text, "changed sentence") {
		t.Fatalf("search should still find the earlier copy: %v %+v", err, r)
	}

	// and once the database is back, the replace works and leaves exactly one copy
	res := e.add(t, "t", "docs", "policy.md", policy+"\nA changed sentence about carry over.", nil)
	docs, _ = e.svc.ListDocs(ctx, "t", "docs")
	if !res.Replaced || len(docs) != 1 {
		t.Fatalf("replace after recovery: %+v docs=%d", res, len(docs))
	}
	chunks, _, _ := e.svc.st.Load(ctx, "t", "docs")
	if got := fq.count("test_d64"); got != len(chunks) {
		t.Fatalf("%d points for %d chunks: the old copy's points were not removed", got, len(chunks))
	}
}

// bombPDF is a PDF whose page content streams each inflate to about mb megabytes.
func bombPDF(pages, mb int) []byte {
	var z bytes.Buffer
	zw, _ := zlib.NewWriterLevel(&z, 9)
	chunk := bytes.Repeat([]byte(" "), 1<<20)
	for i := 0; i < mb; i++ {
		_, _ = zw.Write(chunk)
	}
	_, _ = zw.Write([]byte("BT /F1 12 Tf (hello) Tj ET"))
	_ = zw.Close()
	var b bytes.Buffer
	b.WriteString("%PDF-1.4\n1 0 obj\n<< /Type /Catalog /Pages 2 0 R >>\nendobj\n")
	kids := ""
	for i := 0; i < pages; i++ {
		kids += fmt.Sprintf("%d 0 R ", 3+i*2)
	}
	fmt.Fprintf(&b, "2 0 obj\n<< /Type /Pages /Kids [%s] /Count %d >>\nendobj\n", kids, pages)
	for i := 0; i < pages; i++ {
		fmt.Fprintf(&b, "%d 0 obj\n<< /Type /Page /Parent 2 0 R /MediaBox [0 0 300 200] /Contents %d 0 R /Resources << /Font << /F1 << /Type /Font /Subtype /Type1 /BaseFont /Helvetica >> >> >> >>\nendobj\n", 3+i*2, 4+i*2)
		fmt.Fprintf(&b, "%d 0 obj\n<< /Length %d /Filter /FlateDecode >>\nstream\n", 4+i*2, z.Len())
		b.Write(z.Bytes())
		b.WriteString("\nendstream\nendobj\n")
	}
	fmt.Fprintf(&b, "trailer\n<< /Size %d /Root 1 0 R >>\n%%%%EOF\n", 3+pages*2)
	return b.Bytes()
}

// A 15 MB upload used to make the built-in reader decode 15 GB (26 seconds, 37 GB of
// allocation). Now the whole file shares one decode budget.
func TestPDFDecompressionBombIsRefused(t *testing.T) {
	t.Setenv("PATH", t.TempDir()) // no pdftotext: the built-in reader does the work
	// The same mechanism with smaller numbers, so the test is quick: one stream may
	// produce 4 MB, the whole file 32 MB; each of the 100 pages inflates to 6 MB.
	oldS, oldD := maxDecoded, maxDocDecoded
	maxDecoded, maxDocDecoded = 4<<20, 32<<20
	t.Cleanup(func() { maxDecoded, maxDocDecoded = oldS, oldD })
	data := bombPDF(100, 6)
	var m0, m1 runtime.MemStats
	runtime.ReadMemStats(&m0)
	start := time.Now()
	_, err := readPDF(context.Background(), data)
	took := time.Since(start)
	runtime.ReadMemStats(&m1)
	if !errors.Is(err, ErrBadInput) || !strings.Contains(err.Error(), "expands") {
		t.Fatalf("expected a refusal that says the file expands, got %v", err)
	}
	// 100 pages x 6 MB = 600 MB if every stream were decoded; the first refusal stops the file.
	if alloc := (m1.TotalAlloc - m0.TotalAlloc) >> 20; alloc > 120 {
		t.Errorf("allocated %d MB for a %d KB file", alloc, len(data)>>10)
	}
	if took > 5*time.Second {
		t.Errorf("took %v", took)
	}
}

func TestPDFLimitsKeepTheirProductionValues(t *testing.T) {
	if maxDecoded != 64<<20 || maxDocDecoded != 512<<20 {
		t.Fatalf("decode limits changed: %d %d", maxDecoded, maxDocDecoded)
	}
}

func TestPDFBudgetDoesNotBreakNormalFiles(t *testing.T) {
	for _, f := range []string{"guide.pdf", "matplotlib.pdf", "reportlab.pdf"} {
		data, err := os.ReadFile("testdata/" + f)
		if err != nil {
			t.Fatal(err)
		}
		d, pages, err := readBuiltIn(context.Background(), data)
		if err != nil || d.over.Load() {
			t.Fatalf("%s: err=%v over=%v", f, err, d != nil && d.over.Load())
		}
		text := 0
		for _, p := range pages {
			if hasText(p.Text) {
				text++
			}
		}
		if text == 0 {
			t.Errorf("%s: no text was read", f)
		}
	}
}

func TestRunLengthIsBounded(t *testing.T) {
	in := bytes.Repeat([]byte{129, 'a'}, 1<<20) // 2 MB that would become 128 MB
	if out := runLength(in, 1<<20); len(out) > 1<<20+256 {
		t.Fatalf("run-length output was %d bytes", len(out))
	}
}

func TestPDFReaderNeverPanicsOnDamagedFiles(t *testing.T) {
	rng := rand.New(rand.NewSource(11))
	for _, f := range []string{"guide.pdf", "reportlab.pdf", "scan_bw.pdf"} {
		orig, _ := os.ReadFile("testdata/" + f)
		for i := 0; i < 150; i++ {
			d := append([]byte(nil), orig...)
			switch i % 3 {
			case 0:
				for k := 0; k < 1+rng.Intn(25); k++ {
					d[rng.Intn(len(d))] = byte(rng.Intn(256))
				}
			case 1:
				d = d[:rng.Intn(len(d))]
			case 2:
				a := rng.Intn(len(d))
				d = append(d[:a], d[a+rng.Intn(len(d)-a):]...)
			}
			_, _, err := readBuiltIn(context.Background(), d)
			if err != nil && strings.Contains(err.Error(), "could not be read (") {
				t.Fatalf("%s mutation %d made the reader panic: %v", f, i, err)
			}
		}
	}
}

func TestProtectTurnsPanicsIntoErrors(t *testing.T) {
	err := protect(func() { panic("boom") })
	if !errors.Is(err, ErrBadInput) {
		t.Fatalf("got %v", err)
	}
	if protect(func() {}) != nil {
		t.Fatal("no panic, no error")
	}
}

func TestBlockedIPIncludesWrappedIPv4(t *testing.T) {
	blocked := []string{
		"127.0.0.1", "10.0.0.1", "169.254.169.254", "100.100.100.200", "::1", "fe80::1", "fc00::1",
		"::ffff:10.0.0.1", "::127.0.0.1", "::a9fe:a9fe", // IPv4-compatible
		"64:ff9b::7f00:1", "64:ff9b::a9fe:a9fe", "64:ff9b:1::1", // NAT64
		"2002:7f00:1::", "2002:a9fe:a9fe::1", "2002:0a00:1::", // 6to4 of 127/8, 169.254/16, 10/8
		"2001:0:4136:e378:8000:63bf:3fff:fdd2", // Teredo
		"192.0.0.192", "198.18.0.1", "198.19.255.255",
	}
	for _, s := range blocked {
		if !blockedIP(netip.MustParseAddr(s)) {
			t.Errorf("%s should be blocked", s)
		}
	}
	allowed := []string{"8.8.8.8", "1.1.1.1", "93.184.216.34", "2606:4700:4700::1111", "2a00:1450:4001:81b::200e", "64:ff9b::808:808", "2002:0808:0808::1", "198.20.0.1"}
	for _, s := range allowed {
		if blockedIP(netip.MustParseAddr(s)) {
			t.Errorf("%s is public and should be allowed", s)
		}
	}
}

// byte(r) on a rune used to turn U+0120 into a space, so a non-ASCII character could be
// dropped from hex data as if it were whitespace.
func TestIsWSRuneOnlyMatchesAsciiWhitespace(t *testing.T) {
	for _, r := range []rune{' ', '\t', '\r', '\n', '\f', 0} {
		if !isWSRune(r) {
			t.Errorf("%q should be whitespace", r)
		}
	}
	for _, r := range []rune{0x120, 0x109, 0x10A, 0x100, 0xFFFD, -1, 'a', '>', '0'} {
		if isWSRune(r) {
			t.Errorf("%q must not be whitespace", r)
		}
	}
}
