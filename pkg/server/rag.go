package server

import (
	"encoding/base64"
	"errors"
	"io"
	"log"
	"mime/multipart"
	"net/http"
	"strconv"

	"github.com/mrmhthegreat/airouter/pkg/rag"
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
	}
	if !decode(w, r, &in, 1<<16) {
		return
	}
	kb, err := s.rag.CreateKB(r.Context(), tenant, rag.CreateOptions{ID: in.ID, Name: in.Name, EmbedProvider: in.EmbedProvider, ChunkTokens: in.ChunkTokens})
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

// addDocs handles POST /v1/knowledge/{kb}/documents: files (multipart field "files")
// or one JSON text {"name": "notes.md", "text": "..."}.
func (s *apiServer) addDocs(w http.ResponseWriter, r *http.Request) {
	tenant, ok := s.ragReady(w, r)
	if !ok {
		return
	}
	kb := r.PathValue("kb")
	type file struct {
		name string
		data []byte
	}
	var files []file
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
			files = append(files, file{h.Filename, data})
		}
	} else {
		var in struct {
			Name string `json:"name"`
			Text string `json:"text"`
		}
		if !decode(w, r, &in, rag.MaxFileBytes+1<<16) {
			return
		}
		if in.Name == "" {
			in.Name = "note.md"
		}
		files = append(files, file{in.Name, []byte(in.Text)})
	}
	if len(files) == 0 {
		writeErr(w, 400, "send files in the multipart field \"files\", or JSON {\"name\", \"text\"}", nil)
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
		res, err := s.rag.Ingest(r.Context(), tenant, kb, f.name, f.data)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			if errors.Is(err, rag.ErrNotFound) { // no such knowledge base: nothing else can work either
				ragErr(w, err)
				return
			}
			out = append(out, result{File: f.name, Error: err.Error()})
			continue
		}
		okCount++
		out = append(out, result{File: f.name, IngestResult: res})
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

// ragQuery handles POST /v1/rag/query: retrieve, then answer with citations.
func (s *apiServer) ragQuery(w http.ResponseWriter, r *http.Request) {
	tenant, ok := s.ragReady(w, r)
	if !ok {
		return
	}
	var in rag.AskRequest
	if !decode(w, r, &in, 1<<18) {
		return
	}
	if h := r.Header.Get("X-AIRouter-No-History"); h != "" && truthy(h) {
		in.NoHistory = true
	}
	res, err := s.rag.Ask(r.Context(), tenant, in)
	if err != nil {
		ragErr(w, err)
		return
	}
	writeJSON(w, 200, res)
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
			ConversationID: v("conversation_id"), HistoryTurns: atoi(v("history_turns")), NoHistory: truthy(v("no_history"))}}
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

func (s *apiServer) initRAG() {
	svc, err := rag.New(s.r)
	if err != nil {
		s.ragErr = err.Error()
		log.Printf("airouter: knowledge bases are off: %v", err)
		return
	}
	s.rag = svc
}
