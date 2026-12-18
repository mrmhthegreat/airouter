package router

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/mrmhthegreat/airouter/v2/pkg/store"
	"github.com/mrmhthegreat/airouter/v2/pkg/types"
)

// capture is a fake provider that records every request it gets.
type capture struct {
	*httptest.Server
	mu    sync.Mutex
	paths []string
	last  map[string]any
	raw   []byte
	hits  atomic.Int64
}

func newCapture(t *testing.T, status int, reply string) *capture {
	c := &capture{}
	c.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		c.mu.Lock()
		c.paths = append(c.paths, r.URL.Path)
		c.raw = body
		c.last = map[string]any{}
		_ = json.Unmarshal(body, &c.last)
		c.mu.Unlock()
		c.hits.Add(1)
		if status != 200 {
			http.Error(w, reply, status)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(reply))
	}))
	t.Cleanup(c.Close)
	return c
}

const okReply = `{"choices":[{"message":{"content":"seen it"}}],"usage":{"total_tokens":7}}`

// content returns message i's content as sent: a string, or a list of parts.
func (c *capture) content(i int) any {
	c.mu.Lock()
	defer c.mu.Unlock()
	msgs, _ := c.last["messages"].([]any)
	return msgs[i].(map[string]any)["content"]
}

func partTypes(content any) []string {
	var out []string
	if parts, ok := content.([]any); ok {
		for _, p := range parts {
			out = append(out, p.(map[string]any)["type"].(string))
		}
	}
	return out
}

func vision(p *types.ProviderConfig) {
	p.Caps, p.CapsSource = []string{types.CapVision}, types.CapsManual
}
func pdfCap(p *types.ProviderConfig) { p.Caps, p.CapsSource = []string{types.CapPDF}, types.CapsManual }
func audioCap(p *types.ProviderConfig) {
	p.Caps, p.CapsSource = []string{types.CapAudio}, types.CapsManual
}

