package rag

import (
	"context"
	"sort"
	"sync"
	"time"
)

// MemoryStore keeps everything in memory (used with the router's memory store, and in tests).
type MemoryStore struct {
	mu     sync.Mutex
	kbs    map[string]*KB            // tenant/id
	docs   map[string]map[string]Doc // tenant/kb -> doc id
	chunks map[string][]Chunk        // tenant/kb
	next   int64
}

func NewMemoryStore() *MemoryStore {
	return &MemoryStore{kbs: map[string]*KB{}, docs: map[string]map[string]Doc{}, chunks: map[string][]Chunk{}}
}

func key(tenant, id string) string { return tenant + "/" + id }

func (m *MemoryStore) CreateKB(_ context.Context, kb KB) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := key(kb.TenantID, kb.ID)
	if m.kbs[k] != nil {
		return ErrExists
	}
	if kb.CreatedAt.IsZero() {
		kb.CreatedAt = time.Now()
	}
	m.kbs[k] = &kb
	m.docs[k] = map[string]Doc{}
	return nil
}

func (m *MemoryStore) GetKB(_ context.Context, tenant, id string) (*KB, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	kb := m.kbs[key(tenant, id)]
	if kb == nil {
		return nil, ErrNotFound
	}
	c := *kb
	c.Docs, c.Chunks = len(m.docs[key(tenant, id)]), len(m.chunks[key(tenant, id)])
	c.KeywordOnly = c.Chunks > 0 && c.Model == ""
	return &c, nil
}

func (m *MemoryStore) ListKBs(_ context.Context, tenant string) ([]KB, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []KB
	for k, kb := range m.kbs {
		if kb.TenantID == tenant {
			c := *kb
			c.Docs, c.Chunks = len(m.docs[k]), len(m.chunks[k])
			c.KeywordOnly = c.Chunks > 0 && c.Model == ""
			out = append(out, c)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].CreatedAt.Before(out[j].CreatedAt) || (out[i].CreatedAt.Equal(out[j].CreatedAt) && out[i].ID < out[j].ID)
	})
	return out, nil
}

func (m *MemoryStore) DeleteKB(_ context.Context, tenant, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := key(tenant, id)
	if m.kbs[k] == nil {
		return ErrNotFound
	}
	delete(m.kbs, k)
	delete(m.docs, k)
	delete(m.chunks, k)
	return nil
}

func (m *MemoryStore) PinKB(_ context.Context, tenant, id, provider, model string, dims int) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	kb := m.kbs[key(tenant, id)]
	if kb == nil {
		return ErrNotFound
	}
	kb.Provider, kb.Model, kb.Dims = provider, model, dims
	kb.Rev++
	return nil
}

func (m *MemoryStore) AddDoc(_ context.Context, tenant, kbid string, d Doc, chunks []Chunk, replaceID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := key(tenant, kbid)
	kb := m.kbs[k]
	if kb == nil {
		return ErrNotFound
	}
	if replaceID != "" {
		m.dropDoc(k, replaceID)
	}
	d.KBID, d.TenantID, d.Chunks = kbid, tenant, len(chunks)
	if d.CreatedAt.IsZero() {
		d.CreatedAt = time.Now()
	}
	m.docs[k][d.ID] = d
	for i := range chunks {
		m.next++
		chunks[i].ID = m.next
		c := chunks[i]
		c.DocID, c.DocName = d.ID, d.Name
		c.Vec = append([]float32(nil), c.Vec...)
		m.chunks[k] = append(m.chunks[k], c)
	}
	kb.Rev++
	return nil
}

func (m *MemoryStore) dropDoc(k, id string) {
	delete(m.docs[k], id)
	keep := m.chunks[k][:0]
	for _, c := range m.chunks[k] {
		if c.DocID != id {
			keep = append(keep, c)
		}
	}
	m.chunks[k] = keep
}

func (m *MemoryStore) ListDocs(_ context.Context, tenant, kb string) ([]Doc, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := key(tenant, kb)
	if m.kbs[k] == nil {
		return nil, ErrNotFound
	}
	var out []Doc
	for _, d := range m.docs[k] {
		out = append(out, d)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].CreatedAt.After(out[j].CreatedAt) || (out[i].CreatedAt.Equal(out[j].CreatedAt) && out[i].ID < out[j].ID)
	})
	return out, nil
}

func (m *MemoryStore) DeleteDoc(_ context.Context, tenant, kb, doc string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := key(tenant, kb)
	if m.kbs[k] == nil {
		return ErrNotFound
	}
	if _, ok := m.docs[k][doc]; !ok {
		return ErrNotFound
	}
	m.dropDoc(k, doc)
	m.kbs[k].Rev++
	return nil
}

func (m *MemoryStore) Load(_ context.Context, tenant, kb string) ([]Chunk, int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := key(tenant, kb)
	if m.kbs[k] == nil {
		return nil, 0, ErrNotFound
	}
	out := make([]Chunk, len(m.chunks[k]))
	for i, c := range m.chunks[k] {
		c.Vec = append([]float32(nil), c.Vec...) // the index normalizes its own copy
		c.Meta = m.docs[k][c.DocID].Meta
		out[i] = c
	}
	return out, m.kbs[k].Rev, nil
}

func (m *MemoryStore) Rev(_ context.Context, tenant, kb string) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if x := m.kbs[key(tenant, kb)]; x != nil {
		return x.Rev, nil
	}
	return 0, ErrNotFound
}

func (m *MemoryStore) ReplaceVectors(_ context.Context, tenant, kb, provider, model string, dims int, vecs map[int64][]float32) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := key(tenant, kb)
	x := m.kbs[k]
	if x == nil {
		return ErrNotFound
	}
	for i := range m.chunks[k] {
		if v, ok := vecs[m.chunks[k][i].ID]; ok {
			m.chunks[k][i].Vec = append([]float32(nil), v...)
		}
	}
	x.Provider, x.Model, x.Dims = provider, model, dims
	x.Rev++
	return nil
}
