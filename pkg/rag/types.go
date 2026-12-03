// Package rag is a small, local-first retrieval-augmented-generation layer on top
// of the router: it parses documents, cuts them into chunks, embeds them with ONE
// pinned embedding model per knowledge base, finds the best chunks for a question
// (vector search + keyword search, fused) and asks a chat model to answer from them,
// with citations.
//
// Everything runs in-process. Vectors live in the same SQLite database as the rest
// of airouter (or in memory when the router uses the memory store). Search is an
// exact scan, which is fast up to roughly 100,000 chunks per knowledge base.
package rag

import (
	"context"
	"errors"
	"time"
)

// Limits. They keep one tenant from filling the machine; raise them in code if needed.
const (
	MaxFileBytes      = 20 << 20 // one uploaded file
	MaxChunksPerDoc   = 5000
	MaxChunksPerKB    = 100000
	DefaultChunkToks  = 400 // about 1,600 characters; fits every common embedding model
	MinChunkToks      = 80
	MaxChunkToks      = 1000
	embedBatch        = 64
	maxQueryChars     = 8000
	defaultTopK       = 6
	maxTopK           = 30
	defaultContextTok = 3000
)

// Errors. The server turns them into HTTP status codes.
var (
	ErrExists      = errors.New("already exists")
	ErrNotFound    = errors.New("no such knowledge base or document")
	ErrBadInput    = errors.New("invalid request")
	ErrUnsupported = errors.New("unsupported file type")
	ErrLimit       = errors.New("too big")
	// ErrModelChanged means the embedding model that answered is not the one this
	// knowledge base was built with, so its vectors cannot be compared.
	ErrModelChanged = errors.New("the embedding model changed")
)

// KB is a knowledge base: a set of documents whose chunks share one embedding model.
type KB struct {
	ID          string    `json:"id"`
	TenantID    string    `json:"-"`
	Name        string    `json:"name"`
	Provider    string    `json:"embed_provider,omitempty"` // pinned once the first document is added
	Model       string    `json:"embed_model,omitempty"`
	Dims        int       `json:"dimensions,omitempty"`
	ChunkTokens int       `json:"chunk_tokens"`
	Rev         int64     `json:"-"`
	Docs        int       `json:"documents"`
	Chunks      int       `json:"chunks"`
	CreatedAt   time.Time `json:"created_at"`
}

// Doc is one ingested file.
type Doc struct {
	ID        string    `json:"id"`
	KBID      string    `json:"kb"`
	TenantID  string    `json:"-"`
	Name      string    `json:"name"`
	Kind      string    `json:"kind"` // pdf | docx | html | markdown | text
	Bytes     int       `json:"bytes"`
	Hash      string    `json:"hash"`
	Chunks    int       `json:"chunks"`
	CreatedAt time.Time `json:"created_at"`
}

// Chunk is one searchable piece of a document.
type Chunk struct {
	ID      int64     `json:"id"`
	DocID   string    `json:"doc_id"`
	DocName string    `json:"file"`
	Ord     int       `json:"ord"`
	Text    string    `json:"text"`
	Page    int       `json:"page,omitempty"`
	Section string    `json:"section,omitempty"`
	Tokens  int       `json:"tokens"`
	Vec     []float32 `json:"-"`
}

// Store keeps knowledge bases, documents, chunks and vectors. Every method is
// scoped to one tenant, so one tenant can never read another's chunks.
// ErrNotFound / ErrExists are returned for a missing / duplicate id.
type Store interface {
	CreateKB(ctx context.Context, kb KB) error
	GetKB(ctx context.Context, tenant, id string) (*KB, error)
	ListKBs(ctx context.Context, tenant string) ([]KB, error) // with Docs and Chunks counted
	DeleteKB(ctx context.Context, tenant, id string) error    // with everything in it
	// PinKB records the embedding model of a knowledge base (first document, or reindex).
	PinKB(ctx context.Context, tenant, id, provider, model string, dims int) error
	// AddDoc stores a document with its chunks. replaceID, when set, is deleted in the
	// same step (re-uploading a file with the same name).
	AddDoc(ctx context.Context, tenant, kb string, d Doc, chunks []Chunk, replaceID string) error
	ListDocs(ctx context.Context, tenant, kb string) ([]Doc, error)
	DeleteDoc(ctx context.Context, tenant, kb, doc string) error
	// Load returns every chunk (with vectors and file names) and the current revision.
	Load(ctx context.Context, tenant, kb string) ([]Chunk, int64, error)
	// Rev changes whenever the chunks of a knowledge base change.
	Rev(ctx context.Context, tenant, kb string) (int64, error)
	// ReplaceVectors swaps the vector of the given chunks and pins the new model (reindex).
	ReplaceVectors(ctx context.Context, tenant, kb, provider, model string, dims int, vecs map[int64][]float32) error
}
