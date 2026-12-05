package rag

import "context"

// VectorPoint is one chunk's vector going to an external vector database.
type VectorPoint struct {
	ID    int64 // the chunk id
	DocID string
	Meta  map[string]string // the document's metadata, so the database can filter on it
	Vec   []float32
}

// VectorHit is one match from an external vector database.
type VectorHit struct {
	ID    int64
	Score float64 // cosine similarity
}

// VectorBackend keeps vectors outside the SQL database, for knowledge bases too big
// to scan in memory. The text, metadata and keyword index stay where they are; only
// the vectors move. Every call is scoped to one tenant and knowledge base.
// Implementations must be safe for concurrent use.
type VectorBackend interface {
	Name() string // stored on the knowledge base, e.g. "qdrant"
	Upsert(ctx context.Context, tenant, kb string, dims int, pts []VectorPoint) error
	Search(ctx context.Context, tenant, kb string, dims int, q []float32, n int, filter map[string]string) ([]VectorHit, error)
	DeleteDoc(ctx context.Context, tenant, kb string, dims int, doc string) error
	DeleteKB(ctx context.Context, tenant, kb string, dims int) error
}
