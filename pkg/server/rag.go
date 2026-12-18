package server

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log"
	"mime/multipart"
	"net/http"
	"os"
	"strconv"
	"strings"

	"github.com/mrmhthegreat/airouter/v2/pkg/rag"
)

// ragErr turns a rag error into an HTTP answer.
func ragErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, rag.ErrNotFound):
		writeErr(w, 404, err.Error(), nil)
	case errors.Is(err, rag.ErrExists), errors.Is(err, rag.ErrModelChanged):
		writeErr(w, 409, err.Error(), nil)
	case errors.Is(err, rag.ErrBadInput):
		writeErr(w, 400, err.Error(), nil)
	case errors.Is(err, rag.ErrUnsupported):
		writeErr(w, 415, err.Error(), nil)
	case errors.Is(err, rag.ErrLimit):
		writeErr(w, 413, err.Error(), nil)
	case errors.Is(err, rag.ErrDisabled):
		writeErr(w, 403, err.Error(), nil)
	default:
		writeRouterErr(w, err)
	}
}

// ragReady resolves the tenant and makes sure the knowledge store works.
func (s *apiServer) ragReady(w http.ResponseWriter, r *http.Request) (tenant string, ok bool) {
	t, ok := s.resolveTenant(w, r)
	if !ok {
		return "", false
	}
	if s.rag == nil {
		writeErr(w, 503, "knowledge bases are not available: "+s.ragErr, nil)
		return "", false
	}
	return t.ID, true
}

func (s *apiServer) createKB(w http.ResponseWriter, r *http.Request) {
	tenant, ok := s.ragReady(w, r)
	if !ok {
		return
	}
	var in struct {
		ID            string `json:"id"`
		Name          string `json:"name"`
		EmbedProvider string `json:"embed_provider"`
		ChunkTokens   int    `json:"chunk_tokens"`
		LocalVectors  bool   `json:"local_vectors"`
	}
	if !decode(w, r, &in, 1<<16) {
		return
	}
	kb, err := s.rag.CreateKB(r.Context(), tenant, rag.CreateOptions{ID: in.ID, Name: in.Name, EmbedProvider: in.EmbedProvider, ChunkTokens: in.ChunkTokens, LocalVectors: in.LocalVectors})
	if err != nil {
		ragErr(w, err)
		return
	}
	writeJSON(w, 201, kb)
}

func (s *apiServer) listKBs(w http.ResponseWriter, r *http.Request) {
	tenant, ok := s.ragReady(w, r)
	if !ok {
		return
	}
	kbs, err := s.rag.ListKBs(r.Context(), tenant)
	if err != nil {
		ragErr(w, err)
		return
	}
	if kbs == nil {
		kbs = []rag.KB{}
	}
	writeJSON(w, 200, map[string]any{"knowledge": kbs})
}

func (s *apiServer) getKB(w http.ResponseWriter, r *http.Request) {
	tenant, ok := s.ragReady(w, r)
	if !ok {
		return
	}
	kb, err := s.rag.GetKB(r.Context(), tenant, r.PathValue("kb"))
	if err != nil {
		ragErr(w, err)
		return
	}
	writeJSON(w, 200, kb)
}

func (s *apiServer) deleteKB(w http.ResponseWriter, r *http.Request) {
	tenant, ok := s.ragReady(w, r)
	if !ok {
		return
	}
	if err := s.rag.DeleteKB(r.Context(), tenant, r.PathValue("kb")); err != nil {
		ragErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"deleted": true})
}

func (s *apiServer) listDocs(w http.ResponseWriter, r *http.Request) {
	tenant, ok := s.ragReady(w, r)
	if !ok {
		return
	}
	docs, err := s.rag.ListDocs(r.Context(), tenant, r.PathValue("kb"))
	if err != nil {
		ragErr(w, err)
		return
	}
	if docs == nil {
		docs = []rag.Doc{}
	}
	writeJSON(w, 200, map[string]any{"documents": docs})
}

