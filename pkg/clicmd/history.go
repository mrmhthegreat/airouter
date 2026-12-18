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
	"time"

	"github.com/mrmhthegreat/airouter/v2/pkg/types"
)

// History implements `history list|show|rm|purge|conversations`: the saved
// requests and responses (prompts, answers, provider and model).
//
// Args:
//
//	["list", "-conversation", "c1", "-q", "invoice", "-limit", "20"]
//	["show", "ID"]                            full entry: messages, answer, attempts
//	["rm", "ID"] / ["rm", "-conversation", "c1"] / ["rm", "-before", "2026-01-01"] / ["rm", "-all"]
//	["purge", "-older-than", "90d"]           every tenant (operator)
//	["conversations"]
func History(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: history list|show ID|rm ID|purge|conversations   (see: history list -h)")
	}
	sub, rest := args[0], args[1:]
	fs := flag.NewFlagSet("history "+sub, flag.ExitOnError)
	db := DbFlag(fs)
	tenant := fs.String("tenant", types.DefaultTenantID, "tenant id")
	kind := fs.String("kind", "", "(list) chat | speak | transcribe | embed")
	provider := fs.String("provider", "", "(list) only this provider")
	model := fs.String("model", "", "(list) only this model")
	conversation := fs.String("conversation", "", "(list, rm) only this conversation")
	status := fs.String("status", "", "(list) ok | error")
	q := fs.String("q", "", "(list) text in the prompt, system prompt or answer")
	since := fs.String("since", "", "(list) from this date, e.g. 2026-11-20")
	until := fs.String("until", "", "(list) up to this date")
	limit := fs.Int("limit", 20, "(list, conversations) how many")
	asJSON := fs.Bool("json", false, "JSON output")
	before := fs.String("before", "", "(rm) entries before this date")
	all := fs.Bool("all", false, "(rm) every entry of the tenant")
	olderThan := fs.String("older-than", "", "(purge) age, e.g. 90d, 2w, 36h")
	_ = parseInterspersed(fs, rest)

	r, err := OpenRouter(*db)
	if err != nil {
		return err
	}
	ctx := context.Background()
	when := func(v string) (time.Time, error) {
		if v == "" {
			return time.Time{}, nil
		}
		if t, err := time.Parse(time.RFC3339, v); err == nil {
			return t, nil
		}
		t, err := time.Parse("2006-01-02", v)
		if err != nil {
			return t, fmt.Errorf("%q is not a date: use 2026-11-20", v)
		}
		return t, nil
	}
	printJSON := func(v any) error {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(v)
	}

	switch sub {
	case "list":
		qq := types.HistoryQuery{TenantID: *tenant, Kind: *kind, Provider: *provider, Model: *model, ConversationID: *conversation, Status: *status, Search: *q, Limit: *limit}
		if qq.Since, err = when(*since); err != nil {
			return err
		}
		if qq.Until, err = when(*until); err != nil {
			return err
		}
		es, next, err := r.ListHistory(ctx, qq)
		if err != nil {
			return err
		}
		if *asJSON {
			return printJSON(map[string]any{"entries": es, "next_cursor": next})
		}
		tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "ID\tTIME\tKIND\tCONVERSATION\tPROVIDER / MODEL\tSTATUS\tPROMPT")
		for _, e := range es {
			prompt := strings.Join(strings.Fields(e.Prompt), " ")
			if len([]rune(prompt)) > 60 {
				prompt = string([]rune(prompt)[:60]) + "…"
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s / %s\t%s\t%s\n", e.ID, e.CreatedAt.Local().Format("2006-01-02 15:04"), e.Kind, e.ConversationID, e.Provider, e.Model, e.Status, prompt)
		}
		if err := tw.Flush(); err != nil {
			return err
		}
		if next != "" {
			fmt.Fprintf(os.Stderr, "(more entries: raise -limit, or narrow with -since / -q)\n")
		}
		return nil
	case "show":
		if fs.NArg() != 1 {
			return errors.New("usage: history show ID")
		}
		e, err := r.GetHistory(ctx, *tenant, fs.Arg(0))
		if err != nil {
			return err
		}
		if *asJSON {
			return printJSON(e)
		}
		fmt.Printf("%s   %s   %s   %s / %s   %s   %d tokens, %dms\n", e.ID, e.CreatedAt.Local().Format("2006-01-02 15:04:05"), e.Kind, e.Provider, e.Model, e.Status, e.Tokens, e.LatencyMS)
		if e.ConversationID != "" {
			fmt.Println("conversation:", e.ConversationID)
		}
		if e.System != "" {
			fmt.Printf("\n[system]\n%s\n", e.System)
		}
		for _, m := range e.Messages {
			fmt.Printf("\n[%s]\n%s\n", m.Role, m.Content)
		}
		for _, a := range e.Attachments {
			fmt.Printf("  attachment %s (%s, %d bytes): %s %s\n", a.Filename, a.Kind, a.Size, a.Handling, a.Note)
		}
		if e.Status == "ok" {
			fmt.Printf("\n[answer]\n%s\n", e.Response)
		} else {
			fmt.Printf("\n[error]\n%s\n", e.Error)
		}
		for _, a := range e.Attempts {
			fmt.Printf("  failed attempt: %s: %s\n", a.Provider, a.Error)
		}
		if e.Truncated {
			fmt.Println("\n(the prompt or answer was cut to the size limit when saved)")
		}
		return nil
	case "rm", "delete":
		d := types.HistoryDelete{ConversationID: *conversation, All: *all, IDs: fs.Args()}
		if d.Before, err = when(*before); err != nil {
			return err
		}
		n, err := r.DeleteHistory(ctx, *tenant, d)
		if err != nil {
			return err
		}
		fmt.Printf("deleted %d entries\n", n)
		return nil
	case "purge":
		if *olderThan == "" {
			return errors.New("usage: history purge -older-than 90d   (removes entries of EVERY tenant older than that)")
		}
		age, err := parseAge(*olderThan)
		if err != nil {
			return err
		}
		n, err := r.PurgeHistory(ctx, age)
		if err != nil {
			return err
		}
		fmt.Printf("purged %d entries older than %s\n", n, *olderThan)
		return nil
	case "conversations":
		cs, err := r.Conversations(ctx, *tenant, *limit)
		if err != nil {
			return err
		}
		if *asJSON {
			return printJSON(map[string]any{"conversations": cs})
		}
		tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "CONVERSATION\tENTRIES\tFIRST\tLAST\tLAST MODEL")
		for _, c := range cs {
			fmt.Fprintf(tw, "%s\t%d\t%s\t%s\t%s / %s\n", c.ConversationID, c.Entries, c.FirstAt.Local().Format("2006-01-02 15:04"), c.LastAt.Local().Format("2006-01-02 15:04"), c.LastProvider, c.LastModel)
		}
		return tw.Flush()
	}
	return fmt.Errorf("unknown history command %q (list, show, rm, purge, conversations)", sub)
}
