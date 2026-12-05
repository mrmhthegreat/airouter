package rag

import (
	"bytes"
	"math"
	"regexp"
	"strings"
)

// pdfPage is what the pure-Go reader got from one page.
type pdfPage struct {
	Text   string
	Images []pdfStream // image XObjects drawn on the page, in drawing order
}

// pdfPages reads the text (and the images, for OCR) of every page.
func (d *pdfDoc) pdfPages() []pdfPage {
	var out []pdfPage
	for _, pg := range d.pages() {
		it := &interp{d: d, tm: ident, tlm: ident, ctm: ident}
		var content []byte
		switch c := d.get(pg["Contents"]).(type) {
		case pdfStream:
			if b, err := d.decode(c); err == nil {
				content = b
			}
		case []any:
			for _, x := range c {
				if st, ok := d.get(x).(pdfStream); ok {
					if b, err := d.decode(st); err == nil {
						content = append(append(content, b...), '\n')
					}
				}
			}
		}
		it.run(content, d.dict(pg["Resources"]), 0)
		out = append(out, pdfPage{Text: tidyPDFText(it.out.String()), Images: it.images})
	}
	return out
}

var spaceRunRE = regexp.MustCompile(`[ \t]{2,}`)

func tidyPDFText(s string) string {
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		lines[i] = strings.TrimSpace(spaceRunRE.ReplaceAllString(l, " "))
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

type matrix [6]float64

var ident = matrix{1, 0, 0, 1, 0, 0}

// mul returns a × b (apply a first, then b), as PDF defines it.
func (a matrix) mul(b matrix) matrix {
	return matrix{
		a[0]*b[0] + a[1]*b[2], a[0]*b[1] + a[1]*b[3],
		a[2]*b[0] + a[3]*b[2], a[2]*b[1] + a[3]*b[3],
		a[4]*b[0] + a[5]*b[2] + b[4], a[4]*b[1] + a[5]*b[3] + b[5],
	}
}

// interp is a tiny content-stream interpreter that only follows text.
type interp struct {
	d        *pdfDoc
	out      strings.Builder
	images   []pdfStream
	font     *pdfFont
	size     float64
	tm, tlm  matrix
	ctm      matrix
	stack    []matrix
	lead     float64
	tc, tw   float64
	lastY    float64
	lastEndX float64
	any      bool
	steps    int
}

const maxInterpOps = 2_000_000

// dev is the text matrix in page space (text matrix followed by the current transformation).
func (it *interp) dev() matrix { return it.tm.mul(it.ctm) }

func (it *interp) effSize() float64 {
	m := it.dev()
	s := math.Abs(it.size * math.Hypot(m[0], m[1]))
	if s < 1e-6 {
		s = 10
	}
	return s
}

// startShow decides, from where the text will land, whether a new line or a word
// space is needed before it.
func (it *interp) startShow() {
	if !it.any {
		return
	}
	eff := it.effSize()
	m := it.dev()
	x, y := m[4], m[5]
	switch {
	case math.Abs(y-it.lastY) > 0.3*eff:
		it.out.WriteByte('\n')
	case x-it.lastEndX > 0.2*eff:
		it.out.WriteByte(' ')
	}
}

func (it *interp) show(s []byte) {
	if it.font == nil {
		return
	}
	text, adv := it.font.decode(s)
	if text != "" {
		it.out.WriteString(text)
		it.any = true
	}
	n := float64(len(s)) / float64(it.font.codeLen)
	t := adv/1000*it.size + n*it.tc
	if it.font.codeLen == 1 {
		t += float64(bytes.Count(s, []byte{32})) * it.tw
	}
	it.tm[4] += t * it.tm[0]
	it.tm[5] += t * it.tm[1]
	m := it.dev()
	it.lastY, it.lastEndX = m[5], m[4]
}

func (it *interp) run(content []byte, res pdfDict, depth int) {
	if depth > 4 {
		return
	}
	d := it.d
	p := &pdfParser{b: content}
	var args []any
	num := func(i int) float64 {
		if i < len(args) {
			if f, ok := args[i].(float64); ok {
				return f
			}
		}
		return 0
	}
	for {
		v, ok := p.value(0)
		if !ok {
			return
		}
		if it.steps++; it.steps > maxInterpOps {
			return
		}
		kw, isOp := v.(pdfKeyword)
		if !isOp {
			if len(args) < 64 {
				args = append(args, v)
			}
			continue
		}
		switch string(kw) {
		case "q":
			if len(it.stack) < 64 {
				it.stack = append(it.stack, it.ctm)
			}
		case "Q":
			if n := len(it.stack); n > 0 {
				it.ctm, it.stack = it.stack[n-1], it.stack[:n-1]
			}
		case "cm":
			if len(args) >= 6 {
				it.ctm = matrix{num(0), num(1), num(2), num(3), num(4), num(5)}.mul(it.ctm)
			}
		case "BT":
			it.tm, it.tlm = ident, ident
		case "Tf":
			if len(args) >= 2 {
				if n, ok := args[0].(pdfName); ok {
					fonts := d.dict(res["Font"])
					it.font = d.font(fonts[string(n)])
				}
				it.size = num(1)
			}
		case "Tc":
			it.tc = num(0)
		case "Tw":
			it.tw = num(0)
		case "TL":
			it.lead = num(0)
		case "Td", "TD":
			if string(kw) == "TD" {
				it.lead = -num(1)
			}
			it.tlm = matrix{1, 0, 0, 1, num(0), num(1)}.mul(it.tlm)
			it.tm = it.tlm
		case "Tm":
			if len(args) >= 6 {
				it.tm = matrix{num(0), num(1), num(2), num(3), num(4), num(5)}
				it.tlm = it.tm
			}
		case "T*":
			it.tlm = matrix{1, 0, 0, 1, 0, -it.lead}.mul(it.tlm)
			it.tm = it.tlm
		case "Tj", "'", `"`:
			if string(kw) != "Tj" {
				it.tlm = matrix{1, 0, 0, 1, 0, -it.lead}.mul(it.tlm)
				it.tm = it.tlm
			}
			if len(args) > 0 {
				if s, ok := args[len(args)-1].(pdfStr); ok {
					it.startShow()
					it.show(s)
				}
			}
		case "TJ":
			if len(args) > 0 {
				if arr, ok := args[len(args)-1].([]any); ok {
					it.startShow()
					for _, e := range arr {
						switch t := e.(type) {
						case pdfStr:
							it.show(t)
						case float64:
							it.tm[4] -= t / 1000 * it.size * it.tm[0]
							it.tm[5] -= t / 1000 * it.size * it.tm[1]
							if t < -200 && it.any {
								it.out.WriteByte(' ')
							}
							m := it.dev()
							it.lastEndX, it.lastY = m[4], m[5]
						}
					}
				}
			}
		case "Do":
			if len(args) > 0 {
				if n, ok := args[0].(pdfName); ok {
					xo := d.dict(res["XObject"])
					switch x := d.get(xo[string(n)]).(type) {
					case pdfStream:
						switch d.name(x.dict["Subtype"]) {
						case "Image":
							it.images = append(it.images, x)
						case "Form":
							if body, err := d.decode(x); err == nil {
								sub := d.dict(x.dict["Resources"])
								if sub == nil {
									sub = res
								}
								it.run(body, sub, depth+1)
							}
						}
					}
				}
			}
		case "BI": // inline image: skip to its end
			if k := bytes.Index(p.b[p.i:], []byte("EI")); k >= 0 {
				p.i += k + 2
			}
		}
		args = args[:0]
	}
}
