package server

import (
	"strings"
	"testing"
)

func TestConversationTitleViewAndDelete(t *testing.T) {
	srv, _, _ := histServer(t)
	key := mkTenant(t, srv, "acme")
	other := mkTenant(t, srv, "other")
	for _, p := range []string{"first  question\nwith   spaces " + strings.Repeat("x", 100), "second question"} {
		if c, _, raw := do(t, srv, "POST", "/v1/generate", key, `{"prompt":`+jsonStr(p)+`,"conversation_id":"chat-1"}`); c != 200 {
			t.Fatalf("%d %s", c, raw)
		}
	}
	_, list, _ := do(t, srv, "GET", "/v1/conversations", key, "")
	cs := list["conversations"].([]any)
	if len(cs) != 1 {
		t.Fatalf("%v", cs)
	}
	title := cs[0].(map[string]any)["title"].(string)
	if !strings.HasPrefix(title, "first question with spaces xxx") || len([]rune(title)) > 81 {
		t.Fatalf("title %q", title)
	}
	// the single view: oldest first, whole text
	c, one, raw := do(t, srv, "GET", "/v1/conversations/chat-1", key, "")
	es, _ := one["entries"].([]any)
	if c != 200 || len(es) != 2 || es[0].(map[string]any)["prompt"].(string)[:5] != "first" || es[1].(map[string]any)["prompt"] != "second question" || one["title"] != title {
		t.Fatalf("%d %s", c, raw)
	}
	if len(es[0].(map[string]any)["prompt"].(string)) < 100 {
		t.Fatal("the view must carry whole prompts")
	}
	// another tenant cannot see or delete it
	if c, _, _ := do(t, srv, "GET", "/v1/conversations/chat-1", other, ""); c != 404 {
		t.Fatalf("other tenant got %d", c)
	}
	if c, _, _ := do(t, srv, "DELETE", "/v1/conversations/chat-1", other, ""); c != 404 {
		t.Fatalf("other tenant delete got %d", c)
	}
	if c, m, _ := do(t, srv, "DELETE", "/v1/conversations/chat-1", key, ""); c != 200 || m["deleted"].(float64) != 2 {
		t.Fatalf("delete %d %v", c, m)
	}
	if c, _, _ := do(t, srv, "GET", "/v1/conversations/chat-1", key, ""); c != 404 {
		t.Fatalf("after delete %d", c)
	}
}

func TestCatalogShowsWhatEachModelReads(t *testing.T) {
	srv, _, _ := histServer(t)
	key := mkTenant(t, srv, "acme")
	_, m, _ := do(t, srv, "GET", "/v1/me/catalog", key, "")
	withCaps := 0
	for _, x := range m["models"].([]any) {
		mm := x.(map[string]any)
		if caps, _ := mm["caps"].([]any); len(caps) > 0 {
			withCaps++
			if mm["caps_source"] == "" || mm["caps_source"] == nil {
				t.Fatalf("caps without a source: %v", mm)
			}
		}
	}
	if withCaps == 0 {
		t.Fatal("no catalog model is marked as reading images; the free pool has Gemini models")
	}
}

func jsonStr(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`)
	return `"` + r.Replace(s) + `"`
}
