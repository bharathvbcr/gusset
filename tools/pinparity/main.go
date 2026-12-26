// Command pinparity fails when a Go module or a CI workflow stops naming the
// exact Go and Rust toolchains this repository builds with.
//
// It checks:
//   - every tracked go.mod declares `go <expected>` (bench/seed/esc is exempt
//     by name: it reproduces a Go 1.24.7 column, DECISIONS.md 2026-11-16 and
//     2026-12-19), and any `toolchain` directive matches;
//   - rust-toolchain.toml, if one exists, names the expected Rust release (the
//     repository has none on purpose: the nightly, 1.97-skew and 1.100-floor
//     CI legs select their toolchain with `rustup default`, which a
//     rust-toolchain.toml would override);
//   - every toolchain a workflow names (go-version, toolchain,
//     --default-toolchain, cargo +X, rustup toolchain install/default,
//     RUSTUP_TOOLCHAIN, GOTOOLCHAIN) is on an allow list: the expected Go
//     and Rust releases, the Rust floor's first release (rustFloorRelease),
//     the listed two-part Rust versions, a dated RUST_NIGHTLY/RUST_BETA the
//     same workflow defines (a Go release candidate needs its own entry,
//     added with the workflow that runs it). Anything else
//     fails, so a new spelling of "float" is refused rather than missed; an
//     exempt module the listing did not return, and workflows that name no
//     toolchain at all, fail too;
//   - optionally, a release-train manifest's gusset pin is within the lag
//     limit of a sibling checkout.
package main

import (
	"encoding/json/v2"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
)

const (
	defaultGoVersion   = "1.27.5"
	defaultGoToolchain = "go1.27.5"
	defaultRustRelease = "1.100.1"
	// rustFloorRelease is the first release of the rust-version floor
	// (Cargo.toml rust-version = "1.100"). The allocator-api leg pins it
	// exactly, because it is the lane that proves the floor still builds;
	// it is the one exact Rust version besides the release one a workflow
	// may name.
	rustFloorRelease = "1.100.0"
	defaultMaxLag    = 50
)

// goLineExempt names the modules allowed to keep their own go line, with the
// line they must keep. A module listed here that moves is also a failure, so
// the exemption cannot quietly widen.
var goLineExempt = map[string]string{
	"bench/seed/esc/go.mod": "1.24",
}

// rustTwoPartAllowed are the two-part Rust versions a workflow may name: the
// rust-version floor (Cargo.toml rust-version = "1.100") and the 1.97 skew
// engine of the allocator-api job. Both are deliberate and are not exact
// releases, so they are listed rather than compared.
var rustTwoPartAllowed = map[string]bool{"1.100": true, "1.97": true}

// datedChannelEnv are the workflow env variables that may hold a Rust
// toolchain, each with the dated form its value must have.
var datedChannelEnv = map[string]*regexp.Regexp{
	"RUST_NIGHTLY": regexp.MustCompile(`^nightly-\d{4}-\d{2}-\d{2}$`),
	"RUST_BETA":    regexp.MustCompile(`^beta-\d{4}-\d{2}-\d{2}$`),
}

// leadingEdgeWorkflow is the dedicated non-blocking workflow that tests
// upcoming Go release candidates and floating Rust beta/nightly channels.
// Scoped allow-list entries below apply only to this file so other workflows
// cannot accidentally float.
const leadingEdgeWorkflow = ".github/workflows/leading-edge.yml"

var (
	reGoReleaseCandidate   = regexp.MustCompile(`^\d+\.\d+\.\d+-rc\.\d+$`)
	leadingEdgeRustAllowed = map[string]bool{
		"${{ matrix.channel }}": true,
		"$RUST_CHANNEL":         true,
	}
)

