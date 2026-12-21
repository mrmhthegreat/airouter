package rag

// A small PDF reader written for this package so that reading a PDF needs no
// external program. It is best-effort: it covers what ordinary generators write
// (plain and compressed objects, object streams, Flate/ASCII filters, simple and
// Type0 fonts with a ToUnicode map or a standard encoding). It does not decrypt,
// and text drawn with unmapped Type0 fonts comes out empty (such a page is then
// treated as having no text layer). pdftotext is still used first when installed.

import (
	"bytes"
	"compress/flate"
	"compress/zlib"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"sync/atomic"
)

type (
	pdfName    string
	pdfRef     int
	pdfKeyword string
	pdfStr     []byte
	pdfDict    map[string]any
)

type pdfStream struct {
	dict pdfDict
	raw  []byte
}

type pdfParser struct {
	b    []byte
	i    int
	refs bool // accept "12 0 R" references (objects, not content streams)
}

func isWS(c byte) bool { return c == ' ' || c == '\t' || c == '\r' || c == '\n' || c == '\f' || c == 0 }

// isWSRune is isWS for a rune: only real ASCII whitespace counts. (A plain byte(r)
// would turn U+0120 into a space.)
func isWSRune(r rune) bool { return r >= 0 && r < 0x80 && isWS(byte(r)) }

func isDelim(c byte) bool {
	switch c {
	case '(', ')', '<', '>', '[', ']', '{', '}', '/', '%':
		return true
	}
	return false
}

func (p *pdfParser) skip() {
	for p.i < len(p.b) {
		c := p.b[p.i]
		switch {
		case isWS(c):
			p.i++
		case c == '%':
			for p.i < len(p.b) && p.b[p.i] != '\n' && p.b[p.i] != '\r' {
				p.i++
			}
		default:
			return
		}
	}
}

func (p *pdfParser) token() string {
	s := p.i
	for p.i < len(p.b) && !isWS(p.b[p.i]) && !isDelim(p.b[p.i]) {
		p.i++
	}
	return string(p.b[s:p.i])
}

// value reads the next value; ok is false at the end of the data.
func (p *pdfParser) value(depth int) (any, bool) {
	p.skip()
	if p.i >= len(p.b) || depth > 40 {
		return nil, false
	}
	c := p.b[p.i]
	switch {
	case c == '<' && p.i+1 < len(p.b) && p.b[p.i+1] == '<':
		p.i += 2
		d := pdfDict{}
		for {
			p.skip()
			if p.i >= len(p.b) {
				return d, true
			}
			if p.b[p.i] == '>' {
				p.i++
				if p.i < len(p.b) && p.b[p.i] == '>' {
					p.i++
				}
				return d, true
			}
			k, ok := p.value(depth + 1)
			if !ok {
				return d, true
			}
			name, isName := k.(pdfName)
			if !isName {
				continue
			}
			v, ok := p.value(depth + 1)
			if !ok {
				return d, true
			}
			if kw, isKw := v.(pdfKeyword); isKw && (kw == ">" || kw == "endobj") {
				continue
			}
			d[string(name)] = v
		}
	case c == '<':
		p.i++
		s := p.i
		for p.i < len(p.b) && p.b[p.i] != '>' {
			p.i++
		}
		h := bytes.Map(func(r rune) rune {
			if isWSRune(r) {
				return -1
			}
			return r
		}, p.b[s:p.i])
		if p.i < len(p.b) {
			p.i++
		}
		if len(h)%2 == 1 {
			h = append(h, '0')
		}
		out := make([]byte, hex.DecodedLen(len(h)))
		n, _ := hex.Decode(out, h)
		return pdfStr(out[:n]), true
	case c == '[':
		p.i++
		var a []any
		for {
			p.skip()
			if p.i >= len(p.b) {
				return a, true
			}
			if p.b[p.i] == ']' {
				p.i++
				return a, true
			}
			v, ok := p.value(depth + 1)
			if !ok {
				return a, true
			}
			a = append(a, v)
		}
	case c == '(':
		return p.literal(), true
	case c == '/':
		p.i++
		return pdfName(unescapeName(p.token())), true
	case c == ')' || c == ']' || c == '>' || c == '{' || c == '}':
		p.i++
		return pdfKeyword(string(c)), true
	}
	t := p.token()
	if t == "" {
		p.i++
		return pdfKeyword(""), true
	}
	if (t[0] >= '0' && t[0] <= '9') || t[0] == '-' || t[0] == '+' || t[0] == '.' {
		if f, err := strconv.ParseFloat(t, 64); err == nil {
			if p.refs && f >= 0 && f == float64(int(f)) && !bytes.ContainsAny([]byte(t), ".+-") {
				save := p.i
				p.skip()
				g := p.token()
				if _, err := strconv.Atoi(g); err == nil {
					p.skip()
					if p.i < len(p.b) && p.b[p.i] == 'R' && (p.i+1 >= len(p.b) || isWS(p.b[p.i+1]) || isDelim(p.b[p.i+1])) {
						p.i++
						return pdfRef(int(f)), true
					}
				}
				p.i = save
			}
			return f, true
		}
	}
	switch t {
	case "true":
		return true, true
	case "false":
		return false, true
	case "null":
		return nil, true
	}
	return pdfKeyword(t), true
}

