package router

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/mrmhthegreat/airouter/v2/pkg/store"
	"github.com/mrmhthegreat/airouter/v2/pkg/types"
)

// The real preset's base URL already ends in /v1beta. The Files and Interactions
// calls must not repeat it, and uploads live at /upload/v1beta on the host root.
func TestGeminiTranscribeUsesRealPresetPaths(t *testing.T) {
	const host = "/generativelanguage.googleapis.com"
	var mu sync.Mutex
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		mu.Lock()
		seen = append(seen, r.Method+" "+r.URL.Path)
		mu.Unlock()
		switch r.Method + " " + r.URL.Path {
		case "POST " + host + "/upload/v1beta/files":
			_, _ = io.WriteString(w, `{"file":{"name":"files/a1","uri":"u","state":"ACTIVE"}}`)
		case "GET " + host + "/v1beta/files/a1":
			_, _ = io.WriteString(w, `{"state":"ACTIVE"}`)
		case "POST " + host + "/v1beta/interactions":
			_, _ = io.WriteString(w, `{"output_text":"hello"}`)
		case "DELETE " + host + "/v1beta/files/a1":
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	r := newRouter(t, nil)
	add(t, r, "stt", srv.URL+host+"/v1beta", 1, 0, func(p *types.ProviderConfig) { p.Category = types.CategorySTT })
	resp, err := r.Transcribe(context.Background(), types.TranscribeRequest{Audio: []byte("x"), Filename: "a.mp3"})
	if err != nil || resp.Text != "hello" {
		t.Fatalf("err=%v resp=%+v paths=%v", err, resp, seen)
	}
}

// The cap follows the tenant's own day, even while the provider (which resets at
// Pacific midnight) is still on the previous date.
func TestTenantCapUsesTenantDay(t *testing.T) {
	for _, poolOnly := range []bool{false, true} {
		srv, hits := fakeProvider(t, alwaysOK("ok"))
		clk := &fakeClock{time.Date(2026, 12, 20, 3, 0, 0, 0, time.UTC)} // still Dec 19 in Los Angeles
		r := newRouter(t, clk)
		add(t, r, "pt", srv.URL, 1, 0, func(p *types.ProviderConfig) { p.ResetTZ = "America/Los_Angeles" })
		ctx := context.Background()
		if _, _, err := r.CreateTenant(ctx, types.Tenant{ID: "acme", DailyRequestLimit: 2, PoolOnlyCap: poolOnly}); err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 2; i++ {
			if _, err := gen(r, types.Request{TenantID: "acme"}); err != nil {
				t.Fatal(err)
			}
		}
		var tl *types.TenantLimitError
		if _, err := gen(r, types.Request{TenantID: "acme"}); !errors.As(err, &tl) {
			t.Fatalf("poolOnly=%v: third request was not stopped by the cap: err=%v hits=%d", poolOnly, err, *hits)
		}
		ov, err := r.TenantOverview(ctx, "acme")
		if err != nil || ov.Cap.Used != 2 || !ov.Cap.Reached {
			t.Fatalf("poolOnly=%v overview: %v %+v", poolOnly, err, ov)
		}
		clk.t = clk.t.Add(22 * time.Hour) // the tenant's next day
		if _, err := gen(r, types.Request{TenantID: "acme"}); err != nil {
			t.Fatalf("the cap did not reset at the tenant's midnight: %v", err)
		}
	}
}

// A caller that hangs up has still used a request.
func TestCancelledRequestCountsTowardUsage(t *testing.T) {
	r := newRouter(t, nil)
	ctx, cancel := context.WithCancel(context.Background())
	srv, _ := fakeProvider(t, func(w http.ResponseWriter, _ map[string]any) { cancel(); time.Sleep(30 * time.Millisecond) })
	st := &ctxStore{Store: r.store}
	r.store = st
	add(t, r, "p", srv.URL, 1, 0, nil)
	_, _ = r.Generate(ctx, types.Request{Prompt: "hi"})
	if u, _ := r.Usage(context.Background(), types.DefaultTenantID, ""); u.RequestsToday != 1 {
		t.Fatalf("requests today = %d, want 1", u.RequestsToday)
	}
}

// Concurrent requests must each book their own token count.
func TestConcurrentTokenAccounting(t *testing.T) {
	r := newRouter(t, nil)
	st := &providerState{}
	p := types.ProviderConfig{ID: 1, Workers: 4, ResetTZ: "UTC"}
	t0 := time.Now()
	for i := 0; i < 3; i++ {
		if ok, _, _, why := r.acquire(context.Background(), p, st, t0.Add(time.Duration(i)*time.Second)); !ok {
			t.Fatal(why)
		}
	}
	for i := 0; i < 3; i++ {
		st.release(t0.Add(time.Duration(i)*time.Second), 100)
	}
	sum := 0
	for _, h := range st.hits {
		sum += h.tokens
	}
	if sum != 300 {
		t.Fatalf("tokens in the last minute = %d, want 300", sum)
	}
}

// Groq Orpheus allows 1200 tokens per minute: several short texts fit in one minute.
func TestShortSpeechIsNotThrottledByTokenGuess(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "audio/wav")
		_, _ = io.WriteString(w, "RIFFxxxxWAVE")
	}))
	t.Cleanup(srv.Close)
	r := newRouter(t, nil)
	add(t, r, "tts", srv.URL, 1, 0, func(p *types.ProviderConfig) { p.Category, p.TPM, p.RPM = types.CategoryTTS, 1200, 10 })
	for i := 0; i < 4; i++ {
		if _, err := r.Speak(context.Background(), types.SpeakRequest{Text: "Hello world"}); err != nil {
			t.Fatalf("call %d: %v", i+1, err)
		}
	}
}

