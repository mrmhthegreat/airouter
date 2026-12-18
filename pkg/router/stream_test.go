package router

import (
	"net/http"
	"strings"
	"testing"

	"github.com/mrmhthegreat/airouter/v2/pkg/types"
)

func sse(w http.ResponseWriter, pieces ...string) {
	w.Header().Set("Content-Type", "text/event-stream")
	f := w.(http.Flusher)
	for _, p := range pieces {
		_, _ = w.Write([]byte(`data: {"choices":[{"delta":{"content":"` + p + `"}}]}` + "\n\n"))
		f.Flush()
	}
	_, _ = w.Write([]byte("data: {\"choices\":[],\"usage\":{\"total_tokens\":42}}\n\ndata: [DONE]\n\n"))
}

func TestStreamDeliversPiecesAsTheyArrive(t *testing.T) {
	srv, _ := fakeProvider(t, func(w http.ResponseWriter, body map[string]any) {
		if body["stream"] != true {
			t.Errorf("stream was not requested: %v", body["stream"])
		}
		sse(w, "Hel", "lo ", "world")
	})
	r := newRouter(t, nil)
	add(t, r, "a", srv.URL, 1, 0, nil)
	var got []string
	resp, err := r.Generate(t.Context(), types.Request{Prompt: "hi", OnToken: func(s string) { got = append(got, s) }})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(got, "|") != "Hel|lo |world" || resp.Text != "Hello world" || resp.Tokens != 42 {
		t.Fatalf("pieces %q, text %q, tokens %d", got, resp.Text, resp.Tokens)
	}
}

func TestStreamOffByDefault(t *testing.T) {
	srv, _ := fakeProvider(t, func(w http.ResponseWriter, body map[string]any) {
		if _, ok := body["stream"]; ok {
			t.Errorf("stream sent without OnToken")
		}
		_, _ = w.Write([]byte(okBody("plain")))
	})
	r := newRouter(t, nil)
	add(t, r, "a", srv.URL, 1, 0, nil)
	if resp, err := gen(r, types.Request{}); err != nil || resp.Text != "plain" {
		t.Fatalf("%v %v", resp, err)
	}
}

func TestStreamFailsOverBeforeFirstPieceButNotAfter(t *testing.T) {
	bad, _ := fakeProvider(t, func(w http.ResponseWriter, _ map[string]any) { http.Error(w, "boom", 500) })
	good, _ := fakeProvider(t, func(w http.ResponseWriter, _ map[string]any) { sse(w, "ok") })
	r := newRouter(t, nil)
	add(t, r, "a", bad.URL, 1, 0, nil)
	add(t, r, "b", good.URL, 2, 0, nil)
	var n int
	resp, err := r.Generate(t.Context(), types.Request{Prompt: "hi", OnToken: func(string) { n++ }})
	if err != nil || resp.Text != "ok" || n != 1 {
		t.Fatalf("%v %v %d", resp, err, n)
	}

	// Mid-answer failure: the first provider sends a piece, then an error event.
	half, _ := fakeProvider(t, func(w http.ResponseWriter, _ map[string]any) {
		_, _ = w.Write([]byte(`data: {"choices":[{"delta":{"content":"par"}}]}` + "\n\n" + `data: {"error":{"message":"overloaded"}}` + "\n\n"))
	})
	r2 := newRouter(t, nil)
	add(t, r2, "a", half.URL, 1, 0, nil)
	add(t, r2, "b", good.URL, 2, 0, nil)
	var pieces []string
	_, err = r2.Generate(t.Context(), types.Request{Prompt: "hi", OnToken: func(s string) { pieces = append(pieces, s) }})
	if err == nil || !strings.Contains(err.Error(), "middle of the answer") || len(pieces) != 1 {
		t.Fatalf("want a mid-answer error and no failover, got %v %q", err, pieces)
	}
}

func TestStreamOllamaLines(t *testing.T) {
	var got []string
	text, tok, err := readStream(strings.NewReader(
		`{"message":{"content":"a"},"done":false}`+"\n"+`{"message":{"content":"b"},"done":false}`+"\n"+`{"message":{"content":""},"done":true,"prompt_eval_count":3,"eval_count":4}`+"\n"),
		true, func(s string) { got = append(got, s) })
	if err != nil || text != "ab" || tok != 7 || len(got) != 2 {
		t.Fatalf("%q %d %v %v", text, tok, got, err)
	}
}

func TestStreamAcceptsAPlainJSONAnswer(t *testing.T) {
	srv, _ := fakeProvider(t, func(w http.ResponseWriter, _ map[string]any) { _, _ = w.Write([]byte(okBody("whole answer"))) })
	r := newRouter(t, nil)
	add(t, r, "a", srv.URL, 1, 0, nil)
	var got []string
	resp, err := r.Generate(t.Context(), types.Request{Prompt: "hi", OnToken: func(s string) { got = append(got, s) }})
	if err != nil || resp.Text != "whole answer" || len(got) != 1 || resp.Tokens != 100 {
		t.Fatalf("%v %v %q", resp, err, got)
	}
}
