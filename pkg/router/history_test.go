package router

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mrmhthegreat/airouter/v2/pkg/store"
	"github.com/mrmhthegreat/airouter/v2/pkg/types"
)

// histRouter is a router with history on and a controllable clock.
func histRouter(t *testing.T, o HistoryOptions) (*Router, *histClock) {
	clk := &histClock{t: time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)}
	o.Enabled = true
	r, err := New(Options{Store: store.NewMemoryStore(), History: o, Now: clk.now, MaxWait: 50 * time.Millisecond,
		TenantPolicy: TenantPolicy{AllowCustomBaseURL: true}})
	if err != nil {
		t.Fatal(err)
	}
	return r, clk
}

type histClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *histClock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *histClock) advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func listAll(t *testing.T, r *Router, q types.HistoryQuery) []types.HistoryEntry {
	t.Helper()
	q.Limit = 200
	es, _, err := r.ListHistory(context.Background(), q)
	if err != nil {
		t.Fatal(err)
	}
	return es
}

func TestHistoryIsOffUnlessTurnedOn(t *testing.T) {
	r := newRouter(t, nil) // library default: off
	add(t, r, "p", newCapture(t, 200, okReply).URL, 1, 0, nil)
	resp, err := r.Generate(context.Background(), types.Request{Prompt: "hi"})
	if err != nil || resp.ID != "" || len(listAll(t, r, types.HistoryQuery{})) != 0 {
		t.Fatalf("nothing may be saved by default: %v %+v", err, resp)
	}
}

func TestHistorySavesPromptResponseProviderAndModel(t *testing.T) {
	r, _ := histRouter(t, HistoryOptions{})
	add(t, r, "groq-x", newCapture(t, 200, okReply).URL, 1, 0, func(p *types.ProviderConfig) { p.Model = "model-7" })
	resp, err := r.Generate(context.Background(), types.Request{System: "Be brief.", Prompt: "Say hi", ConversationID: "c1",
		Metadata: map[string]string{"user": "u-42", "screen": "chat"}})
	if err != nil || resp.ID == "" {
		t.Fatalf("%v %+v", err, resp)
	}
	e, err := r.GetHistory(context.Background(), "", resp.ID)
	if err != nil {
		t.Fatal(err)
	}
	if e.Kind != types.HistoryChat || e.Status != "ok" || e.Provider != "groq-x" || e.Model != "model-7" || e.Prompt != "Say hi" ||
		e.System != "Be brief." || e.Response != "seen it" || e.Tokens != 7 || e.ConversationID != "c1" || e.TenantID != types.DefaultTenantID ||
		e.Metadata["user"] != "u-42" || e.CreatedAt.IsZero() || e.LatencyMS < 0 {
		t.Fatalf("entry: %+v", e)
	}
	if len(e.Messages) != 1 || e.Messages[0].Role != "user" || e.Messages[0].Content != "Say hi" {
		t.Fatalf("messages: %+v", e.Messages)
	}
}

func TestHistorySavesFailuresWithTheirAttempts(t *testing.T) {
	r, _ := histRouter(t, HistoryOptions{})
	add(t, r, "broken", newCapture(t, 500, "boom").URL, 1, 0, nil)
	_, err := r.Generate(context.Background(), types.Request{Prompt: "will fail"})
	if err == nil {
		t.Fatal("expected failure")
	}
	es := listAll(t, r, types.HistoryQuery{})
	if len(es) != 1 || es[0].Status != "error" || es[0].Error == "" || es[0].Prompt != "will fail" || es[0].Response != "" {
		t.Fatalf("%+v", es)
	}
	if len(es[0].Attempts) != 1 || es[0].Attempts[0].Provider != "broken" || es[0].Attempts[0].Status != 500 {
		t.Fatalf("attempts: %+v", es[0].Attempts)
	}
	if got, _, _ := r.ListHistory(context.Background(), types.HistoryQuery{Status: "ok"}); len(got) != 0 {
		t.Fatal("status filter")
	}
}