func (s *apiServer) deleteDoc(w http.ResponseWriter, r *http.Request) {
	tenant, ok := s.ragReady(w, r)
	if !ok {
		return
	}
	if err := s.rag.DeleteDoc(r.Context(), tenant, r.PathValue("kb"), r.PathValue("doc")); err != nil {
		ragErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"deleted": true})
}

// addDocs handles POST /v1/knowledge/{kb}/documents. Send one of:
//   - multipart/form-data with files in the field "files", and optional fields
//     meta (a JSON object), meta.<key> (one label each), ocr, ocr_language, ocr_provider;
//   - JSON {"name": "notes.md", "text": "..."};
//   - JSON {"url": "https://..."} or {"urls": ["https://...", ...]} to fetch pages.
//
// JSON bodies take "meta", "ocr", "ocr_language" and "ocr_provider" too.
func (s *apiServer) addDocs(w http.ResponseWriter, r *http.Request) {
	tenant, ok := s.ragReady(w, r)
	if !ok {
		return
	}
	kb := r.PathValue("kb")
	type file struct {
		name string
		data []byte
		url  string
	}
	var files []file
	var opts rag.IngestOptions
	if ct := r.Header.Get("Content-Type"); len(ct) >= 19 && ct[:19] == "multipart/form-data" {
		r.Body = http.MaxBytesReader(w, r.Body, maxUploadBytes)
		if err := r.ParseMultipartForm(16 << 20); err != nil {
			writeErr(w, 400, "invalid multipart form: "+err.Error(), nil)
			return
		}
		var hs []*multipart.FileHeader
		if r.MultipartForm != nil {
			hs = append(hs, r.MultipartForm.File["files"]...)
			hs = append(hs, r.MultipartForm.File["file"]...)
			meta := map[string]string{}
			if m := r.FormValue("meta"); m != "" {
				if err := json.Unmarshal([]byte(m), &meta); err != nil {
					writeErr(w, 400, `meta must be a JSON object of text values, like {"department":"hr"}`, nil)
					return
				}
			}
			for k, v := range r.MultipartForm.Value {
				if strings.HasPrefix(k, "meta.") && len(v) > 0 {
					meta[strings.TrimPrefix(k, "meta.")] = v[0]
				}
			}
			opts.Meta = meta
			opts.OCR, opts.OCRLanguage, opts.OCRProvider = r.FormValue("ocr"), r.FormValue("ocr_language"), r.FormValue("ocr_provider")
			for _, u := range r.MultipartForm.Value["url"] {
				files = append(files, file{url: u})
			}
		}
		for _, h := range hs {
			f, err := h.Open()
			if err != nil {
				writeErr(w, 400, err.Error(), nil)
				return
			}
			data, err := io.ReadAll(io.LimitReader(f, rag.MaxFileBytes+1))
			_ = f.Close() // read-only multipart handle; the read error below is what matters
			if err != nil {
				writeErr(w, 400, err.Error(), nil)
				return
			}
			files = append(files, file{name: h.Filename, data: data})
		}
	} else {
		var in struct {
			Name        string            `json:"name"`
			Text        string            `json:"text"`
			URL         string            `json:"url"`
			URLs        []string          `json:"urls"`
			Meta        map[string]string `json:"meta"`
			OCR         string            `json:"ocr"`
			OCRLanguage string            `json:"ocr_language"`
			OCRProvider string            `json:"ocr_provider"`
		}
		if !decode(w, r, &in, rag.MaxFileBytes+1<<16) {
			return
		}
		opts = rag.IngestOptions{Meta: in.Meta, OCR: in.OCR, OCRLanguage: in.OCRLanguage, OCRProvider: in.OCRProvider}
		if in.URL != "" {
			files = append(files, file{url: in.URL})
		}
		for _, u := range in.URLs {
			files = append(files, file{url: u})
		}
		if in.URL == "" && len(in.URLs) == 0 {
			if in.Name == "" {
				in.Name = "note.md"
			}
			files = append(files, file{name: in.Name, data: []byte(in.Text)})
		}
	}
	if len(files) == 0 {
		writeErr(w, 400, "send files in the multipart field \"files\", JSON {\"name\", \"text\"}, or JSON {\"url\"}", nil)
		return
	}
	if len(files) > 50 {
		writeErr(w, 413, "at most 50 files per request", nil)
		return
	}
	type result struct {
		File string `json:"file"`
		*rag.IngestResult
		Error string `json:"error,omitempty"`
	}
	var out []result
	var firstErr error
	okCount := 0
	for _, f := range files {
		var res *rag.IngestResult
		var err error
		label := f.name
		if f.url != "" {
			label = f.url
			res, err = s.rag.IngestURL(r.Context(), tenant, kb, f.url, opts)
		} else {
			res, err = s.rag.IngestWith(r.Context(), tenant, kb, f.name, f.data, opts)
		}
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			if errors.Is(err, rag.ErrNotFound) { // no such knowledge base: nothing else can work either
				ragErr(w, err)
				return
			}
			out = append(out, result{File: label, Error: err.Error()})
			continue
		}
		okCount++
		out = append(out, result{File: label, IngestResult: res})
	}
	if okCount == 0 && len(files) == 1 {
		ragErr(w, firstErr)
		return
	}
	writeJSON(w, 200, map[string]any{"results": out, "added": okCount, "failed": len(files) - okCount})
}

