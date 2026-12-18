package router

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/mrmhthegreat/airouter/v2/pkg/types"
)

// Long conversations
//
// A chat can run for hundreds of turns, far more than a free model accepts. Two
// ways to keep one chat going (Request.ContextMode):
//
//	recent   the last N turns word for word; older turns are dropped when they
//	         do not fit in ContextChars. Simple and predictable.
//	summary  the last N turns word for word PLUS a short rolling summary of
//	         everything older. The summary is written by one of the pool's own
//	         models, saved with the conversation, and refreshed in batches, so a
//	         chat can run on and still remember what it was about.
//
// If a summary cannot be written (every model is rate limited, say) the request
// still goes through: the older turns are left out and Response.Context.Warning
// says so. Summaries are deleted together with the conversation's history.

const (
	// ContextRecent and ContextSummary are the values of Request.ContextMode.
	ContextRecent  = "recent"
	ContextSummary = "summary"

	defaultContextChars  = 60_000
	maxContextChars      = 400_000
	defaultKeepTurns     = 6
	summaryMaxChars      = 8_000  // the summary is cut to this
	summaryBatchChars    = 4_000  // older text that piles up before the summary is refreshed (saves requests)
	summaryChunkChars    = 18_000 // transcript sent to the summarizer per call
	summarySideMax       = 6_000  // one side of one turn is cut to this when summarizing
	maxSummaryRounds     = 6
	maxConversationTurns = 1000
)

func checkContextMode(m string) error {
	switch m {
	case "", ContextRecent, ContextSummary:
		return nil
	}
	return fmt.Errorf("%w: context_mode must be %q or %q", types.ErrBadRequest, ContextRecent, ContextSummary)
}

func contextLimit(req types.Request) (int, error) {
	switch {
	case req.ContextChars < 0 || req.ContextChars > maxContextChars:
		return 0, fmt.Errorf("%w: context_chars must be between 1 and %d", types.ErrBadRequest, maxContextChars)
	case req.ContextChars == 0:
		return defaultContextChars, nil
	}
	return req.ContextChars, nil
}

// withHistoryContext puts earlier turns of the conversation, from saved history, in
// front of the request. The saved entry of THIS request keeps only what the caller
// sent, so history does not grow with every turn.
func (r *Router) withHistoryContext(ctx context.Context, req types.Request) (types.Request, *types.ContextInfo, error) {
	mode := req.ContextMode
	if mode == "" {
		mode = ContextRecent
	}
	switch {
	case req.HistoryTurns < 0 || req.HistoryTurns > maxHistoryTurns:
		return req, nil, fmt.Errorf("%w: history_turns must be between 1 and %d", types.ErrBadRequest, maxHistoryTurns)
	case req.ConversationID == "":
		return req, nil, fmt.Errorf("%w: history_turns needs a conversation_id", types.ErrBadRequest)
	case !r.hist.opts.Enabled:
		return req, nil, fmt.Errorf("%w: history_turns needs history to be turned on", types.ErrBadRequest)
	}
	limit, err := contextLimit(req)
	if err != nil {
		return req, nil, err
	}
	if err := r.requireHistoryTenant(ctx, req.TenantID); err != nil {
		return req, nil, err
	}
	cur := currentMessages(req)
	curChars := len(req.System)
	for _, m := range cur {
		curChars += len(m.Content)
	}

	var older, verbatim []types.HistoryEntry
	var summary string
	var nSummarized int
	info := &types.ContextInfo{Mode: mode, Limit: limit}

	if mode == ContextSummary {
		keep := req.HistoryTurns
		if keep == 0 {
			keep = defaultKeepTurns
		}
		var err error
		summary, nSummarized, verbatim, err = r.foldOlderTurns(ctx, req.TenantID, req.ConversationID, keep, false, limit, curChars, info)
		if err != nil {
			return req, nil, err
		}
	} else {
		entries, _, err := r.store.ListHistory(ctx, types.HistoryQuery{TenantID: req.TenantID, Kind: types.HistoryChat,
			ConversationID: req.ConversationID, Status: "ok", Limit: req.HistoryTurns})
		if err != nil {
			return req, nil, err
		}
		budget := limit
		for _, e := range entries { // newest first
			if strings.TrimSpace(e.Response) == "" {
				continue
			}
			c := turnCost(e)
			if c > budget {
				info.Trimmed = true
				break
			}
			budget -= c
			older = append(older, e)
		}
		for i := len(older) - 1; i >= 0; i-- { // oldest first
			verbatim = append(verbatim, older[i])
		}
	}

	var msgs []types.Message
	used := 0
	for _, e := range verbatim {
		u, a := turnMessages(e)
		msgs = append(msgs, u, a)
		used += turnCost(e)
	}
	if summary != "" {
		note := fmt.Sprintf("Summary of the earlier part of this conversation (%d earlier turns, condensed so the chat can go on):\n%s\n\nTreat it as background. The most recent turns follow word for word.", nSummarized, summary)
		if req.System != "" {
			req.System += "\n\n" + note
		} else {
			req.System = note
		}
		used += len(summary)
		info.SummaryChars, info.TurnsSummarized = len(summary), nSummarized
	}
	info.TurnsSent, info.CharsUsed = len(verbatim), used
	req.Messages = append(msgs, cur...)
	req.Prompt = ""
	return req, info, nil
}

