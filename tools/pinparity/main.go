package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

const (
	defaultGoVersion   = "1.27.5"
	defaultGoToolchain = "go1.27.5"
	defaultRustChannel = "1.100.0"
	defaultMaxLag      = 50
)

var (
	reGoDirective        = regexp.MustCompile(`(?m)^go\s+(\S+)\s*$`)
	reToolchainDirective = regexp.MustCompile(`(?m)^toolchain\s+(\S+)\s*$`)
	reRustChannel        = regexp.MustCompile(`(?m)^\s*channel\s*=\s*"([^"]+)"\s*$`)
	reFloatingGo         = regexp.MustCompile(`(?m)^\s+go-version:\s*['"]?1\.\d+\.x['"]?\s*$`)
	reFloatingRust       = regexp.MustCompile(`(?m)^\s+toolchain:\s*['"]?stable['"]?\s*$`)
	reFloatingRustup     = regexp.MustCompile(`--default-toolchain\s+stable\b`)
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

func goMajorMinor(v string) string {
	parts := strings.Split(v, ".")
	if len(parts) >= 2 {
		return parts[0] + "." + parts[1]
	}
	return v
}

func checkGussetParity(opts options) []string {
	var problems []string
	expectedGo := defaultGoVersion
	expectedTC := defaultGoToolchain
	expectedRust := defaultRustChannel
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
		if raw, err := os.ReadFile(manifestPath); err == nil {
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

	expectedFloor := goMajorMinor(expectedGo)
	for _, rel := range []string{"go.mod", "bench/r14/host/go.mod", "bench/seed/go/go.mod"} {
		full := filepath.Join(opts.Root, filepath.FromSlash(rel))
		raw, err := os.ReadFile(full)
		if err != nil {
			if rel == "go.mod" {
				problems = append(problems, fmt.Sprintf("missing %s", rel))
			}
			continue
		}
		text := string(raw)
		goMatch := reGoDirective.FindStringSubmatch(text)
		gotGo := "(missing)"
		if goMatch != nil {
			gotGo = goMatch[1]
		}
		if gotGo != expectedGo && gotGo != expectedFloor {
			problems = append(problems, fmt.Sprintf("%s: declares go %s, expected go %s or go %s", rel, gotGo, expectedFloor, expectedGo))
		}
		needsExplicitTC := expectedTC != "go"+gotGo
		if m := reToolchainDirective.FindStringSubmatch(text); m == nil {
			if needsExplicitTC {
				problems = append(problems, fmt.Sprintf("%s: missing toolchain directive (expected toolchain %s)", rel, expectedTC))
			}
		} else if m[1] != expectedTC {
			problems = append(problems, fmt.Sprintf("%s: declares toolchain %s, expected toolchain %s", rel, m[1], expectedTC))
		}
	}

	rustTomlPath := filepath.Join(opts.Root, "rust-toolchain.toml")
	if raw, err := os.ReadFile(rustTomlPath); err != nil {
		problems = append(problems, "missing rust-toolchain.toml")
	} else {
		m := reRustChannel.FindStringSubmatch(string(raw))
		got := "(missing)"
		if m != nil {
			got = m[1]
		}
		if got != expectedRust {
			problems = append(problems, fmt.Sprintf("rust-toolchain.toml: channel is %q, expected %q", got, expectedRust))
		}
	}

	wfDir := filepath.Join(opts.Root, ".github", "workflows")
	if entries, err := os.ReadDir(wfDir); err == nil {
		for _, e := range entries {
			if e.IsDir() || (!strings.HasSuffix(e.Name(), ".yml") && !strings.HasSuffix(e.Name(), ".yaml")) {
				continue
			}
			rel := filepath.ToSlash(filepath.Join(".github", "workflows", e.Name()))
			raw, err := os.ReadFile(filepath.Join(wfDir, e.Name()))
			if err != nil {
				continue
			}
			text := string(raw)
			if reFloatingGo.MatchString(text) {
				problems = append(problems, fmt.Sprintf("%s: contains floating go-version (1.x.x)", rel))
			}
			if reFloatingRust.MatchString(text) || reFloatingRustup.MatchString(text) {
				problems = append(problems, fmt.Sprintf("%s: contains floating Rust stable toolchain", rel))
			}
		}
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
				problems = append(problems, fmt.Sprintf("upstream gusset pin %s lags HEAD by %d commits (limit: %d)", up.Commit[:12], lag, maxLag))
			}
		}
	}

	return problems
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
	fmt.Println("pinparity: OK (gusset go.mod, rust-toolchain.toml, and CI workflows aligned)")
}
