package rag

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/mrmhthegreat/airouter/v2/pkg/router"
	"github.com/mrmhthegreat/airouter/v2/pkg/types"
)

// Service is the RAG engine. Make one with New and share it.
type Service struct {
	r  *router.Router
	st Store
	vb VectorBackend // optional: external vector database for new knowledge bases

	// Fetch controls adding pages by address (see FetchOptions).
	Fetch FetchOptions

	cache *indexCache // search indexes; least recently used evicted (see SetCacheLimits)
	locks sync.Map    // tenant/kb -> *sync.Mutex (one writer per knowledge base)
}

// New builds a Service that stores its data next to the router's: in the same SQLite
// database when the router uses one, in memory otherwise.
func New(r *router.Router) (*Service, error) {
	if sq, ok := r.Store().(interface{ DB() *sql.DB }); ok {
		if db := sq.DB(); db != nil {
			st, err := NewSQLStore(db)
			if err != nil {
				return nil, err
			}
			return NewWithStore(r, st), nil
		}
	}
	return NewWithStore(r, NewMemoryStore()), nil
}

// NewWithStore uses a store of your own.
func NewWithStore(r *router.Router, st Store) *Service {
	return &Service{r: r, st: st, cache: newIndexCache(0, 0)}
}

// UseVectorBackend makes new knowledge bases keep their vectors in an external
// vector database (see Qdrant). Knowledge bases that already exist keep theirs
// where they are; one that lives in a backend needs that backend configured to be used.
func (s *Service) UseVectorBackend(vb VectorBackend) { s.vb = vb }

// ConfigureFromEnv applies the operator's environment settings:
//
//	AIROUTER_QDRANT_URL      keep the vectors of new knowledge bases in this Qdrant server
//	AIROUTER_QDRANT_API_KEY  its API key, if it has one
//	AIROUTER_QDRANT_PREFIX   collection name prefix (default airouter_rag)
//	AIROUTER_RAG_URLS        "off" turns off adding pages by address; "private" also allows
//	                         addresses inside your network (default: public addresses only)
//	AIROUTER_RAG_CACHE_MB    memory the search cache may use, in MB (default 768)
func (s *Service) ConfigureFromEnv() {
	if mb, err := strconv.Atoi(strings.TrimSpace(os.Getenv("AIROUTER_RAG_CACHE_MB"))); err == nil && mb > 0 {
		s.SetCacheLimits(0, int64(mb)<<20)
	}
	if u := strings.TrimSpace(os.Getenv("AIROUTER_QDRANT_URL")); u != "" {
		s.UseVectorBackend(NewQdrant(u, os.Getenv("AIROUTER_QDRANT_API_KEY"), os.Getenv("AIROUTER_QDRANT_PREFIX")))
	}
	switch strings.ToLower(strings.TrimSpace(os.Getenv("AIROUTER_RAG_URLS"))) {
	case "off", "false", "0", "no":
		s.Fetch.Disabled = true
	case "private", "all":
		s.Fetch.AllowPrivate = true
	}
}

// backend returns the vector backend a knowledge base uses, or nil for local vectors.
func (s *Service) backend(kb *KB) (VectorBackend, error) {
	if kb.Backend == "" {
		return nil, nil
	}
	if s.vb == nil || s.vb.Name() != kb.Backend {
		return nil, fmt.Errorf("%w: this knowledge base keeps its vectors in %s, which is not set up on this server", ErrBadInput, kb.Backend)
	}
	return s.vb, nil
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
	// LocalVectors keeps this knowledge base's vectors in the SQL database even when
	// an external vector database is configured.
	LocalVectors bool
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
	if s.vb != nil && !o.LocalVectors {
		kb.Backend = s.vb.Name()
	}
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
	kb, err := s.st.GetKB(ctx, tenant, id)
	if err != nil {
		return err
	}
	if be, err := s.backend(kb); err != nil {
		return err
	} else if be != nil && kb.Dims > 0 {
		if err := be.DeleteKB(ctx, tenant, id, kb.Dims); err != nil {
			return err
		}
	}
	s.drop(tenant, id)
	return s.st.DeleteKB(ctx, tenant, id)
}

