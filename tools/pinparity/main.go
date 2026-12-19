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
//   - no workflow uses a floating `go-version: 1.N.x` or a Rust `stable`, and
//     every exact three-part Go or Rust version a workflow pins is the
//     expected one. Two-part Rust floors ('1.100', '1.97'), dated nightlies
//     and Go release candidates are deliberate and are not compared, and the
//     floor's first release (rustFloorRelease) is allowed;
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

var (
	reGoDirective        = regexp.MustCompile(`(?m)^go\s+(\S+)\s*$`)
	reToolchainDirective = regexp.MustCompile(`(?m)^toolchain\s+(\S+)\s*$`)
	reRustChannel        = regexp.MustCompile(`(?m)^\s*channel\s*=\s*"([^"]+)"\s*$`)
	reFloatingGo         = regexp.MustCompile(`(?m)^\s+go-version:\s*['"]?\d+\.\d+\.x['"]?\s*$`)
	reFloatingRust       = regexp.MustCompile(`(?m)^\s+toolchain:\s*['"]?stable['"]?\s*$`)
	reFloatingRustup     = regexp.MustCompile(`--default-toolchain\s+stable\b`)
	reFloatingCargoPlus  = regexp.MustCompile(`\bcargo\s+\+stable\b`)
	reExactCargoPlus     = regexp.MustCompile(`\bcargo\s+\+(\d+\.\d+\.\d+)\b`)
	reFloatingRustupEnv  = regexp.MustCompile(`\bRUSTUP_TOOLCHAIN\s*[=:]\s*['"]?stable\b`)
	reExactRustupEnv     = regexp.MustCompile(`\bRUSTUP_TOOLCHAIN\s*[=:]\s*['"]?(\d+\.\d+\.\d+)\b`)
	reExactGo            = regexp.MustCompile(`(?m)^\s+go-version:\s*['"]?(\d+\.\d+\.\d+)['"]?\s*$`)
	reExactRust          = regexp.MustCompile(`(?m)^\s+toolchain:\s*['"]?(\d+\.\d+\.\d+)['"]?\s*$`)
	reExactRustup        = regexp.MustCompile(`--default-toolchain\s+['"]?(\d+\.\d+\.\d+)\b`)
)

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
	checked := 0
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
		checked++
		text := string(raw)
		if reFloatingGo.MatchString(text) {
			problems = append(problems, fmt.Sprintf("%s: contains floating go-version (1.N.x)", rel))
		}
		if reFloatingRust.MatchString(text) || reFloatingRustup.MatchString(text) || reFloatingCargoPlus.MatchString(text) || reFloatingRustupEnv.MatchString(text) {
			problems = append(problems, fmt.Sprintf("%s: contains floating Rust stable toolchain", rel))
		}
		for _, m := range reExactGo.FindAllStringSubmatch(text, -1) {
			if m[1] != expectedGo {
				problems = append(problems, fmt.Sprintf("%s: go-version %s, expected %s", rel, m[1], expectedGo))
			}
		}
		for _, re := range []*regexp.Regexp{reExactRust, reExactRustup, reExactCargoPlus, reExactRustupEnv} {
			for _, m := range re.FindAllStringSubmatch(text, -1) {
				if m[1] != expectedRust && m[1] != rustFloorRelease {
					problems = append(problems, fmt.Sprintf("%s: Rust toolchain %s, expected %s", rel, m[1], expectedRust))
				}
			}
		}
	}
	if err == nil && checked == 0 {
		problems = append(problems, fmt.Sprintf("%s holds no workflow files; nothing was checked", wfDir))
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

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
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
