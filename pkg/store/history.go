package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/mrmhthegreat/airouter/v2/pkg/types"
)

const (
	defaultHistoryLimit = 50
	maxHistoryLimit     = 200
)

func clampLimit(n int) int {
	if n <= 0 {
		return defaultHistoryLimit
	}
	if n > maxHistoryLimit {
		return maxHistoryLimit
	}
	return n
}

// historyData is what goes into the JSON column: everything that is not filtered on.
type historyData struct {
	Messages    []types.Message          `json:"messages,omitempty"`
	Attachments []types.AttachmentResult `json:"attachments,omitempty"`
	Attempts    []types.Attempt          `json:"attempts,omitempty"`
	Metadata    map[string]string        `json:"metadata,omitempty"`
}

// parseCursor reads "<unix-nanoseconds>:<id>".
func parseCursor(c string) (ns int64, id string, ok bool) {
	i := strings.Index(c, ":")
	if i <= 0 {
		return 0, "", false
	}
	n, err := strconv.ParseInt(c[:i], 10, 64)
	if err != nil {
		return 0, "", false
	}
	return n, c[i+1:], true
}

func makeCursor(e types.HistoryEntry) string {
	return strconv.FormatInt(e.CreatedAt.UnixNano(), 10) + ":" + e.ID
}

// matches applies a HistoryQuery to one entry (used by the in-memory store).
func matches(e types.HistoryEntry, q types.HistoryQuery) bool {
	if q.TenantID != "" && e.TenantID != q.TenantID {
		return false
	}
	if q.Kind != "" && e.Kind != q.Kind {
		return false
	}
	if q.Provider != "" && e.Provider != q.Provider {
		return false
	}
	if q.Model != "" && e.Model != q.Model {
		return false
	}
	if q.ConversationID != "" && e.ConversationID != q.ConversationID {
		return false
	}
	if q.Status != "" && e.Status != q.Status {
		return false
	}
	if !q.Since.IsZero() && e.CreatedAt.Before(q.Since) {
		return false
	}
	if !q.Until.IsZero() && !e.CreatedAt.Before(q.Until) {
		return false
	}
	if q.Search != "" {
		needle := strings.ToLower(q.Search)
		if !strings.Contains(strings.ToLower(e.Prompt+"\n"+e.System+"\n"+e.Response), needle) {
			return false
		}
	}
	return true
}

// ---- in-memory -----------------------------------------------------------------

func (m *MemoryStore) AddHistory(_ context.Context, e types.HistoryEntry) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if e.CreatedAt.IsZero() {
		e.CreatedAt = time.Now().UTC()
	}
	m.history = append(m.history, e)
	return nil
}

func (m *MemoryStore) sortedHistory() []types.HistoryEntry {
	out := append([]types.HistoryEntry(nil), m.history...)
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.After(out[j].CreatedAt)
		}
		return out[i].ID > out[j].ID
	})
	return out
}

func (m *MemoryStore) ListHistory(_ context.Context, q types.HistoryQuery) ([]types.HistoryEntry, string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	limit := clampLimit(q.Limit)
	curNS, curID, haveCur := parseCursor(q.Cursor)
	var out []types.HistoryEntry
	next := ""
	for _, e := range m.sortedHistory() {
		if !matches(e, q) {
			continue
		}
		if haveCur {
			ns := e.CreatedAt.UnixNano()
			if ns > curNS || (ns == curNS && e.ID >= curID) {
				continue
			}
		}
		if len(out) == limit {
			next = makeCursor(out[len(out)-1])
			break
		}
		out = append(out, e)
	}
	return out, next, nil
}

func (m *MemoryStore) GetHistory(_ context.Context, tenantID, id string) (*types.HistoryEntry, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, e := range m.history {
		if e.ID == id && (tenantID == "" || e.TenantID == tenantID) {
			c := e
			return &c, nil
		}
	}
	return nil, nil
}

func (m *MemoryStore) DeleteHistory(_ context.Context, tenantID string, d types.HistoryDelete) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	ids := map[string]bool{}
	for _, id := range d.IDs {
		ids[id] = true
	}
	kept := m.history[:0]
	n := 0
	for _, e := range m.history {
		hit := e.TenantID == tenantID && (d.All || ids[e.ID] || (d.ConversationID != "" && e.ConversationID == d.ConversationID) ||
			(!d.Before.IsZero() && e.CreatedAt.Before(d.Before)))
		if hit {
			n++
			continue
		}
		kept = append(kept, e)
	}
	m.history = kept
	for k, c := range m.summaries { // a summary holds conversation text, so it goes with the conversation
		if c.TenantID == tenantID && (d.All || (d.ConversationID != "" && c.ConversationID == d.ConversationID) || (!d.Before.IsZero() && c.UpdatedAt.Before(d.Before))) {
			delete(m.summaries, k)
		}
	}
	return n, nil
}