func (s *apiServer) reindexKB(w http.ResponseWriter, r *http.Request) {
	tenant, ok := s.ragReady(w, r)
	if !ok {
		return
	}
	var in struct {
		EmbedProvider string `json:"embed_provider"`
	}
	if r.ContentLength != 0 && !decode(w, r, &in, 1<<16) {
		return
	}
	kb, err := s.rag.Reindex(r.Context(), tenant, r.PathValue("kb"), in.EmbedProvider)
	if err != nil {
		ragErr(w, err)
		return
	}
	writeJSON(w, 200, kb)
}

func (s *apiServer) searchKB(w http.ResponseWriter, r *http.Request) {
	tenant, ok := s.ragReady(w, r)
	if !ok {
		return
	}
	var in rag.SearchRequest
	if !decode(w, r, &in, 1<<18) {
		return
	}
	in.KB = r.PathValue("kb")
	res, err := s.rag.Search(r.Context(), tenant, in)
	if err != nil {
		ragErr(w, err)
		return
	}
	writeJSON(w, 200, res)
}

// ragQuery handles POST /v1/rag/query: retrieve, then answer with citations. With
// "stream": true the answer arrives as server-sent events: "sources" (the citations,
// before the model starts), then "token" events with the text as it is written, then
// "done" with the full result, or "error".
func (s *apiServer) ragQuery(w http.ResponseWriter, r *http.Request) {
	tenant, ok := s.ragReady(w, r)
	if !ok {
		return
	}
	var in struct {
		rag.AskRequest
		Stream bool `json:"stream"`
	}
	if !decode(w, r, &in, 1<<18) {
		return
	}
	if h := r.Header.Get("X-AIRouter-No-History"); h != "" && truthy(h) {
		in.NoHistory = true
	}
	if !in.Stream {
		res, err := s.rag.Ask(r.Context(), tenant, in.AskRequest)
		if err != nil {
			ragErr(w, err)
			return
		}
		writeJSON(w, 200, res)
		return
	}
	rc := http.NewResponseController(w)
	started := false
	send := func(event string, v any) {
		if !started {
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("Cache-Control", "no-cache")
			w.Header().Set("X-Accel-Buffering", "no") // keep proxies from holding the words back
			w.WriteHeader(200)
			started = true
		}
		b, _ := json.Marshal(v)
		_, _ = w.Write([]byte("event: " + event + "\ndata: " + string(b) + "\n\n"))
		_ = rc.Flush()
	}
	res, err := s.rag.AskStream(r.Context(), tenant, in.AskRequest, rag.StreamHandler{
		Sources: func(src rag.AskSources) { send("sources", src) },
		Token:   func(p string) { send("token", map[string]string{"text": p}) },
	})
	switch {
	case err != nil && !started:
		ragErr(w, err)
	case err != nil:
		send("error", map[string]string{"error": err.Error()})
	default:
		send("done", res)
	}
}