func pngBytes(t *testing.T) []byte {
	img := image.NewRGBA(image.Rect(0, 0, 4, 4))
	img.Set(1, 1, color.RGBA{255, 0, 0, 255})
	var b bytes.Buffer
	if err := png.Encode(&b, img); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

const minimalPDF = `%PDF-1.4
1 0 obj<</Type/Catalog/Pages 2 0 R>>endobj
2 0 obj<</Type/Pages/Kids[3 0 R]/Count 1>>endobj
3 0 obj<</Type/Page/Parent 2 0 R/MediaBox[0 0 300 100]/Contents 4 0 R/Resources<</Font<</F1 5 0 R>>>>>>endobj
4 0 obj<</Length 50>>stream
BT /F1 18 Tf 20 50 Td (Hello PDF World) Tj ET
endstream endobj
5 0 obj<</Type/Font/Subtype/Type1/BaseFont/Helvetica>>endobj
trailer<</Root 1 0 R/Size 6>>
%%EOF
`

func docxBytes(t *testing.T, paragraphs ...string) []byte {
	var b bytes.Buffer
	zw := zip.NewWriter(&b)
	w, _ := zw.Create("word/document.xml")
	var body strings.Builder
	for _, p := range paragraphs {
		body.WriteString("<w:p><w:r><w:t>" + p + "</w:t></w:r></w:p>")
	}
	_, _ = w.Write([]byte(`<?xml version="1.0"?><w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:body>` + body.String() + `</w:body></w:document>`))
	_ = zw.Close()
	return b.Bytes()
}

func attach(name string, data []byte) types.Attachment {
	return types.Attachment{Filename: name, Data: data}
}

func TestImageGoesOnlyToAVisionModel(t *testing.T) {
	textOnly, vis := newCapture(t, 200, okReply), newCapture(t, 200, okReply)
	r := newRouter(t, nil)
	add(t, r, "text-only", textOnly.URL, 1, 0, nil) // best priority, but cannot see
	add(t, r, "eyes", vis.URL, 2, 0, vision)
	resp, err := r.Generate(context.Background(), types.Request{Prompt: "what is this?", Attachments: []types.Attachment{attach("a.png", pngBytes(t))}})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Provider != "eyes" || textOnly.hits.Load() != 0 {
		t.Fatalf("served by %s, text-only model was called %d times", resp.Provider, textOnly.hits.Load())
	}
	if got := partTypes(vis.content(0)); strings.Join(got, ",") != "text,image_url" {
		t.Fatalf("parts = %v", got)
	}
	url := vis.content(0).([]any)[1].(map[string]any)["image_url"].(map[string]any)["url"].(string)
	if !strings.HasPrefix(url, "data:image/png;base64,") {
		t.Fatalf("image url = %.40s", url)
	}
	if len(resp.Attachments) != 1 || resp.Attachments[0].Handling != types.HandledNative || resp.Attachments[0].Kind != types.AttachImage || resp.Attachments[0].SHA256 == "" {
		t.Fatalf("attachment report: %+v", resp.Attachments)
	}
}

func TestNoCapableModelGivesAClearError(t *testing.T) {
	r := newRouter(t, nil)
	add(t, r, "text-only", newCapture(t, 200, okReply).URL, 1, 0, nil)
	_, err := r.Generate(context.Background(), types.Request{Prompt: "?", Attachments: []types.Attachment{attach("a.png", pngBytes(t))}})
	var nc *types.NoCapableProviderError
	if !errors.As(err, &nc) || len(nc.Needs) != 1 || nc.Needs[0] != types.CapVision || nc.Reasons["text-only"] == "" {
		t.Fatalf("want NoCapableProviderError(vision), got %v", err)
	}
	if !strings.Contains(err.Error(), "provider caps") {
		t.Fatalf("the error must say how to fix it: %v", err)
	}
}

func havePdftotext() bool { _, err := exec.LookPath("pdftotext"); return err == nil }

func TestPDFIsReadAsTextByATextOnlyModel(t *testing.T) {
	if !havePdftotext() {
		t.Skip("pdftotext not installed")
	}
	srv := newCapture(t, 200, okReply)
	r := newRouter(t, nil)
	add(t, r, "text-only", srv.URL, 1, 0, nil)
	resp, err := r.Generate(context.Background(), types.Request{Prompt: "summarize", Attachments: []types.Attachment{attach("report.pdf", []byte(minimalPDF))}})
	if err != nil {
		t.Fatal(err)
	}
	c, _ := srv.content(0).(string)
	if !strings.Contains(c, "Hello PDF World") || !strings.Contains(c, "--- Attached file: report.pdf ---") {
		t.Fatalf("the model did not get the PDF text: %q", c)
	}
	if strings.Index(c, "Hello PDF World") > strings.Index(c, "summarize") {
		t.Fatal("the document must come before the question")
	}
	a := resp.Attachments[0]
	if a.Handling != types.HandledText || a.Kind != types.AttachPDF || a.Chars == 0 {
		t.Fatalf("report: %+v", a)
	}
	// "native" mode refuses to convert
	_, err = r.Generate(context.Background(), types.Request{Prompt: "x", AttachMode: types.AttachModeNative, Attachments: []types.Attachment{attach("report.pdf", []byte(minimalPDF))}})
	var nc *types.NoCapableProviderError
	if !errors.As(err, &nc) {
		t.Fatalf("native mode must not convert: %v", err)
	}
}

func TestPDFGoesNativeToAPDFModelAndIsPreferred(t *testing.T) {
	textOnly, pdfModel := newCapture(t, 200, okReply), newCapture(t, 200, okReply)
	r := newRouter(t, nil)
	add(t, r, "text-only", textOnly.URL, 1, 0, nil) // better priority, but would only get extracted text
	add(t, r, "pdf-model", pdfModel.URL, 2, 0, pdfCap)
	resp, err := r.Generate(context.Background(), types.Request{Prompt: "summarize", Attachments: []types.Attachment{attach("r.pdf", []byte(minimalPDF))}})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Provider != "pdf-model" || textOnly.hits.Load() != 0 {
		t.Fatalf("the model that reads PDFs natively should win over text conversion: %s", resp.Provider)
	}
	f := pdfModel.content(0).([]any)[1].(map[string]any)
	file := f["file"].(map[string]any)
	if f["type"] != "file" || file["filename"] != "r.pdf" || !strings.HasPrefix(file["file_data"].(string), "data:application/pdf;base64,") {
		t.Fatalf("file part: %v", f)
	}
	if resp.Attachments[0].Handling != types.HandledNative {
		t.Fatalf("%+v", resp.Attachments)
	}
	// "text" mode converts even though the model could take it natively
	if havePdftotext() {
		resp, err = r.Generate(context.Background(), types.Request{Prompt: "x", AttachMode: types.AttachModeText, Attachments: []types.Attachment{attach("r.pdf", []byte(minimalPDF))}})
		if err != nil || resp.Attachments[0].Handling != types.HandledText {
			t.Fatalf("text mode: %v %+v", err, resp)
		}
	}
}

func TestTextAndWordFilesNeedNoCapability(t *testing.T) {
	srv := newCapture(t, 200, okReply)
	r := newRouter(t, nil)
	add(t, r, "text-only", srv.URL, 1, 0, nil)
	resp, err := r.Generate(context.Background(), types.Request{Prompt: "compare", Attachments: []types.Attachment{
		attach("notes.md", []byte("# Title\nsome notes")),
		attach("data.csv", []byte("a,b\n1,2")),
		attach("letter.docx", docxBytes(t, "Dear Ali,", "Your order shipped.")),
		attach("legacy.txt", []byte("caf\xe9")), // Latin-1
	}})
	if err != nil {
		t.Fatal(err)
	}
	c := srv.content(0).(string)
	for _, want := range []string{"# Title", "a,b", "Dear Ali,\nYour order shipped.", "café", "--- Attached file: letter.docx ---"} {
		if !strings.Contains(c, want) {
			t.Errorf("prompt lacks %q:\n%s", want, c)
		}
	}
	if !strings.HasSuffix(c, "compare") {
		t.Errorf("the user's own words must come last: %q", c[len(c)-30:])
	}
	for _, a := range resp.Attachments {
		if a.Handling != types.HandledText {
			t.Errorf("%s: %+v", a.Filename, a)
		}
	}
}

func TestOllamaGetsImagesAsBase64(t *testing.T) {
	srv := newCapture(t, 200, `{"message":{"content":"a red dot"},"prompt_eval_count":3,"eval_count":4}`)
	r := newRouter(t, nil)
	add(t, r, "llava", srv.URL, 1, 0, func(p *types.ProviderConfig) { p.Kind = "ollama"; p.Model = "llava"; vision(p) })
	resp, err := r.Generate(context.Background(), types.Request{Prompt: "describe", Attachments: []types.Attachment{attach("a.png", pngBytes(t))}})
	if err != nil || resp.Text != "a red dot" {
		t.Fatalf("%v %+v", err, resp)
	}
	srv.mu.Lock()
	defer srv.mu.Unlock()
	m := srv.last["messages"].([]any)[0].(map[string]any)
	imgs := m["images"].([]any)
	if len(imgs) != 1 || m["content"] != "describe" || strings.HasPrefix(imgs[0].(string), "data:") {
		t.Fatalf("ollama message: %v", m)
	}
}

func TestGeminiTakesPDFsAndImagesNatively(t *testing.T) {
	srv := newCapture(t, 200, `{"candidates":[{"content":{"parts":[{"text":"it is a PDF"}]}}],"usageMetadata":{"totalTokenCount":21}}`)
	r := newRouter(t, nil)
	// a Gemini text model: preset capabilities apply with no manual setting
	add(t, r, "gem", srv.URL+"/generativelanguage.googleapis.com/v1beta/openai", 1, 0, func(p *types.ProviderConfig) { p.Model = "gemini-2.5-flash" })
	resp, err := r.Generate(context.Background(), types.Request{System: "Be brief.", Prompt: "what is this?",
		Attachments: []types.Attachment{attach("a.pdf", []byte(minimalPDF)), attach("a.png", pngBytes(t))}})
	if err != nil || resp.Text != "it is a PDF" || resp.Tokens != 21 {
		t.Fatalf("%v %+v", err, resp)
	}
	srv.mu.Lock()
	defer srv.mu.Unlock()
	if len(srv.paths) != 1 || srv.paths[0] != "/generativelanguage.googleapis.com/v1beta/models/gemini-2.5-flash:generateContent" {
		t.Fatalf("path: %v", srv.paths)
	}
	contents := srv.last["contents"].([]any)
	parts := contents[0].(map[string]any)["parts"].([]any)
	if len(parts) != 3 || parts[0].(map[string]any)["text"] != "what is this?" {
		t.Fatalf("parts: %v", parts)
	}
	mimes := []string{}
	for _, p := range parts[1:] {
		mimes = append(mimes, p.(map[string]any)["inlineData"].(map[string]any)["mimeType"].(string))
	}
	if strings.Join(mimes, ",") != "application/pdf,image/png" {
		t.Fatalf("mime types: %v", mimes)
	}
	if si := srv.last["systemInstruction"].(map[string]any)["parts"].([]any)[0].(map[string]any)["text"]; si != "Be brief." {
		t.Fatalf("system instruction: %v", si)
	}
	for _, a := range resp.Attachments {
		if a.Handling != types.HandledNative {
			t.Fatalf("%+v", a)
		}
	}
}

func TestPlainTextToGeminiStillUsesTheCompatibleRoute(t *testing.T) {
	srv := newCapture(t, 200, okReply)
	r := newRouter(t, nil)
	add(t, r, "gem", srv.URL+"/generativelanguage.googleapis.com/v1beta/openai", 1, 0, func(p *types.ProviderConfig) { p.Model = "gemini-2.5-flash" })
	if _, err := r.Generate(context.Background(), types.Request{Prompt: "hi"}); err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(srv.paths[0], "/openai/chat/completions") {
		t.Fatalf("plain text must keep using the OpenAI-compatible route: %v", srv.paths)
	}
}

// A model declared to see images that refuses them is skipped, remembered for a
// while, and NOT paused as if it were broken.
func TestRefusalIsLearnedWithoutPunishingTheProvider(t *testing.T) {
	refuser := newCapture(t, 400, `{"error":{"message":"image input is not supported by this model"}}`)
	good := newCapture(t, 200, okReply)
	r := newRouter(t, nil)
	add(t, r, "claims-vision", refuser.URL, 1, 0, vision)
	add(t, r, "really-vision", good.URL, 2, 0, vision)
	ctx := context.Background()
	req := types.Request{Prompt: "?", Attachments: []types.Attachment{attach("a.png", pngBytes(t))}}
	resp, err := r.Generate(ctx, req)
	if err != nil || resp.Provider != "really-vision" {
		t.Fatalf("%v %+v", err, resp)
	}
	if len(resp.Attempts) != 1 || resp.Attempts[0].Kind != kindUnsupportedInput || resp.Attempts[0].Status != 400 {
		t.Fatalf("attempt: %+v", resp.Attempts)
	}
	for _, s := range r.Status(ctx, "default") {
		if s.Name == "claims-vision" && s.State != "ok" {
			t.Fatalf("the provider was punished: %q", s.State)
		}
	}
	// remembered: the next image request does not even try it, and plain text still can use it
	before := refuser.hits.Load()
	if _, err := r.Generate(ctx, req); err != nil || refuser.hits.Load() != before {
		t.Fatalf("it should be skipped for images: hits %d -> %d (%v)", before, refuser.hits.Load(), err)
	}
	if _, err := r.Generate(ctx, types.Request{Prompt: "hello"}); err != nil {
		t.Fatal(err)
	}
	if refuser.hits.Load() != before+1 {
		t.Fatal("plain text should still use the first provider")
	}
	for _, s := range r.Status(ctx, "default") {
		if s.Name == "claims-vision" && len(s.Caps) != 0 {
			t.Fatalf("status still claims %v", s.Caps)
		}
	}
}

func TestOllamaCapabilitiesAreDiscovered(t *testing.T) {
	var shows atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/show" {
			shows.Add(1)
			_, _ = w.Write([]byte(`{"capabilities":["completion","vision"]}`))
			return
		}
		_, _ = w.Write([]byte(`{"message":{"content":"ok"},"eval_count":1}`))
	}))
	t.Cleanup(srv.Close)
	r := newRouter(t, nil)
	add(t, r, "local", srv.URL, 1, 0, func(p *types.ProviderConfig) { p.Kind = "ollama"; p.Model = "gemma3" }) // nothing declared
	ctx := context.Background()
	req := types.Request{Prompt: "?", Attachments: []types.Attachment{attach("a.png", pngBytes(t))}}
	if _, err := r.Generate(ctx, req); err != nil {
		t.Fatalf("a vision model that Ollama reports should just work: %v", err)
	}
	if _, err := r.Generate(ctx, req); err != nil || shows.Load() != 1 {
		t.Fatalf("discovery must happen once: %d (%v)", shows.Load(), err)
	}
	for _, s := range r.Status(ctx, "default") {
		if s.Name == "local" && (s.CapsSource != types.CapsDiscovered || len(s.Caps) != 1 || s.Caps[0] != types.CapVision) {
			t.Fatalf("status: %+v %v", s.CapsSource, s.Caps)
		}
	}
}

