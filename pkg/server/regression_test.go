package server

import (
	"bytes"
	"context"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mrmhthegreat/airouter/v2/pkg/types"
)

// Tenants see that shared models exist, never the operator's key fingerprint or upstream URL.
func TestUsageHidesOperatorKeyHint(t *testing.T) {
	r := newTestRouter(t)
	if err := r.SaveProvider(context.Background(), &types.ProviderConfig{Name: "shared", Kind: "openai", BaseURL: "http://internal-host/v1", APIKey: "operator-secret-9876", Model: "m"}); err != nil {
		t.Fatal(err)
	}
	_, key, err := r.CreateTenant(context.Background(), types.Tenant{ID: "acme"})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(NewHandler(r, "admin"))
	t.Cleanup(srv.Close)
	if c, _, b := do(t, srv, "GET", "/v1/usage", key, ""); c != 200 || strings.Contains(b, "9876") || strings.Contains(b, "internal-host") {
		t.Fatalf("tenant sees operator details (%d): %s", c, b)
	}
	if _, _, b := do(t, srv, "GET", "/v1/usage", "admin", ""); !strings.Contains(b, "9876") {
		t.Fatal("the operator should still see the key hint")
	}
}

func TestCORSAllowsEveryMethodAndHeaderTheAPIUses(t *testing.T) {
	srv := httptest.NewServer(WithCORS(NewHandler(newTestRouter(t), ""), "*"))
	t.Cleanup(srv.Close)
	req, _ := http.NewRequest("OPTIONS", srv.URL+"/v1/me", nil)
	req.Header.Set("Origin", "https://app.example.com")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if m := resp.Header.Get("Access-Control-Allow-Methods"); !strings.Contains(m, "PATCH") {
		t.Errorf("methods = %q, PATCH is missing", m)
	}
	for _, h := range []string{"X-Conversation-ID", "X-AIRouter-No-History"} {
		if !strings.Contains(resp.Header.Get("Access-Control-Allow-Headers"), h) {
			t.Errorf("header %s is not allowed", h)
		}
	}
}

func TestCreateTenantBadTimezoneIs400(t *testing.T) {
	srv := httptest.NewServer(NewHandler(newTestRouter(t), "admin"))
	t.Cleanup(srv.Close)
	if c, _, b := do(t, srv, "POST", "/v1/tenants", "admin", `{"id":"a","tz":"Mars/Base"}`); c != 400 {
		t.Fatalf("%d %s", c, b)
	}
}

// A recording over the limit must be refused, not cut short and half transcribed.
func TestTranscribeRejectsOversizedUpload(t *testing.T) {
	srv := httptest.NewServer(NewHandler(newTestRouter(t), "admin"))
	t.Cleanup(srv.Close)
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, _ := mw.CreateFormFile("file", "a.mp3")
	_, _ = fw.Write(make([]byte, 33<<20))
	_ = mw.Close()
	req, _ := http.NewRequest("POST", srv.URL+"/v1/transcribe", &buf)
	req.Header.Set("Authorization", "Bearer admin")
	req.Header.Set("Content-Type", mw.FormDataContentType())
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413", resp.StatusCode)
	}
}

func TestCatalogPresetFilter(t *testing.T) {
	srv := httptest.NewServer(NewHandler(newTestRouter(t), "admin"))
	t.Cleanup(srv.Close)
	_, m, _ := do(t, srv, "GET", "/v1/me/catalog?preset=groq", "admin", "")
	ms, _ := m["models"].([]any)
	if len(ms) == 0 {
		t.Fatal("no groq models")
	}
	for _, x := range ms {
		if p := x.(map[string]any)["preset"]; p != "groq" {
			t.Fatalf("?preset=groq returned a %v model", p)
		}
	}
}
