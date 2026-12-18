package router

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/mrmhthegreat/airouter/v2/pkg/types"
)

// Limits for attachments on one request.
const (
	maxAttachments      = 10
	maxAttachmentBytes  = 20 << 20 // per file
	maxAttachmentsTotal = 40 << 20 // all files together
	maxTextChars        = 200_000  // characters of one file put into the prompt
	maxTotalTextChars   = 400_000  // characters of all files together
)

// attachItem is one attached file after detection.
type attachItem struct {
	Msg  int // index of the message it belongs to
	Att  types.Attachment
	Kind string // types.AttachImage | AttachPDF | AttachAudio | AttachText
	Mime string // detected
	Name string
	SHA  string
	Docx bool // Kind is AttachText but the bytes are a Word file

	mu       sync.Mutex
	textDone bool
	text     string
	textNote string
	textErr  error
	conv     []byte // audio converted to mp3, when needed
}

// attachSet is every attachment of one request, detected once and shared by all attempts.
type attachSet struct{ items []*attachItem }

func (s *attachSet) has() bool { return s != nil && len(s.items) > 0 }

// pdfToText extracts text from a PDF with poppler's pdftotext. It is a variable so
// tests can replace it. Missing pdftotext is reported, never ignored.
var pdfToText = func(ctx context.Context, data []byte) (string, error) {
	path, err := exec.LookPath("pdftotext")
	if err != nil {
		return "", errNoPDFText
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	// #nosec G204 -- path comes from exec.LookPath("pdftotext"); the arguments are fixed flags built by this package and the PDF goes in through stdin, never on the command line.
	cmd := exec.CommandContext(ctx, path, "-layout", "-q", "-", "-")
	cmd.Stdin = bytes.NewReader(data)
	out := &capBuffer{max: 8 << 20} // a hostile PDF must not be able to fill memory
	var stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = out, &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("pdftotext failed: %v %s", err, strings.TrimSpace(types.Truncate(stderr.String(), 200)))
	}
	return out.buf.String(), nil
}

// capBuffer keeps at most max bytes and silently drops the rest.
type capBuffer struct {
	buf bytes.Buffer
	max int
}

func (c *capBuffer) Write(p []byte) (int, error) {
	if room := c.max - c.buf.Len(); room > 0 {
		if len(p) > room {
			c.buf.Write(p[:room])
		} else {
			c.buf.Write(p)
		}
	}
	return len(p), nil
}

var errNoPDFText = fmt.Errorf("reading PDFs as text needs pdftotext (apt install poppler-utils) or a model with the pdf capability")

// pdfTextAvailable reports whether PDFs can be converted to text here.
var pdfTextAvailable = func() bool { _, err := exec.LookPath("pdftotext"); return err == nil }

// ---- detection -----------------------------------------------------------------

// detectKind decides what a file is from its bytes (the declared MIME type and
// file name are only hints). It returns an error for files airouter cannot use.
func detectKind(a types.Attachment) (kind, mime string, docx bool, err error) {
	b := a.Data
	switch {
	case len(b) == 0:
		return "", "", false, fmt.Errorf("attachment %q is empty", a.Filename)
	case bytes.HasPrefix(b, []byte("\x89PNG")):
		return types.AttachImage, "image/png", false, nil
	case bytes.HasPrefix(b, []byte("\xff\xd8\xff")):
		return types.AttachImage, "image/jpeg", false, nil
	case bytes.HasPrefix(b, []byte("GIF8")):
		return types.AttachImage, "image/gif", false, nil
	case len(b) > 12 && string(b[:4]) == "RIFF" && string(b[8:12]) == "WEBP":
		return types.AttachImage, "image/webp", false, nil
	case bytes.HasPrefix(b, []byte("%PDF")):
		return types.AttachPDF, "application/pdf", false, nil
	case len(b) > 12 && string(b[:4]) == "RIFF" && string(b[8:12]) == "WAVE":
		return types.AttachAudio, "audio/wav", false, nil
	case bytes.HasPrefix(b, []byte("ID3")), len(b) > 2 && b[0] == 0xFF && b[1]&0xE0 == 0xE0:
		return types.AttachAudio, "audio/mpeg", false, nil
	case bytes.HasPrefix(b, []byte("OggS")):
		return types.AttachAudio, "audio/ogg", false, nil
	case bytes.HasPrefix(b, []byte("fLaC")):
		return types.AttachAudio, "audio/flac", false, nil
	case len(b) > 12 && string(b[4:8]) == "ftyp":
		return types.AttachAudio, "audio/mp4", false, nil
	case bytes.HasPrefix(b, []byte("PK\x03\x04")):
		if zr, err := zip.NewReader(bytes.NewReader(b), int64(len(b))); err == nil {
			for _, f := range zr.File {
				if f.Name == "word/document.xml" {
					return types.AttachText, "application/vnd.openxmlformats-officedocument.wordprocessingml.document", true, nil
				}
			}
		}
		return "", "", false, fmt.Errorf("attachment %q is a zip-based file (xlsx, pptx, zip ...) that airouter cannot read; send a PDF, a Word .docx, an image or a text file", a.Filename)
	}
	head := b
	if len(head) > 8192 {
		head = head[:8192]
	}
	if bytes.IndexByte(head, 0) >= 0 {
		return "", "", false, fmt.Errorf("attachment %q is a binary file of an unsupported type", a.Filename)
	}
	return types.AttachText, "text/plain", false, nil
}