var (
	reGoDirective        = regexp.MustCompile(`(?m)^go\s+(\S+)\s*$`)
	reToolchainDirective = regexp.MustCompile(`(?m)^toolchain\s+(\S+)\s*$`)
	reRustChannel        = regexp.MustCompile(`(?m)^\s*channel\s*=\s*"([^"]+)"\s*$`)

	// Every place a workflow names a toolchain. Each captured value must be on
	// the allow list (allowedRust, allowedGo, allowedGoToolchain): a value
	// that is not recognised fails, so a new spelling of "float" (beta, bare
	// nightly, '1.27', ^1.27, a matrix expression) is refused, not missed.
	reGoVersionField   = regexp.MustCompile(`(?m)^[ \t-]*go-version:[ \t]*(.*?)[ \t]*$`)
	reToolchainField   = regexp.MustCompile(`(?m)^[ \t-]*toolchain:[ \t]*(.*?)[ \t]*$`)
	reDefaultTC        = regexp.MustCompile(`--default-toolchain[ \t]+(\S+)`)
	reCargoPlus        = regexp.MustCompile(`\bcargo[ \t]+\+(\$\{\{[^}]*\}\}|\S+)`)
	reRustupTCEnv      = regexp.MustCompile(`\bRUSTUP_TOOLCHAIN[ \t]*[=:][ \t]*(\S+)`)
	reRustupInstall    = regexp.MustCompile(`\brustup[ \t]+(?:toolchain[ \t]+install|default|override[ \t]+set)[ \t]+(\S+)`)
	reGoToolchainEnv   = regexp.MustCompile(`\bGOTOOLCHAIN[ \t]*[=:][ \t]*(\S+)`)
	reDatedEnvDef      = regexp.MustCompile(`(?m)^[ \t]+(RUST_NIGHTLY|RUST_BETA):[ \t]*(\S+)[ \t]*$`)
	reDatedEnvInputDef = regexp.MustCompile(`(?m)^[ \t]+(RUST_NIGHTLY|RUST_BETA):[ \t]*\$\{\{\s*inputs\.([A-Za-z_][A-Za-z0-9_-]*)\s*\}\}[ \t]*$`)
	reWorkflowCall     = regexp.MustCompile(`(?m)^[ \t]+workflow_call[ \t]*:`)
	reEnvExpr          = regexp.MustCompile(`^\$\{\{\s*env\.([A-Z_]+)\s*\}\}$`)
	reShellVar         = regexp.MustCompile(`^\$\{?([A-Z_]+)\}?$`)
	reYAMLComment      = regexp.MustCompile(`[ \t]+#.*$`)
	reTrailingPunct    = regexp.MustCompile("[`'\",;)]+$")
	reLeadingPunct     = regexp.MustCompile("^[`'\"(]+")
)

// toolchainValue strips what surrounds a toolchain in a workflow line: a YAML
// comment, quotes, and the backtick or comma that ends it in prose or a list.
func toolchainValue(raw string) string {
	v := reYAMLComment.ReplaceAllString(strings.TrimSpace(raw), "")
	v = reTrailingPunct.ReplaceAllString(v, "")
	return reLeadingPunct.ReplaceAllString(v, "")
}

// envRef returns the variable a value reads (`${{ env.X }}`, `$X`, `${X}`),
// or "" when the value is a literal.
func envRef(v string) string {
	if m := reEnvExpr.FindStringSubmatch(v); m != nil {
		return m[1]
	}
	if m := reShellVar.FindStringSubmatch(v); m != nil {
		return m[1]
	}
	return ""
}

type trainManifest struct {
	LagLimits struct {
		MaxCommits int `json:"max_commits"`
	} `json:"lag_limits"`
	Toolchains struct {
		Go          string `json:"go"`
		GoToolchain string `json:"go_toolchain"`
		Rust        string `json:"rust"`
	} `json:"toolchains"`
	Upstreams map[string]struct {
		Commit string `json:"commit"`
	} `json:"upstreams"`
}

type options struct {
	Root           string
	ManifestPath   string
	LocalWorkspace string
	MaxLag         int
	LagOverrides   map[string]int
}

