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
	var requirePass patternList
	fs.Var(&requirePass, "require-pass", "regexp that must match the name of at least one passed test (repeatable)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	cmdArgs := fs.Args()
	if len(cmdArgs) == 0 {
		fmt.Fprintln(stderr, "usage: cigate test-filtered [-min-passed N] [-kind auto|go|go-bin|cargo] [-env K=V]... [-require-pass RE]... -- <cmd> [args...]")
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

	res, exitCode, err := executeFilteredTest(resolvedKind, cmdArgs, env, stdout, stderr)
	passed := res.count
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
	if missing := missingRequiredPasses(requirePass, res.names); len(missing) > 0 {
		for _, re := range missing {
			fmt.Fprintf(stderr, "::error::cigate test-filtered: no passed test matches -require-pass %q; a filter that ran some other test is not a pass for this one\n", re.String())
		}
		return 1
	}
	fmt.Fprintf(stdout, "cigate test-filtered: %d test(s) passed\n", passed)
	return 0
}

// patternList is a repeatable -require-pass flag. Each pattern must match the
// name of at least one passed test: with an alternation such as
// -run 'TestA|TestB', -min-passed alone is satisfied by TestA while TestB
// silently matched nothing (ported from #181's --require-pass).
type patternList []*regexp.Regexp

func (p *patternList) String() string {
	out := make([]string, 0, len(*p))
	for _, re := range *p {
		out = append(out, re.String())
	}
	return strings.Join(out, ",")
}

func (p *patternList) Set(v string) error {
	if v == "" {
		return errors.New("-require-pass: empty pattern matches every test")
	}
	re, err := regexp.Compile(v)
	if err != nil {
		return fmt.Errorf("-require-pass %q: %w", v, err)
	}
	*p = append(*p, re)
	return nil
}

// passResult is what a runner observed: how many tests passed, and the names
// of the passed tests it could see.
type passResult struct {
	count int
	names []string
}

func missingRequiredPasses(required patternList, names []string) []*regexp.Regexp {
	var missing []*regexp.Regexp
	for _, re := range required {
		found := false
		for _, n := range names {
			if re.MatchString(n) {
				found = true
				break
			}
		}
		if !found {
			missing = append(missing, re)
		}
	}
	return missing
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

func executeFilteredTest(kind string, cmdArgs, env []string, stdout, stderr io.Writer) (passResult, int, error) {
	switch kind {
	case "go":
		return runGoTestJSON(cmdArgs, env, stdout, stderr)
	case "go-bin":
		return runGoBinTest(cmdArgs, env, stdout, stderr)
	case "cargo":
		return runCargoTest(cmdArgs, env, stdout, stderr)
	default:
		return passResult{}, 2, fmt.Errorf("unknown runner kind %q", kind)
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

func runGoTestJSON(cmdArgs, env []string, stdout, stderr io.Writer) (passResult, int, error) {
	args := injectGoTestJSON(cmdArgs)
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Env = env
	cmd.Stderr = stderr
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		return passResult{}, 1, err
	}
	if err := cmd.Start(); err != nil {
		return passResult{}, 1, err
	}
	res, parseErr := parseGoTestJSON(pipe, stdout)
	waitErr := cmd.Wait()
	if waitErr != nil {
		return res, exitCodeOf(waitErr), nil
	}
	if parseErr != nil {
		return res, 1, parseErr
	}
	return res, 0, nil
}

func parseGoTestJSON(r io.Reader, stdout io.Writer) (passResult, error) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 4<<20)
	var res passResult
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
			res.count++
			res.names = append(res.names, ev.Test)
		}
	}
	return res, sc.Err()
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

func runGoBinTest(cmdArgs, env []string, stdout, stderr io.Writer) (passResult, int, error) {
	args := injectGoBinVerbose(cmdArgs)
	var buf bytes.Buffer
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Env = env
	cmd.Stdout = io.MultiWriter(stdout, &buf)
	cmd.Stderr = io.MultiWriter(stderr, &buf)
	err := cmd.Run()
	res, scanErr := countGoBinPassed(&buf)
	if err != nil {
		return res, exitCodeOf(err), nil
	}
	if scanErr != nil {
		return res, 1, fmt.Errorf("reading test output: %w; pass count not trusted", scanErr)
	}
	return res, 0, nil
}

func countGoBinPassed(r io.Reader) (passResult, error) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 4<<20)
	var res passResult
	for sc.Scan() {
		if m := goBinPassRe.FindStringSubmatch(sc.Text()); m != nil {
			res.count++
			res.names = append(res.names, m[1])
		}
	}
	// A read error (a line over the 4 MiB buffer) ends the loop early; the
	// count so far is not the run's count.
	return res, sc.Err()
}

var (
	// libtest writes "test result: ", "ok", and ". N passed; M failed; I ignored;
	// M measured; F filtered out" as three separate write() calls. Under
	// MIRIFLAGS=-Zmiri-many-seeds=..., parallel Miri processes share stdout and
	// interleave those chunks across lines (and can place two summaries on one
	// line). Each ". N passed; ... filtered out" fragment is a single < PIPE_BUF
	// write, so matching either a contiguous "test result: ok. N passed; 0 failed;"
	// or the full libtest summary fragment with FindAllStringSubmatchIndex counts
	// every passing seed while ignoring FAILED summaries.
	cargoResultRe = regexp.MustCompile(`test result:\s+ok\.\s+(\d+)\s+passed;\s+0\s+failed;|\.\s+(\d+)\s+passed;\s+0\s+failed;\s+\d+\s+ignored;\s+\d+\s+measured;\s+\d+\s+filtered out`)
	// libtest (and cargo miri, which runs it) prints one line per test.
	cargoPassRe = regexp.MustCompile(`^test (\S+) \.\.\. ok$`)
)

func runCargoTest(cmdArgs, env []string, stdout, stderr io.Writer) (passResult, int, error) {
	var buf bytes.Buffer
	cmd := exec.Command(cmdArgs[0], cmdArgs[1:]...)
	cmd.Env = env
	cmd.Stdout = io.MultiWriter(stdout, &buf)
	cmd.Stderr = io.MultiWriter(stderr, &buf)
	err := cmd.Run()
	res, scanErr := countCargoPassed(&buf)
	if err != nil {
		return res, exitCodeOf(err), nil
	}
	if scanErr != nil {
		return res, 1, fmt.Errorf("reading test output: %w; pass count not trusted", scanErr)
	}
	return res, 0, nil
}

// countCargoPassed sums the "N passed" of every libtest summary (the count
// that -min-passed reads) and collects the per-test "... ok" names that
// -require-pass matches against.
func countCargoPassed(r io.Reader) (passResult, error) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 4<<20)
	var res passResult
	for sc.Scan() {
		line := strings.TrimRight(sc.Text(), "\r")
		if m := cargoPassRe.FindStringSubmatch(line); m != nil {
			res.names = append(res.names, m[1])
			continue
		}
		for _, idx := range cargoResultRe.FindAllStringSubmatchIndex(line, -1) {
			if idx[0] >= len("FAILED") && line[idx[0]-len("FAILED"):idx[0]] == "FAILED" {
				continue
			}
			var numStr string
			if idx[2] >= 0 {
				numStr = line[idx[2]:idx[3]]
			} else if idx[4] >= 0 {
				numStr = line[idx[4]:idx[5]]
			}
			if n, err := strconv.Atoi(numStr); err == nil {
				res.count += n
			}
		}
	}
	return res, sc.Err()
}

func exitCodeOf(err error) int {
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode()
	}
	return 1
}
