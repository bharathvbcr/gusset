// Command acceptance runs Gusset's tiered E2E acceptance suite (tests/e2e,
// tiers 1 through 5) fail-closed and computes deterministic runtime source
// fingerprints using only the Go standard library.
//
//	acceptance [-tier <1|2|3|4|5|all>] [-v] [-json] [-filter <regex>]
//	acceptance -fingerprint-only
//
// It executes `go test -count=1 -json -run <pattern> ./tests/e2e` and decodes
// the JSON test event stream to tally top-level pass, fail, and skip counts
// for TestTier1_ through TestTier5_. The verdict is PASSED only when go test
// exits 0, no test or package fails, total passed is greater than zero, and
// every requested tier executed at least one top-level test.
package main

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	minTier = 1
	maxTier = 5
)

// testEvent mirrors the JSON event emitted by `go test -json`.
type testEvent struct {
	Action  string  `json:"Action"`
	Package string  `json:"Package"`
	Test    string  `json:"Test"`
	Output  string  `json:"Output"`
	Elapsed float64 `json:"Elapsed"`
}

// tierCounts holds top-level test outcomes for one acceptance tier.
type tierCounts struct {
	Tier         int `json:"tier"`
	TestsPassed  int `json:"tests_passed"`
	TestsFailed  int `json:"tests_failed"`
	TestsSkipped int `json:"tests_skipped"`
}

// totalCounts holds aggregate top-level test outcomes across requested tiers.
type totalCounts struct {
	TestsPassed  int `json:"tests_passed"`
	TestsFailed  int `json:"tests_failed"`
	TestsSkipped int `json:"tests_skipped"`
}

// report is the machine-readable JSON summary emitted by -json.
type report struct {
	Status         string       `json:"status"`
	Tier           string       `json:"tier"`
	GoTestExitCode int          `json:"go_test_exit_code"`
	DurationS      int          `json:"duration_s"`
	Fingerprint    string       `json:"fingerprint,omitempty"`
	EmptyTiers     []int        `json:"empty_tiers"`
	Tiers          []tierCounts `json:"tiers"`
	Totals         totalCounts  `json:"totals"`
}

// commandRunner executes `go test` and writes its JSON event stream to out.
// It returns the process exit code and any launch/IO error.
type commandRunner func(root, pattern string, out io.Writer) (exitCode int, err error)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	root, err := findRepoRoot()
	if err != nil {
		fmt.Fprintf(stderr, "acceptance: %v\n", err)
		return 1
	}
	return runWith(args, root, runGoTest, stdout, stderr)
}

