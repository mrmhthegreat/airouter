//go:build cgo

package store

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mrmhthegreat/airouter/v2/pkg/types"
)

func entry(id, tenant, conv, kind, provider, prompt, response string, at time.Time) types.HistoryEntry {
	return types.HistoryEntry{ID: id, TenantID: tenant, ConversationID: conv, Kind: kind, Provider: provider, Model: "m-" + provider,
		Status: "ok", Prompt: prompt, Response: response, CreatedAt: at,
		Messages:    []types.Message{{Role: "user", Content: prompt, Attachments: []types.Attachment{{Filename: "a.png"}}}},
		Attachments: []types.AttachmentResult{{Filename: "a.png", Kind: "image", Size: 3, SHA256: "abc", Handling: "native"}},
		Attempts:    []types.Attempt{{Provider: "x", Error: "boom", Status: 500, Kind: "transient"}},
		Metadata:    map[string]string{"k": "v"}}
}

func bothStores(t *testing.T) map[string]Store {
	return map[string]Store{"memory": NewMemoryStore(), "sql": openSQL(t, filepath.Join(t.TempDir(), "h.db"))}
}

func ids(es []types.HistoryEntry) string {
	var s []string
	for _, e := range es {
		s = append(s, e.ID)
	}
	return strings.Join(s, ",")
}

