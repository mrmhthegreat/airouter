package rag

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/mrmhthegreat/airouter/v2/pkg/types"
)

// OCR modes.
const (
	OCRAuto      = ""          // tesseract when it is installed, otherwise scanned pages are skipped
	OCROff       = "off"       // never
	OCRTesseract = "tesseract" // the local tesseract program (nothing leaves the machine)
	OCRVision    = "vision"    // a vision-capable chat model through the router (page images are sent to that provider)
)

const (
	maxOCRPages    = 40
	maxImagesPage  = 4
	minImageSide   = 120
	ocrTotalBudget = 8 * time.Minute
)

// pageImage is a picture taken from a PDF page, ready to send to an OCR engine.
type pageImage struct {
	Mime string
	Data []byte
}

var errNoImage = errors.New("no readable picture on the page")

// imageFile converts an image XObject to a JPEG or PNG file.
func (d *pdfDoc) imageFile(st pdfStream) (pageImage, error) {
	w, h := int(d.num(st.dict["Width"])), int(d.num(st.dict["Height"]))
	if w < minImageSide || h < minImageSide || w*h > 120_000_000 {
		return pageImage{}, errNoImage
	}
	data, err := d.decode(st)
	var ef errImageFilter
	if errors.As(err, &ef) {
		if ef == "DCTDecode" || ef == "DCT" {
			if bytes.HasPrefix(data, []byte{0xFF, 0xD8}) {
				return pageImage{"image/jpeg", data}, nil
			}
		}
		return pageImage{}, fmt.Errorf("pictures stored as %s are not supported", ef)
	}
	if err != nil {
		return pageImage{}, err
	}
	bpc := int(d.num(st.dict["BitsPerComponent"]))
	if bpc == 0 {
		bpc = 8
	}
	if mask, _ := d.get(st.dict["ImageMask"]).(bool); mask {
		bpc = 1
	}
	comps, pal := 1, []byte(nil)
	cs := d.get(st.dict["ColorSpace"])
	name := ""
	switch c := cs.(type) {
	case pdfName:
		name = string(c)
	case []any:
		if len(c) > 0 {
			name = d.name(c[0])
		}
		switch name {
		case "ICCBased":
			if len(c) > 1 {
				if ic := d.dict(c[1]); ic != nil {
					comps = int(d.num(ic["N"]))
				}
			}
		case "Indexed", "I":
			if len(c) >= 4 {
				base := d.get(c[1])
				bn := ""
				if n, ok := base.(pdfName); ok {
					bn = string(n)
				}
				switch bn {
				case "DeviceRGB", "RGB", "CalRGB":
					comps = 3
				default:
					comps = 1
				}
				switch t := d.get(c[3]).(type) {
				case pdfStr:
					pal = []byte(t)
				case pdfStream:
					pal, _ = d.decode(t)
				}
				if pal == nil {
					return pageImage{}, errNoImage
				}
				name = "Indexed"
			}
		}
	}
	switch name {
	case "DeviceRGB", "RGB", "CalRGB":
		comps = 3
	case "DeviceGray", "G", "CalGray", "":
		if name != "" || comps == 0 {
			comps = 1
		}
	case "DeviceCMYK", "CMYK":
		return pageImage{}, errors.New("CMYK pictures are not supported")
	}
	if comps != 1 && comps != 3 {
		return pageImage{}, errors.New("unsupported picture colors")
	}
	indexed := name == "Indexed"
	samplesPerPix := 1
	if !indexed {
		samplesPerPix = comps
	}
	if bpc != 1 && bpc != 2 && bpc != 4 && bpc != 8 {
		return pageImage{}, errors.New("unsupported picture depth")
	}
	row := (w*samplesPerPix*bpc + 7) / 8
	if len(data) < row*h {
		if len(data) < row {
			return pageImage{}, errNoImage
		}
		h = len(data) / row // truncated picture: use the rows that are there
	}
	inv := false
	if dec := d.array(st.dict["Decode"]); len(dec) == 2 && d.num(dec[0]) == 1 && !indexed {
		inv = true
	}
	sample := func(y, i int) int { // i-th sample of row y
		switch bpc {
		case 8:
			return int(data[y*row+i])
		default:
			bit := i * bpc
			b := data[y*row+bit/8]
			shift := 8 - bpc - bit%8
			return int(b>>uint(shift)) & (1<<uint(bpc) - 1) // #nosec G115 -- bpc is 1, 2, 4 or 8, so shift is 0 to 7
		}
	}
	maxv := 1<<uint(bpc) - 1
	scale := func(v int) uint8 {
		n := v * 255 / maxv
		if n < 0 {
			n = 0
		} else if n > 255 {
			n = 255
		}
		x := uint8(n & 0xFF) // #nosec G115 -- n is 0 to 255
		if inv {
			x = 255 - x
		}
		return x
	}
	var img image.Image
	switch {
	case indexed:
		out := image.NewRGBA(image.Rect(0, 0, w, h))
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				k := sample(y, x)
				var r, g, b uint8
				if comps == 3 && 3*k+2 < len(pal) {
					r, g, b = pal[3*k], pal[3*k+1], pal[3*k+2]
				} else if comps == 1 && k < len(pal) {
					r, g, b = pal[k], pal[k], pal[k]
				}
				out.Set(x, y, color.RGBA{r, g, b, 255})
			}
		}
		img = out
	case comps == 1:
		out := image.NewGray(image.Rect(0, 0, w, h))
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				out.Pix[y*out.Stride+x] = scale(sample(y, x))
			}
		}
		img = out
	default:
		out := image.NewRGBA(image.Rect(0, 0, w, h))
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				out.Set(x, y, color.RGBA{scale(sample(y, 3*x)), scale(sample(y, 3*x+1)), scale(sample(y, 3*x+2)), 255})
			}
		}
		img = out
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return pageImage{}, err
	}
	return pageImage{"image/png", buf.Bytes()}, nil
}