func (s *Service) DeleteDoc(ctx context.Context, tenant, kbid, doc string) error {
	defer s.lock(tenant, kbid)()
	kb, err := s.st.GetKB(ctx, tenant, kbid)
	if err != nil {
		return err
	}
	if be, err := s.backend(kb); err != nil {
		return err
	} else if be != nil && kb.Dims > 0 {
		if err := be.DeleteDoc(ctx, tenant, kbid, kb.Dims, doc); err != nil {
			return err
		}
	}
	return s.st.DeleteDoc(ctx, tenant, kbid, doc)
}

func (s *Service) drop(tenant, kb string) {
	s.cache.drop(key(tenant, kb))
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
	retries         int // extra attempts for a batch that failed (ingest and reindex only)
}

// embedRetryDelay is the pause before the first retry of a failed batch (it doubles).
var embedRetryDelay = 400 * time.Millisecond

// embedMaxWait is the longest an ingest waits for providers that are cooling down.
var embedMaxWait = 30 * time.Second

// retryWait says whether a failed embedding batch is worth another try and how long
// to wait first. Wrong settings (a changed model, a bad request) never improve; a
// provider that says when it will be back is waited for, if that is soon enough;
// anything else gets the short back-off.
func retryWait(err error, backoff time.Duration) (time.Duration, bool) {
	if errors.Is(err, ErrModelChanged) || errors.Is(err, types.ErrBadRequest) || noEmbedProvider(err) {
		return 0, false
	}
	var ex *types.ExhaustedError
	if errors.As(err, &ex) {
		if ex.RetryAfter > embedMaxWait {
			return 0, false
		}
		return ex.RetryAfter + 100*time.Millisecond, true
	}
	return backoff, true
}

// Notes for knowledge bases without vectors.
const (
	noteKeywordOnly = "no embedding provider is set up, so this file can only be found by its words. " +
		"Add one (category embed) and run reindex to search by meaning too"
	noteStillKeyword = "this knowledge base was started without an embedding provider and searches by words only; " +
		"run reindex to search by meaning too"
)

// noEmbedProvider reports whether embedding failed because no provider is set up for it
// (rather than being busy or broken).
func noEmbedProvider(err error) bool {
	if errors.Is(err, types.ErrNoProviders) {
		return true
	}
	var ex *types.ExhaustedError
	if !errors.As(err, &ex) || len(ex.Reasons) == 0 {
		return false
	}
	for _, why := range ex.Reasons {
		if !strings.HasPrefix(why, "no API key") {
			return false
		}
	}
	return true
}

func joinNotes(a, b string) string {
	if a == "" {
		return b
	}
	return a + "; " + b
}