func unescapeName(s string) string {
	if !bytes.ContainsRune([]byte(s), '#') {
		return s
	}
	var out []byte
	for i := 0; i < len(s); i++ {
		if s[i] == '#' && i+2 < len(s)+0 && i+2 <= len(s)-1+0 {
			if b, err := hex.DecodeString(s[i+1 : i+3]); err == nil {
				out = append(out, b[0])
				i += 2
				continue
			}
		}
		out = append(out, s[i])
	}
	return string(out)
}

func (p *pdfParser) literal() pdfStr {
	p.i++ // (
	var out []byte
	depth := 1
	for p.i < len(p.b) {
		c := p.b[p.i]
		p.i++
		switch c {
		case '(':
			depth++
			out = append(out, c)
		case ')':
			depth--
			if depth == 0 {
				return pdfStr(out)
			}
			out = append(out, c)
		case '\\':
			if p.i >= len(p.b) {
				return pdfStr(out)
			}
			e := p.b[p.i]
			p.i++
			switch e {
			case 'n':
				out = append(out, '\n')
			case 'r':
				out = append(out, '\r')
			case 't':
				out = append(out, '\t')
			case 'b':
				out = append(out, '\b')
			case 'f':
				out = append(out, '\f')
			case '\r':
				if p.i < len(p.b) && p.b[p.i] == '\n' {
					p.i++
				}
			case '\n':
			default:
				if e >= '0' && e <= '7' {
					v := int(e - '0')
					for k := 0; k < 2 && p.i < len(p.b) && p.b[p.i] >= '0' && p.b[p.i] <= '7'; k++ {
						v = v*8 + int(p.b[p.i]-'0')
						p.i++
					}
					out = append(out, byte(v&0xFF)) // PDF: a high-order overflow of an octal escape is ignored
				} else {
					out = append(out, e)
				}
			}
		default:
			out = append(out, c)
		}
	}
	return pdfStr(out)
}

// ----- document -------------------------------------------------------------

type pdfDoc struct {
	data  []byte
	objs  map[int]any
	fonts map[int]*pdfFont

	// left is how many more bytes of decoded stream data this file may produce, in
	// total. A small file can hold streams that expand a thousand times (a
	// "decompression bomb"); without a total, a 15 MB upload could make the server
	// decode gigabytes.
	left atomic.Int64
	over atomic.Bool // the limit was hit: some of the file was not read
}

var objRE = regexp.MustCompile(`(\d+)[ \t\r\n]+(\d+)[ \t\r\n]+obj\b`)

const maxPDFObjects = 400000

var errPDFEncrypted = errors.New("the PDF is encrypted")

