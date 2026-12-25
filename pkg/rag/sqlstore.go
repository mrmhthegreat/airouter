package rag

import (
	"context"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
)

// SQLStore keeps knowledge bases in the same SQLite database as the router. It
// creates its own tables (prefixed rag_) the first time it is used.
type SQLStore struct{ db *sql.DB }

const sqlSchema = `
CREATE TABLE IF NOT EXISTS rag_kbs(
  tenant_id TEXT NOT NULL, id TEXT NOT NULL, name TEXT NOT NULL,
  provider TEXT NOT NULL DEFAULT '', model TEXT NOT NULL DEFAULT '', dims INTEGER NOT NULL DEFAULT 0,
  chunk_tokens INTEGER NOT NULL DEFAULT 0, rev INTEGER NOT NULL DEFAULT 0, created_ns INTEGER NOT NULL,
  PRIMARY KEY(tenant_id, id));
CREATE TABLE IF NOT EXISTS rag_docs(
  id TEXT PRIMARY KEY, tenant_id TEXT NOT NULL, kb_id TEXT NOT NULL, name TEXT NOT NULL, kind TEXT NOT NULL,
  bytes INTEGER NOT NULL, hash TEXT NOT NULL, chunks INTEGER NOT NULL, created_ns INTEGER NOT NULL);
CREATE INDEX IF NOT EXISTS rag_docs_kb ON rag_docs(tenant_id, kb_id);
CREATE TABLE IF NOT EXISTS rag_chunks(
  id INTEGER PRIMARY KEY AUTOINCREMENT, tenant_id TEXT NOT NULL, kb_id TEXT NOT NULL, doc_id TEXT NOT NULL,
  ord INTEGER NOT NULL, text TEXT NOT NULL, page INTEGER NOT NULL DEFAULT 0, section TEXT NOT NULL DEFAULT '',
  tokens INTEGER NOT NULL DEFAULT 0, vec BLOB NOT NULL);
CREATE INDEX IF NOT EXISTS rag_chunks_kb ON rag_chunks(tenant_id, kb_id);
CREATE INDEX IF NOT EXISTS rag_chunks_doc ON rag_chunks(doc_id);`

// NewSQLStore opens the store on an existing database handle.
func NewSQLStore(db *sql.DB) (*SQLStore, error) {
	if _, err := db.Exec(sqlSchema); err != nil {
		return nil, fmt.Errorf("rag: migrate: %w", err)
	}
	// Columns added after the first release. Each is added once; a database that
	// already has one answers "duplicate column", which is fine.
	for _, q := range []string{
		`ALTER TABLE rag_docs ADD COLUMN meta TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE rag_docs ADD COLUMN source TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE rag_kbs ADD COLUMN vstore TEXT NOT NULL DEFAULT ''`,
	} {
		if _, err := db.Exec(q); err != nil && !strings.Contains(strings.ToLower(err.Error()), "duplicate column") {
			return nil, fmt.Errorf("rag: migrate: %w", err)
		}
	}
	return &SQLStore{db: db}, nil
}

func encodeMeta(m map[string]string) string {
	if len(m) == 0 {
		return ""
	}
	b, _ := json.Marshal(m)
	return string(b)
}

func decodeMeta(s string) map[string]string {
	if s == "" {
		return nil
	}
	var m map[string]string
	if json.Unmarshal([]byte(s), &m) != nil {
		return nil
	}
	return m
}

func encodeVec(v []float32) []byte {
	b := make([]byte, 4*len(v))
	for i, x := range v {
		binary.LittleEndian.PutUint32(b[4*i:], math.Float32bits(x))
	}
	return b
}

func decodeVec(b []byte) []float32 {
	v := make([]float32, len(b)/4)
	for i := range v {
		v[i] = math.Float32frombits(binary.LittleEndian.Uint32(b[4*i:]))
	}
	return v
}

func isUnique(err error) bool {
	return err != nil && (strings.Contains(err.Error(), "UNIQUE") || strings.Contains(err.Error(), "unique") || strings.Contains(err.Error(), "duplicate"))
}

func (s *SQLStore) CreateKB(ctx context.Context, kb KB) error {
	if kb.CreatedAt.IsZero() {
		kb.CreatedAt = time.Now()
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO rag_kbs(tenant_id,id,name,provider,model,dims,chunk_tokens,rev,created_ns,vstore) VALUES(?,?,?,?,?,?,?,0,?,?)`,
		kb.TenantID, kb.ID, kb.Name, kb.Provider, kb.Model, kb.Dims, kb.ChunkTokens, kb.CreatedAt.UnixNano(), kb.Backend)
	if isUnique(err) {
		return ErrExists
	}
	return err
}

const kbCols = `k.id,k.name,k.provider,k.model,k.dims,k.chunk_tokens,k.rev,k.created_ns,k.vstore,
 (SELECT COUNT(*) FROM rag_docs d WHERE d.tenant_id=k.tenant_id AND d.kb_id=k.id),
 (SELECT COUNT(*) FROM rag_chunks c WHERE c.tenant_id=k.tenant_id AND c.kb_id=k.id)`

func scanKB(sc interface{ Scan(...any) error }, tenant string) (KB, error) {
	var kb KB
	var ns int64
	err := sc.Scan(&kb.ID, &kb.Name, &kb.Provider, &kb.Model, &kb.Dims, &kb.ChunkTokens, &kb.Rev, &ns, &kb.Backend, &kb.Docs, &kb.Chunks)
	kb.TenantID, kb.CreatedAt = tenant, time.Unix(0, ns)
	kb.KeywordOnly = kb.Chunks > 0 && kb.Model == ""
	return kb, err
}

func (s *SQLStore) GetKB(ctx context.Context, tenant, id string) (*KB, error) {
	kb, err := scanKB(s.db.QueryRowContext(ctx, `SELECT `+kbCols+` FROM rag_kbs k WHERE k.tenant_id=? AND k.id=?`, tenant, id), tenant)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &kb, nil
}

func (s *SQLStore) ListKBs(ctx context.Context, tenant string) ([]KB, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+kbCols+` FROM rag_kbs k WHERE k.tenant_id=? ORDER BY k.created_ns, k.id`, tenant)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }() // rows.Err() below reports iteration errors
	var out []KB
	for rows.Next() {
		kb, err := scanKB(rows, tenant)
		if err != nil {
			return nil, err
		}
		out = append(out, kb)
	}
	return out, rows.Err()
}

// inTx runs fn in a transaction (the router's database has one connection, so
// nothing inside fn may use s.db directly).
func (s *SQLStore) inTx(ctx context.Context, fn func(tx *sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

func (s *SQLStore) DeleteKB(ctx context.Context, tenant, id string) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `DELETE FROM rag_kbs WHERE tenant_id=? AND id=?`, tenant, id)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrNotFound
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM rag_chunks WHERE tenant_id=? AND kb_id=?`, tenant, id); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM rag_docs WHERE tenant_id=? AND kb_id=?`, tenant, id)
		return err
	})
}

func (s *SQLStore) PinKB(ctx context.Context, tenant, id, provider, model string, dims int) error {
	res, err := s.db.ExecContext(ctx, `UPDATE rag_kbs SET provider=?, model=?, dims=?, rev=rev+1 WHERE tenant_id=? AND id=?`, provider, model, dims, tenant, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *SQLStore) AddDoc(ctx context.Context, tenant, kbid string, d Doc, chunks []Chunk, replaceID string) error {
	if d.CreatedAt.IsZero() {
		d.CreatedAt = time.Now()
	}
	return s.inTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE rag_kbs SET rev=rev+1 WHERE tenant_id=? AND id=?`, tenant, kbid)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrNotFound
		}
		if replaceID != "" {
			if _, err := tx.ExecContext(ctx, `DELETE FROM rag_chunks WHERE tenant_id=? AND kb_id=? AND doc_id=?`, tenant, kbid, replaceID); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM rag_docs WHERE tenant_id=? AND kb_id=? AND id=?`, tenant, kbid, replaceID); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO rag_docs(id,tenant_id,kb_id,name,kind,bytes,hash,chunks,created_ns,meta,source) VALUES(?,?,?,?,?,?,?,?,?,?,?)`,
			d.ID, tenant, kbid, d.Name, d.Kind, d.Bytes, d.Hash, len(chunks), d.CreatedAt.UnixNano(), encodeMeta(d.Meta), d.Source); err != nil {
			return err
		}
		st, err := tx.PrepareContext(ctx, `INSERT INTO rag_chunks(tenant_id,kb_id,doc_id,ord,text,page,section,tokens,vec) VALUES(?,?,?,?,?,?,?,?,?)`)
		if err != nil {
			return err
		}
		defer func() { _ = st.Close() }() // prepared inside the tx: the tx result is what matters
		for i := range chunks {
			c := chunks[i]
			res, err := st.ExecContext(ctx, tenant, kbid, d.ID, c.Ord, c.Text, c.Page, c.Section, c.Tokens, encodeVec(c.Vec))
			if err != nil {
				return err
			}
			if id, err := res.LastInsertId(); err == nil {
				chunks[i].ID = id
			}
		}
		return nil
	})
}

