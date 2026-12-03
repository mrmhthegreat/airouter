package rag

import (
	"math"
	"sort"
	"strings"
	"unicode"
)

// index is the in-memory search structure of one knowledge base: normalized
// vectors for cosine search and an inverted index for BM25 keyword search.
type index struct {
	rev    int64
	kb     KB
	chunks []Chunk
	post   map[string][]posting
	dl     []int32
	avgdl  float64
}

type posting struct{ doc, tf int32 }

func buildIndex(kb KB, chunks []Chunk, rev int64) *index {
	ix := &index{rev: rev, kb: kb, chunks: chunks, post: map[string][]posting{}, dl: make([]int32, len(chunks))}
	total := 0
	for i := range ix.chunks {
		c := &ix.chunks[i]
		normalize(c.Vec)
		tf := map[string]int32{}
		n := 0
		for _, t := range tokenize(c.Section + " " + c.DocName + " " + c.Text) {
			tf[t]++
			n++
		}
		ix.dl[i] = int32(n)
		total += n
		for t, f := range tf {
			ix.post[t] = append(ix.post[t], posting{int32(i), f})
		}
	}
	if len(chunks) > 0 {
		ix.avgdl = float64(total) / float64(len(chunks))
	}
	return ix
}

func normalize(v []float32) {
	var s float64
	for _, x := range v {
		s += float64(x) * float64(x)
	}
	if s == 0 {
		return
	}
	inv := float32(1 / math.Sqrt(s))
	for i := range v {
		v[i] *= inv
	}
}

// tokenize lowercases and splits on anything that is not a letter or digit. Words
// joined by - _ or . (error codes, file names, versions: ERR-4021, v1.2.3) are also
// kept whole, so an exact identifier still matches exactly.
func tokenize(s string) []string {
	var out []string
	var part, run []rune
	flushPart := func() {
		if len(part) > 1 || (len(part) == 1 && unicode.IsDigit(part[0])) {
			out = append(out, string(part))
		}
		part = part[:0]
	}
	flushRun := func() {
		flushPart()
		w := strings.Trim(string(run), "-_.")
		if len(w) >= 3 && strings.ContainsAny(w, "-_.") {
			out = append(out, w)
		}
		run = run[:0]
	}
	for _, r := range s {
		r = unicode.ToLower(r)
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			part = append(part, r)
			run = append(run, r)
		case (r == '-' || r == '_' || r == '.') && len(run) > 0:
			flushPart()
			run = append(run, r)
		default:
			flushRun()
		}
	}
	flushRun()
	return out
}

type scored struct {
	i int
	s float64
}

// vectorTop returns the n chunks closest to q (cosine similarity; q must be normalized).
func (ix *index) vectorTop(q []float32, n int) []scored {
	out := make([]scored, 0, len(ix.chunks))
	for i := range ix.chunks {
		v := ix.chunks[i].Vec
		if len(v) != len(q) {
			continue
		}
		var d float32
		for j := range q {
			d += q[j] * v[j]
		}
		out = append(out, scored{i, float64(d)})
	}
	return top(out, n)
}

// keywordTop returns the n best BM25 matches for the query words.
func (ix *index) keywordTop(query string, n int) []scored {
	const k1, b = 1.2, 0.75
	N := float64(len(ix.chunks))
	score := map[int32]float64{}
	seen := map[string]bool{}
	for _, t := range tokenize(query) {
		if seen[t] {
			continue
		}
		seen[t] = true
		ps := ix.post[t]
		if len(ps) == 0 {
			continue
		}
		idf := math.Log(1 + (N-float64(len(ps))+0.5)/(float64(len(ps))+0.5))
		for _, p := range ps {
			tf := float64(p.tf)
			norm := 1 - b + b*float64(ix.dl[p.doc])/ix.avgdl
			score[p.doc] += idf * tf * (k1 + 1) / (tf + k1*norm)
		}
	}
	out := make([]scored, 0, len(score))
	for d, s := range score {
		out = append(out, scored{int(d), s})
	}
	return top(out, n)
}

func top(s []scored, n int) []scored {
	sort.Slice(s, func(a, b int) bool {
		if s[a].s != s[b].s {
			return s[a].s > s[b].s
		}
		return s[a].i < s[b].i
	})
	if len(s) > n {
		s = s[:n]
	}
	return s
}

// Hit is one search result.
type Hit struct {
	Chunk
	Score   float64 `json:"score"`            // fused rank score; higher is better
	Cosine  float64 `json:"cosine,omitempty"` // similarity to the question, -1..1 (0 when not found by vector search)
	Keyword float64 `json:"keyword,omitempty"`
}

// fuse merges the two ranked lists with reciprocal rank fusion: a chunk near the
// top of either list ranks high, and one near the top of both ranks highest. It
// needs no tuning and does not depend on the two score scales.
func (ix *index) fuse(vec, kw []scored, k int) []Hit {
	const rrf = 60.0
	type acc struct {
		score, cos, kw float64
	}
	m := map[int]*acc{}
	get := func(i int) *acc {
		if m[i] == nil {
			m[i] = &acc{}
		}
		return m[i]
	}
	for r, s := range vec {
		a := get(s.i)
		a.score += 1 / (rrf + float64(r+1))
		a.cos = s.s
	}
	for r, s := range kw {
		a := get(s.i)
		a.score += 1 / (rrf + float64(r+1))
		a.kw = s.s
	}
	hits := make([]Hit, 0, len(m))
	for i, a := range m {
		c := ix.chunks[i]
		c.Vec = nil
		hits = append(hits, Hit{Chunk: c, Score: a.score, Cosine: a.cos, Keyword: a.kw})
	}
	sort.Slice(hits, func(a, b int) bool {
		if hits[a].Score != hits[b].Score {
			return hits[a].Score > hits[b].Score
		}
		return hits[a].ID < hits[b].ID
	})
	if len(hits) > k {
		hits = hits[:k]
	}
	return hits
}
