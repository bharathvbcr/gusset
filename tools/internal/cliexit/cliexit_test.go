package cliexit

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
	"testing"
)

func TestExitConstants(t *testing.T) {
	if Clean != 0 {
		t.Errorf("Clean = %d, want 0", Clean)
	}
	if Failed != 1 {
		t.Errorf("Failed = %d, want 1", Failed)
	}
	if Usage != 2 {
		t.Errorf("Usage = %d, want 2", Usage)
	}
	if Findings != 3 {
		t.Errorf("Findings = %d, want 3", Findings)
	}
}

func TestErrorConstructorsAndUnwrap(t *testing.T) {
	if FailedErr(nil) != nil || UsageErr(nil) != nil || FindingsErr(nil) != nil {
		t.Fatal("wrapping nil must return nil")
	}

	sentinel := errors.New("sentinel")
	cases := []struct {
		name string
		err  error
		want int
	}{
		{"FailedErr", FailedErr(sentinel), Failed},
		{"Failedf", Failedf("wrap: %w", sentinel), Failed},
		{"UsageErr", UsageErr(sentinel), Usage},
		{"Usagef", Usagef("wrap: %w", sentinel), Usage},
		{"FindingsErr", FindingsErr(sentinel), Findings},
		{"Findingsf", Findingsf("wrap: %w", sentinel), Findings},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := Code(tc.err); got != tc.want {
				t.Errorf("Code(%v) = %d, want %d", tc.err, got, tc.want)
			}
			if !errors.Is(tc.err, sentinel) {
				t.Errorf("errors.Is(%v, sentinel) = false, want true", tc.err)
			}
		})
	}
}

func TestCodeClassificationAndPrecedence(t *testing.T) {
	plainErr := errors.New("io error")
	usageErr := Usagef("bad flag")
	findingsErr := Findingsf("violation found")

	cases := []struct {
		name string
		err  error
		want int
	}{
		{"nil", nil, Clean},
		{"flag.ErrHelp", flag.ErrHelp, Clean},
		{"wrapped flag.ErrHelp", fmt.Errorf("parse: %w", flag.ErrHelp), Clean},
		{"plain error", plainErr, Failed},
		{"usage error", usageErr, Usage},
		{"findings error", findingsErr, Findings},
		{"wrapped findings error", fmt.Errorf("gate: %w", findingsErr), Findings},
		{"wrapped usage error", fmt.Errorf("cli: %w", usageErr), Usage},
		// Precedence: operational failure (1) must outrank findings (3) in either order.
		{"findings then plain error", errors.Join(findingsErr, plainErr), Failed},
		{"plain error then findings", errors.Join(plainErr, findingsErr), Failed},
		{"findings then FailedErr", errors.Join(findingsErr, FailedErr(plainErr)), Failed},
		{"FailedErr then findings", errors.Join(FailedErr(plainErr), findingsErr), Failed},
		{"findings then usage", errors.Join(findingsErr, usageErr), Usage},
		{"usage then findings", errors.Join(usageErr, findingsErr), Usage},
		{"only findings joined", errors.Join(Findingsf("v1"), Findingsf("v2")), Findings},
		{"nested join failure outranks findings", errors.Join(Findingsf("v1"), errors.Join(Findingsf("v2"), plainErr)), Failed},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := Code(tc.err); got != tc.want {
				t.Errorf("Code(%v) = %d, want %d", tc.err, got, tc.want)
			}
		})
	}
}

func TestCombinePrecedence(t *testing.T) {
	cases := []struct {
		codes []int
		want  int
	}{
		{nil, Clean},
		{[]int{Clean, Clean}, Clean},
		{[]int{Clean, Findings}, Findings},
		{[]int{Findings, Clean}, Findings},
		{[]int{Findings, Usage}, Usage},
		{[]int{Usage, Findings}, Usage},
		{[]int{Findings, Failed}, Failed},
		{[]int{Failed, Findings}, Failed},
		{[]int{Usage, Failed}, Failed},
		{[]int{Failed, Usage}, Failed},
		{[]int{Clean, Findings, Usage, Failed}, Failed},
	}
	for _, tc := range cases {
		if got := Combine(tc.codes...); got != tc.want {
			t.Errorf("Combine(%v) = %d, want %d", tc.codes, got, tc.want)
		}
	}
}

func TestParseFlags(t *testing.T) {
	newFS := func() (*flag.FlagSet, *int) {
		fs := NewFlagSet("demo")
		n := fs.Int("n", 0, "count")
		return fs, n
	}

	t.Run("valid flags", func(t *testing.T) {
		fs, n := newFS()
		var stdout bytes.Buffer
		help, err := ParseFlags(fs, []string{"-n", "5", "pos"}, &stdout, nil)
		if help || err != nil {
			t.Fatalf("got help=%v err=%v, want false nil", help, err)
		}
		if *n != 5 || fs.NArg() != 1 || fs.Arg(0) != "pos" {
			t.Fatalf("got n=%d args=%v, want 5 [pos]", *n, fs.Args())
		}
		if stdout.Len() != 0 {
			t.Errorf("unexpected stdout: %q", stdout.String())
		}
	})

	for _, flagName := range []string{"-h", "-help", "--help"} {
		t.Run("help "+flagName+" custom usage", func(t *testing.T) {
			fs, _ := newFS()
			var stdout bytes.Buffer
			help, err := ParseFlags(fs, []string{flagName}, &stdout, func(w io.Writer) {
				fmt.Fprintln(w, "usage: demo [-n N]")
			})
			if !help || err != nil {
				t.Fatalf("got help=%v err=%v, want true nil", help, err)
			}
			if !strings.Contains(stdout.String(), "usage: demo [-n N]") {
				t.Errorf("stdout = %q, want custom usage", stdout.String())
			}
		})
	}

	t.Run("help default usage", func(t *testing.T) {
		fs, _ := newFS()
		var stdout bytes.Buffer
		help, err := ParseFlags(fs, []string{"-help"}, &stdout, nil)
		if !help || err != nil {
			t.Fatalf("got help=%v err=%v, want true nil", help, err)
		}
		if !strings.Contains(stdout.String(), "-n int") {
			t.Errorf("stdout = %q, want flag defaults", stdout.String())
		}
	})

	t.Run("unknown flag", func(t *testing.T) {
		fs, _ := newFS()
		var stdout bytes.Buffer
		help, err := ParseFlags(fs, []string{"-unknown"}, &stdout, nil)
		if help || err == nil {
			t.Fatalf("got help=%v err=%v, want false non-nil", help, err)
		}
		if got := Code(err); got != Usage {
			t.Errorf("Code(err) = %d, want %d (Usage)", got, Usage)
		}
		if stdout.Len() != 0 {
			t.Errorf("unexpected stdout on error: %q", stdout.String())
		}
	})

	t.Run("bad flag value", func(t *testing.T) {
		fs, _ := newFS()
		var stdout bytes.Buffer
		help, err := ParseFlags(fs, []string{"-n", "notanint"}, &stdout, nil)
		if help || err == nil {
			t.Fatalf("got help=%v err=%v, want false non-nil", help, err)
		}
		if got := Code(err); got != Usage {
			t.Errorf("Code(err) = %d, want %d (Usage)", got, Usage)
		}
	})
}