func (s *SQLStore) ListDocs(ctx context.Context, tenant, kb string) ([]Doc, error) {
	if _, err := s.GetKB(ctx, tenant, kb); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id,name,kind,bytes,hash,chunks,created_ns,meta,source FROM rag_docs WHERE tenant_id=? AND kb_id=? ORDER BY created_ns DESC, id`, tenant, kb)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }() // rows.Err() below reports iteration errors
	var out []Doc
	for rows.Next() {
		d := Doc{KBID: kb, TenantID: tenant}
		var ns int64
		var meta string
		if err := rows.Scan(&d.ID, &d.Name, &d.Kind, &d.Bytes, &d.Hash, &d.Chunks, &ns, &meta, &d.Source); err != nil {
			return nil, err
		}
		d.CreatedAt, d.Meta = time.Unix(0, ns), decodeMeta(meta)
		out = append(out, d)
	}
	return out, rows.Err()
}

func (s *SQLStore) DeleteDoc(ctx context.Context, tenant, kb, doc string) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `DELETE FROM rag_docs WHERE tenant_id=? AND kb_id=? AND id=?`, tenant, kb, doc)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrNotFound
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM rag_chunks WHERE tenant_id=? AND kb_id=? AND doc_id=?`, tenant, kb, doc); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE rag_kbs SET rev=rev+1 WHERE tenant_id=? AND id=?`, tenant, kb)
		return err
	})
}

func (s *SQLStore) Rev(ctx context.Context, tenant, kb string) (int64, error) {
	var rev int64
	err := s.db.QueryRowContext(ctx, `SELECT rev FROM rag_kbs WHERE tenant_id=? AND id=?`, tenant, kb).Scan(&rev)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrNotFound
	}
	return rev, err
}

func (s *SQLStore) Load(ctx context.Context, tenant, kb string) ([]Chunk, int64, error) {
	rev, err := s.Rev(ctx, tenant, kb)
	if err != nil {
		return nil, 0, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT c.id,c.doc_id,COALESCE(d.name,''),c.ord,c.text,c.page,c.section,c.tokens,c.vec,COALESCE(d.meta,'')
	  FROM rag_chunks c LEFT JOIN rag_docs d ON d.id=c.doc_id WHERE c.tenant_id=? AND c.kb_id=? ORDER BY c.id`, tenant, kb)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = rows.Close() }() // rows.Err() below reports iteration errors
	var out []Chunk
	metas := map[string]map[string]string{} // one decoded map per document
	for rows.Next() {
		var c Chunk
		var blob []byte
		var meta string
		if err := rows.Scan(&c.ID, &c.DocID, &c.DocName, &c.Ord, &c.Text, &c.Page, &c.Section, &c.Tokens, &blob, &meta); err != nil {
			return nil, 0, err
		}
		c.Vec = decodeVec(blob)
		m, seen := metas[c.DocID]
		if !seen {
			m = decodeMeta(meta)
			metas[c.DocID] = m
		}
		c.Meta = m
		out = append(out, c)
	}
	return out, rev, rows.Err()
}

func (s *SQLStore) ReplaceVectors(ctx context.Context, tenant, kb, provider, model string, dims int, vecs map[int64][]float32) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE rag_kbs SET provider=?, model=?, dims=?, rev=rev+1 WHERE tenant_id=? AND id=?`, provider, model, dims, tenant, kb)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrNotFound
		}
		st, err := tx.PrepareContext(ctx, `UPDATE rag_chunks SET vec=? WHERE id=? AND tenant_id=? AND kb_id=?`)
		if err != nil {
			return err
		}
		defer func() { _ = st.Close() }() // prepared inside the tx: the tx result is what matters
		for id, v := range vecs {
			if _, err := st.ExecContext(ctx, encodeVec(v), id, tenant, kb); err != nil {
				return err
			}
		}
		return nil
	})
}
