package rag

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
	"unicode"
)

// pdfRead is the result of reading a PDF.
type pdfRead struct {
	Secs   []Section // pages that have text, with their page numbers
	Pages  int
	Blank  []int  // page numbers without a text layer (scans, pictures)
	Engine string // pdftotext | built-in
	doc    *pdfDoc
	pages  []pdfPage
}

func hasText(s string) bool {
	n := 0
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			if n++; n >= 8 {
				return true
			}
		}
	}
	return false
}

// readPDF reads a PDF with pdftotext when it is installed (it copes best with
// unusual files) and with the built-in reader otherwise, or when pdftotext fails.
func readPDF(ctx context.Context, data []byte) (*pdfRead, error) {
	var tool string
	var toolErr error
	if bin, err := exec.LookPath("pdftotext"); err == nil {
		pages, err := runPdftotext(ctx, bin, data)
		if err == nil {
			r := &pdfRead{Pages: len(pages), Engine: "pdftotext"}
			for i, t := range pages {
				if hasText(t) {
					r.Secs = append(r.Secs, Section{Text: t, Page: i + 1})
				} else {
					r.Blank = append(r.Blank, i+1)
				}
			}
			// The page images are only needed for OCR: parse lazily with the built-in reader.
			return r, nil
		}
		tool, toolErr = "pdftotext", err
	}
	d, pages, err := readBuiltIn(ctx, data)
	if err != nil {
		if errors.Is(err, errPDFEncrypted) {
			return nil, fmt.Errorf("%w: this PDF is password-protected; remove the password first", ErrUnsupported)
		}
		if errors.Is(err, ErrBadInput) {
			return nil, err
		}
		if toolErr != nil {
			return nil, fmt.Errorf("%w: %s could not read this PDF: %v", ErrBadInput, tool, toolErr)
		}
		return nil, fmt.Errorf("%w: this does not look like a readable PDF (%v)", ErrBadInput, err)
	}
	if d.over.Load() {
		return nil, fmt.Errorf("%w: this PDF expands to far more data than a normal file of its size, so it was not read", ErrBadInput)
	}
	r := &pdfRead{Pages: len(pages), Engine: "built-in", doc: d, pages: pages}
	for i, p := range pages {
		if hasText(p.Text) {
			r.Secs = append(r.Secs, Section{Text: p.Text, Page: i + 1})
		} else {
			r.Blank = append(r.Blank, i+1)
		}
	}
	if len(pages) == 0 {
		return nil, fmt.Errorf("%w: no pages found in this PDF", ErrBadInput)
	}
	return r, nil
}

func runPdftotext(ctx context.Context, bin string, data []byte) ([]string, error) {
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
	// #nosec G204 -- bin is the resolved path of "pdftotext" (exec.LookPath) and the
	// file argument is our own CreateTemp name; neither is attacker-controlled.
	cmd := exec.CommandContext(ctx, bin, "-enc", "UTF-8", f.Name(), "-")
	cmd.Stdout, cmd.Stderr = &out, &stderr
	if err := cmd.Run(); err != nil {
		return nil, errors.New(strings.TrimSpace(stderr.String()))
	}
	pages := strings.Split(out.String(), "\f")
	if n := len(pages); n > 0 && strings.TrimSpace(pages[n-1]) == "" {
		pages = pages[:n-1] // pdftotext ends every page, the last one included, with a form feed
	}
	return pages, nil
}

// readBuiltIn runs the built-in reader with a time limit and a safety net. The reader
// is hand-written and the file is untrusted: a damaged or hostile file must end as an
// error, never as a crash or a request that runs for minutes.
func readBuiltIn(ctx context.Context, data []byte) (*pdfDoc, []pdfPage, error) {
	type result struct {
		d     *pdfDoc
		pages []pdfPage
		err   error
	}
	done := make(chan result, 1)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				done <- result{err: fmt.Errorf("%w: this PDF could not be read (%v)", ErrBadInput, r)}
			}
		}()
		d, err := parsePDFDoc(data)
		if err != nil {
			done <- result{err: err}
			return
		}
		done <- result{d: d, pages: d.pdfPages()}
	}()
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	select {
	case r := <-done:
		return r.d, r.pages, r.err
	case <-ctx.Done():
		return nil, nil, fmt.Errorf("%w: reading this PDF took too long", ErrBadInput)
	}
}

// protect runs fn and turns a panic into an error (see readBuiltIn).
func protect(fn func()) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("%w: this PDF could not be read (%v)", ErrBadInput, r)
		}
	}()
	fn()
	return nil
}
