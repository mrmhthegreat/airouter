package server

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mrmhthegreat/airouter/v2/pkg/router"
	"github.com/mrmhthegreat/airouter/v2/pkg/store"
)

// upstream is a fake OpenAI-compatible provider that records what it receives.
type upstream struct {
	*httptest.Server
	mu   sync.Mutex
	last map[string]any
	hits int
}

func newUpstream(t *testing.T) *upstream {
	u := &upstream{}
	u.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		u.mu.Lock()
		u.hits++
		u.last = map[string]any{}
		_ = json.Unmarshal(b, &u.last)
		u.mu.Unlock()
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"I see it"}}],"usage":{"total_tokens":5}}`))
	}))
	t.Cleanup(u.Close)
	return u
}

func (u *upstream) content(i int) any {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.last["messages"].([]any)[i].(map[string]any)["content"]
}

var tinyPNG = append([]byte("\x89PNG\r\n\x1a\n"), make([]byte, 40)...)

func histServer(t *testing.T) (*httptest.Server, *upstream, string) {
	r, err := router.New(router.Options{Store: store.NewMemoryStore(), MaxWait: 50 * time.Millisecond,
		History: router.HistoryOptions{Enabled: true}, TenantPolicy: router.TenantPolicy{AllowCustomBaseURL: true}})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(NewHandler(r, "admin"))
	t.Cleanup(srv.Close)
	up := newUpstream(t)
	if c, _, b := do(t, srv, "POST", "/v1/providers", "admin", `{"preset":"openai","name":"eyes","base_url":"`+up.URL+`","api_key":"k","model":"vis-1","caps":["vision"]}`); c != 201 {
		t.Fatalf("provider: %d %s", c, b)
	}
	return srv, up, up.URL
}

func mkTenant(t *testing.T, srv *httptest.Server, id string) string {
	_, m, _ := do(t, srv, "POST", "/v1/tenants", "admin", `{"id":"`+id+`"}`)
	return m["api_key"].(string)
}

func TestGenerateWithAnImageAndHistory(t *testing.T) {
	srv, up, _ := histServer(t)
	key := mkTenant(t, srv, "acme")
	body := `{"prompt":"what is this?","conversation_id":"c1","metadata":{"screen":"chat"},"attachments":[{"filename":"a.png","data":"` + base64.StdEncoding.EncodeToString(tinyPNG) + `"}]}`
	req, _ := http.NewRequest("POST", srv.URL+"/v1/generate", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	if resp.StatusCode != 200 || out["text"] != "I see it" {
		t.Fatalf("%d %s", resp.StatusCode, raw)
	}
	atts := out["attachments"].([]any)
	if len(atts) != 1 || atts[0].(map[string]any)["handling"] != "native" || atts[0].(map[string]any)["kind"] != "image" {
		t.Fatalf("attachments: %v", atts)
	}
	id, _ := out["id"].(string)
	if id == "" || resp.Header.Get("X-AIRouter-ID") != id {
		t.Fatalf("history id: %q header %q", id, resp.Header.Get("X-AIRouter-ID"))
	}
	parts := up.content(0).([]any)
	if len(parts) != 2 || !strings.HasPrefix(parts[1].(map[string]any)["image_url"].(map[string]any)["url"].(string), "data:image/png;base64,") {
		t.Fatalf("the model did not get the image: %v", parts)
	}
	// the saved entry holds the prompt, answer, model and conversation, but not the picture
	c, e, raw2 := do(t, srv, "GET", "/v1/history/"+id, key, "")
	if c != 200 || e["prompt"] != "what is this?" || e["response"] != "I see it" || e["model"] != "vis-1" || e["provider"] != "eyes" ||
		e["conversation_id"] != "c1" || e["metadata"].(map[string]any)["screen"] != "chat" || e["status"] != "ok" {
		t.Fatalf("entry: %d %s", c, raw2)
	}
	if strings.Contains(raw2, base64.StdEncoding.EncodeToString(tinyPNG)) {
		t.Fatal("the image bytes were saved")
	}
}

func TestGenerateWithoutAModelThatCanSeeSaysHowToFix(t *testing.T) {
	r, _ := router.New(router.Options{Store: store.NewMemoryStore()})
	srv := httptest.NewServer(NewHandler(r, "admin"))
	t.Cleanup(srv.Close)
	up := newUpstream(t)
	do(t, srv, "POST", "/v1/providers", "admin", `{"preset":"openai","name":"plain","base_url":"`+up.URL+`","api_key":"k","model":"m"}`)
	key := mkTenant(t, srv, "acme")
	c, m, raw := do(t, srv, "POST", "/v1/generate", key, `{"prompt":"?","attachments":[{"data":"`+base64.StdEncoding.EncodeToString(tinyPNG)+`"}]}`)
	if c != 400 || !strings.Contains(raw, "provider caps") || m["needs"].([]any)[0] != "vision" || m["reasons"].(map[string]any)["plain"] == nil {
		t.Fatalf("%d %s", c, raw)
	}
	if up.hits != 0 {
		t.Fatal("the text-only model must not be called")
	}
	// a bad capability name is refused
	c, _, raw = do(t, srv, "POST", "/v1/providers/1/caps", "admin", `{"caps":["telepathy"]}`)
	if c != 400 || !strings.Contains(raw, "vision, pdf, audio") {
		t.Fatalf("%d %s", c, raw)
	}
	// set it by hand: now it works
	if c, _, raw := do(t, srv, "POST", "/v1/providers/1/caps", "admin", `{"caps":["images"]}`); c != 200 {
		t.Fatalf("%d %s", c, raw)
	}
	if c, _, raw := do(t, srv, "POST", "/v1/generate", key, `{"prompt":"?","attachments":[{"data":"`+base64.StdEncoding.EncodeToString(tinyPNG)+`"}]}`); c != 200 {
		t.Fatalf("after setting caps: %d %s", c, raw)
	}
	// and back to automatic
	do(t, srv, "POST", "/v1/providers/1/caps", "admin", `{"auto":true}`)
	if c, _, _ := do(t, srv, "POST", "/v1/generate", key, `{"prompt":"?","attachments":[{"data":"`+base64.StdEncoding.EncodeToString(tinyPNG)+`"}]}`); c != 400 {
		t.Fatalf("auto means no vision again: %d", c)
	}
	// discovery on a provider that cannot report: a clear hint
	if c, _, raw := do(t, srv, "POST", "/v1/providers/1/discover", "admin", ``); c != 400 || !strings.Contains(raw, "provider caps") {
		t.Fatalf("discover: %d %s", c, raw)
	}
	// only the admin token manages capabilities of shared models
	if c, _, _ := do(t, srv, "POST", "/v1/providers/1/caps", key, `{"caps":["vision"]}`); c != 401 {
		t.Fatalf("tenant key on admin route: %d", c)
	}
}

func TestMultipartUploadOfFiles(t *testing.T) {
	srv, up, _ := histServer(t)
	key := mkTenant(t, srv, "acme")
	var b bytes.Buffer
	mw := multipart.NewWriter(&b)
	_ = mw.WriteField("prompt", "summarize the notes")
	_ = mw.WriteField("conversation_id", "notes-1")
	fw, _ := mw.CreateFormFile("files", "notes.md")
	_, _ = fw.Write([]byte("# Meeting\nWe decided to ship on Friday."))
	fw2, _ := mw.CreateFormFile("files", "photo.png")
	_, _ = fw2.Write(tinyPNG)
	_ = mw.Close()
	req, _ := http.NewRequest("POST", srv.URL+"/v1/generate", &b)
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("%d %s", resp.StatusCode, raw)
	}
	parts := up.content(0).([]any)
	text := parts[0].(map[string]any)["text"].(string)
	if !strings.Contains(text, "We decided to ship on Friday.") || !strings.HasSuffix(text, "summarize the notes") || len(parts) != 2 {
		t.Fatalf("upstream got: %v", parts)
	}
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	hs := map[string]string{}
	for _, a := range out["attachments"].([]any) {
		m := a.(map[string]any)
		hs[m["filename"].(string)] = m["handling"].(string)
	}
	if hs["notes.md"] != "text" || hs["photo.png"] != "native" {
		t.Fatalf("handling: %v", hs)
	}
	// bad numbers in the form are reported
	var b2 bytes.Buffer
	mw2 := multipart.NewWriter(&b2)
	_ = mw2.WriteField("prompt", "x")
	_ = mw2.WriteField("history_turns", "many")
	_ = mw2.Close()
	req2, _ := http.NewRequest("POST", srv.URL+"/v1/generate", &b2)
	req2.Header.Set("Authorization", "Bearer "+key)
	req2.Header.Set("Content-Type", mw2.FormDataContentType())
	resp2, _ := http.DefaultClient.Do(req2)
	resp2.Body.Close()
	if resp2.StatusCode != 400 {
		t.Fatalf("bad history_turns: %d", resp2.StatusCode)
	}
}

func TestOpenAIChatAcceptsImagesFilesAndAudio(t *testing.T) {
	srv, up, _ := histServer(t)
	do(t, srv, "POST", "/v1/providers/1/caps", "admin", `{"caps":["vision","pdf","audio"]}`)
	key := mkTenant(t, srv, "acme")
	png := base64.StdEncoding.EncodeToString(tinyPNG)
	wav := base64.StdEncoding.EncodeToString(append([]byte("RIFF\x24\x00\x00\x00WAVE"), make([]byte, 30)...))
	pdf := base64.StdEncoding.EncodeToString([]byte("%PDF-1.4\n%fake"))
	body := fmt.Sprintf(`{"model":"auto","conversation_id":"oa-1","metadata":{"user":42},"messages":[{"role":"user","content":[
	  {"type":"text","text":"look at these"},
	  {"type":"image_url","image_url":{"url":"data:image/png;base64,%s"}},
	  {"type":"file","file":{"filename":"r.pdf","file_data":"data:application/pdf;base64,%s"}},
	  {"type":"input_audio","input_audio":{"data":"%s","format":"wav"}}]}]}`, png, pdf, wav)
	c, m, raw := do(t, srv, "POST", "/v1/chat/completions", key, body)
	if c != 200 {
		t.Fatalf("%d %s", c, raw)
	}
	ai := m["airouter"].(map[string]any)
	if len(ai["attachments"].([]any)) != 3 || ai["id"] == "" {
		t.Fatalf("airouter block: %v", ai)
	}
	var types []string
	for _, p := range up.content(0).([]any) {
		types = append(types, p.(map[string]any)["type"].(string))
	}
	if strings.Join(types, ",") != "text,image_url,file,input_audio" {
		t.Fatalf("upstream parts: %v", types)
	}
	// metadata (numbers become text) and the conversation were saved
	_, e, _ := do(t, srv, "GET", "/v1/history/"+ai["id"].(string), key, "")
	if e["conversation_id"] != "oa-1" || e["metadata"].(map[string]any)["user"] != "42" {
		t.Fatalf("saved: %v", e)
	}
	for name, content := range map[string]string{
		"http image":   `[{"type":"image_url","image_url":{"url":"https://example.com/a.png"}}]`,
		"file id":      `[{"type":"file","file":{"file_id":"file-abc"}}]`,
		"bad base64":   `[{"type":"image_url","image_url":{"url":"data:image/png;base64,@@@"}}]`,
		"unknown part": `[{"type":"video_url","video_url":{"url":"x"}}]`,
		"empty audio":  `[{"type":"input_audio","input_audio":{}}]`,
	} {
		c, _, raw := do(t, srv, "POST", "/v1/chat/completions", key, `{"messages":[{"role":"user","content":`+content+`}]}`)
		if c != 400 {
			t.Errorf("%s: %d %s", name, c, raw)
		}
	}
	if _, _, raw := do(t, srv, "POST", "/v1/chat/completions", key, `{"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://example.com/a.png"}}]}]}`); !strings.Contains(raw, "does not download") {
		t.Errorf("the error must explain why URLs are refused: %s", raw)
	}
	if c, _, _ := do(t, srv, "POST", "/v1/chat/completions", key, `{"messages":[{"role":"user","content":"x"}],"tools":[{}]}`); c != 400 {
		t.Errorf("tool calling must still be refused: %d", c)
	}
	// the model list says what each model takes
	_, ml, _ := do(t, srv, "GET", "/v1/models", key, "")
	for _, d := range ml["data"].([]any) {
		if d.(map[string]any)["id"] == "vis-1" {
			caps := d.(map[string]any)["airouter"].(map[string]any)["capabilities"].([]any)
			if len(caps) != 3 {
				t.Fatalf("capabilities in /v1/models: %v", caps)
			}
			return
		}
	}
	t.Fatal("vis-1 not in /v1/models")
}

func TestHistoryEndpointsAndIsolation(t *testing.T) {
	srv, _, _ := histServer(t)
	alice, bob := mkTenant(t, srv, "alice"), mkTenant(t, srv, "bob")
	var ids []string
	for i := 0; i < 5; i++ {
		_, m, _ := do(t, srv, "POST", "/v1/generate", alice, fmt.Sprintf(`{"prompt":"alice question %d","conversation_id":"c%d"}`, i, i%2))
		ids = append(ids, m["id"].(string))
	}
	_, mb, _ := do(t, srv, "POST", "/v1/generate", bob, `{"prompt":"bob secret","conversation_id":"c0"}`)

	// list, filter, search, page
	c, m, _ := do(t, srv, "GET", "/v1/history?limit=2", alice, "")
	es := m["entries"].([]any)
	if c != 200 || len(es) != 2 || m["next_cursor"] == "" || m["saving"] != true || es[0].(map[string]any)["prompt"] != "alice question 4" {
		t.Fatalf("page 1: %d %v", c, m)
	}
	_, m2, _ := do(t, srv, "GET", "/v1/history?limit=10&cursor="+m["next_cursor"].(string), alice, "")
	if len(m2["entries"].([]any)) != 3 || m2["next_cursor"] != "" {
		t.Fatalf("page 2: %v", m2)
	}
	if _, m, _ := do(t, srv, "GET", "/v1/history?conversation_id=c0", alice, ""); len(m["entries"].([]any)) != 3 {
		t.Fatalf("conversation filter: %v", m)
	}
	if _, m, _ := do(t, srv, "GET", "/v1/history?q=QUESTION+3&kind=chat&status=ok&since=2020-01-01", alice, ""); len(m["entries"].([]any)) != 1 {
		t.Fatalf("search: %v", m)
	}
	for _, bad := range []string{"limit=0", "limit=x", "since=yesterday", "until=2026-13-45"} {
		if c, _, _ := do(t, srv, "GET", "/v1/history?"+bad, alice, ""); c != 400 {
			t.Errorf("%s: %d", bad, c)
		}
	}
	// bob sees only his own, and cannot read, delete or guess alice's
	if _, m, raw := do(t, srv, "GET", "/v1/history", bob, ""); len(m["entries"].([]any)) != 1 || strings.Contains(raw, "alice") {
		t.Fatalf("bob sees: %s", raw)
	}
	if c, _, _ := do(t, srv, "GET", "/v1/history/"+ids[0], bob, ""); c != 404 {
		t.Fatalf("bob read alice's entry: %d", c)
	}
	if c, _, _ := do(t, srv, "DELETE", "/v1/history/"+ids[0], bob, ""); c != 404 {
		t.Fatalf("bob deleted alice's entry: %d", c)
	}
	if c, _, _ := do(t, srv, "GET", "/v1/history", "", ""); c != 401 {
		t.Fatalf("no key: %d", c)
	}
	// conversations
	_, cv, _ := do(t, srv, "GET", "/v1/conversations", alice, "")
	if cs := cv["conversations"].([]any); len(cs) != 2 {
		t.Fatalf("conversations: %v", cv)
	}
	// delete: one, a conversation; an empty filter is refused
	if c, d, _ := do(t, srv, "DELETE", "/v1/history/"+ids[0], alice, ""); c != 200 || d["deleted"].(float64) != 1 {
		t.Fatalf("delete one: %d %v", c, d)
	}
	if c, _, _ := do(t, srv, "DELETE", "/v1/history/"+ids[0], alice, ""); c != 404 {
		t.Fatalf("delete twice: %d", c)
	}
	if c, _, raw := do(t, srv, "DELETE", "/v1/history", alice, ""); c != 400 {
		t.Fatalf("no filter must be refused: %d %s", c, raw)
	}
	if c, d, _ := do(t, srv, "DELETE", "/v1/history?conversation_id=c1", alice, ""); c != 200 || d["deleted"].(float64) != 2 {
		t.Fatalf("delete conversation: %d %v", c, d)
	}
	if c, d, _ := do(t, srv, "DELETE", "/v1/history?all=true", alice, ""); c != 200 || d["deleted"].(float64) != 2 {
		t.Fatalf("delete all: %d %v", c, d)
	}
	if c, _, _ := do(t, srv, "GET", "/v1/history/"+mb["id"].(string), bob, ""); c != 200 {
		t.Fatal("bob's entry must survive alice's deletes")
	}
	// purge by age is for the operator only
	if c, _, _ := do(t, srv, "POST", "/v1/history/purge", bob, `{"older_than_days":1}`); c != 401 {
		t.Fatalf("tenant purge: %d", c)
	}
	for body, want := range map[string]int{`{}`: 400, `{"older_than":"soon"}`: 400, `{"older_than_days":1}`: 200} {
		if c, _, raw := do(t, srv, "POST", "/v1/history/purge", "admin", body); c != want {
			t.Errorf("purge %s: %d %s", body, c, raw)
		}
	}
	if c, _, _ := do(t, srv, "GET", "/v1/history/"+mb["id"].(string), bob, ""); c != 200 {
		t.Fatal("a one-day purge must keep a minute-old entry")
	}
}

func TestHistoryOptOutsOverHTTP(t *testing.T) {
	srv, _, _ := histServer(t)
	key := mkTenant(t, srv, "acme")
	count := func() int {
		_, m, _ := do(t, srv, "GET", "/v1/history", key, "")
		return len(m["entries"].([]any))
	}
	// per request: body field and header
	do(t, srv, "POST", "/v1/generate", key, `{"prompt":"x","no_history":true}`)
	req, _ := http.NewRequest("POST", srv.URL+"/v1/generate", strings.NewReader(`{"prompt":"x"}`))
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("X-AIRouter-No-History", "1")
	resp, _ := http.DefaultClient.Do(req)
	resp.Body.Close()
	if count() != 0 {
		t.Fatalf("%d entries saved despite opt-outs", count())
	}
	// the tenant switches itself off, then on
	if c, m, raw := do(t, srv, "PATCH", "/v1/me", key, `{"history":false}`); c != 200 || m["tenant"].(map[string]any)["no_history"] != true {
		t.Fatalf("%d %s", c, raw)
	}
	do(t, srv, "POST", "/v1/generate", key, `{"prompt":"private"}`)
	if _, m, _ := do(t, srv, "GET", "/v1/history", key, ""); len(m["entries"].([]any)) != 0 || m["saving"] != false {
		t.Fatalf("tenant opt-out: %v", m)
	}
	// the operator can switch it back on for the tenant
	if c, _, _ := do(t, srv, "PATCH", "/v1/tenants/acme", "admin", `{"history":true}`); c != 200 {
		t.Fatal(c)
	}
	do(t, srv, "POST", "/v1/generate", key, `{"prompt":"public"}`)
	if count() != 1 {
		t.Fatalf("after switching back on: %d", count())
	}
}

func TestHistoryTurnsOverHTTP(t *testing.T) {
	srv, up, _ := histServer(t)
	key := mkTenant(t, srv, "acme")
	do(t, srv, "POST", "/v1/generate", key, `{"prompt":"My name is Ali.","conversation_id":"c1"}`)
	c, _, raw := do(t, srv, "POST", "/v1/generate", key, `{"prompt":"What is my name?","conversation_id":"c1","history_turns":3}`)
	if c != 200 {
		t.Fatalf("%d %s", c, raw)
	}
	up.mu.Lock()
	n := len(up.last["messages"].([]any))
	up.mu.Unlock()
	if n != 3 {
		t.Fatalf("the earlier turn must come back as context: %d messages", n)
	}
	if c, _, _ := do(t, srv, "POST", "/v1/generate", key, `{"prompt":"x","history_turns":3}`); c != 400 {
		t.Fatalf("history_turns without a conversation: %d", c)
	}
	// the conversation id may also come in a header
	req, _ := http.NewRequest("POST", srv.URL+"/v1/generate", strings.NewReader(`{"prompt":"again"}`))
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("X-Conversation-ID", "c-header")
	resp, _ := http.DefaultClient.Do(req)
	resp.Body.Close()
	if _, m, _ := do(t, srv, "GET", "/v1/history?conversation_id=c-header", key, ""); len(m["entries"].([]any)) != 1 {
		t.Fatalf("header conversation: %v", m)
	}
}

func TestTenantsManageCapabilitiesOfTheirOwnModelsOnly(t *testing.T) {
	srv, _, upURL := histServer(t)
	alice, bob := mkTenant(t, srv, "alice"), mkTenant(t, srv, "bob")
	c, m, raw := do(t, srv, "POST", "/v1/me/providers", alice, `{"preset":"openai","name":"mine","base_url":"`+upURL+`","api_key":"k","model":"my-vlm","caps":["vision"]}`)
	if c != 201 {
		t.Fatalf("%d %s", c, raw)
	}
	id := int(m["id"].(float64))
	if caps := m["caps"].([]any); len(caps) != 1 || caps[0] != "vision" || m["caps_source"] != "manual" {
		t.Fatalf("caps on add: %v %v", m["caps"], m["caps_source"])
	}
	path := fmt.Sprintf("/v1/me/providers/%d/caps", id)
	if c, _, raw := do(t, srv, "POST", path, alice, `{"caps":["vision","pdf"]}`); c != 200 {
		t.Fatalf("%d %s", c, raw)
	}
	if c, _, _ := do(t, srv, "POST", path, bob, `{"caps":[]}`); c != 404 {
		t.Fatalf("bob changed alice's model: %d", c)
	}
	if c, _, _ := do(t, srv, "POST", fmt.Sprintf("/v1/me/providers/%d/caps", 1), alice, `{"caps":["audio"]}`); c != 404 {
		t.Fatalf("alice changed a shared model: %d", c)
	}
	_, l, _ := do(t, srv, "GET", "/v1/me/providers", alice, "")
	got := l["own"].([]any)[0].(map[string]any)["caps"].([]any)
	if len(got) != 2 {
		t.Fatalf("own model caps: %v", got)
	}
	// discovery keeps what a person set by hand...
	if c, d, raw := do(t, srv, "POST", fmt.Sprintf("/v1/me/providers/%d/discover", id), alice, ``); c != 200 || d["caps_source"] != "manual" || len(d["caps"].([]any)) != 2 {
		t.Fatalf("discover must not overwrite manual caps: %d %s", c, raw)
	}
	// ...unless forced, and a provider that cannot report capabilities says so
	if c, _, raw := do(t, srv, "POST", fmt.Sprintf("/v1/me/providers/%d/discover?force=1", id), alice, ``); c != 400 || !strings.Contains(raw, "caps") {
		t.Fatalf("forced discover: %d %s", c, raw)
	}
}

func TestDecodeDataURI(t *testing.T) {
	enc := base64.StdEncoding.EncodeToString([]byte("hello?>"))
	for name, tc := range map[string]struct {
		in   string
		mime string
		data string
		bad  bool
	}{
		"base64":     {"data:image/png;base64," + enc, "image/png", "hello?>", false},
		"no padding": {"data:text/plain;base64," + strings.TrimRight(enc, "="), "text/plain", "hello?>", false},
		"url-safe":   {"data:text/plain;base64," + base64.URLEncoding.EncodeToString([]byte("hello?>")), "text/plain", "hello?>", false},
		"percent":    {"data:text/plain,hi%20there", "text/plain", "hi there", false},
		"no mime":    {"data:;base64," + enc, "", "hello?>", false},
		"http":       {"http://x/a.png", "", "", true},
		"no comma":   {"data:image/png;base64", "", "", true},
		"bad base64": {"data:image/png;base64,!!!", "", "", true},
		"bad escape": {"data:text/plain,%zz", "", "", true},
	} {
		mime, data, err := decodeDataURI(tc.in)
		if tc.bad != (err != nil) || (!tc.bad && (mime != tc.mime || string(data) != tc.data)) {
			t.Errorf("%s: got %q %q %v", name, mime, data, err)
		}
	}
}

func TestHistoryListIsAPreviewUnlessFull(t *testing.T) {
	srv, _, _ := histServer(t)
	key := mkTenant(t, srv, "acme")
	long := strings.Repeat("word ", 400)
	_, g, _ := do(t, srv, "POST", "/v1/generate", key, `{"prompt":"`+long+`"}`)
	_, m, _ := do(t, srv, "GET", "/v1/history", key, "")
	e := m["entries"].([]any)[0].(map[string]any)
	if m["preview"] != true || len([]rune(e["prompt"].(string))) > 502 || e["messages"] != nil {
		t.Fatalf("list must be a preview: %v", e)
	}
	_, m, _ = do(t, srv, "GET", "/v1/history?full=1", key, "")
	e = m["entries"].([]any)[0].(map[string]any)
	if m["preview"] != false || e["prompt"] != strings.TrimSpace(long) && e["prompt"] != long || e["messages"] == nil {
		t.Fatalf("full=1 must return everything: preview=%v", m["preview"])
	}
	_, one, _ := do(t, srv, "GET", "/v1/history/"+g["id"].(string), key, "")
	if one["prompt"] != long || one["messages"] == nil {
		t.Fatal("GET by id always returns the whole entry")
	}
}
