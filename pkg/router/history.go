package router

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/mrmhthegreat/airouter/pkg/types"
)

// HistoryOptions controls saving of requests and responses.
//
// When Enabled, every Generate, Speak, Transcribe and Embed call is saved in the
// database with its prompt, response, provider, model, tokens, latency and
// failed attempts. Files you attach are NOT stored (only name, type, size and a
// SHA-256 fingerprint), audio is not stored, and embeddings store only counts.
//
// A tenant can opt out (Tenant.NoHistory) and a single request can opt out
// (NoHistory on the request). Saved history can be listed, searched, deleted and
// purged by age.
type HistoryOptions struct {
	Enabled      bool
	MaxBodyBytes int           // longest prompt or response saved, per part (default 256 KiB); longer text is cut and marked Truncated
	Retention    time.Duration // 0 = keep until deleted; otherwise older entries are removed (checked at most hourly, when a new entry is saved)
}

func (o HistoryOptions) withDefaults() HistoryOptions {
	if o.MaxBodyBytes <= 0 {
		o.MaxBodyBytes = 256 << 10
	}
	return o
}

type histState struct {
	opts      HistoryOptions
	mu        sync.Mutex
	lastPurge time.Time
	lastNS    int64 // last number used in an entry id, so ids only ever increase
}

// HistoryEnabled reports whether the router saves history.
func (r *Router) HistoryEnabled() bool { return r.hist.opts.Enabled }

const (
	maxHistoryContextChars = 60_000
	maxHistoryTurns        = 50
	maxMetadataPairs       = 20
)

// newHistoryID makes an id that sorts in creation order. Two requests in the same
// clock tick (common on machines with a coarse clock) still get increasing ids,
// because saved history is ordered by time and then by id, and a conversation
// replayed to a model must come back in the order it happened.
func (r *Router) newHistoryID(now time.Time) string {
	ns := now.UnixNano()
	r.hist.mu.Lock()
	if ns <= r.hist.lastNS {
		ns = r.hist.lastNS + 1
	}
	r.hist.lastNS = ns
	r.hist.mu.Unlock()
	var b [4]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("h_%016x%s", ns, hex.EncodeToString(b[:]))
}

func clip(s string, max int) (string, bool) {
	if len(s) <= max {
		return s, false
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut], true
}

func cleanMetadata(m map[string]string) map[string]string {
	if len(m) == 0 {
		return nil
	}
	out := map[string]string{}
	for k, v := range m {
		if len(out) >= maxMetadataPairs {
			break
		}
		k, _ = clip(strings.TrimSpace(k), 64)
		v, _ = clip(v, 256)
		if k != "" {
			out[k] = v
		}
	}
	return out
}

// historyOn says whether this request should be saved.
func (r *Router) historyOn(ctx context.Context, tenantID string, noHistory bool) bool {
	if !r.hist.opts.Enabled || noHistory {
		return false
	}
	t, err := r.store.TenantByID(ctx, tenantID)
	return err == nil && t != nil && !t.NoHistory
}

func attemptsOf(err error) []types.Attempt {
	var af *types.AllFailedError
	var br *types.BadRequestError
	switch {
	case errors.As(err, &af):
		return af.Attempts
	case errors.As(err, &br):
		return br.Attempts
	}
	return nil
}

// saveEntry writes one entry. It never fails the request: errors are only logged.
func (r *Router) saveEntry(ctx context.Context, e types.HistoryEntry) string {
	max := r.hist.opts.MaxBodyBytes
	var t1, t2, t3 bool
	e.Prompt, t1 = clip(e.Prompt, max)
	e.Response, t2 = clip(e.Response, max)
	e.System, t3 = clip(e.System, max)
	for i := range e.Messages {
		var t bool
		e.Messages[i].Content, t = clip(e.Messages[i].Content, max)
		e.Truncated = e.Truncated || t
	}
	e.Truncated = e.Truncated || t1 || t2 || t3
	e.Metadata = cleanMetadata(e.Metadata)
	e.Error, _ = clip(e.Error, 4096)
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := r.store.AddHistory(wctx, e); err != nil {
		if r.logf != nil {
			r.logf("airouter: saving history failed: %v", err)
		}
		return ""
	}
	r.maybePurge(wctx)
	return e.ID
}

func (r *Router) maybePurge(ctx context.Context) {
	ret := r.hist.opts.Retention
	if ret <= 0 {
		return
	}
	now := r.now()
	r.hist.mu.Lock()
	due := now.Sub(r.hist.lastPurge) > time.Hour
	if due {
		r.hist.lastPurge = now
	}
	r.hist.mu.Unlock()
	if due {
		_, _ = r.store.PurgeHistoryBefore(ctx, now.Add(-ret))
	}
}

