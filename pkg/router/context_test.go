package router

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/mrmhthegreat/airouter/v2/pkg/types"
)

// summaryModel answers chat turns with `reply` and summarizer calls with "SUMMARY-<n>".
// failSummary makes summarizer calls fail. It records the last chat request.
type summaryModel struct {
	summaries   atomic.Int32
	failSummary atomic.Bool
	lastSystem  atomic.Value // string
	lastCount   atomic.Int32 // messages in the last chat request
}

func (m *summaryModel) handler(reply string) func(http.ResponseWriter, map[string]any) {
	return func(w http.ResponseWriter, body map[string]any) {
		msgs, _ := body["messages"].([]any)
		sys := ""
		if len(msgs) > 0 {
			if first, ok := msgs[0].(map[string]any); ok && first["role"] == "system" {
				sys, _ = first["content"].(string)
			}
		}
		if strings.Contains(sys, "running summary") {
			if m.failSummary.Load() {
				http.Error(w, "boom", http.StatusBadRequest)
				return
			}
			n := m.summaries.Add(1)
			_, _ = w.Write([]byte(okBody(fmt.Sprintf("SUMMARY-%d", n))))
			return
		}
		m.lastSystem.Store(sys)
		m.lastCount.Store(int32(len(msgs)))
		_, _ = w.Write([]byte(okBody(reply)))
	}
}

func (m *summaryModel) system() string { s, _ := m.lastSystem.Load().(string); return s }

func chat(t *testing.T, r *Router, conv, prompt string, mod func(*types.Request)) *types.Response {
	t.Helper()
	req := types.Request{Prompt: prompt, ConversationID: conv}
	if mod != nil {
		mod(&req)
	}
	resp, err := r.Generate(context.Background(), req)
	if err != nil {
		t.Fatalf("%q: %v", prompt, err)
	}
	return resp
}

func TestSummaryModeFoldsOlderTurnsAndKeepsRecentOnes(t *testing.T) {
	m := &summaryModel{}
	srv, _ := fakeProvider(t, m.handler(strings.Repeat("r", 1000)))
	r, _ := histRouter(t, HistoryOptions{})
	add(t, r, "p", srv.URL, 1, 0, nil)
	for i := 0; i < 12; i++ {
		chat(t, r, "c1", fmt.Sprintf("turn-%02d %s", i, strings.Repeat("q", 1000)), nil)
	}
	resp := chat(t, r, "c1", "latest question", func(q *types.Request) { q.ContextMode, q.HistoryTurns = ContextSummary, 3 })
	c := resp.Context
	if c == nil || c.Mode != ContextSummary || c.TurnsSent != 3 || !c.NewSummary || c.TurnsSummarized != 9 || c.Warning != "" {
		t.Fatalf("context info: %+v", c)
	}
	if m.summaries.Load() < 1 {
		t.Fatal("the summarizer was never called")
	}
	if !strings.Contains(m.system(), "SUMMARY-") {
		t.Fatalf("the model did not get the summary: %q", m.system())
	}
	if got := m.lastCount.Load(); got != 3*2+1+1 { // system + 3 turns (user+assistant) + the new question
		t.Fatalf("messages sent: %d", got)
	}
	s, _ := r.ConversationContextSummary(context.Background(), "", "c1")
	if s == nil || s.Turns != 9 || s.CoversUntil == "" {
		t.Fatalf("saved summary: %+v", s)
	}

	// the next message folds only a little older text: no new summarizer call, no growth
	calls := m.summaries.Load()
	resp = chat(t, r, "c1", "one more", func(q *types.Request) { q.ContextMode, q.HistoryTurns = ContextSummary, 3 })
	if m.summaries.Load() != calls || resp.Context.NewSummary || resp.Context.TurnsSummarized != 9 {
		t.Fatalf("summary must be refreshed in batches, not on every message: calls %d→%d %+v", calls, m.summaries.Load(), resp.Context)
	}
	if resp.Context.CharsUsed > resp.Context.Limit {
		t.Fatalf("over the limit: %+v", resp.Context)
	}
}

func TestSummaryModeSendsShortChatsWordForWord(t *testing.T) {
	m := &summaryModel{}
	srv, _ := fakeProvider(t, m.handler("ok"))
	r, _ := histRouter(t, HistoryOptions{})
	add(t, r, "p", srv.URL, 1, 0, nil)
	for i := 0; i < 5; i++ {
		chat(t, r, "c", fmt.Sprintf("short %d", i), nil)
	}
	resp := chat(t, r, "c", "next", func(q *types.Request) { q.ContextMode, q.HistoryTurns = ContextSummary, 2 })
	if m.summaries.Load() != 0 || resp.Context.TurnsSent != 5 || resp.Context.TurnsSummarized != 0 {
		t.Fatalf("a short chat should not be summarized: %d calls, %+v", m.summaries.Load(), resp.Context)
	}
}

