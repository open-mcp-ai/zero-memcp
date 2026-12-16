package config

import (
	"testing"
	"time"
)

const w7User = "[[user]]\nname = \"alice\"\n"

func TestW7MaintenanceDefaults(t *testing.T) {
	for _, tc := range []struct {
		input    string
		interval time.Duration
		count    int
		gc       time.Duration
	}{
		{"[commit]\n[gc]\n", 30 * time.Second, 50, 24 * time.Hour},
		{"[commit]\ninterval = \"0s\"\n", 0, 50, 24 * time.Hour},
		{"[commit]\ncount = 0\n[gc]\ninterval = \"0s\"\n", 30 * time.Second, 0, 0},
	} {
		f := mustParse(t, tc.input+w7User)
		if f.Commit.Interval != tc.interval || f.Commit.Count != tc.count || f.GC.Interval != tc.gc {
			t.Errorf("%q: commit=%+v gc=%+v", tc.input, f.Commit, f.GC)
		}
	}
}

func TestW7InvalidSettings(t *testing.T) {
	for _, input := range []string{"[commit]\ncount = -1", "[semantic]\nbatch_size = -1", "[gc]\ninterval = \"\""} {
		if _, err := ParseFile([]byte(input + "\n" + w7User)); err == nil {
			t.Errorf("accepted %q", input)
		}
	}
}

func TestW7NumericLiterals(t *testing.T) {
	for _, s := range []string{"NaN", "+Inf", "-Inf", "9223372036854775808", "0x1.ep2"} {
		if _, err := parseValue(s, 1); err == nil {
			t.Errorf("accepted %q", s)
		}
	}
	for _, s := range []string{"0.25", "1e-2"} {
		if _, err := parseValue(s, 1); err != nil {
			t.Error(err)
		}
	}
}