func TestHistoryStoresBehaveTheSame(t *testing.T) {
	base := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	for name, st := range bothStores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			put := func(e types.HistoryEntry) {
				if err := st.AddHistory(ctx, e); err != nil {
					t.Fatal(err)
				}
			}
			put(entry("a1", "alice", "c1", "chat", "groq", "first about Pakistan_100%", "reply one", base))
			put(entry("a2", "alice", "c1", "chat", "gemini", "second", "reply two", base.Add(time.Minute)))
			put(entry("a3", "alice", "", "speak", "eleven", "say this", "", base.Add(2*time.Minute)))
			put(entry("b1", "bob", "c1", "chat", "groq", "bob's secret", "bob reply", base.Add(3*time.Minute)))
			// three entries with the SAME timestamp: paging must not skip or repeat any
			for _, id := range []string{"t1", "t2", "t3"} {
				put(entry(id, "carol", "", "chat", "groq", "tie "+id, "r", base.Add(time.Hour)))
			}

			// every field survives the round trip, including the JSON part
			e, err := st.GetHistory(ctx, "alice", "a1")
			if err != nil || e == nil {
				t.Fatalf("get: %v %v", e, err)
			}
			if e.Prompt != "first about Pakistan_100%" || e.Response != "reply one" || e.Model != "m-groq" || e.Status != "ok" || !e.CreatedAt.Equal(base) ||
				len(e.Messages) != 1 || e.Messages[0].Attachments[0].Filename != "a.png" || len(e.Attachments) != 1 || e.Attachments[0].SHA256 != "abc" ||
				len(e.Attempts) != 1 || e.Attempts[0].Status != 500 || e.Metadata["k"] != "v" {
				t.Fatalf("round trip lost data: %+v", e)
			}
			// tenant scoping
			if x, _ := st.GetHistory(ctx, "bob", "a1"); x != nil {
				t.Fatal("bob read alice's entry")
			}
			if x, _ := st.GetHistory(ctx, "", "a1"); x == nil {
				t.Fatal("an empty tenant means any tenant")
			}
			if x, _ := st.GetHistory(ctx, "alice", "nope"); x != nil {
				t.Fatal("unknown id")
			}
			list := func(q types.HistoryQuery) string {
				es, _, err := st.ListHistory(ctx, q)
				if err != nil {
					t.Fatal(err)
				}
				return ids(es)
			}
			if got := list(types.HistoryQuery{TenantID: "alice"}); got != "a3,a2,a1" {
				t.Fatalf("newest first: %s", got)
			}
			for q, want := range map[string]string{
				"conv":     list(types.HistoryQuery{TenantID: "alice", ConversationID: "c1"}),
				"kind":     list(types.HistoryQuery{TenantID: "alice", Kind: "speak"}),
				"provider": list(types.HistoryQuery{TenantID: "alice", Provider: "gemini"}),
				"model":    list(types.HistoryQuery{TenantID: "alice", Model: "m-groq"}),
				"since":    list(types.HistoryQuery{TenantID: "alice", Since: base.Add(time.Minute)}),
				"until":    list(types.HistoryQuery{TenantID: "alice", Until: base.Add(time.Minute)}),
				"search":   list(types.HistoryQuery{TenantID: "alice", Search: "REPLY TWO"}),
				"pct":      list(types.HistoryQuery{TenantID: "alice", Search: "100%"}),
				"under":    list(types.HistoryQuery{TenantID: "alice", Search: "n_100"}),
				"wild":     list(types.HistoryQuery{TenantID: "alice", Search: "a%t"}),
				"status":   list(types.HistoryQuery{TenantID: "alice", Status: "error"}),
			} {
				exp := map[string]string{"conv": "a2,a1", "kind": "a3", "provider": "a2", "model": "a1", "since": "a3,a2", "until": "a1", "search": "a2", "pct": "a1", "under": "a1", "wild": "", "status": ""}[q]
				if want != exp {
					t.Errorf("%s: got %q want %q", q, want, exp)
				}
			}
			// paging through the tie
			var seen []string
			cur := ""
			for i := 0; i < 6; i++ {
				es, next, err := st.ListHistory(ctx, types.HistoryQuery{TenantID: "carol", Limit: 2, Cursor: cur})
				if err != nil {
					t.Fatal(err)
				}
				for _, x := range es {
					seen = append(seen, x.ID)
				}
				if next == "" {
					break
				}
				cur = next
			}
			if strings.Join(seen, ",") != "t3,t2,t1" {
				t.Fatalf("paging over equal timestamps: %v", seen)
			}
			if _, _, err := st.ListHistory(ctx, types.HistoryQuery{TenantID: "alice", Cursor: "garbage"}); err != nil {
				t.Fatalf("a bad cursor must be ignored, not crash: %v", err)
			}
			// conversations
			cs, err := st.ListConversations(ctx, "alice", 10)
			if err != nil || len(cs) != 1 || cs[0].ConversationID != "c1" || cs[0].Entries != 2 || cs[0].LastProvider != "gemini" ||
				!cs[0].FirstAt.Equal(base) || !cs[0].LastAt.Equal(base.Add(time.Minute)) {
				t.Fatalf("conversations: %+v %v", cs, err)
			}
			// delete is scoped to the tenant
			if n, _ := st.DeleteHistory(ctx, "bob", types.HistoryDelete{IDs: []string{"a1"}}); n != 0 {
				t.Fatal("bob deleted alice's entry")
			}
			if n, _ := st.DeleteHistory(ctx, "alice", types.HistoryDelete{IDs: []string{"a1"}}); n != 1 {
				t.Fatalf("delete by id: %d", n)
			}
			if n, _ := st.DeleteHistory(ctx, "alice", types.HistoryDelete{ConversationID: "c1"}); n != 1 {
				t.Fatalf("delete by conversation: %d", n)
			}
			if n, _ := st.DeleteHistory(ctx, "alice", types.HistoryDelete{Before: base.Add(time.Hour)}); n != 1 {
				t.Fatalf("delete before: %d", n)
			}
			if n, _ := st.DeleteHistory(ctx, "alice", types.HistoryDelete{}); n != 0 {
				t.Fatal("an empty filter deletes nothing")
			}
			if x, _ := st.GetHistory(ctx, "bob", "b1"); x == nil {
				t.Fatal("bob's entry must survive")
			}
			// purge by age, across tenants
			if n, _ := st.PurgeHistoryBefore(ctx, base.Add(30*time.Minute)); n != 1 { // b1 only; carol's are newer
				t.Fatalf("purge: %d", n)
			}
			if n, _ := st.DeleteHistory(ctx, "carol", types.HistoryDelete{All: true}); n != 3 {
				t.Fatalf("delete all: %d", n)
			}
			// many ids at once
			for i := 0; i < 30; i++ {
				put(entry(fmt.Sprintf("m%02d", i), "dave", "", "chat", "groq", "x", "y", base))
			}
			var all []string
			for i := 0; i < 30; i++ {
				all = append(all, fmt.Sprintf("m%02d", i))
			}
			if n, _ := st.DeleteHistory(ctx, "dave", types.HistoryDelete{IDs: all}); n != 30 {
				t.Fatalf("delete many: %d", n)
			}
		})
	}
}