func measureLocalCommitLag(repoDir, pinnedSHA string) (int, bool) {
	if _, err := os.Stat(filepath.Join(repoDir, ".git")); err != nil {
		return 0, false
	}
	out, err := exec.Command("git", "-C", repoDir, "rev-list", "--count", pinnedSHA+"..HEAD").Output()
	if err != nil {
		return 0, false
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil {
		return 0, false
	}
	return n, true
}

// goModules lists the go.mod files git tracks under root, so a module added
// later is checked without editing this tool. Outside a git checkout (the
// tests' fixtures) it falls back to walking the tree.
func goModules(root string) ([]string, error) {
	out, err := exec.Command("git", "-C", root, "ls-files", "-z", "--", "go.mod", "**/go.mod").Output()
	if err == nil {
		var mods []string
		for _, p := range strings.Split(string(out), "\x00") {
			if p != "" {
				mods = append(mods, filepath.ToSlash(p))
			}
		}
		if len(mods) > 0 {
			sort.Strings(mods)
			return mods, nil
		}
	}
	var mods []string
	walkErr := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && (d.Name() == ".git" || d.Name() == "target") {
			return filepath.SkipDir
		}
		if !d.IsDir() && d.Name() == "go.mod" {
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			mods = append(mods, filepath.ToSlash(rel))
		}
		return nil
	})
	sort.Strings(mods)
	return mods, walkErr
}

