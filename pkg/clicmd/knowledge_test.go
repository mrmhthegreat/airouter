package clicmd

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/mrmhthegreat/airouter/v2/pkg/rag"
)

// Every command opens the database again. Knowledge bases used to be kept in memory whenever provider
// keys were encrypted (always, in the command and the server), so the next command could not find them.
func TestKnowledgeSurvivesBetweenCommands(t *testing.T) {
	dir := t.TempDir()
	db := filepath.Join(dir, "a.db")
	t.Setenv("AIROUTER_SECRET", "test")
	file := filepath.Join(dir, "hr.md")
	if err := os.WriteFile(file, []byte("# Leave\n\nTwenty days of paid leave.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"create", "-db", db, "Office", "docs"},
		{"add", "-db", db, "office-docs", file}, // no embedding provider: kept for keyword search
		{"list", "-db", db},
		{"search", "-db", db, "office-docs", "paid leave"},
	} {
		if err := Knowledge(args); err != nil {
			t.Fatalf("knowledge %v: %v", args, err)
		}
	}
	r, err := OpenRouter(db)
	if err != nil {
		t.Fatal(err)
	}
	svc, err := rag.New(r)
	if err != nil {
		t.Fatal(err)
	}
	kb, err := svc.GetKB(context.Background(), "default", "office-docs")
	if err != nil || kb.Docs != 1 || !kb.KeywordOnly {
		t.Fatalf("after reopening: %+v, %v", kb, err)
	}
}