// truncRunes cuts s to at most n bytes without splitting a UTF-8 character.
func truncRunes(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

func (s *Service) embedderFor(tenant string, kb *KB) *embedder {
	return &embedder{s: s, tenant: tenant, provider: kb.Provider, model: kb.Model, dims: kb.Dims, retries: 2}
}

// batch embeds one batch and checks the answer: the right number of vectors, from the
// pinned model. (The router itself already refuses vectors of the wrong size.)
func (e *embedder) batch(ctx context.Context, texts []string) (*types.EmbedResponse, error) {
	resp, err := e.s.r.Embed(ctx, types.EmbedRequest{TenantID: e.tenant, Texts: texts, Provider: e.provider, Dimensions: e.dims, NoHistory: true})
	if err != nil {
		return nil, err
	}
	if len(resp.Vectors) != len(texts) {
		return nil, fmt.Errorf("the embedding provider returned %d vectors for %d texts", len(resp.Vectors), len(texts))
	}
	if e.model != "" && resp.Model != e.model {
		return nil, fmt.Errorf("%w: this knowledge base uses %q but %q answered; vectors of different models cannot be compared. Run reindex to switch models on purpose", ErrModelChanged, e.model, resp.Model)
	}
	return resp, nil
}

func (e *embedder) embed(ctx context.Context, texts []string) ([][]float32, error) {
	var out [][]float32
	for from := 0; from < len(texts); from += embedBatch {
		to := from + embedBatch
		if to > len(texts) {
			to = len(texts)
		}
		resp, err := e.batch(ctx, texts[from:to])
		for attempt, backoff := 0, embedRetryDelay; err != nil && attempt < e.retries && ctx.Err() == nil; attempt++ {
			wait, ok := retryWait(err, backoff)
			if !ok {
				break
			}
			select {
			case <-time.After(wait):
				backoff *= 2
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			resp, err = e.batch(ctx, texts[from:to])
		}
		if err != nil {
			return nil, err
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

// IngestOptions are the optional settings of one file.
type IngestOptions struct {
	// Meta labels the file (department=hr, year=2025 ...); searches can filter on it.
	Meta map[string]string
	// Source is the address the file came from (set by IngestURL). Adding the same
	// source again replaces the earlier copy.
	Source string
	// OCR reads scanned PDF pages: "" (auto: local tesseract when installed),
	// "off", "tesseract", or "vision" (a vision model through the router; the page
	// pictures are sent to that provider).
	OCR         string
	OCRLanguage string // tesseract language (default eng)
	OCRProvider string // pin the provider for OCR=vision
}

// Ingest parses, chunks, embeds and stores one file. The same bytes added twice are
// skipped; a file with the same name and new content replaces the old one. Without any
// embedding provider the file is stored for keyword search (see KB.KeywordOnly).
func (s *Service) Ingest(ctx context.Context, tenant, kbid, name string, data []byte) (*IngestResult, error) {
	return s.IngestWith(ctx, tenant, kbid, name, data, IngestOptions{})
}

// IngestURL fetches a web page (or a PDF, Word or text file) and adds it. It makes
// a request from the server, so it refuses private network addresses unless the
// operator allowed them (see FetchOptions).
func (s *Service) IngestURL(ctx context.Context, tenant, kbid, rawURL string, o IngestOptions) (*IngestResult, error) {
	if _, err := s.st.GetKB(ctx, tenant, kbid); err != nil { // do not fetch for a knowledge base that is not there
		return nil, err
	}
	f, err := s.Fetch.fetchURL(ctx, rawURL)
	if err != nil {
		return nil, err
	}
	o.Source = f.Source
	return s.IngestWith(ctx, tenant, kbid, f.Name, f.Data, o)
}

// extract reads a file into sections; scanned PDF pages go through OCR when it is available.
func (s *Service) extract(ctx context.Context, tenant, name string, data []byte, o IngestOptions) (kind string, secs []Section, note string, err error) {
	if !strings.EqualFold(filepath.Ext(name), ".pdf") && !bytes.HasPrefix(data, []byte("%PDF-")) {
		kind, secs, err = Extract(ctx, name, data)
		return
	}
	if len(data) == 0 {
		return "", nil, "", fmt.Errorf("%w: %s is empty", ErrBadInput, name)
	}
	pr, err := readPDF(ctx, data)
	if err != nil {
		return "pdf", nil, "", err
	}
	secs = pr.Secs
	if len(pr.Blank) > 0 {
		eng, why := s.pickOCR(tenant, o.OCR, o.OCRLanguage, o.OCRProvider)
		if eng != nil {
			var more []Section
			var n string
			if perr := protect(func() { more, n = s.ocrPages(ctx, pr, data, eng) }); perr != nil {
				return "pdf", nil, "", perr
			}
			secs = append(secs, more...)
			sort.SliceStable(secs, func(i, j int) bool { return secs[i].Page < secs[j].Page })
			note = n
		} else if len(pr.Secs) > 0 && len(pr.Blank) < pr.Pages {
			note = fmt.Sprintf("%d of %d page(s) have no text and were skipped (%s)", len(pr.Blank), pr.Pages, why)
		}
		if len(secs) == 0 {
			msg := "this PDF has no text layer (a scan?)"
			if eng == nil {
				msg += ": " + why
			} else if note != "" {
				msg += ": " + note
			}
			return "pdf", nil, "", fmt.Errorf("%w: %s", ErrBadInput, msg)
		}
	}
	return "pdf", secs, note, nil
}

// IngestWith is Ingest with options.
func (s *Service) IngestWith(ctx context.Context, tenant, kbid, name string, data []byte, o IngestOptions) (*IngestResult, error) {
	name = filepath.Base(strings.TrimSpace(name))
	if name == "" || name == "." {
		name = "document.txt"
	}
	if len(data) > MaxFileBytes {
		return nil, fmt.Errorf("%w: %s is larger than %d MB", ErrLimit, name, MaxFileBytes>>20)
	}
	meta, err := cleanMeta(o.Meta)
	if err != nil {
		return nil, err
	}
	defer s.lock(tenant, kbid)()
	kb, err := s.st.GetKB(ctx, tenant, kbid)
	if err != nil {
		return nil, err
	}
	be, err := s.backend(kb)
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
			if sameMeta(d.Meta, meta) && (o.Source == "" || d.Source == o.Source) {
				dd := d
				return &IngestResult{Doc: &dd, Chunks: d.Chunks, Skipped: true, Note: "the same content is already in this knowledge base"}, nil
			}
			replace = d.ID // same content with new labels: store it again
			break
		}
		if (o.Source != "" && d.Source == o.Source) || (o.Source == "" && d.Name == name) {
			replace = d.ID
		}
	}
	kind, secs, note, err := s.extract(ctx, tenant, name, data, o)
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
	var vecs [][]float32
	if kb.KeywordOnly { // stays that way until reindex, so that all its files are searched alike
		note = joinNotes(note, noteStillKeyword)
	} else if vecs, err = emb.embed(ctx, texts); err != nil {
		if kb.Model != "" || kb.Provider != "" || !noEmbedProvider(err) {
			return nil, err
		}
		vecs, note = nil, joinNotes(note, noteKeywordOnly)
	}
	external := be != nil && vecs != nil
	chunks := make([]Chunk, len(pieces))
	for i, p := range pieces {
		chunks[i] = Chunk{Ord: i, Text: p.Text, Page: p.Page, Section: p.Section, Tokens: p.Tokens}
		if be == nil && vecs != nil {
			chunks[i].Vec = vecs[i]
		}
	}
	doc := Doc{ID: newID(), KBID: kbid, TenantID: tenant, Name: name, Kind: kind, Bytes: len(data), Hash: hash, CreatedAt: time.Now(), Meta: meta, Source: o.Source}
	if emb.changed {
		if err := s.st.PinKB(ctx, tenant, kbid, emb.provider, emb.model, emb.dims); err != nil {
			return nil, err
		}
	}
	// With an external vector database the earlier copy of a file stays until the new
	// one is fully stored there, so a failure leaves the old copy as it was.
	sqlReplace := replace
	if external {
		sqlReplace = ""
	}
	if err := s.st.AddDoc(ctx, tenant, kbid, doc, chunks, sqlReplace); err != nil {
		return nil, err
	}
	if external {
		pts := make([]VectorPoint, len(chunks))
		for i, c := range chunks {
			pts[i] = VectorPoint{ID: c.ID, DocID: doc.ID, Meta: meta, Vec: vecs[i]}
		}
		if err := be.Upsert(ctx, tenant, kbid, emb.dims, pts); err != nil {
			_ = s.st.DeleteDoc(ctx, tenant, kbid, doc.ID)         // do not keep text that has no vectors
			_ = be.DeleteDoc(ctx, tenant, kbid, emb.dims, doc.ID) // nor the points that got in before the failure
			return nil, err
		}
		if replace != "" {
			if err := s.st.DeleteDoc(ctx, tenant, kbid, replace); err != nil {
				return nil, fmt.Errorf("%s was added, but its earlier copy could not be removed: %w", name, err)
			}
			_ = be.DeleteDoc(ctx, tenant, kbid, emb.dims, replace)
		}
	}
	doc.Chunks = len(chunks)
	return &IngestResult{Doc: &doc, Chunks: len(chunks), Tokens: emb.totalTok, Replaced: replace != "", Note: note}, nil
}

// Reindex re-embeds every chunk, to move a knowledge base to another embedding
// provider or model, or to give one that was started without an embedding provider its vectors. Search keeps using the old vectors until it is finished.
func (s *Service) Reindex(ctx context.Context, tenant, kbid, provider string) (*KB, error) {
	defer s.lock(tenant, kbid)()
	kb, err := s.st.GetKB(ctx, tenant, kbid)
	if err != nil {
		return nil, err
	}
	be, err := s.backend(kb)
	if err != nil {
		return nil, err
	}
	chunks, _, err := s.st.Load(ctx, tenant, kbid)
	if err != nil {
		return nil, err
	}
	if len(chunks) == 0 {
		return nil, fmt.Errorf("%w: the knowledge base is empty; add a document instead", ErrBadInput)
	}
	emb := &embedder{s: s, tenant: tenant, provider: provider, retries: 2}
	texts := make([]string, len(chunks))
	for i, c := range chunks {
		texts[i] = embedText(c.Section, c.Text)
	}
	vecs, err := emb.embed(ctx, texts)
	if err != nil {
		return nil, err
	}
	m := make(map[int64][]float32, len(chunks))
	if be != nil {
		pts := make([]VectorPoint, len(chunks))
		for i, c := range chunks {
			pts[i] = VectorPoint{ID: c.ID, DocID: c.DocID, Meta: c.Meta, Vec: vecs[i]}
		}
		if err := be.Upsert(ctx, tenant, kbid, emb.dims, pts); err != nil {
			return nil, err
		}
	} else {
		for i, c := range chunks {
			m[c.ID] = vecs[i]
		}
	}
	if err := s.st.ReplaceVectors(ctx, tenant, kbid, emb.provider, emb.model, emb.dims, m); err != nil {
		return nil, err
	}
	if be != nil && kb.Dims > 0 && kb.Dims != emb.dims {
		_ = be.DeleteKB(ctx, tenant, kbid, kb.Dims) // the old vectors, in the collection for the old size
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
	// Filter keeps only files whose metadata has every one of these values.
	Filter map[string]string `json:"filter,omitempty"`
	// Rerank has a chat model re-score the best candidates and reorder them, which
	// finds the right passage more often at the cost of one more model call.
	Rerank         bool   `json:"rerank,omitempty"`
	RerankProvider string `json:"rerank_provider,omitempty"`
}

// SearchResult is what a search found.
type SearchResult struct {
	Hits       []Hit  `json:"hits"`
	Mode       string `json:"mode"`               // the mode that was used
	Degraded   string `json:"degraded,omitempty"` // why keyword search alone was used, when it was
	Chunks     int    `json:"chunks_searched"`
	Model      string `json:"embed_model,omitempty"`
	Reranked   bool   `json:"reranked,omitempty"`
	RerankNote string `json:"rerank_note,omitempty"` // why reranking was skipped, when it was
}

func (s *Service) index(ctx context.Context, tenant, kbid string) (*index, error) {
	rev, err := s.st.Rev(ctx, tenant, kbid)
	if err != nil {
		return nil, err
	}
	k := key(tenant, kbid)
	if ix := s.cache.get(k, rev); ix != nil {
		return ix, nil
	}
	return s.cache.build(ctx, k, rev, func() (*index, error) {
		kb, err := s.st.GetKB(ctx, tenant, kbid)
		if err != nil {
			return nil, err
		}
		chunks, rev, err := s.st.Load(ctx, tenant, kbid)
		if err != nil {
			return nil, err
		}
		return buildIndex(*kb, chunks, rev), nil
	})
}

// Search finds the chunks that best answer the query: vector similarity and keyword
// match, merged by rank. When the embedding provider is unavailable, hybrid search
// falls back to keywords and says so in Degraded.
func (s *Service) Search(ctx context.Context, tenant string, req SearchRequest) (*SearchResult, error) {
	q := strings.TrimSpace(req.Query)
	if q == "" {
		return nil, fmt.Errorf("%w: query is required", ErrBadInput)
	}
	q = truncRunes(q, maxQueryChars)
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
	filter, err := cleanMeta(req.Filter)
	if err != nil {
		return nil, err
	}
	ix, err := s.index(ctx, tenant, req.KB)
	if err != nil {
		return nil, err
	}
	be, err := s.backend(&ix.kb)
	if err != nil {
		return nil, err
	}
	res := &SearchResult{Mode: mode, Chunks: len(ix.chunks), Model: ix.kb.Model, Hits: []Hit{}}
	if len(ix.chunks) == 0 {
		return res, nil
	}
	mask := ix.mask(filter)
	pool := k * 4
	if pool < 20 {
		pool = 20
	}
	var vec, kw []scored
	switch {
	case mode == "keyword":
	case ix.kb.Model == "" && mode == "vector":
		return nil, fmt.Errorf("%w: this knowledge base has no vectors: set up an embedding provider and run reindex, or search with mode keyword", ErrBadInput)
	case ix.kb.Model == "":
		res.Mode, res.Degraded = "keyword", noteStillKeyword
	default:
		emb := &embedder{s: s, tenant: tenant, provider: ix.kb.Provider, model: ix.kb.Model, dims: ix.kb.Dims}
		qv, err := emb.embed(ctx, []string{q})
		if err == nil {
			normalize(qv[0])
			if be != nil {
				var vh []VectorHit
				vh, err = be.Search(ctx, tenant, req.KB, ix.kb.Dims, qv[0], pool, filter)
				for _, h := range vh {
					if i, ok := ix.byID[h.ID]; ok && (mask == nil || mask[i]) {
						vec = append(vec, scored{i, h.Score})
					}
				}
			} else {
				vec = ix.vectorTop(qv[0], pool, mask)
			}
		}
		switch {
		case err == nil:
			if req.MinScore > 0 {
				keep := vec[:0]
				for _, v := range vec {
					if v.s >= req.MinScore {
						keep = append(keep, v)
					}
				}
				vec = keep
			}
		case mode == "vector" || errors.Is(err, ErrModelChanged) || ctx.Err() != nil:
			return nil, err
		default:
			res.Mode, res.Degraded = "keyword", "vector search failed ("+err.Error()+"), so only keywords were used"
		}
	}
	if res.Mode != "vector" {
		kw = ix.keywordTop(q, pool, mask)
	}
	limit := k
	if req.Rerank {
		limit = k * 3
		if limit < 12 {
			limit = 12
		}
		if limit > maxRerankPool {
			limit = maxRerankPool
		}
	}
	res.Hits = ix.fuse(vec, kw, limit)
	if req.Rerank && len(res.Hits) > 1 {
		if re, err := s.rerank(ctx, tenant, q, res.Hits, req.RerankProvider); err != nil {
			res.RerankNote = "reranking was skipped: " + err.Error()
		} else {
			res.Hits, res.Reranked = re, true
		}
	}
	if len(res.Hits) > k {
		res.Hits = res.Hits[:k]
	}
	return res, nil
}