func TestOpenRouterCapabilitiesAreDiscovered(t *testing.T) {
	srv := newCapture(t, 200, okReply)
	var lists atomic.Int64
	mux := http.NewServeMux()
	mux.HandleFunc("/openrouter.ai/api/v1/models", func(w http.ResponseWriter, _ *http.Request) {
		lists.Add(1)
		_, _ = w.Write([]byte(`{"data":[{"id":"a/text-only:free","architecture":{"input_modalities":["text"]}},{"id":"b/seer:free","architecture":{"input_modalities":["text","image","file"]}}]}`))
	})
	mux.Handle("/", srv.Config.Handler)
	front := httptest.NewServer(mux)
	t.Cleanup(front.Close)
	r := newRouter(t, nil)
	base := front.URL + "/openrouter.ai/api/v1"
	add(t, r, "or-text", base, 1, 0, func(p *types.ProviderConfig) { p.Model = "a/text-only:free" })
	add(t, r, "or-seer", base, 2, 0, func(p *types.ProviderConfig) { p.Model = "b/seer:free" })
	resp, err := r.Generate(context.Background(), types.Request{Prompt: "?", Attachments: []types.Attachment{attach("a.png", pngBytes(t)), attach("a.pdf", []byte(minimalPDF))}})
	if err != nil || resp.Provider != "or-seer" {
		t.Fatalf("%v %+v", err, resp)
	}
	for _, a := range resp.Attachments {
		if a.Handling != types.HandledNative {
			t.Fatalf("the model reports image and file input, so both go native: %+v", a)
		}
	}
}

