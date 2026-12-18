package router

import (
	"reflect"
	"testing"

	"github.com/mrmhthegreat/airouter/v2/pkg/types"
)

func TestGuessCapsFromModelName(t *testing.T) {
	cases := []struct {
		model, category string
		want            []string
	}{
		{"gpt-4o-mini", "", []string{"vision"}},
		{"gpt-4o-audio-preview", "", []string{"audio", "vision"}},
		{"meta-llama/llama-3.2-11b-vision-instruct", "", []string{"vision"}},
		{"qwen2.5-vl-72b-instruct", "", []string{"vision"}},
		{"llava:13b", "", []string{"vision"}},
		{"claude-3-5-sonnet", "", []string{"vision"}},
		{"gemma-3-27b-it", "", []string{"vision"}},
		{"gemma-3-1b-it", "", nil},
		{"my-vlm", "", nil},
		{"qwen3-vl:8b", "", []string{"vision"}},
		{"openai/gpt-oss-20b", "", nil},
		{"llama-3.3-70b-versatile", "", nil},
		{"mistral-large", "", nil},
		{"text-embedding-3-small", "", nil},
		{"gpt-4o-mini-tts", "", nil},
		{"gpt-4o-transcribe", "", nil},
		{"gpt-4o", "tts", nil},
		{"whisper-large-v3", "", nil},
	}
	for _, c := range cases {
		if got := guessCaps(c.model, c.category); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: got %v, want %v", c.model, got, c.want)
		}
	}
}

func TestEffectiveCapsOrder(t *testing.T) {
	// a guess is used when nothing else is known ...
	if c, src := effectiveCaps(types.ProviderConfig{Model: "gpt-4o"}); len(c) != 1 || src != types.CapsGuessed {
		t.Fatalf("%v %q", c, src)
	}
	// ... the Gemini list beats a guess ...
	if _, src := effectiveCaps(types.ProviderConfig{BaseURL: "https://generativelanguage.googleapis.com/v1beta/openai", Model: "gemini-2.5-flash"}); src != types.CapsPreset {
		t.Fatalf("source %q", src)
	}
	// ... and what a person set wins over everything, even "text only"
	if c, src := effectiveCaps(types.ProviderConfig{Model: "gpt-4o", Caps: nil, CapsSource: types.CapsManual}); len(c) != 0 || src != types.CapsManual {
		t.Fatalf("%v %q", c, src)
	}
}