func (r *Router) requireHistoryTenant(ctx context.Context, tenantID string) error {
	t, err := r.store.TenantByID(ctx, tenantID)
	if err != nil {
		return err
	}
	if t == nil {
		return types.ErrUnknownTenant
	}
	if t.NoHistory {
		return fmt.Errorf("%w: history is turned off for this tenant", types.ErrBadRequest)
	}
	return nil
}

func currentMessages(req types.Request) []types.Message {
	if len(req.Messages) > 0 {
		return req.Messages
	}
	if req.Prompt != "" {
		return []types.Message{{Role: "user", Content: req.Prompt}}
	}
	return nil
}

func turnUserText(e types.HistoryEntry) string {
	user := e.Prompt
	if len(e.Attachments) > 0 {
		var names []string
		for _, a := range e.Attachments {
			names = append(names, a.Filename)
		}
		user += "\n[earlier attachments, not sent again: " + strings.Join(names, ", ") + "]"
	}
	return user
}

func turnMessages(e types.HistoryEntry) (types.Message, types.Message) {
	return types.Message{Role: "user", Content: turnUserText(e)}, types.Message{Role: "assistant", Content: e.Response}
}

func turnCost(e types.HistoryEntry) int { return len(turnUserText(e)) + len(e.Response) }

// conversationTurns returns the answered chat turns of a conversation, oldest first.
func (r *Router) conversationTurns(ctx context.Context, tenantID, convID string) ([]types.HistoryEntry, error) {
	var newestFirst []types.HistoryEntry
	cursor := ""
	for len(newestFirst) < maxConversationTurns {
		page, next, err := r.store.ListHistory(ctx, types.HistoryQuery{TenantID: tenantID, Kind: types.HistoryChat,
			ConversationID: convID, Status: "ok", Limit: 200, Cursor: cursor})
		if err != nil {
			return nil, err
		}
		for _, e := range page {
			if strings.TrimSpace(e.Response) != "" {
				newestFirst = append(newestFirst, e)
			}
		}
		if next == "" {
			break
		}
		cursor = next
	}
	out := make([]types.HistoryEntry, len(newestFirst))
	for i, e := range newestFirst {
		out[len(newestFirst)-1-i] = e
	}
	return out, nil
}

var summaryLocks sync.Map // "tenant|conversation" -> *sync.Mutex; one summary is built at a time

