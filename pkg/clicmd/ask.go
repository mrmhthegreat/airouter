package clicmd

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/mrmhthegreat/airouter/v2/pkg/router"
	"github.com/mrmhthegreat/airouter/v2/pkg/server"
	"github.com/mrmhthegreat/airouter/v2/pkg/types"
)

// Ask implements `ask [flags] PROMPT...`. Calls *airouter.Client.Generate.
// Output format (in priority order):
//
//	-envelope          full Response as JSON (text + provider + tokens + attempts)
//	-json              ask the model for JSON and pretty-print only that JSON
//	-text              raw text only, no [provider] footer on stderr
//	default            text on stdout + a [provider / model, N tokens, Xms] footer on stderr
//	                  when stdout is a terminal. If stdout is piped, no footer.
//
// Args:
//
//	["What is the capital of France?"]               → text answer + footer
//	["-system", "Be terse.", "What is 2+2?"]        → with system prompt
//	["-json", "Return {\"x\": 5}"]                  → JSON-only output
//	["-provider", "groq-openai/gpt-oss-120b", "..."] → pin one provider
//	["-tenant", "acme", "..."]                      → use this tenant's quota
//	[]                                              → reads prompt from stdin
func Ask(args []string) error {
	fs := flag.NewFlagSet("ask", flag.ExitOnError)
	db := DbFlag(fs)
	tenant := fs.String("tenant", types.DefaultTenantID, "tenant id")
	system := fs.String("system", "", "system prompt")
	asJSON := fs.Bool("json", false, "ask the model for JSON and print only that JSON")
	envelope := fs.Bool("envelope", false, "print the full response (provider, model, tokens, attempts) as JSON")
	asText := fs.Bool("text", false, "raw text only (no provider footer on stderr)")
	provider := fs.String("provider", "", "pin one provider by name")
	strategy := fs.String("strategy", "", "priority | spread")
	maxTok := fs.Int("max-tokens", 0, "max output tokens")
	var files listFlag
	fs.Var(&files, "f", "attach a file: image, PDF, audio, text or Word .docx (repeatable). Only models that can take it are used; PDFs and documents are read as text by the others")
	attachMode := fs.String("attach-mode", "", "native (never convert files to text) | text (read PDFs and documents as text) | empty = automatic")
	conversation := fs.String("conversation", "", "conversation id: groups this with other requests in the saved history")
	histTurns := fs.Int("history", 0, "put the last N turns of --conversation (from saved history) in front of the prompt")
	noHistory := fs.Bool("no-history", false, "do not save this request")
	_ = fs.Parse(args)

	prompt, err := ReadPromptFromStdinOrArgs(fs.Args())
	if err != nil {
		return err
	}
	if prompt == "" {
		return fmt.Errorf("no prompt given (pass it as an argument or on stdin)")
	}

	r, err := OpenRouter(*db)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	var atts []types.Attachment
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			return err
		}
		atts = append(atts, types.Attachment{Filename: filepath.Base(f), Data: data})
	}
	resp, err := r.Generate(ctx, types.Request{
		TenantID: *tenant, System: *system, Prompt: prompt,
		JSON: *asJSON, Provider: *provider, Strategy: *strategy, MaxTokens: *maxTok,
		Attachments: atts, AttachMode: *attachMode, ConversationID: *conversation, HistoryTurns: *histTurns, NoHistory: *noHistory,
	})
	if err != nil {
		return err
	}

	switch {
	case *envelope:
		out, _ := json.MarshalIndent(resp, "", "  ")
		fmt.Println(string(out))
	case *asJSON:
		var v any
		_ = json.Unmarshal(resp.JSON, &v)
		out, _ := json.MarshalIndent(v, "", "  ")
		fmt.Println(string(out))
	default:
		fmt.Println(resp.Text)
	}

	if !*asText && !*envelope && !*asJSON && stdoutIsTerminal() {
		fmt.Fprintf(os.Stderr, "[%s / %s, %d tokens, %dms]\n", resp.Provider, resp.Model, resp.Tokens, resp.LatencyMS)
		for _, a := range resp.Attachments {
			how := "sent to the model"
			if a.Handling == types.HandledText {
				how = fmt.Sprintf("read as text (%d characters)", a.Chars)
			}
			if a.Note != "" {
				how += ": " + a.Note
			}
			fmt.Fprintf(os.Stderr, "  %s: %s\n", a.Filename, how)
		}
		if resp.ID != "" {
			fmt.Fprintf(os.Stderr, "  saved as %s\n", resp.ID)
		}
	}
	return nil
}

