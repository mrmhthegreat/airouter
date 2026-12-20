package server

import (
	"crypto/rand"
	"embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/mrmhthegreat/airouter/v2/pkg/types"
)

// ---- OpenAI-compatible API -------------------------------------------------
//
// Base URL for SDKs:  http://HOST:PORT/v1     API key: an airouter tenant key.
//
//   POST /v1/chat/completions      (stream=true is supported; see below)
//   GET  /v1/models
//   POST /v1/audio/speech
//   POST /v1/audio/transcriptions
//
// model: "auto" (or empty) lets airouter choose and fail over. A provider name
// or an exact model id pins that provider. Not supported (yet): tool/function
// calling — requests that use it get a clear 400. Images, files (PDF, text) and
// audio are accepted as content parts (image_url, file, input_audio) when they are
// data: URIs / base64: the server never downloads a URL on a caller's behalf.
//
// stream=true is "buffered streaming": airouter must see the whole answer to
// fail over safely, so it sends the finished text as SSE chunks. Clients that
// require the streaming wire format work; time-to-first-token does not improve.

type oaiMessage struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

type oaiChatRequest struct {
	Model               string       `json:"model"`
	Messages            []oaiMessage `json:"messages"`
	Temperature         *float64     `json:"temperature"`
	MaxTokens           int          `json:"max_tokens"`
	MaxCompletionTokens int          `json:"max_completion_tokens"`
	Stream              bool         `json:"stream"`
	Tools               []any        `json:"tools"`
	Functions           []any        `json:"functions"`
	ResponseFormat      *struct {
		Type string `json:"type"`
	} `json:"response_format"`
	// airouter extensions
	ConversationID string         `json:"conversation_id"`
	HistoryTurns   int            `json:"history_turns"`
	ContextMode    string         `json:"context_mode"`  // recent | summary
	ContextChars   int            `json:"context_chars"` // budget for earlier conversation
	NoHistory      bool           `json:"no_history"`
	AttachMode     string         `json:"attach_mode"`
	Metadata       map[string]any `json:"metadata"`
}

// parseContent reads a message's content: a string, or a list of parts. Text parts
// are joined; image_url, file and input_audio parts become attachments.
func parseContent(raw json.RawMessage) (string, []types.Attachment, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return "", nil, nil
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s, nil, nil
	}
	var parts []struct {
		Type     string          `json:"type"`
		Text     string          `json:"text"`
		ImageURL json.RawMessage `json:"image_url"`
		File     *struct {
			FileData string `json:"file_data"`
			Filename string `json:"filename"`
			FileID   string `json:"file_id"`
		} `json:"file"`
		Audio *struct {
			Data   string `json:"data"`
			Format string `json:"format"`
		} `json:"input_audio"`
	}
	if err := json.Unmarshal(raw, &parts); err != nil {
		return "", nil, fmt.Errorf("message content must be a string or a list of content parts")
	}
	var b strings.Builder
	var atts []types.Attachment
	for _, p := range parts {
		switch p.Type {
		case "", "text":
			b.WriteString(p.Text)
		case "image_url":
			var u struct {
				URL string `json:"url"`
			}
			if json.Unmarshal(p.ImageURL, &u) != nil || u.URL == "" {
				if json.Unmarshal(p.ImageURL, &u.URL) != nil || u.URL == "" { // some clients send a bare string
					return "", nil, fmt.Errorf("image_url part needs a url")
				}
			}
			mime, data, err := decodeDataURI(u.URL)
			if err != nil {
				return "", nil, fmt.Errorf("image_url: %v", err)
			}
			atts = append(atts, types.Attachment{Filename: fmt.Sprintf("image-%d%s", len(atts)+1, extFor(mime)), MimeType: mime, Data: data})
		case "file":
			if p.File == nil || p.File.FileData == "" {
				if p.File != nil && p.File.FileID != "" {
					return "", nil, fmt.Errorf("file_id is not supported: send the file itself in file_data (a data: URI)")
				}
				return "", nil, fmt.Errorf("file part needs file_data (a data: URI)")
			}
			mime, data, err := decodeDataURI(p.File.FileData)
			if err != nil {
				return "", nil, fmt.Errorf("file: %v", err)
			}
			name := p.File.Filename
			if name == "" {
				name = fmt.Sprintf("file-%d%s", len(atts)+1, extFor(mime))
			}
			atts = append(atts, types.Attachment{Filename: name, MimeType: mime, Data: data})
		case "input_audio":
			if p.Audio == nil || p.Audio.Data == "" {
				return "", nil, fmt.Errorf("input_audio part needs data (base64)")
			}
			data, err := base64.StdEncoding.DecodeString(p.Audio.Data)
			if err != nil {
				return "", nil, fmt.Errorf("input_audio: data is not valid base64")
			}
			f := strings.ToLower(strings.TrimSpace(p.Audio.Format))
			if f == "" {
				f = "wav"
			}
			atts = append(atts, types.Attachment{Filename: fmt.Sprintf("audio-%d.%s", len(atts)+1, f), Data: data})
		default:
			return "", nil, fmt.Errorf("content part type %q is not supported (use text, image_url, file or input_audio)", p.Type)
		}
	}
	return b.String(), atts, nil
}

