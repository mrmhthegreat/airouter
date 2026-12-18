package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/mrmhthegreat/airouter/v2/pkg/types"
)

// parseWhen reads a time as RFC 3339 ("2026-11-20T10:00:00Z") or a date ("2026-11-20").
func parseWhen(v string) (time.Time, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return time.Time{}, nil
	}
	if t, err := time.Parse(time.RFC3339, v); err == nil {
		return t, nil
	}
	if t, err := time.Parse("2006-01-02", v); err == nil {
		return t, nil
	}
	return time.Time{}, fmt.Errorf("%q is not a time: use 2026-11-20 or 2026-11-20T10:00:00Z", v)
}

// listHistory handles GET /v1/history.
//
// Query: kind (chat|speak|transcribe|embed), provider, model, conversation_id,
// status (ok|error), since, until (date or RFC 3339), q (text search), limit
// (default 50, max 200), cursor (next_cursor of the previous page), full=1 (whole
// prompts, answers and messages; by default each is cut to a 500-character preview).
func (s *apiServer) listHistory(w http.ResponseWriter, r *http.Request) {
	t, ok := s.resolveTenant(w, r)
	if !ok {
		return
	}
	v := r.URL.Query()
	q := types.HistoryQuery{TenantID: t.ID, Kind: v.Get("kind"), Provider: v.Get("provider"), Model: v.Get("model"),
		ConversationID: v.Get("conversation_id"), Status: v.Get("status"), Search: v.Get("q"), Cursor: v.Get("cursor")}
	var err error
	if q.Since, err = parseWhen(v.Get("since")); err != nil {
		writeErr(w, 400, err.Error(), nil)
		return
	}
	if q.Until, err = parseWhen(v.Get("until")); err != nil {
		writeErr(w, 400, err.Error(), nil)
		return
	}
	if l := v.Get("limit"); l != "" {
		n, err := strconv.Atoi(l)
		if err != nil || n < 1 {
			writeErr(w, 400, "limit must be a positive number", nil)
			return
		}
		q.Limit = n
	}
	es, next, err := s.r.ListHistory(r.Context(), q)
	if err != nil {
		writeRouterErr(w, err)
		return
	}
	if es == nil {
		es = []types.HistoryEntry{}
	}
	// A list is for browsing: prompts and answers are cut to a preview (and the full
	// messages left out) unless ?full=1. GET /v1/history/{id} always returns everything.
	preview := !truthy(v.Get("full"))
	if preview {
		for i := range es {
			es[i].Prompt = clipRunes(es[i].Prompt, previewChars)
			es[i].Response = clipRunes(es[i].Response, previewChars)
			es[i].System = clipRunes(es[i].System, previewChars)
			es[i].Messages = nil
		}
	}
	writeJSON(w, 200, map[string]any{"entries": es, "next_cursor": next, "saving": s.r.HistoryEnabled() && !t.NoHistory, "preview": preview})
}

// getHistory handles GET /v1/history/{id}.
func (s *apiServer) getHistory(w http.ResponseWriter, r *http.Request) {
	t, ok := s.resolveTenant(w, r)
	if !ok {
		return
	}
	e, err := s.r.GetHistory(r.Context(), t.ID, r.PathValue("id"))
	if err != nil {
		if errors.Is(err, types.ErrNotFound) {
			writeErr(w, 404, "no such history entry", nil)
			return
		}
		writeRouterErr(w, err)
		return
	}
	writeJSON(w, 200, e)
}

// deleteHistoryOne handles DELETE /v1/history/{id}.
func (s *apiServer) deleteHistoryOne(w http.ResponseWriter, r *http.Request) {
	t, ok := s.resolveTenant(w, r)
	if !ok {
		return
	}
	n, err := s.r.DeleteHistory(r.Context(), t.ID, types.HistoryDelete{IDs: []string{r.PathValue("id")}})
	if err != nil {
		writeRouterErr(w, err)
		return
	}
	if n == 0 {
		writeErr(w, 404, "no such history entry", nil)
		return
	}
	writeJSON(w, 200, map[string]any{"deleted": n})
}

// deleteHistoryMany handles DELETE /v1/history?conversation_id=...&before=...&all=true.
// With no filter it answers 400, so a missing parameter can never wipe everything.
func (s *apiServer) deleteHistoryMany(w http.ResponseWriter, r *http.Request) {
	t, ok := s.resolveTenant(w, r)
	if !ok {
		return
	}
	v := r.URL.Query()
	d := types.HistoryDelete{ConversationID: v.Get("conversation_id"), All: truthy(v.Get("all"))}
	var err error
	if d.Before, err = parseWhen(v.Get("before")); err != nil {
		writeErr(w, 400, err.Error(), nil)
		return
	}
	n, err := s.r.DeleteHistory(r.Context(), t.ID, d)
	if err != nil {
		writeRouterErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"deleted": n})
}