// stdoutIsTerminal reports whether os.Stdout is a character device (a TTY).
// Implemented without golang.org/x/term to keep the dependency list small.
func stdoutIsTerminal() bool {
	fi, err := os.Stdout.Stat()
	if err != nil {
		return false
	}
	return fi.Mode()&fs.ModeCharDevice != 0 // Type() also has ModeDevice set, so == never matched
}

// Serve implements `serve [-addr :8080]`. Runs the airouter HTTP API + web UI
// as a standalone server. The same handler can be mounted inside another
// program via airouter.Client.Handler(token) — see examples/embedded_full for
// an example of mounting it at a prefix.
//
// Args:
//
//	["-addr", ":8080"]                  listen address (default :8080)
//	["-cors", "*"]                      allowed browser origins (default: off)
//	["-allow-tenant-urls"]              let tenants add providers with any base URL
//	["-block-tenant-ollama"]            don't let tenants use this server's Ollama
//	["-max-tenant-models", "100"]       most models one tenant may add
//	["-history=false"]                  do not save requests and responses (default: saved)
//	["-history-retention", "90d"]       delete saved history older than this
func Serve(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	db := DbFlag(fs)
	addr := fs.String("addr", ":8080", "listen address")
	cors := fs.String("cors", os.Getenv("AIROUTER_CORS"), "allowed browser origins, comma-separated, or * (default: off)")
	allowURLs := fs.Bool("allow-tenant-urls", os.Getenv("AIROUTER_ALLOW_TENANT_URLS") == "1", "let tenants add models with ANY base URL (default: only catalog providers; custom URLs let a tenant aim the server at internal hosts)")
	blockOllama := fs.Bool("block-tenant-ollama", false, "do not let tenants use this server's Ollama")
	maxModels := fs.Int("max-tenant-models", 100, "most models one tenant may add")
	hist := HistoryFromEnv()
	history := fs.Bool("history", hist.Enabled, "save every request and response in the database (AIROUTER_HISTORY=off turns it off)")
	retention := fs.String("history-retention", os.Getenv("AIROUTER_HISTORY_RETENTION"), "delete saved history older than this, e.g. 90d (default: keep until deleted)")
	_ = fs.Parse(args)
	hist.Enabled = *history
	if *retention != "" {
		d, err := parseAge(*retention)
		if err != nil {
			return err
		}
		hist.Retention = d
	}

	r, err := OpenRouterOpts(*db, router.TenantPolicy{AllowCustomBaseURL: *allowURLs, BlockOllama: *blockOllama, MaxProviders: *maxModels}, hist)
	if err != nil {
		return err
	}
	admin := os.Getenv("AIROUTER_ADMIN_TOKEN")
	if admin == "" {
		fmt.Fprintln(os.Stderr, "note: AIROUTER_ADMIN_TOKEN is not set → admin endpoints are disabled; use the CLI.")
	}
	if hist.Enabled {
		msg := "note: history is ON: prompts and responses are saved in the database (tenants can opt out; -history=false turns it off"
		if hist.Retention > 0 {
			msg += "; entries older than " + hist.Retention.String() + " are deleted"
		}
		fmt.Fprintln(os.Stderr, msg+")")
	}
	ts, _ := r.Store().ListTenants(context.Background())
	if len(ts) <= 1 {
		fmt.Fprintln(os.Stderr, "note: no tenant keys yet. Create one:  tenant add NAME")
	}

	srv := &http.Server{
		Addr:              *addr,
		Handler:           server.WithCORS(server.NewHandler(r, admin), *cors),
		ReadHeaderTimeout: 10 * time.Second,
		WriteTimeout:      4 * time.Minute,
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		<-ctx.Done()
		sh, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = srv.Shutdown(sh)
	}()
	base := localURL(*addr)
	fmt.Fprintf(os.Stderr, "airouter listening on %s (db: %s)\n  web UI:        %s/\n  OpenAI base:   %s/v1\n", *addr, *db, base, base)
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	<-drained // ListenAndServe returns at once; let the requests in progress finish
	return nil
}

// localURL is the address to open in a browser on this machine for a listen address.
func localURL(addr string) string {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return "http://" + addr
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "localhost"
	}
	return "http://" + net.JoinHostPort(host, port)
}