// decodeDataURI reads "data:<mime>;base64,<data>". Anything else (http(s) URLs,
// file ids) is refused: airouter never fetches a URL on a caller's behalf.
func decodeDataURI(u string) (mime string, data []byte, err error) {
	if !strings.HasPrefix(u, "data:") {
		return "", nil, fmt.Errorf("only data: URIs with base64 content are supported; airouter does not download images or files from URLs")
	}
	rest := u[len("data:"):]
	comma := strings.IndexByte(rest, ',')
	if comma < 0 {
		return "", nil, fmt.Errorf("malformed data: URI")
	}
	meta, payload := rest[:comma], rest[comma+1:]
	mime = strings.TrimSuffix(meta, ";base64")
	if strings.HasSuffix(meta, ";base64") {
		for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
			if data, err = enc.DecodeString(payload); err == nil {
				return mime, data, nil
			}
		}
		return "", nil, fmt.Errorf("data: URI is not valid base64")
	}
	dec, err := url.PathUnescape(payload)
	if err != nil {
		return "", nil, fmt.Errorf("malformed data: URI")
	}
	return mime, []byte(dec), nil
}

func extFor(mime string) string {
	switch mime {
	case "image/png":
		return ".png"
	case "image/jpeg":
		return ".jpg"
	case "image/gif":
		return ".gif"
	case "image/webp":
		return ".webp"
	case "application/pdf":
		return ".pdf"
	}
	return ""
}

// firstNonEmpty returns the first non-empty string.
func firstNonEmpty(vs ...string) string {
	for _, v := range vs {
		if v != "" {
			return v
		}
	}
	return ""
}

// historyHeaders reads X-Conversation-ID and X-AIRouter-No-History, which work on every endpoint.
func historyHeaders(r *http.Request) (conversation string, noHistory bool) {
	v := strings.ToLower(strings.TrimSpace(r.Header.Get("X-AIRouter-No-History")))
	return strings.TrimSpace(r.Header.Get("X-Conversation-ID")), v == "1" || v == "true" || v == "yes"
}

func metadataFrom(m map[string]any) map[string]string {
	if len(m) == 0 {
		return nil
	}
	out := map[string]string{}
	for k, v := range m {
		out[k] = fmt.Sprint(v)
	}
	return out
}

func writeOAIErr(w http.ResponseWriter, code int, typ, msg string, extra map[string]any) {
	if ra, ok := extra["retry_after_seconds"].(int64); ok && ra > 0 {
		w.Header().Set("Retry-After", strconv.FormatInt(ra, 10))
	}
	body := map[string]any{"error": map[string]any{"message": msg, "type": typ, "code": code, "param": nil}}
	if extra != nil {
		body["airouter"] = extra
	}
	writeJSON(w, code, body)
}

func writeOAIRouterErr(w http.ResponseWriter, err error) {
	code, typ, extra := mapErr(err)
	writeOAIErr(w, code, typ, err.Error(), extra)
}

func randID() string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return "chatcmpl-air-" + hex.EncodeToString(b)
}

