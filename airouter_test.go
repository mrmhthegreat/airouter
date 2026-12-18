package airouter

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/mrmhthegreat/airouter/v2/pkg/router"
	"github.com/mrmhthegreat/airouter/v2/pkg/types"
)

func fakeChat(t *testing.T) *httptest.Server {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"hello back"}}],"usage":{"total_tokens":3}}`))
	}))
	t.Cleanup(s.Close)
	return s
}

// The library saves nothing unless asked; with History on, an embedding app gets
// its prompts and answers back from the same database file.
func TestLibraryHistoryIsOptIn(t *testing.T) {
	up := fakeChat(t)
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		opts Options
		want int
	}{
		{"default", Options{}, 0},
		{"enabled", Options{History: router.HistoryOptions{Enabled: true}}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.opts.DB = filepath.Join(t.TempDir(), "lib.db")
			c, err := Open(tc.opts)
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			if err := c.SaveProvider(ctx, &types.ProviderConfig{Name: "p", Kind: "openai", BaseURL: up.URL, APIKey: "k", Model: "m"}); err != nil {
				t.Fatal(err)
			}
			text, err := c.Chat(ctx, "hello")
			if err != nil || text != "hello back" {
				t.Fatalf("%v %q", err, text)
			}
			es, _, err := c.ListHistory(ctx, types.HistoryQuery{})
			if err != nil || len(es) != tc.want {
				t.Fatalf("saved %d entries (want %d): %v", len(es), tc.want, err)
			}
			if tc.want == 1 && (es[0].Prompt != "hello" || es[0].Response != "hello back" || es[0].Model != "m") {
				t.Fatalf("entry: %+v", es[0])
			}
		})
	}
}