func TestManualCapabilitiesAreNeverOverwrittenByDiscovery(t *testing.T) {
	var shows atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		shows.Add(1)
		_, _ = w.Write([]byte(`{"capabilities":["completion","vision"]}`))
	}))
	t.Cleanup(srv.Close)
	r := newRouter(t, nil)
	add(t, r, "local", srv.URL, 1, 0, func(p *types.ProviderConfig) {
		p.Kind, p.Model = "ollama", "gemma3"
		p.Caps, p.CapsSource = nil, types.CapsManual // a person said: text only
	})
	_, err := r.Generate(context.Background(), types.Request{Prompt: "?", Attachments: []types.Attachment{attach("a.png", pngBytes(t))}})
	var nc *types.NoCapableProviderError
	if !errors.As(err, &nc) || shows.Load() != 0 {
		t.Fatalf("a manual 'text only' must win and no discovery call may be made: %v (shows=%d)", err, shows.Load())
	}
}

func TestAudioIsSentAsInputAudio(t *testing.T) {
	srv := newCapture(t, 200, okReply)
	r := newRouter(t, nil)
	add(t, r, "ears", srv.URL, 1, 0, audioCap)
	wav := pcmToWAV(rawPCM(800), 16000, 1, 16)
	if _, err := r.Generate(context.Background(), types.Request{Prompt: "transcribe", Attachments: []types.Attachment{attach("a.wav", wav)}}); err != nil {
		t.Fatal(err)
	}
	p := srv.content(0).([]any)[1].(map[string]any)
	ia := p["input_audio"].(map[string]any)
	if p["type"] != "input_audio" || ia["format"] != "wav" || ia["data"] == "" {
		t.Fatalf("audio part: %v", p)
	}
	if haveFFmpeg() { // an ogg file is converted to mp3 first
		ogg, _, err := convertAudio(context.Background(), wav, "opus")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r.Generate(context.Background(), types.Request{Prompt: "transcribe", Attachments: []types.Attachment{attach("a.ogg", ogg)}}); err != nil {
			t.Fatal(err)
		}
		if f := srv.content(0).([]any)[1].(map[string]any)["input_audio"].(map[string]any)["format"]; f != "mp3" {
			t.Fatalf("ogg must be converted to mp3, got %v", f)
		}
	}
}