// Attached files are never stored: only name, type, size and a fingerprint.
func TestHistoryNeverStoresAttachmentBytes(t *testing.T) {
	r, _ := histRouter(t, HistoryOptions{})
	add(t, r, "eyes", newCapture(t, 200, okReply).URL, 1, 0, vision)
	img := pngBytes(t)
	resp, err := r.Generate(context.Background(), types.Request{Prompt: "look", Attachments: []types.Attachment{{Filename: "photo.png", Data: img}}})
	if err != nil {
		t.Fatal(err)
	}
	e, _ := r.GetHistory(context.Background(), "", resp.ID)
	raw, _ := json.Marshal(e)
	if strings.Contains(string(raw), b64(img)) || strings.Contains(string(raw), `"data"`) {
		t.Fatalf("attachment bytes were saved: %s", raw)
	}
	if len(e.Attachments) != 1 || e.Attachments[0].Filename != "photo.png" || e.Attachments[0].Handling != types.HandledNative ||
		e.Attachments[0].Size != len(img) || len(e.Attachments[0].SHA256) != 64 {
		t.Fatalf("attachment metadata: %+v", e.Attachments)
	}
	if len(e.Messages[0].Attachments) != 1 || e.Messages[0].Attachments[0].Filename != "photo.png" || len(e.Messages[0].Attachments[0].Data) != 0 {
		t.Fatalf("message attachments: %+v", e.Messages[0].Attachments)
	}
	// a failed request keeps the metadata too
	r2, _ := histRouter(t, HistoryOptions{})
	add(t, r2, "text-only", newCapture(t, 200, okReply).URL, 1, 0, nil)
	if _, err := r2.Generate(context.Background(), types.Request{Prompt: "look", Attachments: []types.Attachment{{Filename: "p.png", Data: img}}}); err == nil {
		t.Fatal("no model can see")
	}
	if es := listAll(t, r2, types.HistoryQuery{}); len(es) != 1 || len(es[0].Attachments) != 1 || es[0].Attachments[0].Handling != types.HandledSkipped {
		t.Fatalf("%+v", es)
	}
}

func TestHistoryIsPrivatePerTenant(t *testing.T) {
	r, _ := histRouter(t, HistoryOptions{})
	add(t, r, "p", newCapture(t, 200, okReply).URL, 1, 0, nil)
	ctx := context.Background()
	for _, id := range []string{"alice", "bob"} {
		if _, _, err := r.CreateTenant(ctx, types.Tenant{ID: id}); err != nil {
			t.Fatal(err)
		}
	}
	a, _ := r.Generate(ctx, types.Request{TenantID: "alice", Prompt: "alice secret", ConversationID: "shared-name"})
	b, _ := r.Generate(ctx, types.Request{TenantID: "bob", Prompt: "bob secret", ConversationID: "shared-name"})
	if got := listAll(t, r, types.HistoryQuery{TenantID: "bob"}); len(got) != 1 || got[0].Prompt != "bob secret" {
		t.Fatalf("bob sees %+v", got)
	}
	if _, err := r.GetHistory(ctx, "bob", a.ID); !errors.Is(err, types.ErrNotFound) {
		t.Fatalf("bob read alice's entry: %v", err)
	}
	if n, err := r.DeleteHistory(ctx, "bob", types.HistoryDelete{IDs: []string{a.ID}}); err != nil || n != 0 {
		t.Fatalf("bob deleted alice's entry: %d %v", n, err)
	}
	if n, _ := r.DeleteHistory(ctx, "bob", types.HistoryDelete{ConversationID: "shared-name"}); n != 1 {
		t.Fatalf("a conversation id is scoped to the tenant: deleted %d", n)
	}
	if _, err := r.GetHistory(ctx, "alice", a.ID); err != nil {
		t.Fatalf("alice's entry must survive: %v", err)
	}
	if _, err := r.GetHistory(ctx, "bob", b.ID); !errors.Is(err, types.ErrNotFound) {
		t.Fatal("bob's own entry should be gone")
	}
	if cs, _ := r.Conversations(ctx, "alice", 10); len(cs) != 1 || cs[0].Entries != 1 {
		t.Fatalf("conversations: %+v", cs)
	}
}