// listConversations handles GET /v1/conversations?limit=.
func (s *apiServer) listConversations(w http.ResponseWriter, r *http.Request) {
	t, ok := s.resolveTenant(w, r)
	if !ok {
		return
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	cs, err := s.r.Conversations(r.Context(), t.ID, limit)
	if err != nil {
		writeRouterErr(w, err)
		return
	}
	if cs == nil {
		cs = []types.ConversationSummary{}
	}
	writeJSON(w, 200, map[string]any{"conversations": cs})
}

// getConversation handles GET /v1/conversations/{id}: every saved turn of one
// conversation, oldest first, with whole prompts and answers.
func (s *apiServer) getConversation(w http.ResponseWriter, r *http.Request) {
	t, ok := s.resolveTenant(w, r)
	if !ok {
		return
	}
	id := r.PathValue("id")
	es, err := s.r.Conversation(r.Context(), t.ID, id)
	if err != nil {
		if errors.Is(err, types.ErrNotFound) {
			writeErr(w, 404, "no such conversation", nil)
			return
		}
		writeRouterErr(w, err)
		return
	}
	title := ""
	for _, e := range es {
		if e.Prompt != "" {
			title = clipRunes(strings.Join(strings.Fields(e.Prompt), " "), 80)
			break
		}
	}
	out := map[string]any{"conversation_id": id, "title": title, "entries": es}
	if sum, err := s.r.ConversationContextSummary(r.Context(), t.ID, id); err == nil && sum != nil {
		out["summary"] = sum
	}
	writeJSON(w, 200, out)
}

// deleteConversation handles DELETE /v1/conversations/{id}.
func (s *apiServer) deleteConversation(w http.ResponseWriter, r *http.Request) {
	t, ok := s.resolveTenant(w, r)
	if !ok {
		return
	}
	n, err := s.r.DeleteHistory(r.Context(), t.ID, types.HistoryDelete{ConversationID: r.PathValue("id")})
	if err != nil {
		writeRouterErr(w, err)
		return
	}
	if n == 0 {
		writeErr(w, 404, "no such conversation", nil)
		return
	}
	writeJSON(w, 200, map[string]any{"deleted": n})
}

// purgeHistory handles POST /v1/history/purge (admin token): {"older_than_days": 90}
// or {"older_than": "720h"} removes entries of EVERY tenant older than that.
func (s *apiServer) purgeHistory(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Days      float64 `json:"older_than_days"`
		OlderThan string  `json:"older_than"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&in); err != nil {
		writeErr(w, 400, `send {"older_than_days": 90} or {"older_than": "720h"}`, nil)
		return
	}
	age := time.Duration(in.Days * float64(24*time.Hour))
	if in.OlderThan != "" {
		d, err := time.ParseDuration(in.OlderThan)
		if err != nil {
			writeErr(w, 400, `older_than must be a duration like "720h"`, nil)
			return
		}
		age = d
	}
	n, err := s.r.PurgeHistory(r.Context(), age)
	if err != nil {
		writeRouterErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"deleted": n})
}

const previewChars = 500

func clipRunes(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

// conversationSummary handles GET /v1/conversations/{id}/summary: the saved rolling summary, or {"summary":null}.
func (s *apiServer) conversationSummary(w http.ResponseWriter, r *http.Request) {
	t, ok := s.resolveTenant(w, r)
	if !ok {
		return
	}
	sum, err := s.r.ConversationContextSummary(r.Context(), t.ID, r.PathValue("id"))
	if err != nil {
		writeRouterErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"conversation_id": r.PathValue("id"), "summary": sum})
}

// summarizeConversation handles POST /v1/conversations/{id}/summarize {"keep": 0}: summarize now.
// keep = how many of the latest turns stay out of the summary (default 0 = summarize everything).
func (s *apiServer) summarizeConversation(w http.ResponseWriter, r *http.Request) {
	t, ok := s.resolveTenant(w, r)
	if !ok {
		return
	}
	var in struct {
		Keep int `json:"keep"`
	}
	if r.ContentLength != 0 {
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&in); err != nil && err != io.EOF {
			writeErr(w, 400, `send {"keep": 0}`, nil)
			return
		}
	}
	sum, err := s.r.SummarizeConversation(r.Context(), t.ID, r.PathValue("id"), in.Keep)
	if err != nil {
		if errors.Is(err, types.ErrNotFound) {
			writeErr(w, 404, "nothing to summarize yet: this conversation has no answered messages", nil)
			return
		}
		writeRouterErr(w, err)
		return
	}
	writeJSON(w, 200, sum)
}

// forkConversation handles POST /v1/conversations/{id}/fork {"new_id": "..."}: start a new
// conversation that carries this one forward as a summary. The old one is left untouched.
func (s *apiServer) forkConversation(w http.ResponseWriter, r *http.Request) {
	t, ok := s.resolveTenant(w, r)
	if !ok {
		return
	}
	var in struct {
		NewID string `json:"new_id"`
	}
	if r.ContentLength != 0 {
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&in); err != nil && err != io.EOF {
			writeErr(w, 400, `send {"new_id": "optional-id"}`, nil)
			return
		}
	}
	if in.NewID == "" {
		in.NewID = "c-" + strings.TrimPrefix(randID(), "chatcmpl-air-")[:12]
	}
	sum, err := s.r.ForkConversation(r.Context(), t.ID, r.PathValue("id"), in.NewID)
	if err != nil {
		if errors.Is(err, types.ErrNotFound) {
			writeErr(w, 404, "nothing to carry forward: this conversation has no answered messages", nil)
			return
		}
		writeRouterErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"conversation_id": in.NewID, "summary": sum})
}
