package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"regexp"
	"runtime"
	"strings"
)

// The airouter command loads a ".env" file from the current directory when it starts,
// so `./airouter serve` works the same as `export`-ing every line first. Rules:
//
//   - A variable that is already set in the real environment is never replaced.
//   - A few names that change how programs are found or run (PATH, LD_*, ...) are
//     ignored, so a stray .env in some directory cannot redirect where airouter
//     looks for pdftotext or tesseract.
//   - No ${VAR} expansion and no multi-line values; that is all most .env files use.
//
// AIROUTER_ENV_FILE=path loads that file instead (it must exist); AIROUTER_ENV_FILE=off
// loads nothing. This lives in the command, not in the library, so programs that embed
// airouter as a Go package never have their environment changed.

const maxEnvFileBytes = 1 << 20

var envKeyRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// envFileChoice says which file to load: "" means none. explicit is true when the
// user named the file, so that a missing file is an error and not just "no .env here".
func envFileChoice(v string) (path string, explicit bool) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "":
		return ".env", false
	case "off", "none", "false", "0", "no":
		return "", false
	}
	return strings.TrimSpace(v), true
}

// deniedEnv reports names a .env file may not set.
func deniedEnv(k string) bool {
	switch k {
	case "PATH", "HOME", "SHELL", "IFS", "BASH_ENV", "ENV", "GODEBUG":
		return true
	}
	return strings.HasPrefix(k, "LD_") || strings.HasPrefix(k, "DYLD_")
}

type envLoad struct {
	Set     []string // variables this file set
	Kept    []string // variables already in the environment, so left alone
	Denied  []string // names that are not allowed in a .env file
	Skipped int      // lines that were not NAME=value
	Loose   bool     // other users can read the file
}

// parseEnvLine reads one NAME=value line (an optional leading "export " is allowed).
// ok is false for blank lines, comments and anything that is not NAME=value.
func parseEnvLine(line string) (key, val string, ok bool) {
	line = strings.TrimSpace(line)
	if line == "" || strings.HasPrefix(line, "#") {
		return "", "", false
	}
	line = strings.TrimPrefix(line, "export ")
	k, v, found := strings.Cut(line, "=")
	k = strings.TrimSpace(k)
	if !found || !envKeyRE.MatchString(k) {
		return "", "", false
	}
	v = strings.TrimSpace(v)
	switch {
	case strings.HasPrefix(v, `"`): // "text with \n \t \" \\ escapes"; anything after the closing quote is a comment
		var b strings.Builder
		for i := 1; i < len(v); i++ {
			c := v[i]
			if c == '"' {
				return k, b.String(), true
			}
			if c == '\\' && i+1 < len(v) {
				i++
				switch v[i] {
				case 'n':
					b.WriteByte('\n')
				case 't':
					b.WriteByte('\t')
				default:
					b.WriteByte(v[i])
				}
				continue
			}
			b.WriteByte(c)
		}
		return k, b.String(), true // no closing quote: take the rest as it is
	case strings.HasPrefix(v, `'`): // literal text
		if end := strings.IndexByte(v[1:], '\''); end >= 0 {
			return k, v[1 : 1+end], true
		}
		return k, v[1:], true
	}
	if i := strings.Index(v, " #"); i >= 0 { // an unquoted value ends at " #"
		v = strings.TrimSpace(v[:i])
	}
	return k, v, true
}

// loadDotEnv reads path and sets the variables that are not already set.
func loadDotEnv(path string) (*envLoad, error) {
	// #nosec G703 -- path is chosen by whoever starts the program (AIROUTER_ENV_FILE, or ./.env);
	// that person can already read every file airouter can. No request from a client reaches it.
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }() // read-only: a failed close loses nothing
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if st.IsDir() {
		return nil, errors.New("is a directory")
	}
	if st.Size() > maxEnvFileBytes {
		return nil, fmt.Errorf("file is larger than %d bytes", maxEnvFileBytes)
	}
	res := &envLoad{Loose: runtime.GOOS != "windows" && st.Mode().Perm()&0o077 != 0}
	sc := bufio.NewScanner(io.LimitReader(f, maxEnvFileBytes+1))
	sc.Buffer(make([]byte, 0, 64*1024), maxEnvFileBytes)
	first := true
	for sc.Scan() {
		line := sc.Text()
		if first { // a byte-order mark from Windows editors would hide the first name
			line, first = strings.TrimPrefix(line, "\ufeff"), false
		}
		k, v, ok := parseEnvLine(line)
		if !ok {
			if t := strings.TrimSpace(line); t != "" && !strings.HasPrefix(t, "#") {
				res.Skipped++
			}
			continue
		}
		switch {
		case deniedEnv(k):
			res.Denied = append(res.Denied, k)
		default:
			if _, set := os.LookupEnv(k); set {
				res.Kept = append(res.Kept, k)
			} else if err := os.Setenv(k, v); err == nil {
				res.Set = append(res.Set, k)
			}
		}
	}
	return res, sc.Err()
}

// startupEnv loads the .env file before any command runs. Only `serve` reports what it
// did (names only, never values), so the output of other commands stays clean.
func startupEnv(args []string) {
	path, explicit := envFileChoice(os.Getenv("AIROUTER_ENV_FILE"))
	if path == "" {
		return
	}
	res, err := loadDotEnv(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) && !explicit {
			return // no .env here: nothing to do
		}
		fmt.Fprintf(os.Stderr, "airouter: cannot read %s: %v\n", path, err)
		if explicit {
			os.Exit(1)
		}
		return
	}
	if len(args) == 0 || args[0] != "serve" {
		return
	}
	fmt.Fprintf(os.Stderr, "note: loaded %d variable(s) from %s (variables already set in the environment are kept)\n", len(res.Set), path)
	if len(res.Denied) > 0 {
		fmt.Fprintf(os.Stderr, "note: %s: ignored %s (not allowed in an env file)\n", path, strings.Join(res.Denied, ", "))
	}
	if res.Skipped > 0 {
		fmt.Fprintf(os.Stderr, "note: %s: %d line(s) are not NAME=value and were skipped\n", path, res.Skipped)
	}
	if res.Loose {
		fmt.Fprintf(os.Stderr, "note: %s can be read by other users; it holds secrets, so run: chmod 600 %s\n", path, path)
	}
}
