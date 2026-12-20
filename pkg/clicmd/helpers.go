package clicmd

import (
	"bufio"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strings"
	"time"

	"github.com/mrmhthegreat/airouter/v2/pkg/router"
	"github.com/mrmhthegreat/airouter/v2/pkg/sqlopen"
)

// DbFlag registers the standard -db flag. Default is $AIROUTER_DB or ./airouter.db.
// Exported so embedders can register the same flag in their own FlagSet.
func DbFlag(fs *flag.FlagSet) *string {
	def := os.Getenv("AIROUTER_DB")
	if def == "" {
		def = "airouter.db"
	}
	return fs.String("db", def, "SQLite database file")
}

// OpenRouter opens the SQLite store (provider keys encrypted at rest) and
// constructs a Router wired up with a stderr logger. Used by every
// subcommand. Exported so embedders can build the same Router.
func OpenRouter(path string, policy ...router.TenantPolicy) (*router.Router, error) {
	var pol router.TenantPolicy
	if len(policy) > 0 {
		pol = policy[0]
	}
	return OpenRouterOpts(path, pol, HistoryFromEnv())
}

// OpenRouterOpts is OpenRouter with explicit tenant policy and history options.
func OpenRouterOpts(path string, policy router.TenantPolicy, hist router.HistoryOptions) (*router.Router, error) {
	logf := func(f string, a ...any) { fmt.Fprintf(os.Stderr, "[airouter] "+f+"\n", a...) }
	st, _, err := sqlopen.Store(path, logf)
	if err != nil {
		return nil, err
	}
	return router.New(router.Options{Store: st, Logf: logf, TenantPolicy: policy, History: hist})
}

// HistoryFromEnv decides whether the CLI and the server save request history.
// It is ON by default (the whole point of the command line tool and server is to
// keep a record); set AIROUTER_HISTORY=off to turn it off, and
// AIROUTER_HISTORY_RETENTION=90d to delete entries older than that.
func HistoryFromEnv() router.HistoryOptions {
	o := router.HistoryOptions{Enabled: true}
	switch strings.ToLower(strings.TrimSpace(os.Getenv("AIROUTER_HISTORY"))) {
	case "off", "0", "false", "no":
		o.Enabled = false
	}
	if v := strings.TrimSpace(os.Getenv("AIROUTER_HISTORY_RETENTION")); v != "" {
		if d, err := parseAge(v); err == nil {
			o.Retention = d
		}
	}
	return o
}

// parseAge reads "90d", "2w", "36h" or "30m".
func parseAge(s string) (time.Duration, error) {
	s = strings.TrimSpace(strings.ToLower(s))
	for suffix, unit := range map[string]time.Duration{"d": 24 * time.Hour, "w": 7 * 24 * time.Hour} {
		if strings.HasSuffix(s, suffix) {
			var n float64
			if _, err := fmt.Sscan(strings.TrimSuffix(s, suffix), &n); err != nil || n <= 0 {
				return 0, fmt.Errorf("%q is not an age: use 90d, 2w, 36h or 30m", s)
			}
			return time.Duration(n * float64(unit)), nil
		}
	}
	d, err := time.ParseDuration(s)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("%q is not an age: use 90d, 2w, 36h or 30m", s)
	}
	return d, nil
}

// listFlag collects a repeated string flag (-f a.png -f b.pdf).
type listFlag []string

func (l *listFlag) String() string     { return strings.Join(*l, ",") }
func (l *listFlag) Set(v string) error { *l = append(*l, v); return nil }

// ReadSecret reads a secret without echoing it into shell history: from the
// -key flag value if given, else one line from stdin. Exported for embedders.
func ReadSecret(flagVal, what string) (string, error) {
	if flagVal != "" {
		return flagVal, nil
	}
	fmt.Fprintf(os.Stderr, "%s (input is not hidden; paste and press Enter): ", what)
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil && line == "" {
		return "", errors.New("no key given")
	}
	return strings.TrimSpace(line), nil
}

// ReadPromptFromStdinOrArgs returns the prompt from joined args, or from stdin
// when args are empty or "-". Empty result means the user gave nothing.
func ReadPromptFromStdinOrArgs(args []string) (string, error) {
	prompt := strings.Join(args, " ")
	if prompt == "" || prompt == "-" {
		b, err := io.ReadAll(os.Stdin)
		if err != nil {
			return "", err
		}
		prompt = string(b)
	}
	return strings.TrimSpace(prompt), nil
}

// EnvOr returns os.Getenv(k) when set, else def.
func EnvOr(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}

// StdoutIsTerminal reports whether os.Stdout is a character device (a TTY).
func StdoutIsTerminal() bool {
	fi, err := os.Stdout.Stat()
	if err != nil {
		return false
	}
	return fi.Mode()&fs.ModeCharDevice != 0 // Type() also has ModeDevice set, so == never matched
}

// JoinSpace joins args with single spaces — kept as a helper for the speak subcommand.
func JoinSpace(parts []string) string {
	return strings.Join(parts, " ")
}

// FmtDur turns a number of seconds into "1h05m" / "0h02m" style strings.
func FmtDur(sec int64) string { return fmt.Sprintf("%dh%02dm", sec/3600, sec%3600/60) }

// FormatLimit turns an int limit into a human-readable cell value: 0 becomes "—".
func FormatLimit(n int) string {
	if n == 0 {
		return "—"
	}
	return fmt.Sprint(n)
}

// FormatCategoriesLabel pretty-prints the categories list for the stderr banner.
// Mirrors the BootstrapProviders convention: nil = default text, empty = all.
func FormatCategoriesLabel(cats []string) string {
	if cats == nil {
		return "text (default)"
	}
	if len(cats) == 0 {
		return "all"
	}
	return strings.Join(cats, ", ")
}

// parseInterspersed parses flags that appear before OR after positional
// arguments, so both `tenant add acme -limit 5` and `tenant add -limit 5 acme`
// work. (Go's flag package stops at the first positional argument and would
// silently ignore the rest.) After it returns, fs.Args() holds only the
// positional arguments, in order.
func parseInterspersed(fs *flag.FlagSet, args []string) error {
	var pos []string
	for len(args) > 0 {
		if err := fs.Parse(args); err != nil {
			return err
		}
		args = fs.Args()
		if len(args) > 0 {
			pos, args = append(pos, args[0]), args[1:]
		}
	}
	return fs.Parse(pos) // no flags left: this just sets fs.Args() to the positionals
}
