package server

import (
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mrmhthegreat/airouter/v2/pkg/router"
	"github.com/mrmhthegreat/airouter/v2/pkg/store"
)

func TestCreateTenantValidationAndConflict(t *testing.T) {
	srv := httptest.NewServer(NewHandler(newTestRouter(t), "admin"))
	t.Cleanup(srv.Close)
	for _, bad := range []string{`{"id":"My App"}`, `{"id":"-x"}`, `{"id":"a/b"}`, `{"id":""}`, `{"id":"` + strings.Repeat("a", 70) + `"}`} {
		if c, _, b := do(t, srv, "POST", "/v1/tenants", "admin", bad); c != 400 || !strings.Contains(b, "tenant id") {
			t.Errorf("%s -> %d %s", bad, c, b)
		}
	}
	if c, m, b := do(t, srv, "POST", "/v1/tenants", "admin", `{"id":"My-App_1.x","daily_request_limit":"25"}`); c != 201 || m["tenant"].(map[string]any)["daily_request_limit"].(float64) != 25 {
		t.Fatalf("a text limit must work: %d %s", c, b)
	}
	c, _, b := do(t, srv, "POST", "/v1/tenants", "admin", `{"id":"My-App_1.x"}`)
	if c != 409 || strings.Contains(b, "UNIQUE") || !strings.Contains(b, "already exists") {
		t.Fatalf("duplicate: %d %s", c, b)
	}
	if c, _, _ := do(t, srv, "POST", "/v1/tenants", "admin", `{"id":"neg","daily_request_limit":-3}`); c != 400 {
		t.Fatalf("negative limit: %d", c)
	}
	if c, _, _ := do(t, srv, "POST", "/v1/tenants", "admin", `{"id":"x","daily_request_limit":"lots"}`); c != 400 {
		t.Fatalf("non-numeric limit: %d", c)
	}
}

func TestImportAcceptsListObjectAndExportFormat(t *testing.T) {
	srv := httptest.NewServer(NewHandler(newTestRouter(t), "admin"))
	t.Cleanup(srv.Close)
	k := tenantKey(t, srv, "ana")
	for name, body := range map[string]string{
		"export format": `{"providers":[{"preset":"groq","model":"openai/gpt-oss-20b","api_key":"k1"}]}`,
		"bare list":     `[{"preset":"groq","model":"openai/gpt-oss-120b","api_key":"k2"}]`,
		"one object":    `{"preset":"openrouter","model":"qwen/qwen3-coder:free","api_key":"k3"}`,
	} {
		c, m, b := do(t, srv, "POST", "/v1/me/import", k, body)
		if c != 200 || len(m["added"].([]any)) != 1 {
			t.Errorf("%s: %d %s", name, c, b)
		}
	}
	if c, _, b := do(t, srv, "POST", "/v1/me/import", k, `{"nothing":1}`); c != 400 || !strings.Contains(b, "expected") {
		t.Errorf("garbage: %d %s", c, b)
	}
	if got := len(ownIDs(t, srv, k)); got != 3 {
		t.Errorf("own models: %d", got)
	}
}

func TestAdminAddsSharedModelsWithAPastedKey(t *testing.T) {
	srv := httptest.NewServer(NewHandler(newTestRouter(t), "admin"))
	t.Cleanup(srv.Close)
	if c, _, b := do(t, srv, "POST", "/v1/providers/catalog", "admin", `{"preset":"groq","models":["openai/gpt-oss-20b"]}`); c != 400 || !strings.Contains(b, "API key") {
		t.Fatalf("no key: %d %s", c, b)
	}
	c, m, b := do(t, srv, "POST", "/v1/providers/catalog", "admin", `{"preset":"groq","api_key":"gsk_x","models":["openai/gpt-oss-20b","nope/model"]}`)
	if c != 200 || len(m["added"].([]any)) != 1 || len(m["skipped"].([]any)) != 1 {
		t.Fatalf("add: %d %s", c, b)
	}
	// every tenant sees it as shared
	bob := tenantKey(t, srv, "bob")
	_, mm, _ := do(t, srv, "GET", "/v1/me/providers", bob, "")
	if len(mm["shared"].([]any)) != 1 || len(mm["own"].([]any)) != 0 {
		t.Fatalf("shared pool: %v", mm)
	}
	// adding it again is skipped with a reason, not an error
	if _, m, _ = do(t, srv, "POST", "/v1/providers/catalog", "admin", `{"preset":"groq","api_key":"gsk_x","models":["openai/gpt-oss-20b"]}`); len(m["added"].([]any)) != 0 || !strings.Contains(fmt.Sprint(m["skipped"]), "already") {
		t.Fatalf("again: %v", m)
	}
	// admin limits keep the stored key
	_, list, _ := do(t, srv, "GET", "/v1/providers", "admin", "")
	_ = list
	c, _, b = do(t, srv, "GET", "/v1/providers", "admin", "")
	if c != 200 || !strings.Contains(b, `"has_key": true`) {
		t.Fatalf("providers: %d %s", c, b)
	}
	if c, _, b := do(t, srv, "POST", "/v1/providers/1/limits", "admin", `{"rpm":7,"rpd":70}`); c != 200 {
		t.Fatalf("limits: %d %s", c, b)
	}
	_, _, b = do(t, srv, "GET", "/v1/providers", "admin", "")
	if !strings.Contains(b, `"rpm": 7`) || !strings.Contains(b, `"has_key": true`) {
		t.Fatalf("limits must apply and keep the key: %s", b)
	}
	if c, _, _ := do(t, srv, "POST", "/v1/providers/99/limits", "admin", `{"rpm":1}`); c != 404 {
		t.Fatalf("unknown id: %d", c)
	}
}