// resolveModel maps an OpenAI "model" string to a provider name to pin.
func (s *apiServer) resolveModel(r *http.Request, tenantID, model, category string) (provider string, found bool) {
	switch strings.ToLower(strings.TrimSpace(model)) {
	case "", "auto", "airouter", "default":
		return "", true
	}
	for _, st := range s.r.Status(r.Context(), tenantID) {
		cat := st.Category
		if cat == "" {
			cat = types.CategoryText
		}
		if cat == category && (st.Name == model || st.Model == model) {
			return st.Name, true
		}
	}
	return "", false
}

func (s *apiServer) chatCompletions(w http.ResponseWriter, r *http.Request) {
	t, ok := s.resolveTenantOAI(w, r)
	if !ok {
		return
	}
	var in oaiChatRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxUploadBytes)).Decode(&in); err != nil {
		writeOAIErr(w, 400, "bad_request", "invalid JSON body: "+err.Error(), nil)
		return
	}
	if len(in.Tools) > 0 || len(in.Functions) > 0 {
		writeOAIErr(w, 400, "bad_request", "tool / function calling is not supported by airouter yet; send plain chat messages", nil)
		return
	}
	req := types.Request{TenantID: t.ID, Temperature: in.Temperature, MaxTokens: in.MaxTokens}
	if in.MaxCompletionTokens > 0 {
		req.MaxTokens = in.MaxCompletionTokens
	}
	if in.ResponseFormat != nil && (in.ResponseFormat.Type == "json_object" || in.ResponseFormat.Type == "json_schema") {
		req.JSON = true
	}
	hc, hn := historyHeaders(r)
	req.ConversationID, req.HistoryTurns = firstNonEmpty(in.ConversationID, hc), in.HistoryTurns
	req.ContextMode, req.ContextChars = in.ContextMode, in.ContextChars
	req.NoHistory, req.AttachMode, req.Metadata = in.NoHistory || hn, in.AttachMode, metadataFrom(in.Metadata)
	for _, m := range in.Messages {
		text, atts, err := parseContent(m.Content)
		if err != nil {
			writeOAIErr(w, 400, "bad_request", err.Error(), nil)
			return
		}
		role := m.Role
		switch role {
		case "developer":
			role = "system"
		case "system", "user", "assistant":
		default:
			writeOAIErr(w, 400, "bad_request", fmt.Sprintf("message role %q is not supported", m.Role), nil)
			return
		}
		req.Messages = append(req.Messages, types.Message{Role: role, Content: text, Attachments: atts})
	}
	prov, found := s.resolveModel(r, t.ID, in.Model, types.CategoryText)
	if !found {
		writeOAIErr(w, 404, "model_not_found", fmt.Sprintf("model %q not found; use \"auto\" or see GET /v1/models", in.Model), nil)
		return
	}
	req.Provider = prov

	resp, err := s.r.Generate(r.Context(), req)
	if err != nil {
		writeOAIRouterErr(w, err)
		return
	}
	content := resp.Text
	if req.JSON && len(resp.JSON) > 0 {
		content = string(resp.JSON)
	}
	w.Header().Set("X-AIRouter-Provider", resp.Provider)
	w.Header().Set("X-AIRouter-Model", resp.Model)
	if resp.ID != "" {
		w.Header().Set("X-AIRouter-ID", resp.ID)
	}
	id, created := randID(), time.Now().Unix()

	if !in.Stream {
		writeJSON(w, 200, map[string]any{
			"id": id, "object": "chat.completion", "created": created, "model": resp.Model,
			"choices": []any{map[string]any{
				"index": 0, "finish_reason": "stop",
				"message": map[string]any{"role": "assistant", "content": content},
			}},
			"usage":    map[string]any{"prompt_tokens": 0, "completion_tokens": 0, "total_tokens": resp.Tokens},
			"airouter": map[string]any{"provider": resp.Provider, "latency_ms": resp.LatencyMS, "attempts": resp.Attempts, "id": resp.ID, "attachments": resp.Attachments, "context": resp.Context},
		})
		return
	}

	// Buffered streaming (see header comment).
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(200)
	fl, _ := w.(http.Flusher)
	send := func(delta map[string]any, finish any) {
		b, _ := json.Marshal(map[string]any{
			"id": id, "object": "chat.completion.chunk", "created": created, "model": resp.Model,
			"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}},
		})
		fmt.Fprintf(w, "data: %s\n\n", b)
		if fl != nil {
			fl.Flush()
		}
	}
	send(map[string]any{"role": "assistant", "content": ""}, nil)
	for _, chunk := range splitRunes(content, 48) {
		send(map[string]any{"content": chunk}, nil)
	}
	send(map[string]any{}, "stop")
	fmt.Fprint(w, "data: [DONE]\n\n")
	if fl != nil {
		fl.Flush()
	}
}

