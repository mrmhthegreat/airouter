package router

import (
	"bufio"
	"encoding/json"
	"io"
	"strings"

	"github.com/mrmhthegreat/airouter/v2/pkg/types"
)

// readStream reads a streamed chat answer and hands each piece of text to emit as
// it arrives. It understands the two wire formats airouter talks to: server-sent
// events from OpenAI-compatible providers ("data: {...}", ending "data: [DONE]") and
// the line-delimited JSON of Ollama. It returns the whole text and the token count
// when the provider reports one (otherwise an estimate of 4 characters per token).
func readStream(body io.Reader, ollama bool, emit func(string)) (string, int, error) {
	br := bufio.NewReaderSize(body, 64<<10)
	if !ollama {
		// A provider that ignores "stream": true answers with one ordinary JSON body.
		if first, _ := br.Peek(1); len(first) == 1 && first[0] == '{' {
			data, _ := io.ReadAll(io.LimitReader(br, 8<<20))
			var d struct {
				Choices []struct {
					Message struct {
						Content string `json:"content"`
					} `json:"message"`
				} `json:"choices"`
				Usage struct {
					Total int `json:"total_tokens"`
				} `json:"usage"`
			}
			if err := json.Unmarshal(data, &d); err != nil || len(d.Choices) == 0 {
				return "", 0, errBadResponse("bad response: " + types.Truncate(string(data), 160))
			}
			text := d.Choices[0].Message.Content
			if text != "" {
				emit(text)
			}
			return text, d.Usage.Total, nil
		}
	}
	sc := bufio.NewScanner(br)
	sc.Buffer(make([]byte, 64<<10), 4<<20)
	var all strings.Builder
	tokens := 0
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, ":") {
			continue
		}
		if ollama {
			var d struct {
				Message struct {
					Content string `json:"content"`
				} `json:"message"`
				Done       bool   `json:"done"`
				PromptEval int    `json:"prompt_eval_count"`
				Eval       int    `json:"eval_count"`
				Error      string `json:"error"`
			}
			if json.Unmarshal([]byte(line), &d) != nil {
				continue
			}
			if d.Error != "" {
				return all.String(), tokens, errBadResponse("provider stream error: " + d.Error)
			}
			if d.Message.Content != "" {
				all.WriteString(d.Message.Content)
				emit(d.Message.Content)
			}
			if d.Done {
				tokens = d.PromptEval + d.Eval
				break
			}
			continue
		}
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if payload == "[DONE]" {
			break
		}
		var d struct {
			Choices []struct {
				Delta struct {
					Content string `json:"content"`
				} `json:"delta"`
			} `json:"choices"`
			Usage *struct {
				Total int `json:"total_tokens"`
			} `json:"usage"`
			Error *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal([]byte(payload), &d) != nil {
			continue
		}
		if d.Error != nil {
			return all.String(), tokens, errBadResponse("provider stream error: " + d.Error.Message)
		}
		if d.Usage != nil && d.Usage.Total > 0 {
			tokens = d.Usage.Total
		}
		if len(d.Choices) > 0 && d.Choices[0].Delta.Content != "" {
			all.WriteString(d.Choices[0].Delta.Content)
			emit(d.Choices[0].Delta.Content)
		}
	}
	if err := sc.Err(); err != nil {
		return all.String(), tokens, err
	}
	if tokens == 0 {
		tokens = all.Len() / 4
	}
	return all.String(), tokens, nil
}