func TestTenantHistoryFlagAndProviderCapsPersist(t *testing.T) {
	for name, st := range bothStores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			if err := st.CreateTenant(ctx, types.Tenant{ID: "acme", TZ: "UTC"}, "hash"); err != nil {
				t.Fatal(err)
			}
			if tn, _ := st.TenantByID(ctx, "acme"); tn.NoHistory {
				t.Fatal("history is on by default for a tenant")
			}
			if err := st.SetTenantHistory(ctx, "acme", true); err != nil {
				t.Fatal(err)
			}
			if tn, _ := st.TenantByID(ctx, "acme"); !tn.NoHistory {
				t.Fatal("opt-out lost")
			}
			if err := st.SetTenantHistory(ctx, "ghost", true); err == nil {
				t.Fatal("unknown tenant must fail")
			}
			p := &types.ProviderConfig{Name: "m", Kind: "openai", BaseURL: "http://x", Model: "m", Caps: []string{"pdf", "vision"}, CapsSource: types.CapsManual}
			if err := st.SaveProvider(ctx, p); err != nil {
				t.Fatal(err)
			}
			get := func() types.ProviderConfig {
				ps, _ := st.ListProviders(ctx)
				for _, x := range ps {
					if x.ID == p.ID {
						return x
					}
				}
				t.Fatal("provider missing")
				return types.ProviderConfig{}
			}
			if g := get(); strings.Join(g.Caps, ",") != "pdf,vision" || g.CapsSource != types.CapsManual {
				t.Fatalf("caps lost: %+v", g)
			}
			if err := st.SetProviderCaps(ctx, p.ID, nil, types.CapsDiscovered); err != nil {
				t.Fatal(err)
			}
			if g := get(); len(g.Caps) != 0 || g.CapsSource != types.CapsDiscovered {
				t.Fatalf("empty discovered caps: %+v", g)
			}
			if err := st.SetProviderCaps(ctx, 9999, nil, ""); err == nil {
				t.Fatal("unknown provider must fail")
			}
		})
	}
}

// Databases made before history and capabilities existed must open and keep working.
func TestOldDatabaseIsMigratedForHistoryAndCaps(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	db, err := sql.Open("sqlite3", "file:"+path+"?_busy_timeout=5000&_journal_mode=WAL")
	if err != nil {
		t.Fatal(err)
	}
	// the tenants and providers tables as they were before: no no_history, caps or caps_source
	_, err = db.Exec(`
CREATE TABLE tenants(id TEXT PRIMARY KEY, name TEXT NOT NULL DEFAULT '', api_key_hash TEXT NOT NULL DEFAULT '', tz TEXT NOT NULL DEFAULT 'UTC',
  daily_request_limit INTEGER NOT NULL DEFAULT 0, disabled INTEGER NOT NULL DEFAULT 0, created_at TEXT NOT NULL);
INSERT INTO tenants(id,name,api_key_hash,created_at) VALUES('legacy','Legacy','h','2026-01-01T00:00:00Z');`)
	if err != nil {
		t.Fatal(err)
	}
	st, err := NewSQLStore(db)
	if err != nil {
		t.Fatalf("an old database must open: %v", err)
	}
	ctx := context.Background()
	tn, err := st.TenantByID(ctx, "legacy")
	if err != nil || tn == nil || tn.NoHistory {
		t.Fatalf("legacy tenant: %+v %v", tn, err)
	}
	if err := st.SetTenantHistory(ctx, "legacy", true); err != nil {
		t.Fatal(err)
	}
	if err := st.AddHistory(ctx, entry("x", "legacy", "", "chat", "p", "q", "a", time.Now())); err != nil {
		t.Fatalf("history table missing after migration: %v", err)
	}
}

