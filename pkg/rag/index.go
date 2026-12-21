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
	byID   map[int64]int // chunk id -> position in chunks
}

type posting struct{ doc, tf int32 }

func buildIndex(kb KB, chunks []Chunk, rev int64) *index {
	ix := &index{rev: rev, kb: kb, chunks: chunks, post: map[string][]posting{}, dl: make([]int32, len(chunks)), byID: make(map[int64]int, len(chunks))}
	total := 0
	for i := range ix.chunks {
		c := &ix.chunks[i]
		ix.byID[c.ID] = i
		normalize(c.Vec)
		tf := map[string]int32{}
		n := 0
		for _, t := range tokenize(c.Section + " " + c.DocName + " " + c.Text) {
			tf[t]++
			n++
		}
		ix.dl[i] = int32(n) // #nosec G115 -- words in one chunk; a chunk is a few hundred tokens
		total += n
		for t, f := range tf {
			ix.post[t] = append(ix.post[t], posting{int32(i), f}) // #nosec G115 -- i is below the limit of 100,000 chunks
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
//
// Two things keep non-Latin text searchable: combining marks (Hindi vowel signs,
// accents written as separate characters) stay inside their word, and Arabic-script
// short-vowel marks are dropped so that a vocalized and an unvocalized spelling match.
// Languages written without spaces (Chinese, Japanese kana, Thai, Lao, Khmer,
// Burmese) are indexed as overlapping two-character pieces.
func tokenize(s string) []string {
	var out []string
	var part, run, spaceless []rune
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
	flushSpaceless := func() {
		switch {
		case len(spaceless) == 1:
			out = append(out, string(spaceless))
		case len(spaceless) > 1:
			for i := 0; i+1 < len(spaceless); i++ {
				out = append(out, string(spaceless[i:i+2]))
			}
		}
		spaceless = spaceless[:0]
	}
	for _, r := range s {
		r = unicode.ToLower(r)
		if isArabicMark(r) {
			continue // not part of the spelling for matching purposes
		}
		if isSpaceless(r) {
			flushRun()
			spaceless = append(spaceless, r)
			continue
		}
		if len(spaceless) > 0 {
			flushSpaceless()
		}
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			part = append(part, r)
			run = append(run, r)
		case unicode.IsMark(r) && len(part) > 0: // a vowel sign or accent belongs to its word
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
	flushSpaceless()
	return out
}

// isArabicMark reports the Arabic/Urdu/Persian short-vowel marks and the tatweel
// (a stretching character).
func isArabicMark(r rune) bool {
	return (r >= 0x064B && r <= 0x065F) || r == 0x0670 || r == 0x0640
}

// isSpaceless reports characters of scripts that are written without spaces between words.
func isSpaceless(r rune) bool {
	switch {
	case r >= 0x0E00 && r <= 0x0EFF, // Thai, Lao
		r >= 0x1000 && r <= 0x109F, // Burmese
		r >= 0x1780 && r <= 0x17FF: // Khmer
		return true
	}
	return unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana)
}

type scored struct {
	i int
	s float64
}

// vectorTop returns the n chunks closest to q (cosine similarity; q must be normalized).
func (ix *index) vectorTop(q []float32, n int, mask []bool) []scored {
	out := make([]scored, 0, len(ix.chunks))
	for i := range ix.chunks {
		if mask != nil && !mask[i] {
			continue
		}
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
func (ix *index) keywordTop(query string, n int, mask []bool) []scored {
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
			if mask != nil && !mask[p.doc] {
				continue
			}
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
	// Relevance is the 0-10 score a model gave the passage when reranking was on.
	Relevance float64 `json:"relevance,omitempty"`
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

// mask marks the chunks whose document has every key=value of filter. It is nil
// (everything allowed) when there is no filter.
func (ix *index) mask(filter map[string]string) []bool {
	if len(filter) == 0 {
		return nil
	}
	m := make([]bool, len(ix.chunks))
	for i := range ix.chunks {
		m[i] = matches(ix.chunks[i].Meta, filter)
	}
	return m
}