// parsePDFDoc reads every object of the file, ignoring the cross-reference table
// (it is rebuilt by scanning, which also copes with damaged or appended files).
func parsePDFDoc(data []byte) (*pdfDoc, error) {
	if !bytes.Contains(data[:min(len(data), 1024)], []byte("%PDF-")) {
		return nil, errors.New("not a PDF file")
	}
	if bytes.Contains(data, []byte("/Encrypt")) {
		return nil, errPDFEncrypted
	}
	d := &pdfDoc{data: data, objs: map[int]any{}, fonts: map[int]*pdfFont{}}
	d.left.Store(maxDocDecoded)
	var packed []int
	for _, m := range objRE.FindAllSubmatchIndex(data, maxPDFObjects) {
		num, _ := strconv.Atoi(string(data[m[2]:m[3]]))
		p := &pdfParser{b: data, i: m[1], refs: true}
		v, ok := p.value(0)
		if !ok {
			continue
		}
		if dict, isDict := v.(pdfDict); isDict {
			p.skip()
			if bytes.HasPrefix(data[p.i:], []byte("stream")) {
				v = d.readStream(dict, p.i+6)
				if t, _ := dict["Type"].(pdfName); t == "ObjStm" {
					packed = append(packed, num)
				}
			}
		}
		d.objs[num] = v
	}
	for _, n := range packed { // objects stored inside object streams
		st, _ := d.objs[n].(pdfStream)
		body, err := d.decode(st)
		if err != nil {
			continue
		}
		cnt, first := int(d.num(st.dict["N"])), int(d.num(st.dict["First"]))
		if cnt <= 0 || first <= 0 || first > len(body) {
			continue
		}
		hp := &pdfParser{b: body[:first]}
		type pair struct{ num, off int }
		var pairs []pair
		for k := 0; k < cnt; k++ {
			a, ok1 := hp.value(0)
			b, ok2 := hp.value(0)
			af, _ := a.(float64)
			bf, _ := b.(float64)
			if !ok1 || !ok2 {
				break
			}
			pairs = append(pairs, pair{int(af), int(bf)})
		}
		for _, pr := range pairs {
			if _, exists := d.objs[pr.num]; exists || first+pr.off >= len(body) {
				continue
			}
			op := &pdfParser{b: body, i: first + pr.off, refs: true}
			if v, ok := op.value(0); ok {
				d.objs[pr.num] = v
			}
		}
	}
	if len(d.objs) == 0 {
		return nil, errors.New("no PDF objects found")
	}
	return d, nil
}

// readStream finds the bytes of a stream whose "stream" keyword ends at i.
func (d *pdfDoc) readStream(dict pdfDict, i int) pdfStream {
	b := d.data
	if i < len(b) && b[i] == '\r' {
		i++
	}
	if i < len(b) && b[i] == '\n' {
		i++
	}
	end := -1
	if l, ok := dict["Length"].(float64); ok && l >= 0 && i+int(l) <= len(b) {
		j := i + int(l)
		for j < len(b) && isWS(b[j]) {
			j++
		}
		if bytes.HasPrefix(b[j:], []byte("endstream")) {
			end = i + int(l)
		}
	}
	if end < 0 {
		k := bytes.Index(b[i:], []byte("endstream"))
		if k < 0 {
			return pdfStream{dict, b[i:]}
		}
		end = i + k
		if end > i && b[end-1] == '\n' {
			end--
		}
		if end > i && b[end-1] == '\r' {
			end--
		}
	}
	return pdfStream{dict, b[i:end]}
}

// get follows references.
func (d *pdfDoc) get(v any) any {
	for n := 0; n < 20; n++ {
		r, ok := v.(pdfRef)
		if !ok {
			return v
		}
		v = d.objs[int(r)]
	}
	return nil
}

func (d *pdfDoc) num(v any) float64 {
	f, _ := d.get(v).(float64)
	return f
}

func (d *pdfDoc) dict(v any) pdfDict {
	switch x := d.get(v).(type) {
	case pdfDict:
		return x
	case pdfStream:
		return x.dict
	}
	return nil
}

func (d *pdfDoc) array(v any) []any {
	a, _ := d.get(v).([]any)
	return a
}

func (d *pdfDoc) name(v any) string {
	n, _ := d.get(v).(pdfName)
	return string(n)
}

// Limits on decoded stream data. Variables only so that tests can lower them.
var (
	maxDecoded    int64 = 64 << 20  // one stream, after decoding
	maxDocDecoded int64 = 512 << 20 // all streams of one file together
)

var errPDFBudget = errors.New("the PDF expands to more data than is allowed")

// room is how many bytes the next decoding step may produce. Once the limit has been
// hit the file is not read any further: it is almost certainly built to waste time.
func (d *pdfDoc) room() int64 {
	if d.over.Load() {
		return 0
	}
	r := d.left.Load()
	if r > maxDecoded {
		r = maxDecoded
	}
	return r
}

