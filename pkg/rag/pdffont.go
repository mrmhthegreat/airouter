package rag

import (
	"strconv"
	"strings"
	"unicode/utf16"
)

// pdfFont knows how to turn the bytes of a text-showing operator into text and how
// wide they are.
type pdfFont struct {
	toUni      map[uint32]string
	codeLen    int // bytes per code: 1 for simple fonts, usually 2 for Type0
	enc        *[256]rune
	composite  bool
	unreadable bool // Type0 font without a ToUnicode map: text cannot be recovered
	first      int
	widths     []float64
	wmap       map[int]float64 // composite fonts: CID -> width
	defW       float64
	scale      float64 // glyph units -> 1/1000 em (1 except for Type3)
}

func (d *pdfDoc) font(v any) *pdfFont {
	if r, ok := v.(pdfRef); ok {
		if f := d.fonts[int(r)]; f != nil {
			return f
		}
		f := d.loadFont(d.dict(v))
		d.fonts[int(r)] = f
		return f
	}
	return d.loadFont(d.dict(v))
}

func (d *pdfDoc) loadFont(fd pdfDict) *pdfFont {
	f := &pdfFont{codeLen: 1, scale: 1, defW: 500}
	if fd == nil {
		f.unreadable = true
		return f
	}
	sub := d.name(fd["Subtype"])
	if sub == "Type0" {
		f.composite, f.codeLen, f.defW = true, 2, 1000
		if desc := d.array(fd["DescendantFonts"]); len(desc) > 0 {
			cf := d.dict(desc[0])
			if dw, ok := d.get(cf["DW"]).(float64); ok {
				f.defW = dw
			}
			f.wmap = d.cidWidths(d.array(cf["W"]))
		}
	}
	if sub == "Type3" {
		if fm := d.array(fd["FontMatrix"]); len(fm) > 0 {
			f.scale = d.num(fm[0]) * 1000
		}
	}
	if tu, ok := d.get(fd["ToUnicode"]).(pdfStream); ok {
		if body, err := d.decode(tu); err == nil {
			f.toUni, f.codeLen = parseToUnicode(body, f.codeLen)
		}
	}
	if !f.composite {
		f.codeLen = 1 // simple fonts use one byte per character, whatever the ToUnicode codespace says
		f.enc = d.encoding(fd["Encoding"])
		f.first = int(d.num(fd["FirstChar"]))
		for _, w := range d.array(fd["Widths"]) {
			f.widths = append(f.widths, d.num(w))
		}
	} else if f.toUni == nil {
		f.unreadable = true
	}
	return f
}

func (d *pdfDoc) cidWidths(w []any) map[int]float64 {
	m := map[int]float64{}
	for i := 0; i < len(w); {
		c := int(d.num(w[i]))
		if i+1 >= len(w) {
			break
		}
		if arr, ok := d.get(w[i+1]).([]any); ok {
			for k, x := range arr {
				m[c+k] = d.num(x)
			}
			i += 2
		} else if i+2 < len(w) {
			hi, wd := int(d.num(w[i+1])), d.num(w[i+2])
			for k := c; k <= hi && k-c < 70000; k++ {
				m[k] = wd
			}
			i += 3
		} else {
			break
		}
	}
	return m
}

func (f *pdfFont) width(code int) float64 {
	if f.composite {
		if w, ok := f.wmap[code]; ok {
			return w
		}
		return f.defW
	}
	if i := code - f.first; i >= 0 && i < len(f.widths) {
		return f.widths[i] * f.scale
	}
	return f.defW
}

// decode returns the text of the string and its width in 1/1000 em.
func (f *pdfFont) decode(b []byte) (string, float64) {
	if f.unreadable {
		return "", float64(len(b)) / float64(f.codeLen) * f.defW
	}
	var sb strings.Builder
	adv := 0.0
	for i := 0; i < len(b); {
		code := uint32(b[i])
		n := 1
		if f.codeLen == 2 && i+1 < len(b) {
			code, n = uint32(b[i])<<8|uint32(b[i+1]), 2
		}
		i += n
		adv += f.width(int(code))
		if s, ok := f.toUni[code]; ok {
			sb.WriteString(s)
			continue
		}
		if n == 1 && f.enc != nil && f.enc[code] != 0 {
			sb.WriteRune(f.enc[code])
		} else if n == 1 && f.enc == nil && !f.composite && code >= 32 {
			sb.WriteRune(rune(code & 0xFF)) // n == 1: a single byte
		}
	}
	return sb.String(), adv
}

// ----- ToUnicode ------------------------------------------------------------

