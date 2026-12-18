package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

type envList []string

func (e *envList) String() string { return strings.Join(*e, ",") }

func (e *envList) Set(v string) error {
	if k, _, ok := strings.Cut(v, "="); !ok || k == "" {
		return fmt.Errorf("-env %q: want KEY=VALUE", v)
	}
	*e = append(*e, v)
	return nil
}

func runTestFiltered(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("test-filtered", flag.ContinueOnError)
	fs.SetOutput(stderr)
	minPassed := fs.Int("min-passed", 1, "minimum number of tests that must pass")
	kind := fs.String("kind", "auto", "runner kind: auto, go, go-bin, cargo")
	var extraEnv envList
	fs.Var(&extraEnv, "env", "KEY=VALUE environment override for the child process (repeatable)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	cmdArgs := fs.Args()
	if len(cmdArgs) == 0 {
		fmt.Fprintln(stderr, "usage: cigate test-filtered [-min-passed N] [-kind auto|go|go-bin|cargo] [-env K=V]... -- <cmd> [args...]")
		return 2
	}
	if *minPassed < 1 {
		fmt.Fprintf(stderr, "cigate test-filtered: -min-passed %d must be at least 1\n", *minPassed)
		return 2
	}

	resolvedKind := *kind
	if resolvedKind == "auto" {
		resolvedKind = detectRunnerKind(cmdArgs)
	}

	env := prependGoBin(os.Environ())
	for _, kv := range extraEnv {
		k, v, _ := strings.Cut(kv, "=")
		env = setEnv(env, k, v)
	}

	passed, exitCode, err := executeFilteredTest(resolvedKind, cmdArgs, env, stdout, stderr)
	if err != nil {
		fmt.Fprintf(stderr, "::error::cigate test-filtered: %v\n", err)
		if exitCode != 0 {
			return exitCode
		}
		return 1
	}
	if exitCode != 0 {
		return exitCode
	}
	if passed < *minPassed {
		fmt.Fprintf(stderr, "::error::cigate test-filtered: %d test(s) passed (need at least %d); a filtered test step that matched nothing is not a pass\n", passed, *minPassed)
		return 1
	}
	fmt.Fprintf(stdout, "cigate test-filtered: %d test(s) passed\n", passed)
	return 0
}

func detectRunnerKind(cmdArgs []string) string {
	base := filepath.Base(cmdArgs[0])
	if base == "go" && len(cmdArgs) > 1 && cmdArgs[1] == "test" {
		return "go"
	}
	if base == "cargo" {
		return "cargo"
	}
	if strings.HasSuffix(base, ".test") {
		return "go-bin"
	}
	for _, a := range cmdArgs[1:] {
		if strings.HasPrefix(a, "-test.") {
			return "go-bin"
		}
	}
	return "go-bin"
}

func executeFilteredTest(kind string, cmdArgs, env []string, stdout, stderr io.Writer) (int, int, error) {
	switch kind {
	case "go":
		return runGoTestJSON(cmdArgs, env, stdout, stderr)
	case "go-bin":
		return runGoBinTest(cmdArgs, env, stdout, stderr)
	case "cargo":
		return runCargoTest(cmdArgs, env, stdout, stderr)
	default:
		return 0, 2, fmt.Errorf("unknown runner kind %q", kind)
	}
}

type goTestEvent struct {
	Action string `json:"Action"`
	Test   string `json:"Test"`
	Output string `json:"Output"`
}

func injectGoTestJSON(cmdArgs []string) []string {
	for _, a := range cmdArgs[2:] {
		if a == "-json" || a == "-json=true" {
			return cmdArgs
		}
		if a == "--" {
			break
		}
	}
	out := make([]string, 0, len(cmdArgs)+1)
	out = append(out, cmdArgs[0], cmdArgs[1], "-json")
	out = append(out, cmdArgs[2:]...)
	return out
}

func runGoTestJSON(cmdArgs, env []string, stdout, stderr io.Writer) (int, int, error) {
	args := injectGoTestJSON(cmdArgs)
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Env = env
	cmd.Stderr = stderr
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		return 0, 1, err
	}
	if err := cmd.Start(); err != nil {
		return 0, 1, err
	}
	passed, parseErr := parseGoTestJSON(pipe, stdout)
	waitErr := cmd.Wait()
	if waitErr != nil {
		return passed, exitCodeOf(waitErr), nil
	}
	if parseErr != nil {
		return passed, 1, parseErr
	}
	return passed, 0, nil
}

func parseGoTestJSON(r io.Reader, stdout io.Writer) (int, error) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 4<<20)
	passed := 0
	for sc.Scan() {
		line := sc.Bytes()
		var ev goTestEvent
		if err := json.Unmarshal(line, &ev); err != nil {
			// Non-JSON lines (e.g., build/cgo output) are passed through.
			_, _ = stdout.Write(line)
			_, _ = stdout.Write([]byte("\n"))
			continue
		}
		if ev.Output != "" {
			_, _ = io.WriteString(stdout, ev.Output)
		}
		if ev.Action == "pass" && ev.Test != "" {
			passed++
		}
	}
	return passed, sc.Err()
}

var goBinPassRe = regexp.MustCompile(`^\s*--- PASS:\s+(\S+)`)

func injectGoBinVerbose(cmdArgs []string) []string {
	for _, a := range cmdArgs[1:] {
		if a == "-test.v" || a == "-test.v=true" {
			return cmdArgs
		}
		if a == "--" {
			break
		}
	}
	out := make([]string, 0, len(cmdArgs)+1)
	out = append(out, cmdArgs[0], "-test.v")
	out = append(out, cmdArgs[1:]...)
	return out
}

func runGoBinTest(cmdArgs, env []string, stdout, stderr io.Writer) (int, int, error) {
	args := injectGoBinVerbose(cmdArgs)
	var buf bytes.Buffer
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Env = env
	cmd.Stdout = io.MultiWriter(stdout, &buf)
	cmd.Stderr = io.MultiWriter(stderr, &buf)
	err := cmd.Run()
	passed := countGoBinPassed(&buf)
	if err != nil {
		return passed, exitCodeOf(err), nil
	}
	return passed, 0, nil
}

func countGoBinPassed(r io.Reader) int {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 4<<20)
	passed := 0
	for sc.Scan() {
		if goBinPassRe.MatchString(sc.Text()) {
			passed++
		}
	}
	return passed
}

var cargoResultRe = regexp.MustCompile(`test result:\s+ok\.\s+(\d+)\s+passed;\s+(\d+)\s+failed;`)

func runCargoTest(cmdArgs, env []string, stdout, stderr io.Writer) (int, int, error) {
	var buf bytes.Buffer
	cmd := exec.Command(cmdArgs[0], cmdArgs[1:]...)
	cmd.Env = env
	cmd.Stdout = io.MultiWriter(stdout, &buf)
	cmd.Stderr = io.MultiWriter(stderr, &buf)
	err := cmd.Run()
	passed := countCargoPassed(&buf)
	if err != nil {
		return passed, exitCodeOf(err), nil
	}
	return passed, 0, nil
}

func countCargoPassed(r io.Reader) int {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 4<<20)
	total := 0
	for sc.Scan() {
		m := cargoResultRe.FindStringSubmatch(sc.Text())
		if m == nil {
			continue
		}
		if n, err := strconv.Atoi(m[1]); err == nil {
			total += n
		}
	}
	return total
}

func exitCodeOf(err error) int {
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode()
	}
	return 1
}