// A new key must be the one that is used, even when an environment variable still holds the old one.
func TestSetProviderKeyReplacesEnvKey(t *testing.T) {
	t.Setenv("REGRESSION_KEY", "old-key")
	r := newRouter(t, nil)
	add(t, r, "p", "http://x", 1, 0, func(p *types.ProviderConfig) { p.APIKey, p.APIKeyEnv = "", "REGRESSION_KEY" })
	if err := r.SetProviderKey(context.Background(), 1, "new-key"); err != nil {
		t.Fatal(err)
	}
	ps, _ := r.store.ListProviders(context.Background())
	if got := ps[0].ResolveKey(); got != "new-key" {
		t.Fatalf("key in use = %q, want the new one", got)
	}
}

// Retry-After may be an HTTP date, for speech as well as chat.
func TestSpeakHonoursRetryAfterDate(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", time.Now().Add(2*time.Minute).UTC().Format(http.TimeFormat))
		w.WriteHeader(429)
	}))
	t.Cleanup(srv.Close)
	r := newRouter(t, nil)
	add(t, r, "tts", srv.URL, 1, 0, func(p *types.ProviderConfig) { p.Category = types.CategoryTTS })
	_, _ = r.Speak(context.Background(), types.SpeakRequest{Text: "hi"})
	st := r.states[1]
	if d := time.Until(st.coolUntil); d < 90*time.Second {
		t.Fatalf("cooldown = %s, want about 2m", d)
	}
}

func TestNoAudioProvidersIsErrNoProviders(t *testing.T) {
	r := newRouter(t, nil)
	_, err1 := r.Speak(context.Background(), types.SpeakRequest{Text: "hi"})
	_, err2 := r.Transcribe(context.Background(), types.TranscribeRequest{Audio: []byte("x")})
	_, err3 := r.Embed(context.Background(), types.EmbedRequest{Texts: []string{"x"}})
	for _, err := range []error{err1, err2, err3} {
		if !errors.Is(err, types.ErrNoProviders) {
			t.Errorf("%v is not ErrNoProviders", err)
		}
	}
}

// ctxStore refuses writes on an ended context, as a SQL store does.
type ctxStore struct{ store.Store }

func (s *ctxStore) AddUsage(ctx context.Context, tenant string, pid int64, day string, req, tok, errs int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.Store.AddUsage(ctx, tenant, pid, day, req, tok, errs)
}