func lockSummary(tenantID, convID string) func() {
	v, _ := summaryLocks.LoadOrStore(tenantID+"|"+convID, &sync.Mutex{})
	mu := v.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

// foldOlderTurns decides which turns stay word for word (the last `keep`, within the
// budget) and folds the older ones into the conversation's saved summary when that is
// worthwhile (or when force is set). It returns the summary text to use, how many
// turns it stands for, and the turns to send word for word, oldest first.
func (r *Router) foldOlderTurns(ctx context.Context, tenantID, convID string, keep int, force bool, limit, curChars int, info *types.ContextInfo) (string, int, []types.HistoryEntry, error) {
	unlock := lockSummary(tenantID, convID)
	defer unlock()

	entries, err := r.conversationTurns(ctx, tenantID, convID)
	if err != nil {
		return "", 0, nil, err
	}
	sum, err := r.store.GetContextSummary(ctx, tenantID, convID)
	if err != nil {
		return "", 0, nil, err
	}
	covers, text, nSum := "", "", 0
	if sum != nil {
		covers, text, nSum = sum.CoversUntil, sum.Text, sum.Turns
	}
	var unc []types.HistoryEntry // turns the summary does not cover yet (ids sort in time order)
	for _, e := range entries {
		if e.ID > covers {
			unc = append(unc, e)
		}
	}
	reserve := summaryMaxChars
	if limit/3 < reserve {
		reserve = limit / 3
	}
	recentBudget := limit - curChars - reserve
	if recentBudget < 0 {
		recentBudget = 0
	}
	start, used := len(unc), 0
	for i := len(unc) - 1; i >= 0 && len(unc)-i <= keep; i-- {
		c := turnCost(unc[i])
		if used+c > recentBudget {
			break
		}
		used += c
		start = i
	}
	older, recent := unc[:start], unc[start:]
	olderCost := 0
	for _, e := range older {
		olderCost += turnCost(e)
	}
	need := len(older) > 0 && (force || olderCost >= summaryBatchChars || len(text)+olderCost+used+curChars > limit)
	if !need {
		return text, nSum, unc, nil // small enough: keep the older turns word for word too
	}
	newText, covered, serr := r.summarizeTurns(ctx, tenantID, text, older)
	if serr != nil || covered == 0 {
		info.Trimmed = true
		msg := "could not write the summary"
		if serr != nil {
			msg += " (" + serr.Error() + ")"
		}
		info.Warning = msg + "; older turns were left out and will be summarized on a later message"
		if force {
			return text, nSum, recent, fmt.Errorf("%w: %s", types.ErrNoProviders, msg)
		}
		return text, nSum, recent, nil
	}
	ns := types.ContextSummary{TenantID: tenantID, ConversationID: convID, Text: newText, CoversUntil: older[covered-1].ID, Turns: nSum + covered}
	if err := r.store.SaveContextSummary(ctx, ns); err != nil {
		info.Warning = "the summary was written but could not be saved: " + err.Error()
	}
	info.NewSummary = true
	if covered < len(older) {
		info.Trimmed = true
		info.Warning = fmt.Sprintf("the conversation is long: %d older turns will be summarized on the next messages", len(older)-covered)
	}
	return newText, ns.Turns, recent, nil
}

func transcript(e types.HistoryEntry) string {
	cut := func(s string) string {
		if len(s) > summarySideMax {
			s, _ = clip(s, summarySideMax)
			s += " […]"
		}
		return s
	}
	return "User: " + cut(turnUserText(e)) + "\nAssistant: " + cut(e.Response) + "\n\n"
}

const summarizerSystem = "You keep a running summary of a conversation between a user and an AI assistant, so the conversation can go on later without the full text. " +
	"Write in the language the conversation uses. Keep: the user's goals and preferences, facts, names, numbers, decisions made, results reached, open questions, " +
	"and any code, file names, commands or identifiers that matter. Leave out greetings and repetition. Never invent anything. " +
	"Answer with the summary only, as plain text, under 500 words."

// summarizeTurns folds turns into prev, in rounds if there is a lot of text. It returns the
// new summary and how many of the turns it includes (fewer than all when there were too many for one go).
func (r *Router) summarizeTurns(ctx context.Context, tenantID, prev string, turns []types.HistoryEntry) (string, int, error) {
	cur, i := prev, 0
	temp := 0.2
	for round := 0; i < len(turns) && round < maxSummaryRounds; round++ {
		var b strings.Builder
		j := i
		for j < len(turns) {
			t := transcript(turns[j])
			if b.Len() > 0 && b.Len()+len(t) > summaryChunkChars {
				break
			}
			b.WriteString(t)
			j++
		}
		existing := cur
		if existing == "" {
			existing = "(none yet)"
		}
		resp, err := r.generate(ctx, types.Request{TenantID: tenantID, System: summarizerSystem, Temperature: &temp, MaxTokens: 1500,
			Prompt: "Existing summary:\n" + existing + "\n\nNew turns to fold in:\n" + b.String() + "\nWrite the updated summary."})
		if err != nil {
			if i > 0 {
				return cur, i, nil // keep what the earlier rounds achieved
			}
			return prev, 0, err
		}
		out := strings.TrimSpace(resp.Text)
		if out == "" {
			if i > 0 {
				return cur, i, nil
			}
			return prev, 0, errors.New("the model returned an empty summary")
		}
		if len(out) > summaryMaxChars {
			out, _ = clip(out, summaryMaxChars)
			out += " […]"
		}
		cur, i = out, j
	}
	return cur, i, nil
}

// ConversationContextSummary returns the saved summary of a conversation, or nil when there is none.
func (r *Router) ConversationContextSummary(ctx context.Context, tenantID, convID string) (*types.ContextSummary, error) {
	if tenantID == "" {
		tenantID = types.DefaultTenantID
	}
	return r.store.GetContextSummary(ctx, tenantID, convID)
}

// SummarizeConversation summarizes a conversation now, keeping the last `keep` turns out of
// the summary (0 = summarize everything). It returns the saved summary.
func (r *Router) SummarizeConversation(ctx context.Context, tenantID, convID string, keep int) (*types.ContextSummary, error) {
	if tenantID == "" {
		tenantID = types.DefaultTenantID
	}
	switch {
	case convID == "":
		return nil, fmt.Errorf("%w: a conversation id is required", types.ErrBadRequest)
	case keep < 0 || keep > maxHistoryTurns:
		return nil, fmt.Errorf("%w: keep must be between 0 and %d", types.ErrBadRequest, maxHistoryTurns)
	case !r.hist.opts.Enabled:
		return nil, fmt.Errorf("%w: summaries need history to be turned on", types.ErrBadRequest)
	}
	if err := r.requireHistoryTenant(ctx, tenantID); err != nil {
		return nil, err
	}
	info := &types.ContextInfo{}
	if _, _, _, err := r.foldOlderTurns(ctx, tenantID, convID, keep, true, defaultContextChars, 0, info); err != nil {
		return nil, err
	}
	s, err := r.store.GetContextSummary(ctx, tenantID, convID)
	if err != nil {
		return nil, err
	}
	if s == nil {
		return nil, types.ErrNotFound // nothing to summarize yet
	}
	return s, nil
}

// ForkConversation starts a new conversation that carries the old one forward as a
// summary: the old turns are summarized (keeping nothing word for word) and the summary
// becomes the new conversation's starting point. The old conversation is left as it is.
func (r *Router) ForkConversation(ctx context.Context, tenantID, fromID, newID string) (*types.ContextSummary, error) {
	if tenantID == "" {
		tenantID = types.DefaultTenantID
	}
	if newID == "" || newID == fromID {
		return nil, fmt.Errorf("%w: the new conversation needs its own id", types.ErrBadRequest)
	}
	s, err := r.SummarizeConversation(ctx, tenantID, fromID, 0)
	if err != nil {
		return nil, err
	}
	seed := types.ContextSummary{TenantID: tenantID, ConversationID: newID, Text: s.Text, Turns: s.Turns}
	if err := r.store.SaveContextSummary(ctx, seed); err != nil {
		return nil, err
	}
	return &seed, nil
}