// renderPage draws one PDF page as a picture with pdftoppm (poppler-utils), for scans
// whose pictures this package cannot decode itself (CCITT, JBIG2, JPEG 2000).
func renderPage(ctx context.Context, data []byte, page int) (pageImage, error) {
	bin, err := exec.LookPath("pdftoppm")
	if err != nil {
		return pageImage{}, errors.New("pdftoppm is not installed")
	}
	dir, err := os.MkdirTemp("", "airouter-rag-*")
	if err != nil {
		return pageImage{}, err
	}
	defer func() { _ = os.RemoveAll(dir) }() // best-effort cleanup
	in := filepath.Join(dir, "in.pdf")
	if err := os.WriteFile(in, data, 0o600); err != nil {
		return pageImage{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	p := strconv.Itoa(page)
	// #nosec G204 -- bin is the resolved path of "pdftoppm"; the other arguments are numbers and our own temp paths.
	if err := exec.CommandContext(ctx, bin, "-png", "-r", "200", "-gray", "-f", p, "-l", p, "-singlefile", in, filepath.Join(dir, "out")).Run(); err != nil {
		return pageImage{}, fmt.Errorf("pdftoppm: %w", err)
	}
	b, err := os.ReadFile(filepath.Join(dir, "out.png"))
	if err != nil {
		return pageImage{}, err
	}
	return pageImage{"image/png", b}, nil
}

// ocrEngine reads text from a page picture.
type ocrEngine interface {
	name() string
	read(ctx context.Context, img pageImage) (string, error)
}

type tesseractOCR struct {
	bin, lang string
}

func (t tesseractOCR) name() string { return "tesseract" }

func (t tesseractOCR) read(ctx context.Context, img pageImage) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	// #nosec G204 -- t.bin comes from exec.LookPath("tesseract"); t.lang is passed as one
	// argument (no shell) and tesseract rejects a language it does not have.
	cmd := exec.CommandContext(ctx, t.bin, "stdin", "stdout", "-l", t.lang)
	cmd.Stdin = bytes.NewReader(img.Data)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("tesseract: %s", strings.TrimSpace(errb.String()))
	}
	return out.String(), nil
}

type visionOCR struct {
	s        *Service
	tenant   string
	provider string
}

func (v visionOCR) name() string { return "vision model" }

const ocrPrompt = `Transcribe all the text in this page image exactly as written, in reading order. Keep line breaks between paragraphs and write tables as plain lines. Output only the transcription, with no comments. If there is no text, output nothing.`