// Saving a model again (bootstrap -overwrite, an edit) must not wipe capabilities
// that a person set or that discovery found; an explicit setting still wins.
func TestResavingAProviderKeepsItsCapabilities(t *testing.T) {
	for name, st := range bothStores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			p := &types.ProviderConfig{Name: "m", Kind: "openai", BaseURL: "http://x", Model: "m", Caps: []string{"vision"}, CapsSource: types.CapsManual}
			if err := st.SaveProvider(ctx, p); err != nil {
				t.Fatal(err)
			}
			get := func() types.ProviderConfig {
				ps, _ := st.ListProviders(ctx)
				for _, x := range ps {
					if x.ID == p.ID {
						return x
					}
				}
				t.Fatal("missing")
				return types.ProviderConfig{}
			}
			// same model saved again with no capabilities specified (the catalog does this)
			again := &types.ProviderConfig{ID: p.ID, Name: "m", Kind: "openai", BaseURL: "http://x", Model: "m", Priority: 5}
			if err := st.SaveProvider(ctx, again); err != nil {
				t.Fatal(err)
			}
			if g := get(); g.Priority != 5 || len(g.Caps) != 1 || g.Caps[0] != "vision" || g.CapsSource != types.CapsManual {
				t.Fatalf("capabilities were wiped: %+v", g)
			}
			// an explicit change still applies, including "text only" set by hand
			if err := st.SaveProvider(ctx, &types.ProviderConfig{ID: p.ID, Name: "m", Kind: "openai", BaseURL: "http://x", Model: "m", Caps: []string{"pdf"}, CapsSource: types.CapsManual}); err != nil {
				t.Fatal(err)
			}
			if g := get(); len(g.Caps) != 1 || g.Caps[0] != "pdf" {
				t.Fatalf("explicit change lost: %+v", g)
			}
			if err := st.SaveProvider(ctx, &types.ProviderConfig{ID: p.ID, Name: "m", Kind: "openai", BaseURL: "http://x", Model: "m", CapsSource: types.CapsManual}); err != nil {
				t.Fatal(err)
			}
			if g := get(); len(g.Caps) != 0 || g.CapsSource != types.CapsManual {
				t.Fatalf("a manual 'text only' must be storable: %+v", g)
			}
		})
	}
}

// Every filter value reaches SQL as a bound parameter. Nothing a caller types can
// change the statement, which is why the dynamic WHERE clauses are safe (and why the
// two gosec G202 suppressions in history.go are justified).
func TestHistoryFiltersAreNotInjectable(t *testing.T) {
	payloads := []string{
		"'; DROP TABLE history; --",
		"x' OR '1'='1",
		`" OR ""="`,
		"1; DELETE FROM history WHERE 1=1; --",
		"%' UNION SELECT id,tenant_id,0,kind,'','','',0,'','','','','',0,0,0,'' FROM history WHERE tenant_id<>'mallory' --",
		"\\' OR 1=1 --",
	}
	base := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	for name, st := range bothStores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			for i, who := range []string{"alice", "bob", "mallory"} {
				if err := st.AddHistory(ctx, entry(fmt.Sprintf("e%d", i), who, "c1", "chat", "groq", "secret of "+who, "answer", base)); err != nil {
					t.Fatal(err)
				}
			}
			for _, p := range payloads {
				for field, q := range map[string]types.HistoryQuery{
					"tenant": {TenantID: p}, "kind": {TenantID: "mallory", Kind: p}, "provider": {TenantID: "mallory", Provider: p},
					"model": {TenantID: "mallory", Model: p}, "conversation": {TenantID: "mallory", ConversationID: p},
					"status": {TenantID: "mallory", Status: p}, "search": {TenantID: "mallory", Search: p}, "cursor": {TenantID: "mallory", Cursor: p},
				} {
					es, _, err := st.ListHistory(ctx, q)
					if err != nil {
						t.Fatalf("%s=%q: %v", field, p, err)
					}
					for _, e := range es {
						if e.TenantID != "mallory" && field != "tenant" {
							t.Fatalf("%s=%q leaked %s's entry", field, p, e.TenantID)
						}
						if field == "tenant" {
							t.Fatalf("a made-up tenant id %q matched %s", p, e.TenantID)
						}
					}
				}
				if n, err := st.DeleteHistory(ctx, "mallory", types.HistoryDelete{ConversationID: p, IDs: []string{p}}); err != nil || n != 0 {
					t.Fatalf("delete with payload %q removed %d (%v)", p, n, err)
				}
			}
			for _, who := range []string{"alice", "bob", "mallory"} {
				if es, _, _ := st.ListHistory(ctx, types.HistoryQuery{TenantID: who}); len(es) != 1 {
					t.Fatalf("%s lost or gained entries after the injection attempts: %d", who, len(es))
				}
			}
		})
	}
}