func TestHistoryOptOuts(t *testing.T) {
	r, _ := histRouter(t, HistoryOptions{})
	add(t, r, "p", newCapture(t, 200, okReply).URL, 1, 0, nil)
	ctx := context.Background()
	if _, _, err := r.CreateTenant(ctx, types.Tenant{ID: "acme"}); err != nil {
		t.Fatal(err)
	}
	if resp, err := r.Generate(ctx, types.Request{TenantID: "acme", Prompt: "x", NoHistory: true}); err != nil || resp.ID != "" {
		t.Fatalf("per-request opt-out: %v %+v", err, resp)
	}
	if err := r.SetTenantHistory(ctx, "acme", false); err != nil {
		t.Fatal(err)
	}
	if resp, err := r.Generate(ctx, types.Request{TenantID: "acme", Prompt: "x"}); err != nil || resp.ID != "" {
		t.Fatalf("tenant opt-out: %v %+v", err, resp)
	}
	if n := len(listAll(t, r, types.HistoryQuery{TenantID: "acme"})); n != 0 {
		t.Fatalf("%d entries saved despite opt-outs", n)
	}
	if err := r.SetTenantHistory(ctx, "acme", true); err != nil {
		t.Fatal(err)
	}
	if resp, _ := r.Generate(ctx, types.Request{TenantID: "acme", Prompt: "x"}); resp.ID == "" {
		t.Fatal("turned back on, it must save again")
	}
}

func TestHistoryFiltersSearchAndPaging(t *testing.T) {
	r, clk := histRouter(t, HistoryOptions{})
	a, b := newCapture(t, 200, okReply), newCapture(t, 200, okReply)
	add(t, r, "alpha", a.URL, 1, 0, func(p *types.ProviderConfig) { p.Model = "m-a" })
	add(t, r, "beta", b.URL, 2, 0, func(p *types.ProviderConfig) { p.Model = "m-b" })
	ctx := context.Background()
	for i := 0; i < 5; i++ {
		clk.advance(time.Minute)
		conv := "even"
		if i%2 == 1 {
			conv = "odd"
		}
		req := types.Request{Prompt: fmt.Sprintf("question number %d about Pakistan_100%%", i), ConversationID: conv}
		if i == 4 {
			req.Provider = "beta"
		}
		if _, err := r.Generate(ctx, req); err != nil {
			t.Fatal(err)
		}
	}
	if got := listAll(t, r, types.HistoryQuery{}); len(got) != 5 || got[0].Prompt != "question number 4 about Pakistan_100%" {
		t.Fatalf("newest first: %d %q", len(got), got[0].Prompt)
	}
	for name, tc := range map[string]struct {
		q    types.HistoryQuery
		want int
	}{
		"conversation": {types.HistoryQuery{ConversationID: "even"}, 3},
		"provider":     {types.HistoryQuery{Provider: "beta"}, 1},
		"model":        {types.HistoryQuery{Model: "m-a"}, 4},
		"kind":         {types.HistoryQuery{Kind: types.HistoryChat}, 5},
		"other kind":   {types.HistoryQuery{Kind: types.HistorySpeak}, 0},
		"search":       {types.HistoryQuery{Search: "NUMBER 3"}, 1},
		"search %":     {types.HistoryQuery{Search: "100%"}, 5}, // % and _ are plain characters, not wildcards
		"search _":     {types.HistoryQuery{Search: "n_100"}, 5},
		"no wildcard":  {types.HistoryQuery{Search: "number _ about"}, 0},
		"since":        {types.HistoryQuery{Since: clk.now().Add(-150 * time.Second)}, 3},
		"until":        {types.HistoryQuery{Until: clk.now().Add(-150 * time.Second)}, 2},
	} {
		if got := listAll(t, r, tc.q); len(got) != tc.want {
			t.Errorf("%s: got %d want %d", name, len(got), tc.want)
		}
	}
	// paging: 2 + 2 + 1, no repeats, no gaps
	var seen []string
	cursor := ""
	for page := 0; page < 5; page++ {
		es, next, err := r.ListHistory(ctx, types.HistoryQuery{Limit: 2, Cursor: cursor})
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range es {
			seen = append(seen, e.ID)
		}
		if next == "" {
			break
		}
		cursor = next
	}
	uniq := map[string]bool{}
	for _, id := range seen {
		uniq[id] = true
	}
	if len(seen) != 5 || len(uniq) != 5 {
		t.Fatalf("paging returned %d entries (%d unique)", len(seen), len(uniq))
	}
}