func runWith(args []string, root string, execTests commandRunner, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("acceptance", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var (
		tierFlag        string
		verbose         bool
		jsonOut         bool
		filter          string
		fingerprintOnly bool
	)
	fs.StringVar(&tierFlag, "tier", "all", "acceptance tier to run: 1, 2, 3, 4, 5, or all")
	fs.BoolVar(&verbose, "v", false, "stream go test output")
	fs.BoolVar(&jsonOut, "json", false, "emit summary as JSON (stdout carries only JSON; -v output goes to stderr)")
	fs.StringVar(&filter, "filter", "", "override the go test -run filter (empty-tier rejection still applies)")
	fs.BoolVar(&fingerprintOnly, "fingerprint-only", false, "print the 16-hex runtime source fingerprint and exit")

	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 0 {
		fmt.Fprintf(stderr, "acceptance: unexpected positional arguments: %v\n", fs.Args())
		return 2
	}

	fp, fpErr := runtimeFingerprint(root)
	if fingerprintOnly {
		if fpErr != nil {
			fmt.Fprintf(stderr, "acceptance: fingerprint: %v\n", fpErr)
			return 1
		}
		fmt.Fprintln(stdout, fp)
		return 0
	}

	tiers, defaultPattern, err := parseTier(tierFlag)
	if err != nil {
		fmt.Fprintf(stderr, "acceptance: %v\n", err)
		return 2
	}
	pattern := defaultPattern
	if filter != "" {
		pattern = filter
	}

	var (
		streamDest   io.Writer
		rawBuf       bytes.Buffer
		pipeR, pipeW = io.Pipe()
	)
	if verbose {
		if jsonOut {
			streamDest = stderr
		} else {
			streamDest = stdout
		}
	}

	parseDone := make(chan parseResult, 1)
	go func() {
		parseDone <- parseTestEvents(pipeR, tiers, streamDest, &rawBuf)
	}()

	start := time.Now()
	exitCode, runErr := execTests(root, pattern, pipeW)
	_ = pipeW.Close()
	parsed := <-parseDone
	durationS := int(time.Since(start).Seconds())

	if runErr != nil && exitCode == 0 {
		exitCode = 1
	}

	rep := buildReport(tierFlag, exitCode, durationS, fp, tiers, parsed, runErr)

	if jsonOut {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(rep); err != nil {
			fmt.Fprintf(stderr, "acceptance: encode json: %v\n", err)
			return 1
		}
		if rep.Status != "PASSED" {
			return 1
		}
		return 0
	}

	writeTextReport(stdout, rep)
	if rep.Status == "PASSED" {
		fmt.Fprintln(stdout, "PASSED")
		return 0
	}

	if len(rep.EmptyTiers) > 0 {
		fmt.Fprintf(stdout, "FAILED (tier(s) %s ran no tests; go test exit code %d)\n", formatIntList(rep.EmptyTiers), rep.GoTestExitCode)
	} else {
		fmt.Fprintf(stdout, "FAILED (go test exit code %d)\n", rep.GoTestExitCode)
	}
	if runErr != nil {
		fmt.Fprintf(stderr, "acceptance: go test execution error: %v\n", runErr)
	}
	if !verbose && rawBuf.Len() > 0 {
		_, _ = stdout.Write(rawBuf.Bytes())
	}
	return 1
}

func parseTier(v string) ([]int, string, error) {
	if v == "all" {
		tiers := make([]int, 0, maxTier-minTier+1)
		for t := minTier; t <= maxTier; t++ {
			tiers = append(tiers, t)
		}
		return tiers, fmt.Sprintf("^TestTier[%d-%d]_", minTier, maxTier), nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < minTier || n > maxTier {
		return nil, "", fmt.Errorf("invalid tier %q: choose 1, 2, 3, 4, 5, or all", v)
	}
	return []int{n}, fmt.Sprintf("^TestTier%d_", n), nil
}

type parseResult struct {
	counts    map[int]*tierCounts
	pkgFailed bool
	otherFail bool
	readErr   error
}

// parseTestEvents decodes a `go test -json` event stream, tallying top-level
// pass, fail, and skip counts for TestTier1_ through TestTier5_.
func parseTestEvents(r io.Reader, tiers []int, streamDest io.Writer, captured *bytes.Buffer) parseResult {
	res := parseResult{
		counts: make(map[int]*tierCounts, len(tiers)),
	}
	for _, t := range tiers {
		res.counts[t] = &tierCounts{Tier: t}
	}

	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := sc.Bytes()
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var ev testEvent
		if err := json.Unmarshal(line, &ev); err != nil {
			// Non-JSON lines (for example build errors) are preserved for failure output.
			text := string(line) + "\n"
			if captured != nil {
				captured.WriteString(text)
			}
			if streamDest != nil {
				_, _ = io.WriteString(streamDest, text)
			}
			continue
		}

		if ev.Action == "output" && ev.Output != "" {
			if captured != nil {
				captured.WriteString(ev.Output)
			}
			if streamDest != nil {
				_, _ = io.WriteString(streamDest, ev.Output)
			}
			continue
		}

		// Package-level failure (compile failure, panic, or subtest failure).
		if ev.Test == "" {
			if ev.Action == "fail" {
				res.pkgFailed = true
			}
			continue
		}

		// Ignore subtests (e.g. TestTier1_Foo/sub) so each top-level tier test
		// is counted once. A failing subtest also fails its parent top-level test.
		if strings.Contains(ev.Test, "/") {
			continue
		}

		tier, ok := testTier(ev.Test)
		if !ok {
			if ev.Action == "fail" {
				res.otherFail = true
			}
			continue
		}

		tc, tracked := res.counts[tier]
		if !tracked {
			if ev.Action == "fail" {
				res.otherFail = true
			}
			continue
		}

		switch ev.Action {
		case "pass":
			tc.TestsPassed++
		case "fail":
			tc.TestsFailed++
		case "skip":
			tc.TestsSkipped++
		}
	}
	if err := sc.Err(); err != nil {
		res.readErr = err
	}
	return res
}

func testTier(name string) (int, bool) {
	if !strings.HasPrefix(name, "TestTier") || len(name) < len("TestTier1_") {
		return 0, false
	}
	if name[len("TestTier")+1] != '_' {
		return 0, false
	}
	d := name[len("TestTier")]
	if d < '0'+minTier || d > '0'+maxTier {
		return 0, false
	}
	return int(d - '0'), true
}

func buildReport(tierFlag string, exitCode, durationS int, fingerprint string, tiers []int, parsed parseResult, runErr error) report {
	rows := make([]tierCounts, 0, len(tiers))
	emptyTiers := make([]int, 0)
	var totals totalCounts

	for _, t := range tiers {
		tc := *parsed.counts[t]
		rows = append(rows, tc)
		if tc.TestsPassed+tc.TestsFailed+tc.TestsSkipped == 0 {
			emptyTiers = append(emptyTiers, t)
		}
		totals.TestsPassed += tc.TestsPassed
		totals.TestsFailed += tc.TestsFailed
		totals.TestsSkipped += tc.TestsSkipped
	}

	status := "FAILED"
	if runErr == nil &&
		parsed.readErr == nil &&
		exitCode == 0 &&
		!parsed.pkgFailed &&
		!parsed.otherFail &&
		totals.TestsFailed == 0 &&
		totals.TestsPassed > 0 &&
		len(emptyTiers) == 0 {
		status = "PASSED"
	}

	return report{
		Status:         status,
		Tier:           tierFlag,
		GoTestExitCode: exitCode,
		DurationS:      durationS,
		Fingerprint:    fingerprint,
		EmptyTiers:     emptyTiers,
		Tiers:          rows,
		Totals:         totals,
	}
}

func writeTextReport(w io.Writer, rep report) {
	fmt.Fprintf(w, "gusset acceptance tests (tests/e2e), tier %s, %s\n", rep.Tier, runtime.Version())
	if rep.Fingerprint != "" {
		fmt.Fprintf(w, "Runtime fingerprint: %s\n", rep.Fingerprint)
	}
	fmt.Fprintf(w, "%-8s %8s %8s %8s\n", "Tier", "Passed", "Failed", "Skipped")
	for _, row := range rep.Tiers {
		fmt.Fprintf(w, "%-8d %8d %8d %8d\n", row.Tier, row.TestsPassed, row.TestsFailed, row.TestsSkipped)
	}
	fmt.Fprintf(w, "%-8s %8d %8d %8d\n", "Total", rep.Totals.TestsPassed, rep.Totals.TestsFailed, rep.Totals.TestsSkipped)
	fmt.Fprintf(w, "Duration: %ds\n", rep.DurationS)
}

func formatIntList(nums []int) string {
	parts := make([]string, len(nums))
	for i, n := range nums {
		parts[i] = strconv.Itoa(n)
	}
	return strings.Join(parts, " ")
}

func runGoTest(root, pattern string, out io.Writer) (int, error) {
	cmd := exec.Command("go", "test", "-count=1", "-json", "-run", pattern, "./tests/e2e")
	cmd.Dir = root
	cmd.Stdout = out
	cmd.Stderr = out
	err := cmd.Run()
	if err == nil {
		return 0, nil
	}
	if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
		return exitErr.ExitCode(), nil
	}
	return 1, err
}

