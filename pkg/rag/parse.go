package rag

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"html"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

// Extract turns an uploaded file into text sections (with pages and headings) and
// says what kind of file it was. It needs no external service; PDFs use the
// pdftotext tool (poppler-utils) when it is installed.
func Extract(ctx context.Context, name string, data []byte) (kind string, secs []Section, err error) {
	if len(data) == 0 {
		return "", nil, fmt.Errorf("%w: %s is empty", ErrBadInput, name)
	}
	switch ext := strings.ToLower(filepath.Ext(name)); {
	case ext == ".pdf" || bytes.HasPrefix(data, []byte("%PDF-")):
		secs, err = parsePDF(ctx, data)
		return "pdf", secs, err
	case ext == ".docx" || (len(data) > 4 && bytes.HasPrefix(data, []byte("PK\x03\x04")) && ext != ".zip" && ext != ".xlsx" && ext != ".pptx" && looksDocx(data)):
		secs, err = parseDocx(data)
		return "docx", secs, err
	case ext == ".html" || ext == ".htm" || ext == ".xhtml":
		return "html", parseMarkdown(htmlToMarkdown(decodeUTF8(data))), nil
	case ext == ".md" || ext == ".markdown":
		return "markdown", parseMarkdown(decodeUTF8(data)), nil
	}
	if bytes.IndexByte(data[:min(len(data), 4096)], 0) >= 0 || (!utf8.Valid(data) && !likelyText(data)) {
		return "", nil, fmt.Errorf("%w: %s (use PDF, DOCX, HTML, Markdown or plain text)", ErrUnsupported, name)
	}
	text := decodeUTF8(data)
	if strings.Contains(text, "\f") { // text exported from a PDF keeps its page breaks
		return "text", splitPages(text), nil
	}
	return "text", parseMarkdown(text), nil
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func likelyText(b []byte) bool {
	n := min(len(b), 4096)
	bad := 0
	for _, c := range b[:n] {
		if c < 9 || (c > 13 && c < 32) {
			bad++
		}
	}
	return bad*100 < n
}

// decodeUTF8 drops a byte-order mark and replaces invalid bytes.
func decodeUTF8(b []byte) string {
	b = bytes.TrimPrefix(b, []byte("\xef\xbb\xbf"))
	if utf8.Valid(b) {
		return string(b)
	}
	return strings.ToValidUTF8(string(b), "�")
}

func splitPages(text string) []Section {
	var out []Section
	for i, p := range strings.Split(text, "\f") {
		if strings.TrimSpace(p) != "" {
			out = append(out, Section{Text: p, Page: i + 1})
		}
	}
	return out
}

// ----- markdown / text ------------------------------------------------------

var headingRE = regexp.MustCompile(`^(#{1,6})[ \t]+(.+?)[ \t#]*$`)

// parseMarkdown splits text at headings. Headings inside code fences are ignored.
func parseMarkdown(text string) []Section {
	var out []Section
	var stack []string // heading path
	var cur strings.Builder
	curHead := ""
	flush := func() {
		if strings.TrimSpace(cur.String()) != "" {
			out = append(out, Section{Text: cur.String(), Heading: curHead})
		}
		cur.Reset()
	}
	fence := false
	for _, line := range strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n") {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "```") || strings.HasPrefix(t, "~~~") {
			fence = !fence
		}
		if m := headingRE.FindStringSubmatch(line); m != nil && !fence {
			flush()
			depth := len(m[1])
			if depth-1 < len(stack) {
				stack = stack[:depth-1]
			}
			for len(stack) < depth-1 {
				stack = append(stack, "")
			}
			stack = append(stack, strings.TrimSpace(m[2]))
			var path []string
			for _, h := range stack {
				if h != "" {
					path = append(path, h)
				}
			}
			curHead = strings.Join(path, " > ")
			continue
		}
		cur.WriteString(line)
		cur.WriteByte('\n')
	}
	flush()
	return out
}

// ----- html -----------------------------------------------------------------

var (
	dropTags   = []string{"script", "style", "noscript", "svg", "template", "nav", "header", "footer", "aside", "form", "iframe", "select", "button"}
	dropREs    = func() []*regexp.Regexp { return compileDrop(dropTags) }()
	commentRE  = regexp.MustCompile(`(?s)<!--.*?-->`)
	titleRE    = regexp.MustCompile(`(?is)<title[^>]*>(.*?)</title>`)
	h1RE       = regexp.MustCompile(`(?is)<h1[\s>]`)
	headRE     = regexp.MustCompile(`(?is)<h([1-6])\b[^>]*>(.*?)</h[1-6]>`)
	liRE       = regexp.MustCompile(`(?i)<li\b[^>]*>`)
	blockEndRE = regexp.MustCompile(`(?i)</(p|div|section|article|main|table|ul|ol|blockquote|pre|figure|dl)>|<br\s*/?>|</tr>|</li>|</dd>|</dt>`)
	tagRE      = regexp.MustCompile(`(?s)<[^>]*>`)
	spacesRE   = regexp.MustCompile(`[ \t\f\v\x{00a0}]+`)
	blankRE    = regexp.MustCompile(`\n{3,}`)
)

func compileDrop(tags []string) []*regexp.Regexp {
	var out []*regexp.Regexp
	for _, t := range tags {
		out = append(out, regexp.MustCompile(`(?is)<`+t+`\b[^>]*>.*?</`+t+`\s*>`))
	}
	return out
}

// htmlToMarkdown keeps the readable part of a web page: the <article> or <main>
// when there is one, else the body without navigation, scripts and footers.
func htmlToMarkdown(src string) string {
	title := ""
	if m := titleRE.FindStringSubmatch(src); m != nil {
		title = strings.TrimSpace(html.UnescapeString(tagRE.ReplaceAllString(m[1], "")))
	}
	src = commentRE.ReplaceAllString(src, "")
	for _, tag := range []string{"article", "main"} { // the real content, if the page marks it
		lo := strings.Index(strings.ToLower(src), "<"+tag)
		hi := strings.LastIndex(strings.ToLower(src), "</"+tag)
		if lo >= 0 && hi > lo {
			src = src[lo:hi]
			break
		}
	}
	for _, re := range dropREs {
		src = re.ReplaceAllString(src, "")
	}
	src = headRE.ReplaceAllStringFunc(src, func(m string) string {
		sub := headRE.FindStringSubmatch(m)
		text := strings.TrimSpace(tagRE.ReplaceAllString(sub[2], ""))
		return "\n\n" + strings.Repeat("#", int(sub[1][0]-'0')) + " " + text + "\n\n"
	})
	src = liRE.ReplaceAllString(src, "\n- ")
	src = blockEndRE.ReplaceAllString(src, "\n\n")
	src = tagRE.ReplaceAllString(src, "")
	src = html.UnescapeString(src)
	lines := strings.Split(src, "\n")
	for i, l := range lines {
		lines[i] = strings.TrimSpace(spacesRE.ReplaceAllString(l, " "))
	}
	out := blankRE.ReplaceAllString(strings.Join(lines, "\n"), "\n\n")
	out = strings.TrimSpace(out)
	if title != "" && !h1RE.MatchString(src) && !strings.HasPrefix(out, "# ") {
		out = "# " + title + "\n\n" + out
	}
	return out
}

// ----- docx -----------------------------------------------------------------

func looksDocx(data []byte) bool {
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return false
	}
	for _, f := range zr.File {
		if f.Name == "word/document.xml" {
			return true
		}
	}
	return false
}

const maxDocxXML = 64 << 20

// parseDocx reads the paragraphs of a Word file. Heading styles become headings.
func parseDocx(data []byte) ([]Section, error) {
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, fmt.Errorf("%w: not a valid .docx file", ErrBadInput)
	}
	for _, f := range zr.File {
		if f.Name != "word/document.xml" {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			return nil, err
		}
		defer func() { _ = rc.Close() }() // read-only zip entry: nothing to do with a close error
		dec := xml.NewDecoder(io.LimitReader(rc, maxDocxXML))
		var md strings.Builder
		var para strings.Builder
		style, inText := "", false
		for {
			tok, err := dec.Token()
			if err == io.EOF {
				break
			}
			if err != nil {
				return nil, fmt.Errorf("%w: damaged .docx (%v)", ErrBadInput, err)
			}
			switch t := tok.(type) {
			case xml.StartElement:
				switch t.Name.Local {
				case "p":
					para.Reset()
					style = ""
				case "pStyle":
					for _, a := range t.Attr {
						if a.Name.Local == "val" {
							style = a.Value
						}
					}
				case "t":
					inText = true
				case "tab":
					para.WriteByte('\t')
				case "br", "cr":
					para.WriteByte('\n')
				}
			case xml.CharData:
				if inText {
					para.Write(t)
				}
			case xml.EndElement:
				switch t.Name.Local {
				case "t":
					inText = false
				case "p":
					text := strings.TrimSpace(para.String())
					if text == "" {
						break
					}
					if lvl := headingLevel(style); lvl > 0 {
						md.WriteString("\n" + strings.Repeat("#", lvl) + " " + strings.ReplaceAll(text, "\n", " ") + "\n\n")
					} else {
						md.WriteString(text + "\n\n")
					}
				}
			}
		}
		secs := parseMarkdown(md.String())
		if len(secs) == 0 {
			return nil, fmt.Errorf("%w: the document has no text", ErrBadInput)
		}
		return secs, nil
	}
	return nil, fmt.Errorf("%w: not a Word document", ErrUnsupported)
}

func headingLevel(style string) int {
	s := strings.ToLower(style)
	if s == "title" {
		return 1
	}
	if strings.HasPrefix(s, "heading") && len(s) > 7 {
		if n := int(s[len(s)-1] - '0'); n >= 1 && n <= 6 {
			return n
		}
	}
	return 0
}

// ----- pdf ------------------------------------------------------------------

// parsePDF runs pdftotext (poppler-utils) and keeps the page numbers.
func parsePDF(ctx context.Context, data []byte) ([]Section, error) {
	bin, err := exec.LookPath("pdftotext")
	if err != nil {
		return nil, fmt.Errorf("%w: reading PDFs needs the pdftotext tool (install poppler-utils); or upload the text as .txt or .md", ErrUnsupported)
	}
	f, err := os.CreateTemp("", "airouter-rag-*.pdf")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.Remove(f.Name()) }() // best-effort cleanup of the temp file
	if _, err := f.Write(data); err != nil {
		_ = f.Close() // the write error matters more than a close error here
		return nil, err
	}
	if err := f.Close(); err != nil { // the data is only flushed on a clean close
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	var out, stderr bytes.Buffer
	// #nosec G204 -- bin is the resolved path of the constant "pdftotext" (checked
	// with exec.LookPath above) and the file argument is our own CreateTemp name;
	// neither is attacker-controlled.
	cmd := exec.CommandContext(ctx, bin, "-enc", "UTF-8", f.Name(), "-")
	cmd.Stdout, cmd.Stderr = &out, &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("%w: pdftotext could not read this PDF: %s", ErrBadInput, strings.TrimSpace(stderr.String()))
	}
	secs := splitPages(out.String())
	if len(secs) == 0 {
		return nil, fmt.Errorf("%w: this PDF has no text layer (a scan?); run OCR on it first", ErrBadInput)
	}
	return secs, nil
}