// Earlier turns of a conversation come back as context, in order, and the saved
// entry of the new request keeps only what the caller sent.
func TestHistoryTurnsBringBackTheConversation(t *testing.T) {
	srv := newCapture(t, 200, okReply)
	r, _ := histRouter(t, HistoryOptions{})
	add(t, r, "p", srv.URL, 1, 0, nil)
	ctx := context.Background()
	for _, p := range []string{"My name is Ali.", "I live in Abbottabad."} {
		if _, err := r.Generate(ctx, types.Request{Prompt: p, ConversationID: "c1"}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := r.Generate(ctx, types.Request{Prompt: "Other conversation.", ConversationID: "c2"}); err != nil {
		t.Fatal(err)
	}
	resp, err := r.Generate(ctx, types.Request{System: "Be brief.", Prompt: "Where do I live?", ConversationID: "c1", HistoryTurns: 5})
	if err != nil {
		t.Fatal(err)
	}
	srv.mu.Lock()
	msgs := srv.last["messages"].([]any)
	srv.mu.Unlock()
	var got []string
	for _, m := range msgs {
		mm := m.(map[string]any)
		got = append(got, mm["role"].(string)+":"+mm["content"].(string))
	}
	want := "system:Be brief.|user:My name is Ali.|assistant:seen it|user:I live in Abbottabad.|assistant:seen it|user:Where do I live?"
	if strings.Join(got, "|") != want {
		t.Fatalf("context sent to the model:\n got  %v\n want %s", got, want)
	}
	e, _ := r.GetHistory(ctx, "", resp.ID)
	if len(e.Messages) != 1 || e.Messages[0].Content != "Where do I live?" {
		t.Fatalf("the saved entry must hold only the new message: %+v", e.Messages)
	}
	// limited to the last N turns
	srv.mu.Lock()
	srv.last = nil
	srv.mu.Unlock()
	if _, err := r.Generate(ctx, types.Request{Prompt: "again", ConversationID: "c1", HistoryTurns: 1}); err != nil {
		t.Fatal(err)
	}
	if n := len(srv.last["messages"].([]any)); n != 3 { // 1 earlier turn (2 messages) + the new one
		t.Fatalf("history_turns=1 sent %d messages", n)
	}
	// mistakes are reported, not ignored
	for name, req := range map[string]types.Request{
		"no conversation": {Prompt: "x", HistoryTurns: 3},
		"too many":        {Prompt: "x", ConversationID: "c1", HistoryTurns: 999},
		"negative":        {Prompt: "x", ConversationID: "c1", HistoryTurns: -1},
	} {
		if _, err := r.Generate(ctx, req); !errors.Is(err, types.ErrBadRequest) {
			t.Errorf("%s: %v", name, err)
		}
	}
	off := newRouter(t, nil)
	add(t, off, "p", srv.URL, 1, 0, nil)
	if _, err := off.Generate(ctx, types.Request{Prompt: "x", ConversationID: "c", HistoryTurns: 2}); !errors.Is(err, types.ErrBadRequest) {
		t.Errorf("history off: %v", err)
	}
}

func TestHistoryTruncationKeepsValidUTF8(t *testing.T) {
	r, _ := histRouter(t, HistoryOptions{MaxBodyBytes: 20})
	add(t, r, "p", newCapture(t, 200, `{"choices":[{"message":{"content":"`+strings.Repeat("é", 50)+`"}}],"usage":{"total_tokens":1}}`).URL, 1, 0, nil)
	resp, err := r.Generate(context.Background(), types.Request{Prompt: strings.Repeat("ß", 40)})
	if err != nil || len(resp.Text) < 90 {
		t.Fatalf("the caller must still get the full answer: %v", err)
	}
	e, _ := r.GetHistory(context.Background(), "", resp.ID)
	if !e.Truncated || len(e.Response) > 20 || len(e.Prompt) > 20 || !jsonValid(e.Response+e.Prompt) {
		t.Fatalf("truncation: %+v", e)
	}
}

func jsonValid(s string) bool { b, _ := json.Marshal(s); return !strings.Contains(string(b), `\ufffd`) }

func TestHistoryRetentionAndPurge(t *testing.T) {
	r, clk := histRouter(t, HistoryOptions{Retention: 48 * time.Hour})
	add(t, r, "p", newCapture(t, 200, okReply).URL, 1, 0, nil)
	ctx := context.Background()
	if _, err := r.Generate(ctx, types.Request{Prompt: "old"}); err != nil {
		t.Fatal(err)
	}
	clk.advance(30 * time.Hour)
	if _, err := r.Generate(ctx, types.Request{Prompt: "middle"}); err != nil {
		t.Fatal(err)
	}
	clk.advance(30 * time.Hour) // "old" is now 60h old, past retention; the purge runs when a new entry is saved
	if _, err := r.Generate(ctx, types.Request{Prompt: "new"}); err != nil {
		t.Fatal(err)
	}
	var prompts []string
	for _, e := range listAll(t, r, types.HistoryQuery{}) {
		prompts = append(prompts, e.Prompt)
	}
	if strings.Join(prompts, ",") != "new,middle" {
		t.Fatalf("retention left %v", prompts)
	}
	clk.advance(24 * time.Hour)
	if n, err := r.PurgeHistory(ctx, 36*time.Hour); err != nil || n != 1 { // "middle" is 54h old, "new" 24h
		t.Fatalf("manual purge removed %d (%v)", n, err)
	}
	if _, err := r.PurgeHistory(ctx, 0); !errors.Is(err, types.ErrBadRequest) {
		t.Fatalf("purge with no age: %v", err)
	}
}

func TestHistoryDeleteNeverWipesByAccident(t *testing.T) {
	r, _ := histRouter(t, HistoryOptions{})
	add(t, r, "p", newCapture(t, 200, okReply).URL, 1, 0, nil)
	ctx := context.Background()
	var ids []string
	for i := 0; i < 3; i++ {
		resp, _ := r.Generate(ctx, types.Request{Prompt: "x", ConversationID: "c"})
		ids = append(ids, resp.ID)
	}
	if _, err := r.DeleteHistory(ctx, "", types.HistoryDelete{}); !errors.Is(err, types.ErrBadRequest) {
		t.Fatalf("an empty filter must be refused: %v", err)
	}
	if n, _ := r.DeleteHistory(ctx, "", types.HistoryDelete{IDs: ids[:1]}); n != 1 {
		t.Fatalf("by id: %d", n)
	}
	if n, _ := r.DeleteHistory(ctx, "", types.HistoryDelete{ConversationID: "c"}); n != 2 {
		t.Fatalf("by conversation: %d", n)
	}
	r.Generate(ctx, types.Request{Prompt: "y"})
	if n, _ := r.DeleteHistory(ctx, "", types.HistoryDelete{All: true}); n != 1 {
		t.Fatalf("all: %d", n)
	}
}

func TestHistoryCoversSpeechTranscriptionAndEmbeddings(t *testing.T) {
	r, _ := histRouter(t, HistoryOptions{})
	tts, _ := fakeTTSProviderOpenAI(t, pcmToWAV(rawPCM(100), 24000, 1, 16))
	add(t, r, "tts", tts.URL, 1, 0, func(p *types.ProviderConfig) { p.Category = types.CategoryTTS })
	stt, _ := fakeSTTProvider(t, "hello world")
	add(t, r, "stt", stt.URL, 1, 0, func(p *types.ProviderConfig) { p.Category = types.CategorySTT })
	emb := newDimServer(t, 3, 200)
	add(t, r, "emb", emb.URL, 1, 0, embedMod)
	ctx := context.Background()
	sp, err := r.Speak(ctx, types.SpeakRequest{Text: "say this", Voice: "tara"})
	if err != nil || sp.ID == "" {
		t.Fatalf("speak: %v", err)
	}
	tr, err := r.Transcribe(ctx, types.TranscribeRequest{Audio: []byte("audio-bytes"), Filename: "a.wav"})
	if err != nil || tr.ID == "" {
		t.Fatalf("transcribe: %v", err)
	}
	em, err := r.Embed(ctx, types.EmbedRequest{Texts: []string{"secret chunk one", "secret chunk two"}})
	if err != nil || em.ID == "" {
		t.Fatalf("embed: %v", err)
	}
	se, _ := r.GetHistory(ctx, "", sp.ID)
	te, _ := r.GetHistory(ctx, "", tr.ID)
	ee, _ := r.GetHistory(ctx, "", em.ID)
	if se.Kind != types.HistorySpeak || se.Prompt != "say this" || se.Metadata["audio_bytes"] == "" || se.Response != "" {
		t.Fatalf("speak entry: %+v", se)
	}
	if te.Kind != types.HistoryTranscribe || te.Response != "hello world" || !strings.Contains(te.Prompt, "a.wav") {
		t.Fatalf("transcribe entry: %+v", te)
	}
	if ee.Kind != types.HistoryEmbed || strings.Contains(ee.Prompt, "secret") || ee.Metadata["dimensions"] != "3" || !strings.Contains(ee.Prompt, "2 texts") {
		t.Fatalf("embed entry must hold counts only: %+v", ee)
	}
	if raw, _ := json.Marshal([]*types.HistoryEntry{se, te, ee}); strings.Contains(string(raw), "secret chunk") {
		t.Fatal("embedding inputs were saved")
	}
}

// failingStore makes saving history fail.
type failingStore struct{ store.Store }

func (failingStore) AddHistory(context.Context, types.HistoryEntry) error {
	return errors.New("disk full")
}

func TestAFailingHistoryStoreNeverBreaksARequest(t *testing.T) {
	var logged []string
	r, err := New(Options{Store: failingStore{store.NewMemoryStore()}, History: HistoryOptions{Enabled: true},
		Logf: func(f string, a ...any) { logged = append(logged, fmt.Sprintf(f, a...)) }})
	if err != nil {
		t.Fatal(err)
	}
	add(t, r, "p", newCapture(t, 200, okReply).URL, 1, 0, nil)
	resp, err := r.Generate(context.Background(), types.Request{Prompt: "hi"})
	if err != nil || resp.Text != "seen it" || resp.ID != "" {
		t.Fatalf("the answer must still be returned: %v %+v", err, resp)
	}
	if len(logged) == 0 || !strings.Contains(logged[0], "disk full") {
		t.Fatalf("the failure must be logged: %v", logged)
	}
}

// With a clock that does not move (or a coarse one), saved entries must still come
// back in the order they happened: newest first in lists, oldest first in replayed context.
func TestHistoryKeepsOrderWhenTheClockDoesNotMove(t *testing.T) {
	r, _ := histRouter(t, HistoryOptions{}) // histClock never advances here
	add(t, r, "p", newCapture(t, 200, okReply).URL, 1, 0, nil)
	ctx := context.Background()
	var ids []string
	for i := 0; i < 30; i++ {
		resp, err := r.Generate(ctx, types.Request{Prompt: fmt.Sprintf("turn %02d", i), ConversationID: "c"})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, resp.ID)
	}
	for i := 1; i < len(ids); i++ {
		if ids[i] <= ids[i-1] {
			t.Fatalf("ids must increase: %s then %s", ids[i-1], ids[i])
		}
	}
	es := listAll(t, r, types.HistoryQuery{ConversationID: "c"})
	for i, e := range es { // newest first
		if want := fmt.Sprintf("turn %02d", 29-i); e.Prompt != want {
			t.Fatalf("position %d is %q, want %q", i, e.Prompt, want)
		}
	}
	// a page boundary in the middle of identical timestamps loses nothing
	var seen []string
	cursor := ""
	for {
		page, next, err := r.ListHistory(ctx, types.HistoryQuery{ConversationID: "c", Limit: 7, Cursor: cursor})
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range page {
			seen = append(seen, e.Prompt)
		}
		if next == "" {
			break
		}
		cursor = next
	}
	if len(seen) != 30 || seen[0] != "turn 29" || seen[29] != "turn 00" {
		t.Fatalf("paging lost or reordered entries: %d, first %q last %q", len(seen), seen[0], seen[len(seen)-1])
	}
}