// newAttachSet detects and validates every attachment of the messages.
func newAttachSet(msgs []types.Message) (*attachSet, error) {
	set := &attachSet{}
	total := 0
	for mi, m := range msgs {
		if len(m.Attachments) > 0 && m.Role != "user" {
			return nil, fmt.Errorf("%w: attachments are only allowed on user messages", types.ErrBadRequest)
		}
		for _, a := range m.Attachments {
			if len(set.items) >= maxAttachments {
				return nil, fmt.Errorf("%w: at most %d attachments per request", types.ErrBadRequest, maxAttachments)
			}
			if len(a.Data) > maxAttachmentBytes {
				return nil, fmt.Errorf("%w: attachment %q is larger than %d MB", types.ErrBadRequest, a.Filename, maxAttachmentBytes>>20)
			}
			total += len(a.Data)
			if total > maxAttachmentsTotal {
				return nil, fmt.Errorf("%w: attachments are larger than %d MB together", types.ErrBadRequest, maxAttachmentsTotal>>20)
			}
			kind, mime, docx, err := detectKind(a)
			if err != nil {
				return nil, fmt.Errorf("%w: %v", types.ErrBadRequest, err)
			}
			sum := sha256.Sum256(a.Data)
			name := a.Filename
			if name == "" {
				name = fmt.Sprintf("attachment-%d", len(set.items)+1)
			}
			set.items = append(set.items, &attachItem{Msg: mi, Att: a, Kind: kind, Mime: mime, Name: name, SHA: hex.EncodeToString(sum[:]), Docx: docx})
		}
	}
	// Text and Word files are cheap to read: do it now so a broken file fails the request up front.
	budget := maxTotalTextChars
	for _, it := range set.items {
		if it.Kind != types.AttachText {
			continue
		}
		txt, note, err := it.readText(context.Background(), &budget)
		_ = txt
		_ = note
		if err != nil {
			return nil, fmt.Errorf("%w: cannot read %q: %v", types.ErrBadRequest, it.Name, err)
		}
	}
	return set, nil
}

// ---- reading files as text -----------------------------------------------------

// readText returns the file's text (memoized). budget is the number of characters
// still available for all files of the request; it is reduced by what this file uses.
func (it *attachItem) readText(ctx context.Context, budget *int) (string, string, error) {
	it.mu.Lock()
	defer it.mu.Unlock()
	if it.textDone {
		return it.text, it.textNote, it.textErr
	}
	it.textDone = true
	var raw string
	switch {
	case it.Kind == types.AttachPDF:
		raw, it.textErr = pdfToText(ctx, it.Att.Data)
		if it.textErr == nil && strings.TrimSpace(raw) == "" {
			it.textNote = "no text found: this looks like a scanned PDF (images only). Use a model with the pdf or vision capability"
		}
	case it.Docx:
		raw, it.textErr = docxText(it.Att.Data)
	default:
		raw = decodeText(it.Att.Data)
	}
	if it.textErr != nil {
		return "", "", it.textErr
	}
	limit := maxTextChars
	if budget != nil && *budget < limit {
		limit = *budget
	}
	if n := utf8.RuneCountInString(raw); n > limit {
		raw = string([]rune(raw)[:limit])
		it.textNote = fmt.Sprintf("truncated to %d characters", limit)
	}
	if budget != nil {
		*budget -= utf8.RuneCountInString(raw)
		if *budget < 0 {
			*budget = 0
		}
	}
	it.text = raw
	return it.text, it.textNote, nil
}

// decodeText turns bytes into a string: UTF-8 (BOM removed), else Latin-1.
func decodeText(b []byte) string {
	b = bytes.TrimPrefix(b, []byte("\xef\xbb\xbf"))
	if utf8.Valid(b) {
		return string(b)
	}
	r := make([]rune, len(b))
	for i, c := range b {
		r[i] = rune(c)
	}
	return string(r)
}

// docxText extracts the paragraphs of a Word document.
func docxText(data []byte) (string, error) {
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return "", fmt.Errorf("not a valid .docx file: %v", err)
	}
	for _, f := range zr.File {
		if f.Name != "word/document.xml" {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			return "", err
		}
		defer rc.Close()
		dec := xml.NewDecoder(io.LimitReader(rc, 64<<20))
		var sb strings.Builder
		inText := false
		for {
			tok, err := dec.Token()
			if err == io.EOF {
				break
			}
			if err != nil {
				return "", fmt.Errorf("broken .docx content: %v", err)
			}
			switch t := tok.(type) {
			case xml.StartElement:
				switch t.Name.Local {
				case "t":
					inText = true
				case "tab":
					sb.WriteByte('\t')
				case "br", "cr":
					sb.WriteByte('\n')
				}
			case xml.EndElement:
				switch t.Name.Local {
				case "t":
					inText = false
				case "p":
					sb.WriteByte('\n')
				}
			case xml.CharData:
				if inText {
					sb.Write(t)
				}
			}
		}
		return strings.TrimSpace(sb.String()), nil
	}
	return "", fmt.Errorf("not a Word document (no word/document.xml)")
}

// textBlock formats a file's text for the prompt.
func textBlock(name, text, note string) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "\n\n--- Attached file: %s ---\n%s", name, strings.TrimRight(text, "\n"))
	if note != "" {
		fmt.Fprintf(&sb, "\n[%s]", note)
	}
	fmt.Fprintf(&sb, "\n--- End of %s ---", name)
	return sb.String()
}

func sha256Hex(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }
