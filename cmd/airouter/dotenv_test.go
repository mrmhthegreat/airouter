package main

import (
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

func TestParseEnvLine(t *testing.T) {
	cases := []struct {
		line, key, val string
		ok             bool
	}{
		{"A=1", "A", "1", true},
		{"  A = 1  ", "A", "1", true},
		{"export A=1", "A", "1", true},
		{"A=", "A", "", true},
		{`A="hello world"`, "A", "hello world", true},
		{`A="line1\nline2 \"q\" \\"`, "A", "line1\nline2 \"q\" \\", true},
		{`A="x" # comment`, "A", "x", true},
		{`A='raw \n $HOME'`, "A", `raw \n $HOME`, true},
		{"A=value # comment", "A", "value", true},
		{"A=va#lue", "A", "va#lue", true}, // only " #" starts a comment
		{"A=b=c", "A", "b=c", true},       // only the first = splits
		{"URL=https://x.test/a?b=1#f", "URL", "https://x.test/a?b=1#f", true},
		{"# A=1", "", "", false},
		{"", "", "", false},
		{"1A=x", "", "", false},
		{"A B=x", "", "", false},
		{"just words", "", "", false},
	}
	for _, c := range cases {
		k, v, ok := parseEnvLine(c.line)
		if ok != c.ok || k != c.key || v != c.val {
			t.Errorf("%q -> (%q, %q, %v), want (%q, %q, %v)", c.line, k, v, ok, c.key, c.val, c.ok)
		}
	}
}

func TestEnvFileChoice(t *testing.T) {
	for in, want := range map[string]struct {
		path     string
		explicit bool
	}{
		"":           {".env", false},
		"  ":         {".env", false},
		"off":        {"", false},
		"NONE":       {"", false},
		"0":          {"", false},
		"/etc/a.env": {"/etc/a.env", true},
	} {
		if p, e := envFileChoice(in); p != want.path || e != want.explicit {
			t.Errorf("%q -> (%q, %v), want %+v", in, p, e, want)
		}
	}
}

func writeEnv(t *testing.T, mode os.FileMode, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), ".env")
	if err := os.WriteFile(p, []byte(body), mode); err != nil {
		t.Fatal(err)
	}
	return p
}

func forget(t *testing.T, names ...string) {
	t.Helper()
	for _, n := range names {
		_ = os.Unsetenv(n)
	}
	t.Cleanup(func() {
		for _, n := range names {
			_ = os.Unsetenv(n)
		}
	})
}

func TestLoadDotEnvSetsVariables(t *testing.T) {
	forget(t, "AIR_T_ADMIN", "AIR_T_KEY", "AIR_T_QUOTED")
	p := writeEnv(t, 0o600, "\ufeff# keys\nAIR_T_ADMIN=secret\nexport AIR_T_KEY=abc # note\nAIR_T_QUOTED=\"a b\"\nnot a line\n")
	res, err := loadDotEnv(p)
	if err != nil {
		t.Fatal(err)
	}
	if os.Getenv("AIR_T_ADMIN") != "secret" || os.Getenv("AIR_T_KEY") != "abc" || os.Getenv("AIR_T_QUOTED") != "a b" {
		t.Fatalf("variables not set (a byte-order mark must not hide the first one): %v", res)
	}
	if !reflect.DeepEqual(res.Set, []string{"AIR_T_ADMIN", "AIR_T_KEY", "AIR_T_QUOTED"}) || res.Skipped != 1 {
		t.Fatalf("%+v", res)
	}
}

func TestRealEnvironmentWins(t *testing.T) {
	t.Setenv("AIR_T_WINS", "from-shell")
	t.Setenv("AIR_T_EMPTY", "") // set but empty still counts as set
	forget(t, "AIR_T_NEW")
	p := writeEnv(t, 0o600, "AIR_T_WINS=from-file\nAIR_T_EMPTY=from-file\nAIR_T_NEW=from-file\n")
	res, err := loadDotEnv(p)
	if err != nil {
		t.Fatal(err)
	}
	if os.Getenv("AIR_T_WINS") != "from-shell" || os.Getenv("AIR_T_EMPTY") != "" || os.Getenv("AIR_T_NEW") != "from-file" {
		t.Fatalf("the file must not replace variables that are already set: %+v", res)
	}
	if !reflect.DeepEqual(res.Kept, []string{"AIR_T_WINS", "AIR_T_EMPTY"}) {
		t.Fatalf("%+v", res)
	}
}

func TestDangerousNamesAreIgnored(t *testing.T) {
	t.Setenv("PATH", os.Getenv("PATH"))
	before := os.Getenv("PATH")
	forget(t, "LD_PRELOAD", "DYLD_INSERT_LIBRARIES", "BASH_ENV")
	p := writeEnv(t, 0o600, "PATH=/tmp/evil\nLD_PRELOAD=/tmp/evil.so\nDYLD_INSERT_LIBRARIES=/x\nBASH_ENV=/tmp/x\nHOME=/tmp\n")
	res, err := loadDotEnv(p)
	if err != nil {
		t.Fatal(err)
	}
	if os.Getenv("PATH") != before || os.Getenv("LD_PRELOAD") != "" || os.Getenv("BASH_ENV") != "" {
		t.Fatal("a .env file must not be able to change PATH or preload libraries")
	}
	if len(res.Denied) != 5 || len(res.Set) != 0 {
		t.Fatalf("%+v", res)
	}
}

func TestLooseFilePermissionsAreReported(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("permission bits mean nothing on Windows")
	}
	forget(t, "AIR_T_P")
	p := writeEnv(t, 0o644, "AIR_T_P=1\n")
	if err := os.Chmod(p, 0o644); err != nil {
		t.Fatal(err)
	}
	if res, _ := loadDotEnv(p); !res.Loose {
		t.Error("a world-readable .env should be reported")
	}
	if err := os.Chmod(p, 0o600); err != nil {
		t.Fatal(err)
	}
	if res, _ := loadDotEnv(p); res.Loose {
		t.Error("a 0600 .env is fine")
	}
}

func TestLoadDotEnvRefusesBadFiles(t *testing.T) {
	if _, err := loadDotEnv(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Error("a missing file is an error (the caller decides if that matters)")
	}
	if _, err := loadDotEnv(t.TempDir()); err == nil {
		t.Error("a directory is not an env file")
	}
	big := writeEnv(t, 0o600, "A="+strings.Repeat("x", maxEnvFileBytes))
	if _, err := loadDotEnv(big); err == nil {
		t.Error("a huge file must be refused")
	}
}
