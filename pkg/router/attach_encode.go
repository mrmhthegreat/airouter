package router

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/mrmhthegreat/airouter/v2/pkg/types"
)

// nativeFile is a file sent to the model as itself (not as text).
type nativeFile struct {
	Kind string
	Mime string
	Name string
	Data []byte
}

// wireMsg is a message ready to be written in any provider's format.
type wireMsg struct {
	Role  string
	Text  string
	Files []nativeFile
}

func anyFiles(ws []wireMsg) bool {
	for _, w := range ws {
		if len(w.Files) > 0 {
			return true
		}
	}
	return false
}

// encodeAttachments turns messages and their attachments into wire messages for
// one model, following planFor. Files read as text are put in front of the
// user's own words (documents first, then the question).
func (r *Router) encodeAttachments(ctx context.Context, p types.ProviderConfig, msgs []types.Message, set *attachSet, mode string, now time.Time) ([]wireMsg, []types.AttachmentResult, error) {
	plans, _, why, ok := r.planFor(p, set, mode, now)
	if !ok {
		return nil, nil, fmt.Errorf("%w: %s cannot take these attachments: %s", types.ErrBadRequest, p.Name, why)
	}
	byItem := map[*attachItem]string{}
	for _, pl := range plans {
		byItem[pl.it] = pl.handling
	}
	out := make([]wireMsg, len(msgs))
	for i, m := range msgs {
		out[i] = wireMsg{Role: m.Role, Text: m.Content}
	}
	budget := maxTotalTextChars
	var results []types.AttachmentResult
	prefix := map[int]string{}
	for _, it := range set.items {
		res := types.AttachmentResult{Filename: it.Name, Kind: it.Kind, MimeType: it.Mime, Size: len(it.Att.Data), SHA256: it.SHA, Handling: byItem[it]}
		switch byItem[it] {
		case types.HandledText:
			text, note, err := it.readText(ctx, &budget)
			if err != nil {
				return nil, nil, fmt.Errorf("%w: cannot read %q: %v", types.ErrBadRequest, it.Name, err)
			}
			prefix[it.Msg] += textBlock(it.Name, text, note)
			res.Chars, res.Note = len([]rune(text)), note
		default: // native
			f := nativeFile{Kind: it.Kind, Mime: it.Mime, Name: it.Name, Data: it.Att.Data}
			if it.Kind == types.AttachAudio && !nativeAudioFormat(it.Mime) {
				conv, err := it.audioAsMP3(ctx)
				if err != nil {
					return nil, nil, fmt.Errorf("%w: cannot convert %q to mp3: %v", types.ErrBadRequest, it.Name, err)
				}
				f.Data, f.Mime = conv, "audio/mpeg"
			}
			out[it.Msg].Files = append(out[it.Msg].Files, f)
		}
		results = append(results, res)
	}
	for mi, pre := range prefix {
		out[mi].Text = strings.TrimLeft(pre, "\n") + "\n\n" + out[mi].Text
	}
	return out, results, nil
}

func (it *attachItem) audioAsMP3(ctx context.Context) ([]byte, error) {
	it.mu.Lock()
	defer it.mu.Unlock()
	if it.conv != nil {
		return it.conv, nil
	}
	b, _, err := convertAudio(ctx, it.Att.Data, "mp3")
	if err != nil {
		return nil, err
	}
	it.conv = b
	return b, nil
}

func b64(b []byte) string { return base64.StdEncoding.EncodeToString(b) }

// openAIWire writes messages in OpenAI's chat format: a plain string when there
// are no files, content parts when there are.
func openAIWire(ws []wireMsg) []map[string]any {
	out := make([]map[string]any, len(ws))
	for i, w := range ws {
		if len(w.Files) == 0 {
			out[i] = map[string]any{"role": w.Role, "content": w.Text}
			continue
		}
		var parts []map[string]any
		if strings.TrimSpace(w.Text) != "" {
			parts = append(parts, map[string]any{"type": "text", "text": w.Text})
		}
		for _, f := range w.Files {
			switch f.Kind {
			case types.AttachImage:
				parts = append(parts, map[string]any{"type": "image_url", "image_url": map[string]any{"url": "data:" + f.Mime + ";base64," + b64(f.Data)}})
			case types.AttachPDF:
				parts = append(parts, map[string]any{"type": "file", "file": map[string]any{"filename": f.Name, "file_data": "data:application/pdf;base64," + b64(f.Data)}})
			case types.AttachAudio:
				format := "wav"
				if f.Mime == "audio/mpeg" {
					format = "mp3"
				}
				parts = append(parts, map[string]any{"type": "input_audio", "input_audio": map[string]any{"data": b64(f.Data), "format": format}})
			}
		}
		out[i] = map[string]any{"role": w.Role, "content": parts}
	}
	return out
}