func (m *MemoryStore) PurgeHistoryBefore(_ context.Context, t time.Time) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	kept := m.history[:0]
	n := 0
	for _, e := range m.history {
		if e.CreatedAt.Before(t) {
			n++
			continue
		}
		kept = append(kept, e)
	}
	m.history = kept
	for k, c := range m.summaries {
		if c.UpdatedAt.Before(t) {
			delete(m.summaries, k)
		}
	}
	return n, nil
}

func (m *MemoryStore) ListConversations(_ context.Context, tenantID string, limit int) ([]types.ConversationSummary, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	by := map[string]*types.ConversationSummary{}
	for _, e := range m.sortedHistory() { // newest first
		if e.TenantID != tenantID || e.ConversationID == "" {
			continue
		}
		c, ok := by[e.ConversationID]
		if !ok {
			by[e.ConversationID] = &types.ConversationSummary{ConversationID: e.ConversationID, Entries: 1, FirstAt: e.CreatedAt, LastAt: e.CreatedAt, LastProvider: e.Provider, LastModel: e.Model, Title: e.Prompt}
			continue
		}
		c.Entries++
		c.FirstAt = e.CreatedAt // sorted newest first, so the last one seen is the oldest
		c.Title = e.Prompt
	}
	out := make([]types.ConversationSummary, 0, len(by))
	for _, c := range by {
		out = append(out, *c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].LastAt.After(out[j].LastAt) })
	if l := clampLimit(limit); len(out) > l {
		out = out[:l]
	}
	return out, nil
}

func (m *MemoryStore) SetTenantHistory(_ context.Context, tenantID string, off bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.tenants[tenantID]
	if !ok {
		return types.ErrNotFound
	}
	t.NoHistory = off
	m.tenants[tenantID] = t
	return nil
}

func (m *MemoryStore) SetProviderCaps(_ context.Context, id int64, caps []string, source string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.providers[id]
	if !ok {
		return types.ErrNotFound
	}
	p.Caps, p.CapsSource = append([]string(nil), caps...), source
	m.providers[id] = p
	return nil
}

// ---- SQL -----------------------------------------------------------------------

func (s *SQLStore) AddHistory(ctx context.Context, e types.HistoryEntry) error {
	if e.CreatedAt.IsZero() {
		e.CreatedAt = time.Now().UTC()
	}
	data, err := json.Marshal(historyData{Messages: e.Messages, Attachments: e.Attachments, Attempts: e.Attempts, Metadata: e.Metadata})
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO history(id,tenant_id,created_ns,kind,conversation_id,provider,model,own,status,error,system,prompt,response,tokens,latency_ms,truncated,data)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		e.ID, e.TenantID, e.CreatedAt.UnixNano(), e.Kind, e.ConversationID, e.Provider, e.Model, b2i(e.Own), e.Status, e.Error,
		e.System, e.Prompt, e.Response, e.Tokens, e.LatencyMS, b2i(e.Truncated), string(data))
	return err
}

const historyCols = `id,tenant_id,created_ns,kind,conversation_id,provider,model,own,status,error,system,prompt,response,tokens,latency_ms,truncated,data`

func scanHistory(row interface{ Scan(...any) error }) (*types.HistoryEntry, error) {
	var e types.HistoryEntry
	var ns int64
	var own, trunc int
	var data string
	if err := row.Scan(&e.ID, &e.TenantID, &ns, &e.Kind, &e.ConversationID, &e.Provider, &e.Model, &own, &e.Status, &e.Error,
		&e.System, &e.Prompt, &e.Response, &e.Tokens, &e.LatencyMS, &trunc, &data); err != nil {
		return nil, err
	}
	e.CreatedAt = time.Unix(0, ns).UTC()
	e.Own, e.Truncated = own != 0, trunc != 0
	if data != "" {
		var d historyData
		if err := json.Unmarshal([]byte(data), &d); err == nil {
			e.Messages, e.Attachments, e.Attempts, e.Metadata = d.Messages, d.Attachments, d.Attempts, d.Metadata
		}
	}
	return &e, nil
}

// likeEscape makes user text safe inside LIKE ... ESCAPE '\'.
func likeEscape(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `%`, `\%`)
	return strings.ReplaceAll(s, `_`, `\_`)
}