func TestSummaryFailureDoesNotFailTheRequest(t *testing.T) {
	m := &summaryModel{}
	srv, _ := fakeProvider(t, m.handler(strings.Repeat("r", 1000)))
	r, _ := histRouter(t, HistoryOptions{})
	add(t, r, "p", srv.URL, 1, 0, nil)
	for i := 0; i < 8; i++ {
		chat(t, r, "c", strings.Repeat("q", 1000), nil)
	}
	m.failSummary.Store(true)
	resp := chat(t, r, "c", "still works?", func(q *types.Request) { q.ContextMode, q.HistoryTurns = ContextSummary, 2 })
	c := resp.Context
	if c.Warning == "" || !c.Trimmed || c.TurnsSent != 2 || c.NewSummary {
		t.Fatalf("expected a warning and only the recent turns: %+v", c)
	}
	if s, _ := r.ConversationContextSummary(context.Background(), "", "c"); s != nil {
		t.Fatalf("a failed summary must not be saved: %+v", s)
	}
	// once models work again the older turns are folded in
	m.failSummary.Store(false)
	resp = chat(t, r, "c", "and now?", func(q *types.Request) { q.ContextMode, q.HistoryTurns = ContextSummary, 2 })
	if !resp.Context.NewSummary || resp.Context.Warning != "" {
		t.Fatalf("summary did not recover: %+v", resp.Context)
	}
}

func TestContextCharsLimitsRecentMode(t *testing.T) {
	m := &summaryModel{}
	srv, _ := fakeProvider(t, m.handler(strings.Repeat("r", 500)))
	r, _ := histRouter(t, HistoryOptions{})
	add(t, r, "p", srv.URL, 1, 0, nil)
	for i := 0; i < 6; i++ {
		chat(t, r, "c", strings.Repeat("q", 500), nil)
	}
	resp := chat(t, r, "c", "x", func(q *types.Request) { q.HistoryTurns, q.ContextChars = 6, 2500 })
	if c := resp.Context; c.TurnsSent != 2 || !c.Trimmed || c.CharsUsed > 2500 || c.Mode != ContextRecent {
		t.Fatalf("recent mode with a character limit: %+v", c)
	}
}

func TestSummarizeAndForkCarryAChatToANewConversation(t *testing.T) {
	m := &summaryModel{}
	srv, _ := fakeProvider(t, m.handler("answer"))
	r, _ := histRouter(t, HistoryOptions{})
	add(t, r, "p", srv.URL, 1, 0, nil)
	ctx := context.Background()
	if _, err := r.SummarizeConversation(ctx, "", "none", 0); !errors.Is(err, types.ErrNotFound) {
		t.Fatalf("nothing to summarize should be ErrNotFound, got %v", err)
	}
	for _, p := range []string{"my name is Ali", "I like tea", "I live in Abbottabad"} {
		chat(t, r, "old", p, nil)
	}
	seed, err := r.ForkConversation(ctx, "", "old", "new")
	if err != nil || seed.Text == "" || seed.Turns != 3 {
		t.Fatalf("fork: %+v %v", seed, err)
	}
	resp := chat(t, r, "new", "what do you know?", func(q *types.Request) { q.ContextMode = ContextSummary })
	if resp.Context.TurnsSent != 0 || resp.Context.TurnsSummarized != 3 || !strings.Contains(m.system(), seed.Text) {
		t.Fatalf("the new chat must start from the summary: %+v / %q", resp.Context, m.system())
	}
	if _, err := r.ForkConversation(ctx, "", "old", "old"); !errors.Is(err, types.ErrBadRequest) {
		t.Fatalf("forking onto itself: %v", err)
	}
	// the summary goes when its conversation is deleted
	if _, err := r.DeleteHistory(ctx, "", types.HistoryDelete{ConversationID: "old"}); err != nil {
		t.Fatal(err)
	}
	if s, _ := r.ConversationContextSummary(ctx, "", "old"); s != nil {
		t.Fatalf("summary outlived its conversation: %+v", s)
	}
	if s, _ := r.ConversationContextSummary(ctx, "", "new"); s == nil {
		t.Fatal("the other conversation's summary must stay")
	}
}

func TestContextModeIsChecked(t *testing.T) {
	r, _ := histRouter(t, HistoryOptions{})
	srv, _ := fakeProvider(t, alwaysOK("x"))
	add(t, r, "p", srv.URL, 1, 0, nil)
	ctx := context.Background()
	for name, req := range map[string]types.Request{
		"unknown mode":    {Prompt: "x", ConversationID: "c", HistoryTurns: 2, ContextMode: "magic"},
		"summary no conv": {Prompt: "x", ContextMode: ContextSummary},
		"huge limit":      {Prompt: "x", ConversationID: "c", HistoryTurns: 2, ContextChars: 5_000_000},
		"negative limit":  {Prompt: "x", ConversationID: "c", HistoryTurns: 2, ContextChars: -1},
	} {
		if _, err := r.Generate(ctx, req); !errors.Is(err, types.ErrBadRequest) {
			t.Errorf("%s: want ErrBadRequest, got %v", name, err)
		}
	}
}