func parseToUnicode(b []byte, codeLen int) (map[uint32]string, int) {
	m := map[uint32]string{}
	p := &pdfParser{b: b}
	code := func(v any) (uint32, int, bool) {
		s, ok := v.(pdfStr)
		if !ok || len(s) == 0 || len(s) > 4 {
			return 0, 0, false
		}
		var c uint32
		for _, x := range s {
			c = c<<8 | uint32(x)
		}
		return c, len(s), true
	}
	for {
		v, ok := p.value(0)
		if !ok {
			break
		}
		kw, _ := v.(pdfKeyword)
		switch kw {
		case "begincodespacerange":
			for {
				a, ok := p.value(0)
				if !ok {
					break
				}
				if _, end := a.(pdfKeyword); end {
					break
				}
				p.value(0)
				if _, n, ok := code(a); ok {
					codeLen = n
				}
			}
		case "beginbfchar":
			for {
				a, ok := p.value(0)
				if !ok {
					break
				}
				if _, end := a.(pdfKeyword); end {
					break
				}
				dst, _ := p.value(0)
				if c, _, ok := code(a); ok {
					if s, ok := dst.(pdfStr); ok {
						m[c] = utf16str(s)
					}
				}
			}
		case "beginbfrange":
			for {
				a, ok := p.value(0)
				if !ok {
					break
				}
				if _, end := a.(pdfKeyword); end {
					break
				}
				bv, _ := p.value(0)
				dst, _ := p.value(0)
				lo, _, ok1 := code(a)
				hi, _, ok2 := code(bv)
				if !ok1 || !ok2 || hi < lo || hi-lo > 70000 {
					continue
				}
				switch t := dst.(type) {
				case pdfStr:
					u := utf16.Encode([]rune(utf16str(t)))
					for c := lo; c <= hi && len(u) > 0; c++ {
						w := append([]uint16(nil), u...)
						w[len(w)-1] += uint16((c - lo) & 0xFFFF) // #nosec G115 -- masked to 16 bits
						m[c] = string(utf16.Decode(w))
					}
				case []any:
					for k, x := range t {
						c := lo + uint32(k) // #nosec G115 -- k indexes an array in a file of at most 20 MB
						if s, ok := x.(pdfStr); ok && c <= hi {
							m[c] = utf16str(s)
						}
					}
				}
			}
		}
	}
	if len(m) == 0 {
		return nil, codeLen
	}
	return m, codeLen
}

func utf16str(b []byte) string {
	if len(b) == 1 {
		return string(rune(b[0]))
	}
	u := make([]uint16, len(b)/2)
	for i := range u {
		u[i] = uint16(b[2*i])<<8 | uint16(b[2*i+1])
	}
	return string(utf16.Decode(u))
}

// ----- simple-font encodings ------------------------------------------------

var cp1252High = [32]rune{0x20AC, 0, 0x201A, 0x0192, 0x201E, 0x2026, 0x2020, 0x2021, 0x02C6, 0x2030, 0x0160, 0x2039, 0x0152, 0, 0x017D, 0,
	0, 0x2018, 0x2019, 0x201C, 0x201D, 0x2022, 0x2013, 0x2014, 0x02DC, 0x2122, 0x0161, 0x203A, 0x0153, 0, 0x017E, 0x0178}

func (d *pdfDoc) encoding(v any) *[256]rune {
	var e [256]rune
	for i := 32; i < 256; i++ { // Latin-1 is the common ground of the standard encodings
		e[i] = rune(i)
	}
	for i := 127; i < 160; i++ {
		e[i] = 0
	}
	base := ""
	var diffs []any
	switch x := d.get(v).(type) {
	case pdfName:
		base = string(x)
	case pdfDict:
		base = d.name(x["BaseEncoding"])
		diffs = d.array(x["Differences"])
	}
	if base == "WinAnsiEncoding" || base == "" {
		for i, r := range cp1252High {
			e[128+i] = r
		}
	}
	code := 0
	for _, x := range diffs {
		switch t := d.get(x).(type) {
		case float64:
			code = int(t)
		case pdfName:
			if code >= 0 && code < 256 {
				e[code] = glyphRune(string(t))
			}
			code++
		}
	}
	return &e
}

var glyphNames = map[string]rune{
	"space": ' ', "exclam": '!', "quotedbl": '"', "numbersign": '#', "dollar": '$', "percent": '%', "ampersand": '&',
	"quotesingle": '\'', "quoteright": '’', "quoteleft": '‘', "parenleft": '(', "parenright": ')', "asterisk": '*',
	"plus": '+', "comma": ',', "hyphen": '-', "minus": '−', "period": '.', "slash": '/', "colon": ':', "semicolon": ';',
	"less": '<', "equal": '=', "greater": '>', "question": '?', "at": '@', "bracketleft": '[', "backslash": '\\',
	"bracketright": ']', "asciicircum": '^', "underscore": '_', "grave": '`', "braceleft": '{', "bar": '|',
	"braceright": '}', "asciitilde": '~', "bullet": '•', "endash": '–', "emdash": '—', "quotedblleft": '“',
	"quotedblright": '”', "quotesinglbase": '‚', "quotedblbase": '„', "fi": 'ﬁ', "fl": 'ﬂ', "ellipsis": '…',
	"degree": '°', "section": '§', "copyright": '©', "registered": '®', "trademark": '™', "Euro": '€',
	"eacute": 'é', "egrave": 'è', "agrave": 'à', "aacute": 'á', "acircumflex": 'â', "ecircumflex": 'ê', "ocircumflex": 'ô',
	"udieresis": 'ü', "odieresis": 'ö', "adieresis": 'ä', "Udieresis": 'Ü', "Odieresis": 'Ö', "Adieresis": 'Ä',
	"germandbls": 'ß', "ntilde": 'ñ', "ccedilla": 'ç', "iacute": 'í', "oacute": 'ó', "uacute": 'ú', "aring": 'å',
	"zero": '0', "one": '1', "two": '2', "three": '3', "four": '4', "five": '5', "six": '6', "seven": '7', "eight": '8', "nine": '9',
	"multiply": '×', "divide": '÷', "plusminus": '±', "periodcentered": '·', "guillemotleft": '«', "guillemotright": '»',
}

func glyphRune(n string) rune {
	if len(n) == 1 {
		return rune(n[0])
	}
	if r, ok := glyphNames[n]; ok {
		return r
	}
	for _, pre := range []string{"uni", "u"} {
		if strings.HasPrefix(n, pre) && len(n) >= len(pre)+4 {
			if v, err := strconv.ParseUint(n[len(pre):len(pre)+4], 16, 32); err == nil {
				return rune(v & 0xFFFF) // four hex digits: at most 0xFFFF
			}
		}
	}
	return 0
}