func (s *SQLStore) ListHistory(ctx context.Context, q types.HistoryQuery) ([]types.HistoryEntry, string, error) {
	var where []string
	var args []any
	add := func(cond string, a ...any) { where = append(where, cond); args = append(args, a...) }
	if q.TenantID != "" {
		add("tenant_id=?", q.TenantID)
	}
	if q.Kind != "" {
		add("kind=?", q.Kind)
	}
	if q.Provider != "" {
		add("provider=?", q.Provider)
	}
	if q.Model != "" {
		add("model=?", q.Model)
	}
	if q.ConversationID != "" {
		add("conversation_id=?", q.ConversationID)
	}
	if q.Status != "" {
		add("status=?", q.Status)
	}
	if !q.Since.IsZero() {
		add("created_ns>=?", q.Since.UnixNano())
	}
	if !q.Until.IsZero() {
		add("created_ns<?", q.Until.UnixNano())
	}
	if q.Search != "" {
		like := "%" + likeEscape(q.Search) + "%"
		add(`(prompt LIKE ? ESCAPE '\' OR response LIKE ? ESCAPE '\' OR system LIKE ? ESCAPE '\')`, like, like, like)
	}
	if ns, id, ok := parseCursor(q.Cursor); ok {
		add("(created_ns<? OR (created_ns=? AND id<?))", ns, ns, id)
	}
	limit := clampLimit(q.Limit)
	query := `SELECT ` + historyCols + ` FROM history`
	if len(where) > 0 {
		// #nosec G202 -- where clauses contain only static column filters with ? placeholders
		query += ` WHERE ` + strings.Join(where, " AND ")
	}
	// #nosec G202 -- query is built only from constant fragments written in this function (each filter adds a fixed "col=?" text) and limit, an int clamped to 1..200; every filter value travels in args, never in the SQL text (see TestHistoryFiltersAreNotInjectable).
	query += fmt.Sprintf(` ORDER BY created_ns DESC, id DESC LIMIT %d`, limit+1)
	rows, err := s.db.QueryContext(ctx, query, args...) // #nosec G202 -- see the comment above
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()
	var out []types.HistoryEntry
	for rows.Next() {
		e, err := scanHistory(rows)
		if err != nil {
			return nil, "", err
		}
		out = append(out, *e)
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}
	next := ""
	if len(out) > limit {
		out = out[:limit]
		next = makeCursor(out[len(out)-1])
	}
	return out, next, nil
}

func (s *SQLStore) GetHistory(ctx context.Context, tenantID, id string) (*types.HistoryEntry, error) {
	q, args := `SELECT `+historyCols+` FROM history WHERE id=?`, []any{id}
	if tenantID != "" {
		q, args = q+` AND tenant_id=?`, append(args, tenantID)
	}
	e, err := scanHistory(s.db.QueryRowContext(ctx, q, args...))
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return e, err
}

func (s *SQLStore) DeleteHistory(ctx context.Context, tenantID string, d types.HistoryDelete) (int, error) {
	var conds []string
	args := []any{tenantID}
	if d.All {
		conds = append(conds, "1=1")
	}
	if len(d.IDs) > 0 {
		ph := strings.TrimSuffix(strings.Repeat("?,", len(d.IDs)), ",")
		conds = append(conds, "id IN ("+ph+")")
		for _, id := range d.IDs {
			args = append(args, id)
		}
	}
	if d.ConversationID != "" {
		conds = append(conds, "conversation_id=?")
		args = append(args, d.ConversationID)
	}
	if !d.Before.IsZero() {
		conds = append(conds, "created_ns<?")
		args = append(args, d.Before.UnixNano())
	}
	if len(conds) == 0 {
		return 0, nil
	}
	// #nosec G202 -- every element of conds is a constant fragment with a ? placeholder written in this function; all values travel in args (see TestHistoryFiltersAreNotInjectable).
	res, err := s.db.ExecContext(ctx, `DELETE FROM history WHERE tenant_id=? AND (`+strings.Join(conds, " OR ")+`)`, args...)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	// A summary holds conversation text, so it goes with the conversation.
	switch {
	case d.All:
		_, _ = s.db.ExecContext(ctx, `DELETE FROM context_summaries WHERE tenant_id=?`, tenantID)
	default:
		if d.ConversationID != "" {
			_, _ = s.db.ExecContext(ctx, `DELETE FROM context_summaries WHERE tenant_id=? AND conversation_id=?`, tenantID, d.ConversationID)
		}
		if !d.Before.IsZero() {
			_, _ = s.db.ExecContext(ctx, `DELETE FROM context_summaries WHERE tenant_id=? AND updated_ns<?`, tenantID, d.Before.UnixNano())
		}
	}
	return int(n), nil
}