// splitRunes cuts s into pieces of at most n runes (never splitting a rune).
func splitRunes(s string, n int) []string {
	var out []string
	for len(s) > 0 {
		cut, count := 0, 0
		for cut < len(s) && count < n {
			_, size := utf8.DecodeRuneInString(s[cut:])
			cut += size
			count++
		}
		out = append(out, s[:cut])
		s = s[cut:]
	}
	return out
}

func (s *apiServer) models(w http.ResponseWriter, r *http.Request) {
	t, ok := s.resolveTenantOAI(w, r)
	if !ok {
		return
	}
	now := time.Now().Unix()
	data := []any{map[string]any{"id": "auto", "object": "model", "created": now, "owned_by": "airouter"}}
	seen := map[string]bool{"auto": true}
	for _, st := range s.r.Status(r.Context(), t.ID) {
		if (st.Category != "" && st.Category != types.CategoryText) || seen[st.Model] {
			continue
		}
		seen[st.Model] = true
		owner := st.Preset
		if owner == "" {
			owner = st.Kind
		}
		m := map[string]any{"id": st.Model, "object": "model", "created": now, "owned_by": owner}
		if len(st.Caps) > 0 {
			m["airouter"] = map[string]any{"capabilities": st.Caps} // what it takes besides text: vision, pdf, audio
		}
		data = append(data, m)
	}
	writeJSON(w, 200, map[string]any{"object": "list", "data": data})
}

// audioSpeech adapts OpenAI's {model,input,voice,response_format} to Speak.
func (s *apiServer) audioSpeech(w http.ResponseWriter, r *http.Request) {
	t, ok := s.resolveTenantOAI(w, r)
	if !ok {
		return
	}
	var in struct {
		Model          string `json:"model"`
		Input          string `json:"input"`
		Voice          string `json:"voice"`
		ResponseFormat string `json:"response_format"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256<<10)).Decode(&in); err != nil {
		writeOAIErr(w, 400, "bad_request", "invalid JSON body: "+err.Error(), nil)
		return
	}
	prov, found := s.resolveModel(r, t.ID, in.Model, types.CategoryTTS)
	if !found {
		writeOAIErr(w, 404, "model_not_found", fmt.Sprintf("tts model %q not found", in.Model), nil)
		return
	}
	hc, hn := historyHeaders(r)
	resp, err := s.r.Speak(r.Context(), types.SpeakRequest{TenantID: t.ID, Text: in.Input, Voice: in.Voice, Format: in.ResponseFormat, Provider: prov, ConversationID: hc, NoHistory: hn})
	if err != nil {
		writeOAIRouterErr(w, err)
		return
	}
	w.Header().Set("Content-Type", resp.ContentType)
	w.Header().Set("X-AIRouter-Provider", resp.Provider)
	_, _ = w.Write(resp.Audio)
}

// embeddings adapts OpenAI's {model,input,dimensions} to Embed. "input" is one
// string or a list of strings (token arrays are not supported).
func (s *apiServer) embeddings(w http.ResponseWriter, r *http.Request) {
	t, ok := s.resolveTenantOAI(w, r)
	if !ok {
		return
	}
	var in struct {
		Model          string          `json:"model"`
		Input          json.RawMessage `json:"input"`
		Dimensions     int             `json:"dimensions"`
		EncodingFormat string          `json:"encoding_format"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<20)).Decode(&in); err != nil {
		writeOAIErr(w, 400, "bad_request", "invalid JSON body: "+err.Error(), nil)
		return
	}
	if in.EncodingFormat != "" && in.EncodingFormat != "float" {
		writeOAIErr(w, 400, "bad_request", `only encoding_format "float" is supported`, nil)
		return
	}
	var texts []string
	var one string
	if err := json.Unmarshal(in.Input, &one); err == nil {
		texts = []string{one}
	} else if err := json.Unmarshal(in.Input, &texts); err != nil {
		writeOAIErr(w, 400, "bad_request", `"input" must be a string or a list of strings`, nil)
		return
	}
	prov, found := s.resolveModel(r, t.ID, in.Model, types.CategoryEmbed)
	if !found {
		writeOAIErr(w, 404, "model_not_found", fmt.Sprintf("embedding model %q not found", in.Model), nil)
		return
	}
	hc, hn := historyHeaders(r)
	resp, err := s.r.Embed(r.Context(), types.EmbedRequest{TenantID: t.ID, Texts: texts, Provider: prov, Dimensions: in.Dimensions, MaxWait: maxWaitParam(r), ConversationID: hc, NoHistory: hn})
	if err != nil {
		writeOAIRouterErr(w, err)
		return
	}
	data := make([]map[string]any, len(resp.Vectors))
	for i, v := range resp.Vectors {
		data[i] = map[string]any{"object": "embedding", "index": i, "embedding": v}
	}
	w.Header().Set("X-AIRouter-Provider", resp.Provider)
	w.Header().Set("X-AIRouter-Model", resp.Model)
	writeJSON(w, 200, map[string]any{
		"object": "list", "data": data, "model": resp.Model,
		"usage":    map[string]int{"prompt_tokens": resp.Tokens, "total_tokens": resp.Tokens},
		"airouter": map[string]any{"provider": resp.Provider, "dimensions": resp.Dimensions, "own": resp.Own, "latency_ms": resp.LatencyMS, "attempts": resp.Attempts},
	})
}