// ollamaWire writes messages in Ollama's chat format (images as plain base64).
func ollamaWire(ws []wireMsg) []map[string]any {
	out := make([]map[string]any, len(ws))
	for i, w := range ws {
		m := map[string]any{"role": w.Role, "content": w.Text}
		var imgs []string
		for _, f := range w.Files {
			if f.Kind == types.AttachImage {
				imgs = append(imgs, b64(f.Data))
			}
		}
		if len(imgs) > 0 {
			m["images"] = imgs
		}
		out[i] = m
	}
	return out
}

// callGeminiChat uses Gemini's own generateContent API, which takes images, PDFs
// and audio inline. (Plain text still goes through the OpenAI-compatible route.)
func (r *Router) callGeminiChat(ctx context.Context, p types.ProviderConfig, ws []wireMsg, req types.Request) (string, int, http.Header, error) {
	var contents []map[string]any
	var system []string
	for _, w := range ws {
		if w.Role == "system" {
			system = append(system, w.Text)
			continue
		}
		role := "user"
		if w.Role == "assistant" {
			role = "model"
		}
		var parts []map[string]any
		if strings.TrimSpace(w.Text) != "" {
			parts = append(parts, map[string]any{"text": w.Text})
		}
		for _, f := range w.Files {
			parts = append(parts, map[string]any{"inlineData": map[string]any{"mimeType": f.Mime, "data": b64(f.Data)}})
		}
		contents = append(contents, map[string]any{"role": role, "parts": parts})
	}
	body := map[string]any{"contents": contents}
	if len(system) > 0 {
		body["systemInstruction"] = map[string]any{"parts": []map[string]any{{"text": strings.Join(system, "\n\n")}}}
	}
	gen := map[string]any{}
	if req.Temperature != nil {
		gen["temperature"] = *req.Temperature
	}
	if req.MaxTokens > 0 {
		gen["maxOutputTokens"] = req.MaxTokens
	}
	if req.JSON {
		gen["responseMimeType"] = "application/json"
	}
	if len(gen) > 0 {
		body["generationConfig"] = gen
	}
	raw, _ := json.Marshal(body)
	base := strings.TrimSuffix(strings.TrimRight(p.BaseURL, "/"), "/openai")
	callCtx, cancel := context.WithTimeout(ctx, r.attemptTimeout)
	defer cancel()
	httpReq, err := http.NewRequestWithContext(callCtx, http.MethodPost, base+"/models/"+p.Model+":generateContent", bytes.NewReader(raw))
	if err != nil {
		return "", 0, nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if k := p.ResolveKey(); k != "" {
		httpReq.Header.Set("x-goog-api-key", k)
	}
	resp, err := r.client.Do(httpReq)
	if err != nil {
		return "", 0, nil, err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if resp.StatusCode/100 != 2 {
		ra, _ := atoiSafe(resp.Header.Get("Retry-After"))
		return "", 0, resp.Header, &types.HTTPError{Code: resp.StatusCode, Body: string(data), RetryAfter: time.Duration(ra) * time.Second, Header: resp.Header}
	}
	var out struct {
		Candidates []struct {
			Content struct {
				Parts []struct {
					Text string `json:"text"`
				} `json:"parts"`
			} `json:"content"`
			FinishReason string `json:"finishReason"`
		} `json:"candidates"`
		PromptFeedback struct {
			BlockReason string `json:"blockReason"`
		} `json:"promptFeedback"`
		Usage struct {
			Total int `json:"totalTokenCount"`
		} `json:"usageMetadata"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return "", 0, resp.Header, errBadResponse("bad Gemini response: " + types.Truncate(string(data), 200))
	}
	if out.PromptFeedback.BlockReason != "" {
		return "", 0, resp.Header, &types.HTTPError{Code: 400, Body: "Gemini blocked the request: " + out.PromptFeedback.BlockReason}
	}
	var sb strings.Builder
	if len(out.Candidates) > 0 {
		for _, part := range out.Candidates[0].Content.Parts {
			sb.WriteString(part.Text)
		}
	}
	if strings.TrimSpace(sb.String()) == "" {
		return "", 0, resp.Header, errBadResponse("Gemini returned no text")
	}
	return sb.String(), out.Usage.Total, resp.Header, nil
}