// ragVoice handles POST /v1/rag/voice (multipart): a spoken question in the field
// "audio" comes back as text and, when a speech provider is set up, as audio.
func (s *apiServer) ragVoice(w http.ResponseWriter, r *http.Request) {
	tenant, ok := s.ragReady(w, r)
	if !ok {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxUploadBytes)
	if err := r.ParseMultipartForm(16 << 20); err != nil {
		writeErr(w, 400, "send multipart form data with the question as the file field \"audio\"", nil)
		return
	}
	f, h, err := r.FormFile("audio")
	if err != nil {
		writeErr(w, 400, "the audio file is missing (multipart field \"audio\")", nil)
		return
	}
	defer func() { _ = f.Close() }() // read-only multipart handle; the read error below is what matters
	data, err := io.ReadAll(io.LimitReader(f, 25<<20))
	if err != nil {
		writeErr(w, 400, err.Error(), nil)
		return
	}
	v := r.FormValue
	atoi := func(s string) int { n, _ := strconv.Atoi(s); return n }
	req := rag.VoiceRequest{Audio: data, Filename: h.Filename, Language: v("language"), Voice: v("voice"), Format: v("format"),
		AskRequest: rag.AskRequest{KB: v("kb"), K: atoi(v("k")), Mode: v("mode"), Provider: v("provider"), Instructions: v("instructions"),
			ConversationID: v("conversation_id"), HistoryTurns: atoi(v("history_turns")), NoHistory: truthy(v("no_history")),
			Rerank: truthy(v("rerank")), Verify: truthy(v("verify")), VerifyFallback: v("verify_fallback")}}
	if f := v("filter"); f != "" {
		if err := json.Unmarshal([]byte(f), &req.Filter); err != nil {
			writeErr(w, 400, `filter must be a JSON object like {"department":"hr"}`, nil)
			return
		}
	}
	if rw := v("rewrite"); rw != "" {
		b := truthy(rw)
		req.Rewrite = &b
	}
	res, err := s.rag.Voice(r.Context(), tenant, req)
	if err != nil {
		ragErr(w, err)
		return
	}
	body := map[string]any{"question": res.Question, "answer": res.Answer, "citations": res.Citations, "grounded": res.Grounded,
		"mode": res.Mode, "provider": res.Provider, "model": res.Model, "id": res.ID}
	if res.Degraded != "" {
		body["degraded"] = res.Degraded
	}
	if len(res.Audio) > 0 {
		body["audio_base64"] = base64.StdEncoding.EncodeToString(res.Audio)
		body["audio_content_type"] = res.ContentType
	}
	if res.SpeechError != "" {
		body["speech_error"] = res.SpeechError
	}
	writeJSON(w, 200, body)
}

// initRAG starts the knowledge-base service; see rag.Service.ConfigureFromEnv for its settings.
// ragOff reports whether AIROUTER_RAG turns knowledge bases off (off, 0, false, no).
// Off means the rag_* tables are not created and the knowledge routes answer 503.
func ragOff() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("AIROUTER_RAG"))) {
	case "off", "0", "false", "no":
		return true
	}
	return false
}

func (s *apiServer) initRAG() {
	if ragOff() {
		s.ragErr = "they are turned off (AIROUTER_RAG=off)"
		log.Printf("airouter: knowledge bases are off: AIROUTER_RAG=off")
		return
	}
	svc, err := rag.New(s.r)
	if err != nil {
		s.ragErr = err.Error()
		log.Printf("airouter: knowledge bases are off: %v", err)
		return
	}
	svc.ConfigureFromEnv()
	s.rag = svc
}