func (v visionOCR) read(ctx context.Context, img pageImage) (string, error) {
	ext := ".png"
	if img.Mime == "image/jpeg" {
		ext = ".jpg"
	}
	resp, err := v.s.r.Generate(ctx, types.Request{
		TenantID: v.tenant, System: ocrPrompt, Prompt: "Transcribe this page.", Provider: v.provider, NoHistory: true,
		Attachments: []types.Attachment{{Filename: "page" + ext, MimeType: img.Mime, Data: img.Data}},
		Metadata:    map[string]string{"step": "ocr"},
	})
	if err != nil {
		return "", err
	}
	return resp.Text, nil
}

// pickOCR chooses the engine for a mode. It returns nil and a reason when none is available.
func (s *Service) pickOCR(tenant, mode, lang, provider string) (ocrEngine, string) {
	if lang == "" {
		lang = "eng"
	}
	switch mode {
	case OCROff:
		return nil, "OCR is off"
	case OCRVision:
		return visionOCR{s, tenant, provider}, ""
	case OCRTesseract, OCRAuto:
		if bin, err := exec.LookPath("tesseract"); err == nil {
			return tesseractOCR{bin, lang}, ""
		}
		if mode == OCRTesseract {
			return nil, "tesseract is not installed"
		}
		return nil, "tesseract is not installed (ask for ocr=vision to use a vision model instead)"
	}
	return nil, "unknown OCR mode " + mode
}

// ocrPages reads the pages that have no text layer. It returns the text of the pages
// it could read, and a note about the ones it could not.
func (s *Service) ocrPages(ctx context.Context, pr *pdfRead, data []byte, eng ocrEngine) ([]Section, string) {
	if pr.doc == nil { // the text came from pdftotext; read the page pictures with the built-in reader
		d, err := parsePDFDoc(data)
		if err != nil {
			return nil, "could not open the page pictures: " + err.Error()
		}
		pr.doc, pr.pages = d, d.pdfPages()
	}
	ctx, cancel := context.WithTimeout(ctx, ocrTotalBudget)
	defer cancel()
	var secs []Section
	var done, skipped, failed int
	var firstErr error
	for _, pn := range pr.Blank {
		if done >= maxOCRPages {
			skipped++
			continue
		}
		if pn-1 >= len(pr.pages) {
			continue
		}
		var texts []string
		n := 0
		var imgs []pageImage
		unreadable := false
		for _, st := range pr.pages[pn-1].Images {
			if len(imgs) >= maxImagesPage {
				break
			}
			img, err := pr.doc.imageFile(st)
			if err != nil {
				if !errors.Is(err, errNoImage) {
					unreadable = true
					if firstErr == nil {
						firstErr = err
					}
				}
				continue
			}
			imgs = append(imgs, img)
		}
		if len(imgs) == 0 && unreadable { // a picture type we cannot decode: have poppler draw the page
			if img, err := renderPage(ctx, data, pn); err == nil {
				imgs, firstErr = []pageImage{img}, nil
			} else if firstErr != nil {
				firstErr = fmt.Errorf("%v (and the page could not be drawn: %v)", firstErr, err)
			}
		}
		for _, img := range imgs {
			n++
			t, err := eng.read(ctx, img)
			if err != nil {
				if ctx.Err() != nil {
					return secs, "OCR stopped: " + ctx.Err().Error()
				}
				if firstErr == nil {
					firstErr = err
				}
				failed++
				continue
			}
			if hasText(t) {
				texts = append(texts, strings.TrimSpace(t))
			}
		}
		if n > 0 {
			done++
		}
		if len(texts) > 0 {
			secs = append(secs, Section{Text: strings.Join(texts, "\n\n"), Page: pn})
		}
	}
	var notes []string
	if len(secs) > 0 {
		notes = append(notes, fmt.Sprintf("read %d scanned page(s) with %s", len(secs), eng.name()))
	}
	if skipped > 0 {
		notes = append(notes, fmt.Sprintf("%d more page(s) were not read (limit %d pages per file)", skipped, maxOCRPages))
	}
	if firstErr != nil && (failed > 0 || len(secs) == 0) {
		notes = append(notes, "some pages could not be read: "+firstErr.Error())
	}
	return secs, strings.Join(notes, "; ")
}
