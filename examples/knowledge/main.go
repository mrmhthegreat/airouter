// Ask questions about your own files, inside a Go program (no server).
//
//	GROQ_API_KEY=... go run ./examples/knowledge "How many days of leave do I get?"
//	GROQ_API_KEY=... GEMINI_API_KEY=... go run ./examples/knowledge -file manual.pdf "How do I clear ERR-4021?"
//
// It works with a chat model alone: without an embedding provider (category "embed", for example
// Gemini) the files are found by their words. With one they are found by meaning too. If you add an
// embedding provider later, call Reindex (or `airouter knowledge reindex docs`).
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/mrmhthegreat/airouter/v2"
	"github.com/mrmhthegreat/airouter/v2/pkg/rag"
	"github.com/mrmhthegreat/airouter/v2/pkg/router"
)

const sample = `# Staff handbook

## Leave

Full-time staff get 25 days of paid leave a year. Part-time staff get 15 days.

## Printer

ERR-4021 means paper is stuck. Open the rear door and pull the paper out.
`

func main() {
	file := flag.String("file", "", "a PDF, Word, HTML, Markdown or text file (default: a small sample)")
	db := flag.String("db", "airouter.db", "SQLite file; knowledge bases are kept in it")
	flag.Parse()
	question := strings.Join(flag.Args(), " ")
	if question == "" {
		question = "How many days of leave do I get?"
	}
	if err := run(*db, *file, question); err != nil {
		log.Fatal(err)
	}
}

func run(db, file, question string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	c, err := airouter.Open(airouter.Options{DB: db})
	if err != nil {
		return err
	}
	defer c.Close()

	// Models whose key is in the environment: chat ("text") and, if you have one, embeddings ("embed").
	if _, _, err := c.BootstrapProvidersOpts(ctx, router.BootstrapOptions{Categories: []string{"text", "embed"}}); err != nil {
		return err
	}

	svc, err := rag.New(c.Router)
	if err != nil {
		return err
	}
	const tenant, kb = "default", "docs"

	// 1. Create the knowledge base once; the next run finds it in the database.
	if _, err := svc.CreateKB(ctx, tenant, rag.CreateOptions{Name: "Docs"}); err != nil && !errors.Is(err, rag.ErrExists) {
		return err
	}

	// 2. Add a file. The same content is not stored twice.
	name, data := "handbook.md", []byte(sample)
	if file != "" {
		if data, err = os.ReadFile(file); err != nil {
			return err
		}
		name = filepath.Base(file)
	}
	added, err := svc.Ingest(ctx, tenant, kb, name, data)
	if err != nil {
		return fmt.Errorf("adding %s: %w", name, err)
	}
	if added.Note != "" {
		fmt.Println("note:", added.Note)
	}

	// 3. Ask. Verify checks in code that the answer cites a source and that its numbers are in it.
	ans, err := svc.Ask(ctx, tenant, rag.AskRequest{KB: kb, Question: question, Verify: true})
	if err != nil {
		return err
	}
	fmt.Println(ans.Answer)
	for _, s := range ans.Citations {
		if s.Cited {
			fmt.Printf("  [%d] %s %s\n", s.N, s.File, s.Section)
		}
	}
	return nil
}