func TestAttachmentsBelongToTheLastUserMessage(t *testing.T) {
	srv := newCapture(t, 200, okReply)
	r := newRouter(t, nil)
	add(t, r, "eyes", srv.URL, 1, 0, vision)
	_, err := r.Generate(context.Background(), types.Request{
		Messages: []types.Message{
			{Role: "user", Content: "first", Attachments: []types.Attachment{attach("1.png", pngBytes(t))}},
			{Role: "assistant", Content: "ok"},
			{Role: "user", Content: "second"},
		},
		Attachments: []types.Attachment{attach("2.png", pngBytes(t))},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := partTypes(srv.content(0)); strings.Join(got, ",") != "text,image_url" {
		t.Fatalf("message 0: %v", got)
	}
	if _, isString := srv.content(1).(string); !isString {
		t.Fatal("the assistant message must stay plain text")
	}
	if got := partTypes(srv.content(2)); strings.Join(got, ",") != "text,image_url" {
		t.Fatalf("message 2: %v", got)
	}
}

func TestBadAttachmentsAreRejectedBeforeAnyProviderIsCalled(t *testing.T) {
	srv := newCapture(t, 200, okReply)
	r := newRouter(t, nil)
	add(t, r, "any", srv.URL, 1, 0, vision)
	ctx := context.Background()
	many := make([]types.Attachment, maxAttachments+1)
	for i := range many {
		many[i] = attach("t.txt", []byte("x"))
	}
	var xlsx bytes.Buffer
	zw := zip.NewWriter(&xlsx)
	w, _ := zw.Create("xl/workbook.xml")
	_, _ = w.Write([]byte("<x/>"))
	_ = zw.Close()
	for name, atts := range map[string][]types.Attachment{
		"too many":    many,
		"too large":   {attach("big.txt", make([]byte, maxAttachmentBytes+1))},
		"empty":       {attach("e.txt", nil)},
		"xlsx":        {attach("s.xlsx", xlsx.Bytes())},
		"binary":      {attach("x.bin", []byte("abc\x00\x01\x02def"))},
		"broken docx": {attach("d.docx", []byte("PK\x03\x04 not really a zip"))},
	} {
		_, err := r.Generate(ctx, types.Request{Prompt: "x", Attachments: atts})
		if !errors.Is(err, types.ErrBadRequest) {
			t.Errorf("%s: want ErrBadRequest, got %v", name, err)
		}
	}
	_, err := r.Generate(ctx, types.Request{Messages: []types.Message{{Role: "user", Content: "x"}, {Role: "assistant", Content: "y", Attachments: []types.Attachment{attach("a.txt", []byte("x"))}}}})
	if !errors.Is(err, types.ErrBadRequest) {
		t.Errorf("attachments on an assistant message: %v", err)
	}
	if srv.hits.Load() != 0 {
		t.Fatalf("a provider was called %d times for invalid attachments", srv.hits.Load())
	}
}

func TestCapabilitiesCanBeSetAndResetThroughTheRouter(t *testing.T) {
	r, _ := New(Options{Store: store.NewMemoryStore()})
	add(t, r, "m", "http://x", 1, 0, nil)
	ctx := context.Background()
	var id int64
	for _, s := range r.Status(ctx, "default") {
		id = s.ID
	}
	if err := r.SetProviderCaps(ctx, id, []string{"Images", "PDF", "pdf"}); err != nil {
		t.Fatal(err)
	}
	st := r.Status(ctx, "default")[0]
	if st.CapsSource != types.CapsManual || strings.Join(st.Caps, ",") != "pdf,vision" {
		t.Fatalf("%+v", st)
	}
	if err := r.SetProviderCaps(ctx, id, []string{"telepathy"}); !errors.Is(err, types.ErrBadRequest) {
		t.Fatalf("unknown capability: %v", err)
	}
	if err := r.ResetProviderCaps(ctx, id); err != nil {
		t.Fatal(err)
	}
	if st := r.Status(ctx, "default")[0]; st.CapsSource != "" || len(st.Caps) != 0 {
		t.Fatalf("after reset: %+v", st)
	}
	if _, _, err := r.DiscoverCaps(ctx, id, false); err == nil || !strings.Contains(err.Error(), "provider caps") {
		t.Fatalf("a provider that cannot report capabilities must say how to set them: %v", err)
	}
}

// Only a refusal of the KIND of input teaches airouter that a model cannot see.
func TestOtherBadRequestsAreNotMistakenForARefusal(t *testing.T) {
	for name, tc := range map[string]struct {
		body    string
		refusal bool
	}{
		"temperature":   {`{"error":"temperature is not supported for this model"}`, false},
		"too long":      {`{"error":"prompt is too long: maximum context length is 8192"}`, false},
		"corrupt image": {`{"error":"could not decode the image data"}`, false},
		"bad json":      {`{"error":"invalid request body"}`, false},
		"groq style":    {`{"error":{"message":"image input is not supported by this model"}}`, true},
		"openai style":  {`{"error":{"message":"Invalid content type. image_url is only supported by certain models."}}`, true},
		"multimodal":    {`{"error":"this model does not support multimodal input"}`, true},
		"audio":         {`{"error":"audio is not supported"}`, true},
		"pdf":           {`{"error":"PDF files are unsupported"}`, true},
		"text only":     {`{"error":"model is text-only"}`, true},
	} {
		got := attachmentRefusal(&types.HTTPError{Code: 400, Body: tc.body})
		if got != tc.refusal {
			t.Errorf("%s: %q -> %v, want %v", name, tc.body, got, tc.refusal)
		}
	}
	if attachmentRefusal(&types.HTTPError{Code: 500, Body: "image input is not supported"}) || attachmentRefusal(errors.New("image not supported")) {
		t.Error("only 400, 415 and 422 HTTP errors can be a refusal")
	}
	// end to end: an unrelated 400 must not remove the model's capability
	refuser := newCapture(t, 400, `{"error":"temperature is not supported for this model"}`)
	r := newRouter(t, nil)
	add(t, r, "eyes", refuser.URL, 1, 0, vision)
	_, _ = r.Generate(context.Background(), types.Request{Prompt: "?", Attachments: []types.Attachment{attach("a.png", pngBytes(t))}})
	st := r.Status(context.Background(), "default")[0]
	if len(st.Caps) != 1 || st.Caps[0] != types.CapVision {
		t.Fatalf("the model lost its vision capability over an unrelated error: %v", st.Caps)
	}
}