func (r *Router) baseEntry(kind, tenantID, conversation string, start time.Time, err error) types.HistoryEntry {
	e := types.HistoryEntry{ID: r.newHistoryID(start), TenantID: tenantID, CreatedAt: start.UTC(), Kind: kind, ConversationID: conversation, Status: "ok"}
	if err != nil {
		e.Status, e.Error, e.Attempts = "error", err.Error(), attemptsOf(err)
	}
	return e
}

// ---- chat ------------------------------------------------------------------------

// Generate sends a prompt to the best available provider, failing over on errors
// and limits. With attachments, only models that can take them are used (see
// Request.Attachments); with history on, the request and its answer are saved
// (see HistoryOptions), and Request.HistoryTurns can bring earlier turns of a
// conversation back as context.
func (r *Router) Generate(ctx context.Context, req types.Request) (*types.Response, error) {
	start := r.now()
	if req.TenantID == "" {
		req.TenantID = types.DefaultTenantID
	}
	sent := req
	if req.HistoryTurns != 0 {
		var err error
		if req, err = r.withHistoryContext(ctx, req); err != nil {
			return nil, err
		}
	}
	resp, err := r.generate(ctx, req)
	if r.historyOn(ctx, sent.TenantID, sent.NoHistory) {
		e := r.baseEntry(types.HistoryChat, sent.TenantID, sent.ConversationID, start, err)
		e.System, e.Metadata = sent.System, sent.Metadata
		e.Messages = historyMessages(sent)
		e.Prompt = lastUserText(e.Messages)
		if resp != nil {
			e.Provider, e.Model, e.Own, e.Tokens, e.LatencyMS = resp.Provider, resp.Model, resp.Own, resp.Tokens, resp.LatencyMS
			e.Response, e.Attempts, e.Attachments = resp.Text, resp.Attempts, resp.Attachments
		} else {
			e.LatencyMS = r.now().Sub(start).Milliseconds()
			e.Attachments = failedAttachmentMeta(sent)
		}
		if id := r.saveEntry(ctx, e); id != "" && resp != nil {
			resp.ID = id
		}
	}
	return resp, err
}

// historyMessages is what the caller sent, as messages, with attachment BYTES removed.
func historyMessages(req types.Request) []types.Message {
	var msgs []types.Message
	if len(req.Messages) > 0 {
		msgs = append(msgs, req.Messages...)
	} else if req.Prompt != "" {
		msgs = append(msgs, types.Message{Role: "user", Content: req.Prompt})
	}
	if len(req.Attachments) > 0 {
		for i := len(msgs) - 1; i >= 0; i-- {
			if msgs[i].Role == "user" {
				msgs[i].Attachments = append(append([]types.Attachment(nil), msgs[i].Attachments...), req.Attachments...)
				break
			}
		}
	}
	for i := range msgs {
		if len(msgs[i].Attachments) == 0 {
			continue
		}
		meta := make([]types.Attachment, len(msgs[i].Attachments))
		for j, a := range msgs[i].Attachments {
			meta[j] = types.Attachment{Filename: a.Filename, MimeType: a.MimeType} // no Data
		}
		msgs[i].Attachments = meta
	}
	return msgs
}

func lastUserText(msgs []types.Message) string {
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == "user" {
			return msgs[i].Content
		}
	}
	return ""
}

// failedAttachmentMeta describes the attachments of a request that failed.
func failedAttachmentMeta(req types.Request) []types.AttachmentResult {
	var out []types.AttachmentResult
	add := func(as []types.Attachment) {
		for _, a := range as {
			kind, mime, _, err := detectKind(a)
			if err != nil {
				kind = "unknown"
			}
			sum := sha256Hex(a.Data)
			out = append(out, types.AttachmentResult{Filename: a.Filename, Kind: kind, MimeType: mime, Size: len(a.Data), SHA256: sum, Handling: types.HandledSkipped, Note: "the request failed"})
		}
	}
	for _, m := range req.Messages {
		add(m.Attachments)
	}
	add(req.Attachments)
	return out
}