func checkGussetParity(opts options) []string {
	var problems []string
	expectedGo := defaultGoVersion
	expectedTC := defaultGoToolchain
	expectedRust := defaultRustRelease
	maxLag := opts.MaxLag
	if maxLag <= 0 {
		maxLag = defaultMaxLag
	}

	var manifest *trainManifest
	manifestPath := opts.ManifestPath
	if manifestPath == "" && opts.LocalWorkspace != "" {
		manifestPath = filepath.Join(opts.LocalWorkspace, "DevCouncil", "release-train.json")
	}
	if manifestPath != "" {
		raw, err := os.ReadFile(manifestPath)
		switch {
		case err != nil && opts.ManifestPath != "":
			// A manifest named on the command line that cannot be read is a
			// failure, not "no manifest".
			problems = append(problems, fmt.Sprintf("cannot read manifest %s: %v", manifestPath, err))
		case err != nil:
			// The -local-workspace default is optional.
		default:
			var m trainManifest
			if err := json.Unmarshal(raw, &m); err != nil {
				problems = append(problems, fmt.Sprintf("failed to parse manifest %s: %v", manifestPath, err))
			} else {
				manifest = &m
				if m.Toolchains.Go != "" {
					expectedGo = m.Toolchains.Go
				}
				if m.Toolchains.GoToolchain != "" {
					expectedTC = m.Toolchains.GoToolchain
				}
				if m.Toolchains.Rust != "" {
					expectedRust = m.Toolchains.Rust
				}
				if opts.MaxLag <= 0 && m.LagLimits.MaxCommits > 0 {
					maxLag = m.LagLimits.MaxCommits
				}
			}
		}
	}

	mods, err := goModules(opts.Root)
	if err != nil {
		problems = append(problems, fmt.Sprintf("listing go.mod files: %v", err))
	}
	if !contains(mods, "go.mod") {
		problems = append(problems, "missing go.mod")
	}
	needsExplicitTC := expectedTC != "go"+expectedGo
	for _, rel := range mods {
		raw, err := os.ReadFile(filepath.Join(opts.Root, filepath.FromSlash(rel)))
		if err != nil {
			problems = append(problems, fmt.Sprintf("%s: %v", rel, err))
			continue
		}
		text := string(raw)
		want := expectedGo
		exempt := false
		if line, ok := goLineExempt[rel]; ok {
			want, exempt = line, true
		}
		got := "(missing)"
		if m := reGoDirective.FindStringSubmatch(text); m != nil {
			got = m[1]
		}
		if got != want {
			if exempt {
				problems = append(problems, fmt.Sprintf("%s: declares go %s, but it is exempt only at go %s (DECISIONS.md 2026-11-16); moving it needs a DECISIONS row and an edit to goLineExempt", rel, got, want))
			} else {
				problems = append(problems, fmt.Sprintf("%s: declares go %s, expected go %s", rel, got, want))
			}
		}
		if exempt {
			continue
		}
		if m := reToolchainDirective.FindStringSubmatch(text); m == nil {
			if needsExplicitTC {
				problems = append(problems, fmt.Sprintf("%s: missing toolchain directive (expected toolchain %s)", rel, expectedTC))
			}
		} else if m[1] != expectedTC {
			problems = append(problems, fmt.Sprintf("%s: declares toolchain %s, expected toolchain %s", rel, m[1], expectedTC))
		}
	}

	// An exempt module the listing did not return means either the listing
	// missed nested modules (and so checked fewer than it reports) or the
	// module moved and the exemption now covers nothing. Both fail.
	for rel := range goLineExempt {
		if !contains(mods, rel) {
			problems = append(problems, fmt.Sprintf("%s: exempt module not found among the go.mod files listed; the listing missed it or it moved, and goLineExempt must follow", rel))
		}
	}

	rustTomlPath := filepath.Join(opts.Root, "rust-toolchain.toml")
	if raw, err := os.ReadFile(rustTomlPath); err == nil {
		got := "(missing)"
		if m := reRustChannel.FindStringSubmatch(string(raw)); m != nil {
			got = m[1]
		}
		if got != expectedRust {
			problems = append(problems, fmt.Sprintf("rust-toolchain.toml: channel is %q, expected %q", got, expectedRust))
		}
	} else if !os.IsNotExist(err) {
		problems = append(problems, fmt.Sprintf("rust-toolchain.toml: %v", err))
	}

	wfDir := filepath.Join(opts.Root, ".github", "workflows")
	entries, err := os.ReadDir(wfDir)
	if err != nil {
		problems = append(problems, fmt.Sprintf("cannot read %s: %v", wfDir, err))
	}
	wfTexts := map[string]string{}
	var wfRels []string
	for _, e := range entries {
		if e.IsDir() || (!strings.HasSuffix(e.Name(), ".yml") && !strings.HasSuffix(e.Name(), ".yaml")) {
			continue
		}
		rel := filepath.ToSlash(filepath.Join(".github", "workflows", e.Name()))
		raw, err := os.ReadFile(filepath.Join(wfDir, e.Name()))
		if err != nil {
			problems = append(problems, fmt.Sprintf("%s: %v", rel, err))
			continue
		}
		wfTexts[rel] = string(raw)
		wfRels = append(wfRels, rel)
	}
	sort.Strings(wfRels)
	checked, pins := 0, 0
	for _, rel := range wfRels {
		checked++
		p, n := workflowPinProblems(rel, wfTexts[rel], wfTexts, expectedGo, expectedTC, expectedRust)
		problems = append(problems, p...)
		pins += n
	}
	if err == nil && checked == 0 {
		problems = append(problems, fmt.Sprintf("%s holds no workflow files; nothing was checked", wfDir))
	}
	if checked > 0 && pins == 0 {
		problems = append(problems, fmt.Sprintf("%s names no Go or Rust toolchain anywhere; the field patterns found nothing to check", wfDir))
	}

	if manifest != nil {
		if up, ok := manifest.Upstreams["gusset"]; ok && up.Commit != "" {
			var lag int
			var have bool
			if opts.LagOverrides != nil {
				lag, have = opts.LagOverrides["gusset"]
			} else if opts.LocalWorkspace != "" {
				lag, have = measureLocalCommitLag(filepath.Join(opts.LocalWorkspace, "gusset"), up.Commit)
			}
			if have && lag > maxLag {
				short := up.Commit
				if len(short) > 12 {
					short = short[:12]
				}
				problems = append(problems, fmt.Sprintf("upstream gusset pin %s lags HEAD by %d commits (limit: %d)", short, lag, maxLag))
			}
		}
	}

	return problems
}

