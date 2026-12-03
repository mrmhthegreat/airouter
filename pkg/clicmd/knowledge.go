package clicmd

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"text/tabwriter"

	"github.com/mrmhthegreat/airouter/pkg/rag"
	"github.com/mrmhthegreat/airouter/pkg/types"
)

// Knowledge implements `knowledge create|list|docs|add|rm|search|ask|reindex`:
// your own documents as a searchable knowledge base that models answer from.
//
//	knowledge create NAME [-embed-provider P] [-chunk-tokens 400]
//	knowledge list
//	knowledge add KB FILE...             PDF, DOCX, HTML, Markdown, text
//	knowledge docs KB
//	knowledge rm KB [DOC_ID]             a document, or (without DOC_ID) the whole knowledge base
//	knowledge search KB QUESTION...      the best matching chunks
//	knowledge ask KB QUESTION...         an answer with citations
//	knowledge reindex KB [-embed-provider P]   re-embed everything (to change the embedding model)
func Knowledge(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: knowledge create|list|add|docs|rm|search|ask|reindex   (see: knowledge ask -h)")
	}
	sub, rest := args[0], args[1:]
	fs := flag.NewFlagSet("knowledge "+sub, flag.ExitOnError)
	db := DbFlag(fs)
	tenant := fs.String("tenant", types.DefaultTenantID, "tenant id")
	embedProvider := fs.String("embed-provider", "", "(create, reindex) the embedding provider to use")
	chunkTokens := fs.Int("chunk-tokens", 0, "(create) chunk size in tokens (default 400)")
	k := fs.Int("k", 6, "(search, ask) how many chunks")
	mode := fs.String("mode", "hybrid", "(search, ask) hybrid | vector | keyword")
	provider := fs.String("provider", "", "(ask) chat provider to use")
	conversation := fs.String("conversation", "", "(ask) conversation id, so follow-up questions have context")
	asJSON := fs.Bool("json", false, "JSON output")
	_ = parseInterspersed(fs, rest)

	r, err := OpenRouter(*db)
	if err != nil {
		return err
	}
	svc, err := rag.New(r)
	if err != nil {
		return err
	}
	ctx := context.Background()
	printJSON := func(v any) error {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(v)
	}
	need := func(n int, usage string) error {
		if fs.NArg() < n {
			return errors.New("usage: " + usage)
		}
		return nil
	}
	clip := func(s string, n int) string {
		s = strings.Join(strings.Fields(s), " ")
		if rs := []rune(s); len(rs) > n {
			return string(rs[:n]) + "…"
		}
		return s
	}

	switch sub {
	case "create":
		if err := need(1, "knowledge create NAME"); err != nil {
			return err
		}
		kb, err := svc.CreateKB(ctx, *tenant, rag.CreateOptions{Name: strings.Join(fs.Args(), " "), EmbedProvider: *embedProvider, ChunkTokens: *chunkTokens})
		if err != nil {
			return err
		}
		if *asJSON {
			return printJSON(kb)
		}
		fmt.Printf("created knowledge base %q. Add documents with: knowledge add %s FILE...\n", kb.ID, kb.ID)
		return nil
	case "list":
		kbs, err := svc.ListKBs(ctx, *tenant)
		if err != nil {
			return err
		}
		if *asJSON {
			return printJSON(map[string]any{"knowledge": kbs})
		}
		tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
		if _, err := fmt.Fprintln(tw, "ID\tNAME\tDOCUMENTS\tCHUNKS\tEMBEDDING MODEL"); err != nil {
			return err
		}
		for _, kb := range kbs {
			m := kb.Model
			if m == "" {
				m = "(set by the first document)"
			}
			if _, err := fmt.Fprintf(tw, "%s\t%s\t%d\t%d\t%s\n", kb.ID, kb.Name, kb.Docs, kb.Chunks, m); err != nil {
				return err
			}
		}
		return tw.Flush()
	case "add":
		if err := need(2, "knowledge add KB FILE..."); err != nil {
			return err
		}
		failed := 0
		for _, path := range fs.Args()[1:] {
			data, err := os.ReadFile(path)
			if err != nil {
				fmt.Fprintf(os.Stderr, "%s: %v\n", path, err)
				failed++
				continue
			}
			res, err := svc.Ingest(ctx, *tenant, fs.Arg(0), path, data)
			switch {
			case err != nil:
				fmt.Fprintf(os.Stderr, "%s: %v\n", path, err)
				failed++
			case res.Skipped:
				fmt.Printf("%s: skipped (%s)\n", path, res.Note)
			default:
				verb := "added"
				if res.Replaced {
					verb = "replaced"
				}
				fmt.Printf("%s: %s, %d chunks\n", path, verb, res.Chunks)
			}
		}
		if failed > 0 {
			return fmt.Errorf("%d file(s) failed", failed)
		}
		return nil
	case "docs":
		if err := need(1, "knowledge docs KB"); err != nil {
			return err
		}
		docs, err := svc.ListDocs(ctx, *tenant, fs.Arg(0))
		if err != nil {
			return err
		}
		if *asJSON {
			return printJSON(map[string]any{"documents": docs})
		}
		tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
		if _, err := fmt.Fprintln(tw, "ID\tFILE\tKIND\tCHUNKS\tADDED"); err != nil {
			return err
		}
		for _, d := range docs {
			if _, err := fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%s\n", d.ID, d.Name, d.Kind, d.Chunks, d.CreatedAt.Local().Format("2006-01-02 15:04")); err != nil {
				return err
			}
		}
		return tw.Flush()
	case "rm":
		if err := need(1, "knowledge rm KB [DOC_ID]"); err != nil {
			return err
		}
		if fs.NArg() >= 2 {
			return svc.DeleteDoc(ctx, *tenant, fs.Arg(0), fs.Arg(1))
		}
		return svc.DeleteKB(ctx, *tenant, fs.Arg(0))
	case "search":
		if err := need(2, "knowledge search KB QUESTION..."); err != nil {
			return err
		}
		res, err := svc.Search(ctx, *tenant, rag.SearchRequest{KB: fs.Arg(0), Query: strings.Join(fs.Args()[1:], " "), K: *k, Mode: *mode})
		if err != nil {
			return err
		}
		if *asJSON {
			return printJSON(res)
		}
		if res.Degraded != "" {
			fmt.Fprintln(os.Stderr, "note:", res.Degraded)
		}
		for i, h := range res.Hits {
			where := h.DocName
			if h.Page > 0 {
				where += fmt.Sprintf(" p.%d", h.Page)
			}
			if h.Section != "" {
				where += " · " + h.Section
			}
			fmt.Printf("[%d] %s\n    %s\n", i+1, where, clip(h.Text, 240))
		}
		if len(res.Hits) == 0 {
			fmt.Println("nothing found")
		}
		return nil
	case "ask":
		if err := need(2, "knowledge ask KB QUESTION..."); err != nil {
			return err
		}
		res, err := svc.Ask(ctx, *tenant, rag.AskRequest{KB: fs.Arg(0), Question: strings.Join(fs.Args()[1:], " "), K: *k, Mode: *mode, Provider: *provider, ConversationID: *conversation})
		if err != nil {
			return err
		}
		if *asJSON {
			return printJSON(res)
		}
		fmt.Println(res.Answer)
		if res.Degraded != "" {
			fmt.Fprintln(os.Stderr, "note:", res.Degraded)
		}
		for _, c := range res.Citations {
			if !c.Cited {
				continue
			}
			where := c.File
			if c.Page > 0 {
				where += fmt.Sprintf(" p.%d", c.Page)
			}
			fmt.Printf("  [%d] %s\n", c.N, where)
		}
		return nil
	case "reindex":
		if err := need(1, "knowledge reindex KB [-embed-provider P]"); err != nil {
			return err
		}
		kb, err := svc.Reindex(ctx, *tenant, fs.Arg(0), *embedProvider)
		if err != nil {
			return err
		}
		fmt.Printf("%q now uses %s (%d dimensions)\n", kb.ID, kb.Model, kb.Dims)
		return nil
	}
	return fmt.Errorf("unknown knowledge command %q (create|list|add|docs|rm|search|ask|reindex)", sub)
}