// charge takes n decoded bytes from the file's total. It reports false (and marks the
// file as cut short) when the stream is too big for what is left.
func (d *pdfDoc) charge(n int) bool {
	ok := int64(n) <= d.room()
	d.left.Add(-int64(n)) // what was produced counts, even when it is then refused
	if !ok {
		d.over.Store(true)
	}
	return ok
}

// decode applies a stream's filters. Image filters (DCT, JPX, CCITT, JBIG2) stop
// the chain with an errImageFilter that names the filter.
type errImageFilter string

func (e errImageFilter) Error() string { return "image filter " + string(e) }

func (d *pdfDoc) decode(st pdfStream) ([]byte, error) {
	var filters []string
	switch f := d.get(st.dict["Filter"]).(type) {
	case pdfName:
		filters = []string{string(f)}
	case []any:
		for _, x := range f {
			filters = append(filters, d.name(x))
		}
	}
	var parms []pdfDict
	switch p := d.get(st.dict["DecodeParms"]).(type) {
	case pdfDict:
		parms = []pdfDict{p}
	case []any:
		for _, x := range p {
			parms = append(parms, d.dict(x))
		}
	}
	data := st.raw
	for i, f := range filters {
		var parm pdfDict
		if i < len(parms) {
			parm = parms[i]
		}
		switch f {
		case "FlateDecode", "Fl":
			out, err := inflate(data, d.room())
			if err != nil {
				return nil, err
			}
			if !d.charge(len(out)) {
				return nil, errPDFBudget
			}
			if pr := int(d.num(parm["Predictor"])); pr >= 10 {
				cols := int(d.num(parm["Columns"]))
				if cols <= 0 {
					cols = 1
				}
				colors := int(d.num(parm["Colors"]))
				if colors <= 0 {
					colors = 1
				}
				bpc := int(d.num(parm["BitsPerComponent"]))
				if bpc <= 0 {
					bpc = 8
				}
				out = pngUnpredict(out, cols, colors, bpc)
			}
			data = out
		case "ASCIIHexDecode", "AHx":
			h := bytes.Map(func(r rune) rune {
				if r == '>' || isWSRune(r) {
					return -1
				}
				return r
			}, data)
			if len(h)%2 == 1 {
				h = append(h, '0')
			}
			out := make([]byte, len(h)/2)
			n, _ := hex.Decode(out, h)
			data = out[:n]
		case "ASCII85Decode", "A85":
			data = ascii85(data)
			if !d.charge(len(data)) {
				return nil, errPDFBudget
			}
		case "RunLengthDecode", "RL":
			data = runLength(data, d.room())
			if !d.charge(len(data)) {
				return nil, errPDFBudget
			}
		case "DCTDecode", "DCT", "JPXDecode", "CCITTFaxDecode", "CCF", "JBIG2Decode":
			return data, errImageFilter(f)
		default:
			return nil, fmt.Errorf("unsupported stream filter %s", f)
		}
	}
	return data, nil
}

func inflate(b []byte, limit int64) ([]byte, error) {
	if limit <= 0 {
		return nil, errPDFBudget
	}
	zr, err := zlib.NewReader(bytes.NewReader(b))
	var r io.Reader
	if err == nil {
		r = zr
	} else if len(b) > 2 { // damaged header: try the raw deflate data
		r = flate.NewReader(bytes.NewReader(b[2:]))
	} else {
		return nil, err
	}
	out, err := io.ReadAll(io.LimitReader(r, limit+1)) // one byte more tells "too big" from "exactly fits"
	if int64(len(out)) > limit {
		return out, nil // the caller sees the size and refuses it
	}
	if err != nil && len(out) == 0 {
		return nil, err
	}
	return out, nil // a truncated stream still gives the part that was read
}