func TestAdminSaveProviderKeepsKeyAndNamesItself(t *testing.T) {
	srv := httptest.NewServer(NewHandler(newTestRouter(t), "admin"))
	t.Cleanup(srv.Close)
	c, m, b := do(t, srv, "POST", "/v1/providers", "admin", `{"kind":"openai","base_url":"https://example.test/v1","model":"m1","api_key":"secret"}`)
	if c != 201 || m["name"] != "custom-m1" {
		t.Fatalf("auto name: %d %s", c, b)
	}
	if c, _, b := do(t, srv, "POST", "/v1/providers", "admin", `{"kind":"openai","base_url":"https://example.test/v1","model":"m1","api_key":"secret"}`); c != 409 || !strings.Contains(b, "already exists") {
		t.Fatalf("duplicate: %d %s", c, b)
	}
	// an update that leaves the key out must not wipe it
	if c, _, b := do(t, srv, "POST", "/v1/providers", "admin", `{"id":1,"name":"custom-m1","kind":"openai","base_url":"https://example.test/v1","model":"m1","rpm":3}`); c != 201 {
		t.Fatalf("update: %d %s", c, b)
	}
	if _, _, b := do(t, srv, "GET", "/v1/providers", "admin", ""); !strings.Contains(b, `"has_key": true`) {
		t.Fatalf("the key was wiped: %s", b)
	}
}

func TestConversationSummarizeAndFork(t *testing.T) {
	up := fakeProvider(t, "an answer")
	r, err := router.New(router.Options{Store: store.NewMemoryStore(), MaxWait: 50 * time.Millisecond, History: router.HistoryOptions{Enabled: true}})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(NewHandler(r, "admin"))
	t.Cleanup(srv.Close)
	if c, _, b := do(t, srv, "POST", "/v1/providers", "admin", `{"kind":"openai","name":"p","base_url":"`+up.URL+`","api_key":"k","model":"m"}`); c != 201 {
		t.Fatalf("provider: %d %s", c, b)
	}
	k := tenantKey(t, srv, "ann")
	if c, _, _ := do(t, srv, "POST", "/v1/conversations/none/summarize", k, ``); c != 404 {
		t.Fatalf("nothing to summarize: %d", c)
	}
	for _, p := range []string{"one", "two", "three"} {
		if c, _, b := do(t, srv, "POST", "/v1/chat/completions", k, `{"messages":[{"role":"user","content":"`+p+`"}],"conversation_id":"old"}`); c != 200 {
			t.Fatalf("chat: %d %s", c, b)
		}
	}
	// a chat in summary mode reports what it sent
	c, m, b := do(t, srv, "POST", "/v1/chat/completions", k, `{"messages":[{"role":"user","content":"four"}],"conversation_id":"old","context_mode":"summary","history_turns":2}`)
	ctxInfo, _ := m["airouter"].(map[string]any)["context"].(map[string]any)
	if c != 200 || ctxInfo["mode"] != "summary" || ctxInfo["turns_sent"].(float64) != 3 {
		t.Fatalf("context info: %d %s", c, b)
	}
	if c, _, b := do(t, srv, "POST", "/v1/chat/completions", k, `{"messages":[{"role":"user","content":"x"}],"conversation_id":"old","context_mode":"bogus","history_turns":2}`); c != 400 {
		t.Fatalf("bad mode: %d %s", c, b)
	}
	c, m, b = do(t, srv, "POST", "/v1/conversations/old/fork", k, `{"new_id":"fresh"}`)
	if c != 200 || m["conversation_id"] != "fresh" || m["summary"].(map[string]any)["turns"].(float64) != 4 {
		t.Fatalf("fork: %d %s", c, b)
	}
	if _, m, _ = do(t, srv, "GET", "/v1/conversations/fresh/summary", k, ""); m["summary"] == nil {
		t.Fatal("the new conversation must start from the summary")
	}
	if _, m, _ = do(t, srv, "GET", "/v1/conversations/old", k, ""); m["summary"] == nil {
		t.Fatal("the old conversation keeps its summary")
	}
	// another tenant cannot see it
	other := tenantKey(t, srv, "zed")
	if _, m, _ = do(t, srv, "GET", "/v1/conversations/fresh/summary", other, ""); m["summary"] != nil {
		t.Fatalf("summaries are private to a tenant: %v", m)
	}
}