type reusableCallerInput struct {
	callerRel string
	job       string
	value     string
	present   bool
}

// reusableCallerInputs returns the `with.<inputName>` value passed by every
// job across allWorkflows that calls `./<targetRel>`.
func reusableCallerInputs(allWorkflows map[string]string, targetRel, inputName string) []reusableCallerInput {
	wantUses := "./" + targetRel
	var rels []string
	for rel := range allWorkflows {
		rels = append(rels, rel)
	}
	sort.Strings(rels)

	var out []reusableCallerInput
	for _, rel := range rels {
		lines := strings.Split(allWorkflows[rel], "\n")
		inJobs := false
		var curJob string
		var curJobLines []string
		flush := func() {
			if curJob == "" {
				return
			}
			var usesVal string
			inWith := false
			withVal := ""
			withPresent := false
			for _, jl := range curJobLines {
				trimmed := strings.TrimSpace(jl)
				if trimmed == "" || strings.HasPrefix(trimmed, "#") {
					continue
				}
				indent := len(jl) - len(strings.TrimLeft(jl, " "))
				if indent == 4 {
					inWith = false
					if after, ok := strings.CutPrefix(trimmed, "uses:"); ok {
						usesVal = toolchainValue(after)
					} else if trimmed == "with:" {
						inWith = true
					}
					continue
				}
				if inWith && indent == 6 {
					prefix := inputName + ":"
					if after, ok := strings.CutPrefix(trimmed, prefix); ok {
						withVal = toolchainValue(after)
						withPresent = true
					}
				}
			}
			if usesVal == wantUses {
				out = append(out, reusableCallerInput{
					callerRel: rel,
					job:       curJob,
					value:     withVal,
					present:   withPresent,
				})
			}
		}

		for _, l := range lines {
			if l != "" && l[0] != ' ' && l[0] != '#' {
				if inJobs {
					flush()
					curJob = ""
					curJobLines = nil
				}
				inJobs = strings.TrimRight(l, " \t") == "jobs:"
				continue
			}
			if !inJobs {
				continue
			}
			if strings.HasPrefix(l, "  ") && !strings.HasPrefix(l, "   ") {
				t := strings.TrimSpace(l)
				if t != "" && !strings.HasPrefix(t, "#") && strings.HasSuffix(t, ":") {
					flush()
					curJob = strings.TrimSuffix(t, ":")
					curJobLines = nil
					continue
				}
			}
			if curJob != "" {
				curJobLines = append(curJobLines, l)
			}
		}
		if inJobs {
			flush()
		}
	}
	return out
}

