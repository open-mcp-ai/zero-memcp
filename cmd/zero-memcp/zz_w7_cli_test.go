package main

import (
	"bytes"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
)

func TestW7DaemonArgs(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	path := filepath.Join(home, "test config.toml")
	if err := os.WriteFile(path, []byte("[[user]]\nname = \"alice\"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ data, want string }{
		{"", filepath.Join(home, ".zero-memcp", "data")},
		{"~/my data", filepath.Join(home, "my data")},
	} {
		const cfg = "~/test config.toml"
		dir, err := resolveDataDir(tc.data, cfg)
		if err != nil {
			t.Fatal(err)
		}
		want := []string{"serve", "-data", tc.want, "-config", path}
		if got := daemonArgs(cfg, dir); dir != tc.want || !slices.Equal(got, want) {
			t.Errorf("dir=%q args=%q want %q", dir, got, want)
		}
	}
	if got := daemonArgs("", "data"); !slices.Equal(got, []string{"serve", "-data", "data"}) {
		t.Errorf("args=%q", got)
	}
}

func TestW7CLIArgs(t *testing.T) {
	if s := os.Getenv("ZERO_MEMCP_W7_TEST_COMMAND"); s != "" {
		os.Args = []string{"zero-memcp", s}
		if s == "daemon" {
			os.Args = append(os.Args, "status")
		}
		os.Args = append(os.Args, "extra", "-data", "unused")
		main()
		return
	}
	for _, s := range []string{"serve", "daemon", "passwd"} {
		cmd := exec.Command(os.Args[0], "-test.run=^TestW7CLIArgs$")
		cmd.Env = append(os.Environ(), "ZERO_MEMCP_W7_TEST_COMMAND="+s)
		out, err := cmd.CombinedOutput()
		if err == nil || cmd.ProcessState.ExitCode() != 2 || !bytes.Contains(out, []byte("unexpected positional")) {
			t.Errorf("%s: %v %s", s, err, out)
		}
	}
}

func TestW7ParseBytes(t *testing.T) {
	for _, s := range []string{"NaN", "Inf", "-1", "9223372036854775808", "1e20GiB"} {
		if _, err := parseBytes(s); err == nil {
			t.Errorf("accepted %q", s)
		}
	}
	for s, want := range map[string]int64{"9223372036854775807": math.MaxInt64, "1.5KiB": 1536} {
		if n, err := parseBytes(s); err != nil || n != want {
			t.Errorf("%q: %d %v", s, n, err)
		}
	}
}