func pngUnpredict(in []byte, cols, colors, bpc int) []byte {
	bpp := (colors*bpc + 7) / 8
	row := (cols*colors*bpc + 7) / 8
	if row <= 0 {
		return in
	}
	var out []byte
	prev := make([]byte, row)
	for p := 0; p+1+row <= len(in)+0 && p < len(in); p += row + 1 {
		ft := in[p]
		end := p + 1 + row
		if end > len(in) {
			end = len(in)
		}
		cur := make([]byte, row)
		copy(cur, in[p+1:end])
		for i := 0; i < row; i++ {
			var a, c byte
			if i >= bpp {
				a = cur[i-bpp]
				c = prev[i-bpp]
			}
			b := prev[i]
			switch ft {
			case 1:
				cur[i] += a
			case 2:
				cur[i] += b
			case 3:
				cur[i] += byte(((int(a) + int(b)) / 2) & 0xFF) // never above 255
			case 4:
				pa, pb, pc := abs(int(b)-int(c)), abs(int(a)-int(c)), abs(int(a)+int(b)-2*int(c))
				switch {
				case pa <= pb && pa <= pc:
					cur[i] += a
				case pb <= pc:
					cur[i] += b
				default:
					cur[i] += c
				}
			}
		}
		out = append(out, cur...)
		prev = cur
	}
	return out
}

func abs(a int) int {
	if a < 0 {
		return -a
	}
	return a
}

func ascii85(b []byte) []byte {
	var out []byte
	var g [5]byte
	n := 0
	flush := func(k int) {
		for i := n; i < 5; i++ {
			g[i] = 'u' - '!'
		}
		var v uint32
		for i := 0; i < 5; i++ {
			v = v*85 + uint32(g[i])
		}
		for i := 0; i < k-1; i++ {
			out = append(out, byte((v>>(24-8*uint(i)))&0xFF)) // #nosec G115 -- i is 0 to 3
		}
	}
	for i := 0; i < len(b); i++ {
		c := b[i]
		switch {
		case isWS(c):
		case c == '~':
			i = len(b)
		case c == 'z' && n == 0:
			out = append(out, 0, 0, 0, 0)
		case c >= '!' && c <= 'u':
			g[n] = c - '!'
			n++
			if n == 5 {
				flush(5)
				n = 0
			}
		}
	}
	if n > 1 {
		flush(n)
	}
	return out
}

func runLength(b []byte, limit int64) []byte {
	var out []byte
	for i := 0; i < len(b); {
		if int64(len(out)) > limit { // far more than allowed: the caller refuses it
			return out
		}
		l := int(b[i])
		i++
		switch {
		case l == 128:
			return out
		case l < 128:
			e := i + l + 1
			if e > len(b) {
				e = len(b)
			}
			out = append(out, b[i:e]...)
			i = e
		default:
			if i < len(b) {
				for k := 0; k < 257-l; k++ {
					out = append(out, b[i])
				}
				i++
			}
		}
	}
	return out
}

// ----- page tree ------------------------------------------------------------

// pages returns the page dictionaries in reading order, with inherited
// Resources filled in.
func (d *pdfDoc) pages() []pdfDict {
	var root pdfDict
	for _, n := range sortedKeys(d.objs) {
		if dd, ok := d.objs[n].(pdfDict); ok && d.name(dd["Type"]) == "Catalog" {
			root = dd // the last catalog wins (incremental updates)
		}
	}
	var out []pdfDict
	seen := map[int]bool{}
	var walk func(v any, res any, depth int)
	walk = func(v any, res any, depth int) {
		if r, ok := v.(pdfRef); ok {
			if seen[int(r)] {
				return
			}
			seen[int(r)] = true
		}
		dd := d.dict(v)
		if dd == nil || depth > 30 {
			return
		}
		if r, ok := dd["Resources"]; ok {
			res = r
		}
		if kids := d.array(dd["Kids"]); kids != nil && d.name(dd["Type"]) != "Page" {
			for _, k := range kids {
				walk(k, res, depth+1)
			}
			return
		}
		pg := pdfDict{}
		for k, x := range dd {
			pg[k] = x
		}
		if _, ok := pg["Resources"]; !ok && res != nil {
			pg["Resources"] = res
		}
		out = append(out, pg)
	}
	if root != nil {
		walk(root["Pages"], nil, 0)
	}
	if len(out) == 0 { // no usable page tree: take the page objects in file order
		for _, n := range sortedKeys(d.objs) {
			if dd, ok := d.objs[n].(pdfDict); ok && d.name(dd["Type"]) == "Page" {
				out = append(out, dd)
			}
		}
	}
	return out
}

func sortedKeys(m map[int]any) []int {
	ks := make([]int, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	sortInts(ks)
	return ks
}