func findRepoRoot() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", errors.New("could not locate go.mod in current or parent directories")
		}
		dir = parent
	}
}

// runtimeFingerprint computes a deterministic 16-hex SHA-256 digest over
// Gusset's non-test runtime sources:
//   - root *.go (excluding *_test.go)
//   - internal/**/*.go (excluding *_test.go, testdata/, and generated zz_archive_hash.go)
//   - internal/ffi/gusset.h
//   - crates/gusset/src/**/*.rs (excluding tests/ subdirectories)
func runtimeFingerprint(root string) (string, error) {
	files, err := collectRuntimeFiles(root)
	if err != nil {
		return "", err
	}
	if len(files) == 0 {
		return "", errors.New("no runtime source files matched for fingerprint")
	}
	sort.Strings(files)

	outer := sha256.New()
	for _, rel := range files {
		full := filepath.Join(root, filepath.FromSlash(rel))
		data, err := os.ReadFile(full)
		if err != nil {
			return "", fmt.Errorf("read %s: %w", rel, err)
		}
		sum := sha256.Sum256(data)
		fmt.Fprintf(outer, "%x  %s\n", sum, rel)
	}
	return hex.EncodeToString(outer.Sum(nil))[:16], nil
}

func collectRuntimeFiles(root string) ([]string, error) {
	seen := make(map[string]struct{})
	add := func(rel string) {
		seen[filepath.ToSlash(rel)] = struct{}{}
	}

	// 1. Root non-test *.go files.
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, fmt.Errorf("read root dir: %w", err)
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if strings.HasSuffix(name, ".go") && !strings.HasSuffix(name, "_test.go") && !strings.HasPrefix(name, ".") {
			add(name)
		}
	}

	// 2. internal/**/*.go (excluding *_test.go, testdata, and generated archive hash).
	internalDir := filepath.Join(root, "internal")
	if info, err := os.Stat(internalDir); err == nil && info.IsDir() {
		err = filepath.WalkDir(internalDir, func(path string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if d.IsDir() {
				if d.Name() == "testdata" {
					return filepath.SkipDir
				}
				return nil
			}
			name := d.Name()
			if strings.HasPrefix(name, ".") {
				return nil
			}
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			relSlash := filepath.ToSlash(rel)
			if relSlash == "internal/ffi/zz_archive_hash.go" {
				return nil
			}
			if strings.HasSuffix(name, ".go") && !strings.HasSuffix(name, "_test.go") {
				add(relSlash)
			}
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("walk internal: %w", err)
		}
	}

	// 3. internal/ffi/gusset.h.
	headerRel := "internal/ffi/gusset.h"
	if info, err := os.Stat(filepath.Join(root, filepath.FromSlash(headerRel))); err == nil && !info.IsDir() {
		add(headerRel)
	}

	// 4. crates/gusset/src/**/*.rs (excluding Rust test submodules under tests/).
	rustDir := filepath.Join(root, "crates", "gusset", "src")
	if info, err := os.Stat(rustDir); err == nil && info.IsDir() {
		err = filepath.WalkDir(rustDir, func(path string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if d.IsDir() {
				if d.Name() == "tests" {
					return filepath.SkipDir
				}
				return nil
			}
			name := d.Name()
			if strings.HasSuffix(name, ".rs") && !strings.HasPrefix(name, ".") {
				rel, err := filepath.Rel(root, path)
				if err != nil {
					return err
				}
				add(filepath.ToSlash(rel))
			}
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("walk crates/gusset/src: %w", err)
		}
	}

	files := make([]string, 0, len(seen))
	for f := range seen {
		files = append(files, f)
	}
	return files, nil
}
