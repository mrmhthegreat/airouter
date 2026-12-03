package rag

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/mrmhthegreat/airouter/pkg/router"
	"github.com/mrmhthegreat/airouter/pkg/types"
)

// Service is the RAG engine. Make one with New and share it.
type Service struct {
	r  *router.Router
	st Store

	mu    sync.Mutex
	cache map[string]*index
	locks sync.Map // tenant/kb -> *sync.Mutex (one writer per knowledge base)
}

// New builds a Service that stores its data next to the router's: in the same SQLite
// database when the router uses one, in memory otherwise.
func New(r *router.Router) (*Service, error) {
	if sq, ok := r.Store().(interface{ DB() *sql.DB }); ok {
		st, err := NewSQLStore(sq.DB())
		if err != nil {
			return nil, err
		}
		return NewWithStore(r, st), nil
	}
	return NewWithStore(r, NewMemoryStore()), nil
}

// NewWithStore uses a store of your own.
func NewWithStore(r *router.Router, st Store) *Service {
	return &Service{r: r, st: st, cache: map[string]*index{}}
}

var idRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,47}$`)

func slug(name string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(strings.TrimSpace(name)) {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			b.WriteRune(r)
			dash = false
		case b.Len() > 0 && !dash:
			b.WriteByte('-')
			dash = true
		}
	}
	s := strings.Trim(b.String(), "-")
	if len(s) > 48 {
		s = strings.Trim(s[:48], "-")
	}
	return s
}

func newID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func (s *Service) lock(tenant, kb string) func() {
	v, _ := s.locks.LoadOrStore(key(tenant, kb), &sync.Mutex{})
	m := v.(*sync.Mutex)
	m.Lock()
	return m.Unlock
}

// ----- knowledge bases ------------------------------------------------------

// CreateOptions are the settings of a new knowledge base.
type CreateOptions struct {
	ID            string // optional; made from the name when empty
	Name          string
	EmbedProvider string // optional: pin the embedding provider from the start
	ChunkTokens   int    // optional: chunk size (default 400)
}

// CreateKB makes an empty knowledge base. Its embedding model is pinned when the
// first document is added.
func (s *Service) CreateKB(ctx context.Context, tenant string, o CreateOptions) (*KB, error) {
	o.Name = strings.TrimSpace(o.Name)
	if o.Name == "" {
		return nil, fmt.Errorf("%w: a name is required", ErrBadInput)
	}
	if o.ID == "" {
		o.ID = slug(o.Name)
	}
	if !idRE.MatchString(o.ID) {
		return nil, fmt.Errorf("%w: id must be 1-48 characters: a-z, 0-9, - or _", ErrBadInput)
	}
	if o.ChunkTokens == 0 {
		o.ChunkTokens = DefaultChunkToks
	}
	if o.ChunkTokens < MinChunkToks || o.ChunkTokens > MaxChunkToks {
		return nil, fmt.Errorf("%w: chunk_tokens must be between %d and %d", ErrBadInput, MinChunkToks, MaxChunkToks)
	}
	kb := KB{ID: o.ID, TenantID: tenant, Name: o.Name, Provider: o.EmbedProvider, ChunkTokens: o.ChunkTokens, CreatedAt: time.Now()}
	if err := s.st.CreateKB(ctx, kb); err != nil {
		if errors.Is(err, ErrExists) {
			return nil, fmt.Errorf("%w: a knowledge base %q already exists", ErrExists, o.ID)
		}
		return nil, err
	}
	return s.st.GetKB(ctx, tenant, o.ID)
}

func (s *Service) GetKB(ctx context.Context, tenant, id string) (*KB, error) {
	return s.st.GetKB(ctx, tenant, id)
}
func (s *Service) ListKBs(ctx context.Context, tenant string) ([]KB, error) {
	return s.st.ListKBs(ctx, tenant)
}
func (s *Service) ListDocs(ctx context.Context, tenant, kb string) ([]Doc, error) {
	return s.st.ListDocs(ctx, tenant, kb)
}

func (s *Service) DeleteKB(ctx context.Context, tenant, id string) error {
	defer s.lock(tenant, id)()
	s.drop(tenant, id)
	return s.st.DeleteKB(ctx, tenant, id)
}

func (s *Service) DeleteDoc(ctx context.Context, tenant, kb, doc string) error {
	defer s.lock(tenant, kb)()
	return s.st.DeleteDoc(ctx, tenant, kb, doc)
}

func (s *Service) drop(tenant, kb string) {
	s.mu.Lock()
	delete(s.cache, key(tenant, kb))
	s.mu.Unlock()
}

// ----- embedding ------------------------------------------------------------

// embedder embeds texts with the knowledge base's pinned model. For a knowledge base
// that has none yet, the first answer decides it and the rest of the batches follow.
type embedder struct {
	s               *Service
	tenant          string
	provider, model string
	dims            int
	changed         bool // the pin was set by this embedder
	totalTok        int
}

func (s *Service) embedderFor(tenant string, kb *KB) *embedder {
	return &embedder{s: s, tenant: tenant, provider: kb.Provider, model: kb.Model, dims: kb.Dims}
}

func (e *embedder) embed(ctx context.Context, texts []string) ([][]float32, error) {
	var out [][]float32
	for from := 0; from < len(texts); from += embedBatch {
		to := from + embedBatch
		if to > len(texts) {
			to = len(texts)
		}
		resp, err := e.s.r.Embed(ctx, types.EmbedRequest{TenantID: e.tenant, Texts: texts[from:to], Provider: e.provider, Dimensions: e.dims, NoHistory: true})
		if err != nil {
			return nil, err
		}
		if len(resp.Vectors) != to-from {
			return nil, fmt.Errorf("the embedding provider returned %d vectors for %d texts", len(resp.Vectors), to-from)
		}
		if e.model != "" && resp.Model != e.model {
			return nil, fmt.Errorf("%w: this knowledge base uses %q but %q answered; vectors of different models cannot be compared. Run reindex to switch models on purpose", ErrModelChanged, e.model, resp.Model)
		}
		if e.model == "" { // first answer: everything after it must come from the same place
			e.provider, e.model, e.dims, e.changed = resp.Provider, resp.Model, resp.Dimensions, true
		}
		e.totalTok += resp.Tokens
		out = append(out, resp.Vectors...)
	}
	return out, nil
}

func embedText(section, text string) string {
	if section != "" {
		return section + "\n" + text
	}
	return text
}

// ----- ingestion ------------------------------------------------------------

// IngestResult says what happened to one file.
type IngestResult struct {
	Doc      *Doc   `json:"document,omitempty"`
	Chunks   int    `json:"chunks"`
	Tokens   int    `json:"tokens"` // estimated embedding tokens used
	Skipped  bool   `json:"skipped,omitempty"`
	Replaced bool   `json:"replaced,omitempty"`
	Note     string `json:"note,omitempty"`
}

// Ingest parses, chunks, embeds and stores one file. The same bytes added twice are
// skipped; a file with the same name and new content replaces the old one.
func (s *Service) Ingest(ctx context.Context, tenant, kbid, name string, data []byte) (*IngestResult, error) {
	name = filepath.Base(strings.TrimSpace(name))
	if name == "" || name == "." {
		name = "document.txt"
	}
	if len(data) > MaxFileBytes {
		return nil, fmt.Errorf("%w: %s is larger than %d MB", ErrLimit, name, MaxFileBytes>>20)
	}
	defer s.lock(tenant, kbid)()
	kb, err := s.st.GetKB(ctx, tenant, kbid)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(data)
	hash := hex.EncodeToString(sum[:])
	docs, err := s.st.ListDocs(ctx, tenant, kbid)
	if err != nil {
		return nil, err
	}
	replace := ""
	for _, d := range docs {
		if d.Hash == hash {
			dd := d
			return &IngestResult{Doc: &dd, Chunks: d.Chunks, Skipped: true, Note: "the same content is already in this knowledge base"}, nil
		}
		if d.Name == name {
			replace = d.ID
		}
	}
	kind, secs, err := Extract(ctx, name, data)
	if err != nil {
		return nil, err
	}
	pieces := Split(secs, kb.ChunkTokens)
	if len(pieces) == 0 {
		return nil, fmt.Errorf("%w: no text found in %s", ErrBadInput, name)
	}
	if len(pieces) > MaxChunksPerDoc {
		return nil, fmt.Errorf("%w: %s would make %d chunks (limit %d per file); split it into smaller files", ErrLimit, name, len(pieces), MaxChunksPerDoc)
	}
	if kb.Chunks+len(pieces) > MaxChunksPerKB {
		return nil, fmt.Errorf("%w: this knowledge base is full (%d chunks)", ErrLimit, MaxChunksPerKB)
	}
	texts := make([]string, len(pieces))
	for i, p := range pieces {
		texts[i] = embedText(p.Section, p.Text)
	}
	emb := s.embedderFor(tenant, kb)
	vecs, err := emb.embed(ctx, texts)
	if err != nil {
		return nil, err
	}
	chunks := make([]Chunk, len(pieces))
	for i, p := range pieces {
		chunks[i] = Chunk{Ord: i, Text: p.Text, Page: p.Page, Section: p.Section, Tokens: p.Tokens, Vec: vecs[i]}
	}
	doc := Doc{ID: newID(), KBID: kbid, TenantID: tenant, Name: name, Kind: kind, Bytes: len(data), Hash: hash, CreatedAt: time.Now()}
	if emb.changed {
		if err := s.st.PinKB(ctx, tenant, kbid, emb.provider, emb.model, emb.dims); err != nil {
			return nil, err
		}
	}
	if err := s.st.AddDoc(ctx, tenant, kbid, doc, chunks, replace); err != nil {
		return nil, err
	}
	doc.Chunks = len(chunks)
	return &IngestResult{Doc: &doc, Chunks: len(chunks), Tokens: emb.totalTok, Replaced: replace != ""}, nil
}

// Reindex re-embeds every chunk, to move a knowledge base to another embedding
// provider or model. Search keeps using the old vectors until it is finished.
func (s *Service) Reindex(ctx context.Context, tenant, kbid, provider string) (*KB, error) {
	defer s.lock(tenant, kbid)()
	if _, err := s.st.GetKB(ctx, tenant, kbid); err != nil {
		return nil, err
	}
	chunks, _, err := s.st.Load(ctx, tenant, kbid)
	if err != nil {
		return nil, err
	}
	if len(chunks) == 0 {
		return nil, fmt.Errorf("%w: the knowledge base is empty; add a document instead", ErrBadInput)
	}
	emb := &embedder{s: s, tenant: tenant, provider: provider}
	texts := make([]string, len(chunks))
	for i, c := range chunks {
		texts[i] = embedText(c.Section, c.Text)
	}
	vecs, err := emb.embed(ctx, texts)
	if err != nil {
		return nil, err
	}
	m := make(map[int64][]float32, len(chunks))
	for i, c := range chunks {
		m[c.ID] = vecs[i]
	}
	if err := s.st.ReplaceVectors(ctx, tenant, kbid, emb.provider, emb.model, emb.dims, m); err != nil {
		return nil, err
	}
	s.drop(tenant, kbid)
	return s.st.GetKB(ctx, tenant, kbid)
}

// ----- search ---------------------------------------------------------------

// SearchRequest is a search in one knowledge base.
type SearchRequest struct {
	KB       string  `json:"kb"`
	Query    string  `json:"query"`
	K        int     `json:"k,omitempty"`         // results (default 6, at most 30)
	Mode     string  `json:"mode,omitempty"`      // hybrid (default) | vector | keyword
	MinScore float64 `json:"min_score,omitempty"` // drop vector matches below this cosine similarity (0 = keep all)
}

// SearchResult is what a search found.
type SearchResult struct {
	Hits     []Hit  `json:"hits"`
	Mode     string `json:"mode"`               // the mode that was used
	Degraded string `json:"degraded,omitempty"` // why keyword search alone was used, when it was
	Chunks   int    `json:"chunks_searched"`
	Model    string `json:"embed_model,omitempty"`
}

func (s *Service) index(ctx context.Context, tenant, kbid string) (*index, error) {
	rev, err := s.st.Rev(ctx, tenant, kbid)
	if err != nil {
		return nil, err
	}
	k := key(tenant, kbid)
	s.mu.Lock()
	ix := s.cache[k]
	s.mu.Unlock()
	if ix != nil && ix.rev == rev {
		return ix, nil
	}
	kb, err := s.st.GetKB(ctx, tenant, kbid)
	if err != nil {
		return nil, err
	}
	chunks, rev, err := s.st.Load(ctx, tenant, kbid)
	if err != nil {
		return nil, err
	}
	ix = buildIndex(*kb, chunks, rev)
	s.mu.Lock()
	if len(s.cache) >= 12 { // keep memory bounded: drop everything, it is rebuilt on demand
		s.cache = map[string]*index{}
	}
	s.cache[k] = ix
	s.mu.Unlock()
	return ix, nil
}

// Search finds the chunks that best answer the query: vector similarity and keyword
// match, merged by rank. When the embedding provider is unavailable, hybrid search
// falls back to keywords and says so in Degraded.
func (s *Service) Search(ctx context.Context, tenant string, req SearchRequest) (*SearchResult, error) {
	q := strings.TrimSpace(req.Query)
	if q == "" {
		return nil, fmt.Errorf("%w: query is required", ErrBadInput)
	}
	if len(q) > maxQueryChars {
		q = q[:maxQueryChars]
	}
	k := req.K
	if k <= 0 {
		k = defaultTopK
	}
	if k > maxTopK {
		k = maxTopK
	}
	mode := req.Mode
	switch mode {
	case "":
		mode = "hybrid"
	case "hybrid", "vector", "keyword":
	default:
		return nil, fmt.Errorf("%w: mode must be hybrid, vector or keyword", ErrBadInput)
	}
	ix, err := s.index(ctx, tenant, req.KB)
	if err != nil {
		return nil, err
	}
	res := &SearchResult{Mode: mode, Chunks: len(ix.chunks), Model: ix.kb.Model, Hits: []Hit{}}
	if len(ix.chunks) == 0 {
		return res, nil
	}
	pool := k * 4
	if pool < 20 {
		pool = 20
	}
	var vec, kw []scored
	if mode != "keyword" {
		emb := &embedder{s: s, tenant: tenant, provider: ix.kb.Provider, model: ix.kb.Model, dims: ix.kb.Dims}
		qv, err := emb.embed(ctx, []string{q})
		switch {
		case err == nil:
			normalize(qv[0])
			vec = ix.vectorTop(qv[0], pool)
			if req.MinScore > 0 {
				keep := vec[:0]
				for _, v := range vec {
					if v.s >= req.MinScore {
						keep = append(keep, v)
					}
				}
				vec = keep
			}
		case mode == "vector" || errors.Is(err, ErrModelChanged):
			return nil, err
		default:
			res.Mode, res.Degraded = "keyword", "the embedding provider failed ("+err.Error()+"), so only keywords were used"
		}
	}
	if res.Mode != "vector" {
		kw = ix.keywordTop(q, pool)
	}
	res.Hits = ix.fuse(vec, kw, k)
	return res, nil
}
