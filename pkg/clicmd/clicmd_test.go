package clicmd

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// `me history show|rm ID` and `me caps ID LIST` used to lose their arguments.
func TestMeSubcommandsSendTheirArguments(t *testing.T) {
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got = strings.TrimSpace(r.Method + " " + r.URL.Path + " " + string(b))
		_, _ = io.WriteString(w, `{}`)
	}))
	defer srv.Close()
	for args, want := range map[string]string{
		"history show h_1":  "GET /v1/history/h_1",
		"history rm h_1":    "DELETE /v1/history/h_1",
		"caps 5 vision,pdf": `POST /v1/me/providers/5/caps {"caps":["vision","pdf"]}`,
		"caps 5 none":       `POST /v1/me/providers/5/caps {"caps":[]}`,
		"caps 5":            `POST /v1/me/providers/5/caps {"auto":true}`,
	} {
		got = ""
		if err := Me(append([]string{"-url", srv.URL, "-key", "k"}, strings.Fields(args)...)); err != nil {
			t.Errorf("me %s: %v", args, err)
		}
		if got != want {
			t.Errorf("me %s sent %q, want %q", args, got, want)
		}
	}
}

func TestProviderImportTwiceAndSharedLimits(t *testing.T) {
	dir := t.TempDir()
	db := filepath.Join(dir, "a.db")
	t.Setenv("AIROUTER_SECRET", "test")
	write := func(v any) string {
		b, _ := json.Marshal(v)
		f := filepath.Join(dir, "p.json")
		if err := os.WriteFile(f, b, 0o600); err != nil {
			t.Fatal(err)
		}
		return f
	}
	entry := map[string]any{"preset": "groq", "model": "openai/gpt-oss-20b", "api_key": "key-12345678"}
	if err := Provider([]string{"import", "-db", db, write(map[string]any{"providers": []any{entry}})}); err != nil {
		t.Fatal(err)
	}
	delete(entry, "api_key") // an exported file has no keys
	if err := Provider([]string{"import", "-db", db, write([]any{entry})}); err != nil {
		t.Fatalf("importing the same model again: %v", err)
	}
	if err := Provider([]string{"limits", "1", "-db", db, "-rpm", "7"}); err != nil {
		t.Fatalf("limits on a shared model: %v", err)
	}
	r, err := OpenRouter(db)
	if err != nil {
		t.Fatal(err)
	}
	ps, _ := r.Store().ListProviders(context.Background())
	if len(ps) != 1 || ps[0].APIKey != "key-12345678" || ps[0].RPM != 7 {
		t.Fatalf("after re-import: %+v", ps)
	}
}