// withHistoryContext puts the last N turns of the conversation, from saved
// history, in front of the request. The saved entry of THIS request keeps only
// what the caller sent, so history does not grow with every turn.
func (r *Router) withHistoryContext(ctx context.Context, req types.Request) (types.Request, error) {
	switch {
	case req.HistoryTurns < 0 || req.HistoryTurns > maxHistoryTurns:
		return req, fmt.Errorf("%w: history_turns must be between 1 and %d", types.ErrBadRequest, maxHistoryTurns)
	case req.ConversationID == "":
		return req, fmt.Errorf("%w: history_turns needs a conversation_id", types.ErrBadRequest)
	case !r.hist.opts.Enabled:
		return req, fmt.Errorf("%w: history_turns needs history to be turned on", types.ErrBadRequest)
	}
	t, err := r.store.TenantByID(ctx, req.TenantID)
	if err != nil {
		return req, err
	}
	if t == nil {
		return req, types.ErrUnknownTenant
	}
	if t.NoHistory {
		return req, fmt.Errorf("%w: history is turned off for this tenant", types.ErrBadRequest)
	}
	entries, _, err := r.store.ListHistory(ctx, types.HistoryQuery{TenantID: req.TenantID, Kind: types.HistoryChat,
		ConversationID: req.ConversationID, Status: "ok", Limit: req.HistoryTurns})
	if err != nil {
		return req, err
	}
	var turns [][2]types.Message // newest first
	budget := maxHistoryContextChars
	for _, e := range entries {
		if strings.TrimSpace(e.Response) == "" {
			continue
		}
		user := e.Prompt
		if len(e.Attachments) > 0 {
			var names []string
			for _, a := range e.Attachments {
				names = append(names, a.Filename)
			}
			user += "\n[earlier attachments, not sent again: " + strings.Join(names, ", ") + "]"
		}
		cost := len(user) + len(e.Response)
		if cost > budget {
			break
		}
		budget -= cost
		turns = append(turns, [2]types.Message{{Role: "user", Content: user}, {Role: "assistant", Content: e.Response}})
	}
	var msgs []types.Message
	for i := len(turns) - 1; i >= 0; i-- { // oldest first
		msgs = append(msgs, turns[i][0], turns[i][1])
	}
	cur := req.Messages
	if len(cur) == 0 && req.Prompt != "" {
		cur = []types.Message{{Role: "user", Content: req.Prompt}}
	}
	req.Messages = append(msgs, cur...)
	req.Prompt = ""
	return req, nil
}

// ---- speech, transcription, embeddings -------------------------------------------

// Speak converts text to audio. See speak for the routing rules. With history
// on, the text and the voice are saved (never the audio).
func (r *Router) Speak(ctx context.Context, req types.SpeakRequest) (*types.SpeakResponse, error) {
	start := r.now()
	if req.TenantID == "" {
		req.TenantID = types.DefaultTenantID
	}
	resp, err := r.speak(ctx, req)
	if r.historyOn(ctx, req.TenantID, req.NoHistory) {
		e := r.baseEntry(types.HistorySpeak, req.TenantID, req.ConversationID, start, err)
		e.Prompt = req.Text
		e.Metadata = map[string]string{"voice": req.Voice, "format": req.Format, "language": req.Language}
		if resp != nil {
			e.Provider, e.Model, e.Own, e.LatencyMS, e.Attempts = resp.Provider, resp.Model, resp.Own, resp.LatencyMS, resp.Attempts
			e.Metadata["voice"], e.Metadata["format"] = resp.Voice, resp.Format
			e.Metadata["audio_bytes"] = fmt.Sprint(len(resp.Audio))
		}
		if id := r.saveEntry(ctx, e); id != "" && resp != nil {
			resp.ID = id
		}
	}
	return resp, err
}

// Transcribe converts speech to text. With history on, the file name, size and
// the transcript are saved (never the audio).
func (r *Router) Transcribe(ctx context.Context, req types.TranscribeRequest) (*types.TranscribeResponse, error) {
	start := r.now()
	if req.TenantID == "" {
		req.TenantID = types.DefaultTenantID
	}
	resp, err := r.transcribe(ctx, req)
	if r.historyOn(ctx, req.TenantID, req.NoHistory) {
		e := r.baseEntry(types.HistoryTranscribe, req.TenantID, req.ConversationID, start, err)
		e.Prompt = fmt.Sprintf("(audio file %s, %d bytes)", req.Filename, len(req.Audio))
		e.Metadata = map[string]string{"language": req.Language, "filename": req.Filename}
		if resp != nil {
			e.Provider, e.Model, e.Own, e.LatencyMS, e.Attempts, e.Response = resp.Provider, resp.Model, resp.Own, resp.LatencyMS, resp.Attempts, resp.Text
		}
		if id := r.saveEntry(ctx, e); id != "" && resp != nil {
			resp.ID = id
		}
	}
	return resp, err
}