// resolveTenantOAI is resolveTenant with OpenAI-shaped 401/403 errors.
func (s *apiServer) resolveTenantOAI(w http.ResponseWriter, r *http.Request) (*types.Tenant, bool) {
	if s.isAdmin(r) {
		return s.resolveTenant(w, r)
	}
	key := bearer(r)
	if key == "" {
		writeOAIErr(w, 401, "unauthorized", "missing API key (Authorization: Bearer <airouter key>)", nil)
		return nil, false
	}
	t, err := s.r.Authenticate(r.Context(), key)
	if err != nil {
		writeOAIRouterErr(w, err)
		return nil, false
	}
	return t, true
}

// ---- web UI -----------------------------------------------------------------

//go:embed web/index.html
var webFS embed.FS

func uiHandler() http.Handler {
	page, _ := webFS.ReadFile("web/index.html")
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; style-src 'self' 'unsafe-inline'; script-src 'self' 'unsafe-inline'; connect-src 'self'; img-src 'self' data:")
		_, _ = w.Write(page)
	})
}

// WithCORS lets browser apps on other origins call the API. origins is a
// comma-separated allow-list ("https://app.example.com") or "*". Empty = off.
func WithCORS(next http.Handler, origins string) http.Handler {
	origins = strings.TrimSpace(origins)
	if origins == "" {
		return next
	}
	allow := map[string]bool{}
	for _, o := range strings.Split(origins, ",") {
		allow[strings.TrimSpace(o)] = true
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		o := r.Header.Get("Origin")
		if o != "" && (allow["*"] || allow[o]) {
			if allow["*"] {
				w.Header().Set("Access-Control-Allow-Origin", "*")
			} else {
				w.Header().Set("Access-Control-Allow-Origin", o)
				w.Header().Add("Vary", "Origin")
			}
			w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, X-API-Key, X-Tenant-ID, X-Conversation-ID, X-AIRouter-No-History")
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PATCH, DELETE, OPTIONS")
			w.Header().Set("Access-Control-Expose-Headers", "X-AIRouter-Provider, X-AIRouter-Model, X-AIRouter-ID, X-AIRouter-Voice, Retry-After")
		}
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}