func (s *SQLStore) PurgeHistoryBefore(ctx context.Context, t time.Time) (int, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM history WHERE created_ns<?`, t.UnixNano())
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	_, _ = s.db.ExecContext(ctx, `DELETE FROM context_summaries WHERE updated_ns<?`, t.UnixNano())
	return int(n), nil
}

func (s *SQLStore) ListConversations(ctx context.Context, tenantID string, limit int) ([]types.ConversationSummary, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT h.conversation_id, COUNT(*), MIN(h.created_ns), MAX(h.created_ns),
		(SELECT provider FROM history x WHERE x.tenant_id=h.tenant_id AND x.conversation_id=h.conversation_id ORDER BY x.created_ns DESC, x.id DESC LIMIT 1),
		(SELECT model FROM history x WHERE x.tenant_id=h.tenant_id AND x.conversation_id=h.conversation_id ORDER BY x.created_ns DESC, x.id DESC LIMIT 1),
		(SELECT prompt FROM history x WHERE x.tenant_id=h.tenant_id AND x.conversation_id=h.conversation_id ORDER BY x.created_ns ASC, x.id ASC LIMIT 1)
		FROM history h WHERE h.tenant_id=? AND h.conversation_id<>'' GROUP BY h.conversation_id ORDER BY MAX(h.created_ns) DESC LIMIT ?`,
		tenantID, clampLimit(limit))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []types.ConversationSummary
	for rows.Next() {
		var c types.ConversationSummary
		var first, last int64
		if err := rows.Scan(&c.ConversationID, &c.Entries, &first, &last, &c.LastProvider, &c.LastModel, &c.Title); err != nil {
			return nil, err
		}
		c.FirstAt, c.LastAt = time.Unix(0, first).UTC(), time.Unix(0, last).UTC()
		out = append(out, c)
	}
	return out, rows.Err()
}

func (s *SQLStore) SetTenantHistory(ctx context.Context, tenantID string, off bool) error {
	res, err := s.db.ExecContext(ctx, `UPDATE tenants SET no_history=? WHERE id=?`, b2i(off), tenantID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return types.ErrNotFound
	}
	return nil
}

func (s *SQLStore) SetProviderCaps(ctx context.Context, id int64, caps []string, source string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE providers SET caps=?, caps_source=? WHERE id=?`, strings.Join(caps, ","), source, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return types.ErrNotFound
	}
	return nil
}

// ---- context summaries -------------------------------------------------------------

func summaryKey(tenantID, conversationID string) string { return tenantID + "|" + conversationID }

func (m *MemoryStore) GetContextSummary(_ context.Context, tenantID, conversationID string) (*types.ContextSummary, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if s, ok := m.summaries[summaryKey(tenantID, conversationID)]; ok {
		return &s, nil
	}
	return nil, nil
}

func (m *MemoryStore) SaveContextSummary(_ context.Context, s types.ContextSummary) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.summaries == nil {
		m.summaries = map[string]types.ContextSummary{}
	}
	if s.UpdatedAt.IsZero() {
		s.UpdatedAt = time.Now().UTC()
	}
	m.summaries[summaryKey(s.TenantID, s.ConversationID)] = s
	return nil
}

func (m *MemoryStore) DeleteContextSummary(_ context.Context, tenantID, conversationID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.summaries, summaryKey(tenantID, conversationID))
	return nil
}

func (s *SQLStore) GetContextSummary(ctx context.Context, tenantID, conversationID string) (*types.ContextSummary, error) {
	var c types.ContextSummary
	var ns int64
	err := s.db.QueryRowContext(ctx, `SELECT tenant_id, conversation_id, summary, covers_until, turns, updated_ns FROM context_summaries WHERE tenant_id=? AND conversation_id=?`,
		tenantID, conversationID).Scan(&c.TenantID, &c.ConversationID, &c.Text, &c.CoversUntil, &c.Turns, &ns)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	c.UpdatedAt = time.Unix(0, ns).UTC()
	return &c, nil
}

func (s *SQLStore) SaveContextSummary(ctx context.Context, c types.ContextSummary) error {
	if c.UpdatedAt.IsZero() {
		c.UpdatedAt = time.Now().UTC()
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO context_summaries(tenant_id, conversation_id, summary, covers_until, turns, updated_ns) VALUES(?,?,?,?,?,?)
		ON CONFLICT(tenant_id, conversation_id) DO UPDATE SET summary=excluded.summary, covers_until=excluded.covers_until, turns=excluded.turns, updated_ns=excluded.updated_ns`,
		c.TenantID, c.ConversationID, c.Text, c.CoversUntil, c.Turns, c.UpdatedAt.UnixNano())
	return err
}

func (s *SQLStore) DeleteContextSummary(ctx context.Context, tenantID, conversationID string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM context_summaries WHERE tenant_id=? AND conversation_id=?`, tenantID, conversationID)
	return err
}