// Embed turns texts into vectors. With history on, only the number of texts and
// the vector size are saved, not the texts or the vectors.
func (r *Router) Embed(ctx context.Context, req types.EmbedRequest) (*types.EmbedResponse, error) {
	start := r.now()
	if req.TenantID == "" {
		req.TenantID = types.DefaultTenantID
	}
	resp, err := r.embed(ctx, req)
	if r.historyOn(ctx, req.TenantID, req.NoHistory) {
		chars := 0
		for _, t := range req.Texts {
			chars += len(t)
		}
		e := r.baseEntry(types.HistoryEmbed, req.TenantID, req.ConversationID, start, err)
		e.Prompt = fmt.Sprintf("(%d texts, %d characters)", len(req.Texts), chars)
		if resp != nil {
			e.Provider, e.Model, e.Own, e.Tokens, e.LatencyMS, e.Attempts = resp.Provider, resp.Model, resp.Own, resp.Tokens, resp.LatencyMS, resp.Attempts
			e.Metadata = map[string]string{"dimensions": fmt.Sprint(resp.Dimensions)}
		}
		if id := r.saveEntry(ctx, e); id != "" && resp != nil {
			resp.ID = id
		}
	}
	return resp, err
}

// ---- reading and deleting history ------------------------------------------------

// ListHistory returns a tenant's saved entries, newest first, with a cursor for the
// next page. It works even when saving is switched off (older entries stay readable).
func (r *Router) ListHistory(ctx context.Context, q types.HistoryQuery) ([]types.HistoryEntry, string, error) {
	if q.TenantID == "" {
		q.TenantID = types.DefaultTenantID
	}
	return r.store.ListHistory(ctx, q)
}

// GetHistory returns one saved entry of the tenant (types.ErrNotFound otherwise).
func (r *Router) GetHistory(ctx context.Context, tenantID, id string) (*types.HistoryEntry, error) {
	if tenantID == "" {
		tenantID = types.DefaultTenantID
	}
	e, err := r.store.GetHistory(ctx, tenantID, id)
	if err != nil {
		return nil, err
	}
	if e == nil {
		return nil, types.ErrNotFound
	}
	return e, nil
}

// DeleteHistory removes entries of one tenant and returns how many. It refuses an
// empty filter so a missing parameter can never wipe everything; set All explicitly.
func (r *Router) DeleteHistory(ctx context.Context, tenantID string, d types.HistoryDelete) (int, error) {
	if tenantID == "" {
		tenantID = types.DefaultTenantID
	}
	if len(d.IDs) == 0 && d.ConversationID == "" && d.Before.IsZero() && !d.All {
		return 0, fmt.Errorf("%w: say what to delete: ids, a conversation, entries before a date, or all", types.ErrBadRequest)
	}
	return r.store.DeleteHistory(ctx, tenantID, d)
}

// Conversations lists a tenant's conversations, most recently used first.
func (r *Router) Conversations(ctx context.Context, tenantID string, limit int) ([]types.ConversationSummary, error) {
	if tenantID == "" {
		tenantID = types.DefaultTenantID
	}
	cs, err := r.store.ListConversations(ctx, tenantID, limit)
	for i := range cs {
		cs[i].Title = conversationTitle(cs[i].Title)
	}
	return cs, err
}

// conversationTitle is the first prompt on one line, cut to 80 characters.
func conversationTitle(prompt string) string {
	t := strings.Join(strings.Fields(prompt), " ")
	if rs := []rune(t); len(rs) > 80 {
		t = string(rs[:80]) + "…"
	}
	return t
}

// Conversation returns every saved entry of one conversation, oldest first (at most
// 1000), with the whole prompts and answers. types.ErrNotFound if there is none.
func (r *Router) Conversation(ctx context.Context, tenantID, id string) ([]types.HistoryEntry, error) {
	if tenantID == "" {
		tenantID = types.DefaultTenantID
	}
	var all []types.HistoryEntry
	cursor := ""
	for page := 0; page < 5; page++ {
		es, next, err := r.store.ListHistory(ctx, types.HistoryQuery{TenantID: tenantID, ConversationID: id, Limit: 200, Cursor: cursor})
		if err != nil {
			return nil, err
		}
		all = append(all, es...)
		if next == "" || len(es) == 0 {
			break
		}
		cursor = next
	}
	if len(all) == 0 {
		return nil, types.ErrNotFound
	}
	for i, j := 0, len(all)-1; i < j; i, j = i+1, j-1 { // the store gives newest first
		all[i], all[j] = all[j], all[i]
	}
	return all, nil
}

// PurgeHistory removes entries of every tenant older than d and returns how many.
func (r *Router) PurgeHistory(ctx context.Context, olderThan time.Duration) (int, error) {
	if olderThan <= 0 {
		return 0, fmt.Errorf("%w: give a positive age", types.ErrBadRequest)
	}
	return r.store.PurgeHistoryBefore(ctx, r.now().Add(-olderThan))
}

// SetTenantHistory turns history saving on or off for one tenant.
func (r *Router) SetTenantHistory(ctx context.Context, tenantID string, enabled bool) error {
	return r.store.SetTenantHistory(ctx, tenantID, !enabled)
}
