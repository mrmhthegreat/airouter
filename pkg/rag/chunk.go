package rag

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// Section is a piece of a document with a known place: a page, a heading, or both.
// Chunks never cross a section, so every chunk can cite where it came from.
type Section struct {
	Text    string
	Page    int    // 1-based; 0 when the format has no pages
	Heading string // "Chapter > Part" path of the headings above it
}

// Piece is one chunk before it is embedded.
type Piece struct {
	Text    string
	Page    int
	Section string
	Tokens  int
}

// estTokens is about 4 characters per token, the same estimate the router uses.
func estTokens(s string) int { return (utf8.RuneCountInString(s) + 3) / 4 }

type unit struct {
	text string
	sep  string // what sat before it in the source: "\n\n", "\n" or " "
	toks int
}

// Split cuts sections into chunks of about target tokens, with about 12% overlap:
// paragraphs first, then lines, then sentences, then words, so a sentence is not
// cut in half unless it is longer than a whole chunk.
func Split(sections []Section, target int) []Piece {
	if target < MinChunkToks {
		target = MinChunkToks
	}
	if target > MaxChunkToks {
		target = MaxChunkToks
	}
	overlap := target * 12 / 100
	var out []Piece
	for _, sec := range sections {
		units := splitUnits(sec.Text, target, "\n\n", 0)
		for _, text := range pack(units, target, overlap) {
			out = append(out, Piece{Text: text, Page: sec.Page, Section: sec.Heading, Tokens: estTokens(text)})
		}
	}
	return out
}

var levels = []string{"\n\n", "\n", ". ", " "}

// splitUnits breaks text into units that each fit in max tokens.
func splitUnits(text string, max int, sep string, level int) []unit {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil
	}
	if t := estTokens(text); t <= max {
		return []unit{{text: text, sep: sep, toks: t}}
	}
	if level >= len(levels) {
		// one "word" longer than a chunk (a base64 blob, a long URL): cut it hard
		var out []unit
		rs := []rune(text)
		step := max * 4
		for i := 0; i < len(rs); i += step {
			end := i + step
			if end > len(rs) {
				end = len(rs)
			}
			s := string(rs[i:end])
			out = append(out, unit{text: s, sep: " ", toks: estTokens(s)})
		}
		return out
	}
	parts := cut(text, levels[level])
	if len(parts) <= 1 {
		return splitUnits(text, max, sep, level+1)
	}
	var out []unit
	for i, p := range parts {
		s := sep
		if i > 0 {
			s = joinerFor(levels[level])
		}
		out = append(out, splitUnits(p, max, s, level+1)...)
	}
	return out
}

func joinerFor(level string) string {
	if level == ". " {
		return " "
	}
	return level
}

// cut splits text at a separator; sentences keep their closing punctuation.
func cut(text, sep string) []string {
	if sep != ". " {
		var out []string
		for _, p := range strings.Split(text, sep) {
			if strings.TrimSpace(p) != "" {
				out = append(out, p)
			}
		}
		return out
	}
	var out []string
	rs := []rune(text)
	start := 0
	for i := 0; i < len(rs); i++ {
		if (rs[i] == '.' || rs[i] == '!' || rs[i] == '?' || rs[i] == '。' || rs[i] == '؟') && (i+1 == len(rs) || unicode.IsSpace(rs[i+1])) {
			if s := strings.TrimSpace(string(rs[start : i+1])); s != "" {
				out = append(out, s)
			}
			start = i + 1
		}
	}
	if s := strings.TrimSpace(string(rs[start:])); s != "" {
		out = append(out, s)
	}
	return out
}

// pack joins units into chunks of at most target tokens, repeating the last
// units of a chunk (up to overlap tokens) at the start of the next one.
func pack(units []unit, target, overlap int) []string {
	var out []string
	var cur []unit
	curToks, fresh := 0, 0 // fresh: units in cur that are not overlap
	emit := func() {
		if fresh == 0 {
			return
		}
		out = append(out, render(cur))
	}
	for _, u := range units {
		if curToks+u.toks > target && fresh > 0 {
			emit()
			// start the next chunk with the tail of this one
			var tail []unit
			t := 0
			for i := len(cur) - 1; i > 0; i-- { // i > 0: never repeat the whole chunk
				if t+cur[i].toks > overlap {
					break
				}
				tail = append([]unit{cur[i]}, tail...)
				t += cur[i].toks
			}
			cur, curToks, fresh = tail, t, 0
		}
		cur = append(cur, u)
		curToks += u.toks
		fresh++
	}
	emit()
	return out
}

func render(us []unit) string {
	var b strings.Builder
	for i, u := range us {
		if i > 0 {
			b.WriteString(u.sep)
		}
		b.WriteString(u.text)
	}
	return b.String()
}