// workflowPinProblems checks every toolchain one workflow names against the
// allow list and returns the problems and how many pins it looked at.
func workflowPinProblems(rel, text string, allWorkflows map[string]string, expectedGo, expectedTC, expectedRust string) ([]string, int) {
	var problems []string
	pins := 0

	defined := map[string]string{}
	for _, m := range reDatedEnvDef.FindAllStringSubmatch(text, -1) {
		v := toolchainValue(m[2])
		defined[m[1]] = v
		if !datedChannelEnv[m[1]].MatchString(v) {
			problems = append(problems, fmt.Sprintf("%s: %s is %q, which is not a dated toolchain (%s)", rel, m[1], v, datedChannelEnv[m[1]]))
		}
	}
	for _, m := range reDatedEnvInputDef.FindAllStringSubmatch(text, -1) {
		envName, inputName := m[1], m[2]
		if !reWorkflowCall.MatchString(text) {
			problems = append(problems, fmt.Sprintf("%s: %s references inputs.%s, but workflow has no workflow_call trigger", rel, envName, inputName))
			continue
		}
		callers := reusableCallerInputs(allWorkflows, rel, inputName)
		if len(callers) == 0 {
			problems = append(problems, fmt.Sprintf("%s: %s references inputs.%s, but no workflow calls ./%s", rel, envName, inputName, rel))
			continue
		}
		allValid := true
		for _, c := range callers {
			if !c.present || !datedChannelEnv[envName].MatchString(c.value) {
				allValid = false
				problems = append(problems, fmt.Sprintf("%s: caller %s (job %s) passes %s=%q to ./%s, which is not a dated toolchain (%s)", rel, c.callerRel, c.job, inputName, c.value, rel, datedChannelEnv[envName]))
			}
		}
		if allValid {
			defined[envName] = "inputs." + inputName
		}
	}

	allowedRust := func(v string) bool {
		if v == expectedRust || v == rustFloorRelease || rustTwoPartAllowed[v] {
			return true
		}
		if rel == leadingEdgeWorkflow && leadingEdgeRustAllowed[v] {
			return true
		}
		if name := envRef(v); name != "" {
			_, ok := datedChannelEnv[name]
			_, def := defined[name]
			return ok && def
		}
		for _, re := range datedChannelEnv {
			if re.MatchString(v) {
				return true
			}
		}
		return false
	}
	rust := func(v string) {
		pins++
		if !allowedRust(v) {
			problems = append(problems, fmt.Sprintf("%s: Rust toolchain %s, expected %s (or another entry of the allow list in tools/pinparity)", rel, v, expectedRust))
		}
	}

	for _, m := range reToolchainField.FindAllStringSubmatch(text, -1) {
		rust(toolchainValue(m[1]))
	}
	for _, re := range []*regexp.Regexp{reDefaultTC, reCargoPlus, reRustupInstall} {
		for _, m := range re.FindAllStringSubmatch(text, -1) {
			rust(toolchainValue(m[1]))
		}
	}
	for _, m := range reRustupTCEnv.FindAllStringSubmatch(text, -1) {
		pins++
		if v := toolchainValue(m[1]); v != expectedRust {
			problems = append(problems, fmt.Sprintf("%s: Rust toolchain %s, expected %s (RUSTUP_TOOLCHAIN)", rel, v, expectedRust))
		}
	}

	for _, m := range reGoVersionField.FindAllStringSubmatch(text, -1) {
		pins++
		v := toolchainValue(m[1])
		if v == expectedGo {
			continue
		}
		if rel == leadingEdgeWorkflow && reGoReleaseCandidate.MatchString(v) {
			continue
		}
		problems = append(problems, fmt.Sprintf("%s: go-version %s, expected %s", rel, v, expectedGo))
	}
	for _, m := range reGoToolchainEnv.FindAllStringSubmatch(text, -1) {
		pins++
		if v := toolchainValue(m[1]); v != "local" && v != expectedTC {
			problems = append(problems, fmt.Sprintf("%s: GOTOOLCHAIN %s, expected local or %s", rel, v, expectedTC))
		}
	}
	return problems, pins
}

func contains(list []string, s string) bool {
	return slices.Contains(list, s)
}

func main() {
	root := flag.String("root", ".", "repository root directory")
	manifest := flag.String("manifest", "", "optional path to active release-train.json manifest")
	localWorkspace := flag.String("local-workspace", "", "optional parent directory with sibling checkouts")
	maxLag := flag.Int("max-lag", 0, "optional override for max commit lag")
	flag.Parse()

	problems := checkGussetParity(options{
		Root:           *root,
		ManifestPath:   *manifest,
		LocalWorkspace: *localWorkspace,
		MaxLag:         *maxLag,
	})
	if len(problems) > 0 {
		for _, p := range problems {
			fmt.Fprintln(os.Stderr, "pinparity: FAIL:", p)
		}
		os.Exit(1)
	}
	fmt.Println("pinparity: OK (go.mod lines, CI workflow Go and Rust pins aligned)")
}
