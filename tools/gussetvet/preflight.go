package main

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// Exit codes matching gussetvet's CLI contract:
//   - 0: every module, package, and tag set analyzed cleanly (or -h)
//   - 1: violation found, or a package/module failed to load or analyze
//   - 2: usage error, unknown flag, or refused verdict-masking flag
const (
	exitClean     = 0
	exitViolation = 1
	exitUsage     = 2
)

// valueFlags are the flags that consume the following argument when not given as -name=value.
var valueFlags = map[string]bool{
	"exports":    true,
	"tags":       true,
	"tag-matrix": true,
}

// passCovers describes what each analysis pass enforces, used in stderr warnings
// whenever a pass is switched off on the command line.
var passCovers = map[string]string{
	"r1": "R1 export wrapper coverage",
	"r4": "R4 allocator symmetry (C.free and preamble free()/realloc(..., 0))",
	"r5": "R5 cgo directives (#cgo noescape/nocallback, unlisted targetDir calls) and //export ban",
}

// cmdFlag is one flag parsed by scanFlags.
type cmdFlag struct {
	name     string
	value    string
	hasValue bool
	start    int
	end      int
}

// scanFlags walks the leading flags before the first positional argument or "--".
// It is the single flag scanner used by preflight so all checks agree on flag
// boundaries and consumed values (modeled on GoSree cmd/gosree/preflight.go).
func scanFlags(args []string) (flags []cmdFlag, posArgs []string, err error) {
	i := 0
	for ; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			return flags, args[i+1:], nil
		}
		if len(arg) < 2 || arg[0] != '-' {
			break
		}
		name := strings.TrimLeft(arg, "-")
		if name == "" {
			return nil, nil, fmt.Errorf("invalid flag %q", arg)
		}
		f := cmdFlag{name: name, start: i}
		if k := strings.IndexByte(name, '='); k >= 0 {
			f.name, f.value, f.hasValue = name[:k], name[k+1:], true
		} else if valueFlags[name] {
			if i+1 >= len(args) {
				return nil, nil, fmt.Errorf("flag needs an argument: -%s", name)
			}
			i++
			f.value, f.hasValue = args[i], true
		}
		f.end = i + 1
		flags = append(flags, f)
	}
	return flags, args[i:], nil
}

func (f cmdFlag) parseBool() (bool, error) {
	if !f.hasValue {
		return true, nil
	}
	b, err := strconv.ParseBool(f.value)
	if err != nil {
		return false, fmt.Errorf("invalid boolean value %q for -%s: %w", f.value, f.name, err)
	}
	return b, nil
}

// cliPlan is the validated execution plan produced by preflight.
type cliPlan struct {
	help          bool
	scanModule    bool
	targetDir     string
	exportsFile   string
	tagSets       [][]string // each element is one comma-separated tag configuration (nil = default build)
	nestedModules bool
	enableR1      bool
	enableR4      bool
	enableR5      bool
	warnings      []string
}

// parseCommandLine performs fail-closed preflight validation on args.
//
// It refuses verdict-masking flags (-fix, -diff, -h=false), validates -tags and
// -tag-matrix strictly, and records stderr warnings whenever flags narrow
// analysis coverage (-r1=false, -r4=false, -r5=false, -nested-modules=false) or
// conflict across repeated flags.
func parseCommandLine(args []string) (cliPlan, error) {
	flags, posArgs, err := scanFlags(args)
	if err != nil {
		return cliPlan{}, err
	}

	p := cliPlan{
		targetDir:     "internal/ffi",
		nestedModules: true,
		enableR1:      true,
		enableR4:      true,
		enableR5:      true,
	}

	var (
		exportsSet   bool
		tagsSet      bool
		tagMatrixSet bool
		tagsRaw      string
		tagMatrixRaw string
		givenBool    = map[string]bool{}
		changedBool  []string
	)
	recordBool := func(name string, v bool) {
		if prev, ok := givenBool[name]; ok && prev != v && !slices.Contains(changedBool, name) {
			changedBool = append(changedBool, name)
		}
		givenBool[name] = v
	}

	for _, f := range flags {
		switch f.name {
		case "h", "help":
			b, err := f.parseBool()
			if err != nil {
				return cliPlan{}, err
			}
			if !b {
				return cliPlan{}, errors.New("-" + f.name + "=false is not supported: refusing to bypass analysis")
			}
			return cliPlan{help: true}, nil

		case "fix", "diff":
			b, err := f.parseBool()
			if err != nil {
				return cliPlan{}, err
			}
			if b {
				return cliPlan{}, errors.New("-" + f.name + " is not supported: gussetvet offers no suggested fixes, and verdict-masking flags are refused")
			}

		case "exports":
			exportsSet = true
			p.exportsFile = f.value

		case "tags":
			tagsSet = true
			tagsRaw = f.value

		case "tag-matrix":
			tagMatrixSet = true
			tagMatrixRaw = f.value

		case "nested-modules":
			b, err := f.parseBool()
			if err != nil {
				return cliPlan{}, err
			}
			p.nestedModules = b
			recordBool("nested-modules", b)

		case "scan-module":
			b, err := f.parseBool()
			if err != nil {
				return cliPlan{}, err
			}
			p.scanModule = b
			recordBool("scan-module", b)

		case "r1":
			b, err := f.parseBool()
			if err != nil {
				return cliPlan{}, err
			}
			p.enableR1 = b
			recordBool("r1", b)

		case "r4":
			b, err := f.parseBool()
			if err != nil {
				return cliPlan{}, err
			}
			p.enableR4 = b
			recordBool("r4", b)

		case "r5":
			b, err := f.parseBool()
			if err != nil {
				return cliPlan{}, err
			}
			p.enableR5 = b
			recordBool("r5", b)

		default:
			return cliPlan{}, fmt.Errorf("flag provided but not defined: -%s", f.name)
		}
	}

	if len(posArgs) > 1 {
		return cliPlan{}, fmt.Errorf("want at most one directory, got %d", len(posArgs))
	}
	if len(posArgs) == 1 {
		p.targetDir = posArgs[0]
	} else if p.scanModule {
		p.targetDir = "."
	}

	if exportsSet && p.exportsFile == "" {
		return cliPlan{}, errors.New("-exports needs a file")
	}

	if p.scanModule && exportsSet {
		return cliPlan{}, errors.New("-scan-module cannot be combined with -exports")
	}

	if tagsSet && tagMatrixSet {
		return cliPlan{}, errors.New("-tags and -tag-matrix cannot be used together")
	}

	if tagMatrixSet {
		sets, err := parseTagMatrix(tagMatrixRaw)
		if err != nil {
			return cliPlan{}, fmt.Errorf("-tag-matrix: %w", err)
		}
		p.tagSets = sets
	} else {
		tags, err := parseTags(tagsRaw)
		if err != nil {
			return cliPlan{}, fmt.Errorf("-tags: %w", err)
		}
		p.tagSets = [][]string{tags}
	}

	for _, name := range changedBool {
		p.warnings = append(p.warnings, fmt.Sprintf("-%s was given more than once with different values: the last, -%s=%t, decides", name, name, givenBool[name]))
	}
	if !p.nestedModules {
		p.warnings = append(p.warnings, "-nested-modules=false: nested Go modules under the repository root are not analysed; exit status 0 does not mean nested modules were checked")
	}

	var off []string
	if !p.enableR1 {
		off = append(off, "-r1 ("+passCovers["r1"]+")")
	}
	if !p.enableR4 {
		off = append(off, "-r4 ("+passCovers["r4"]+")")
	}
	if !p.enableR5 {
		off = append(off, "-r5 ("+passCovers["r5"]+")")
	}
	if len(off) > 0 {
		p.warnings = append(p.warnings, "analysis passes are switched off by the command line: "+strings.Join(off, "; ")+
			". Exit status 0 then does not mean those rules were checked")
	}

	return p, nil
}

// buildTag is what a //go:build expression accepts as a tag.
var buildTag = regexp.MustCompile(`^[A-Za-z0-9_.]+$`)

// parseTags splits a -tags value on commas, as go build does, dropping empty
// entries. Anything that is not a tag is a usage error.
func parseTags(s string) ([]string, error) {
	var tags []string
	for _, t := range strings.Split(s, ",") {
		if t == "" {
			continue
		}
		if !buildTag.MatchString(t) {
			return nil, fmt.Errorf("%q is not a build tag; separate tags with commas", t)
		}
		tags = append(tags, t)
	}
	return tags, nil
}

// parseTagMatrix parses a semicolon-separated list of build-tag configurations.
// The literal "default" or an empty entry selects the default build (no extra tags).
// Example: "default;gusset_pkgconfig;gusset_uniffi_engine".
func parseTagMatrix(s string) ([][]string, error) {
	if strings.TrimSpace(s) == "" {
		return nil, errors.New("must specify at least one tag configuration")
	}
	parts := strings.Split(s, ";")
	var out [][]string
	for _, part := range parts {
		if part == "" || part == "default" {
			out = append(out, nil)
			continue
		}
		tags, err := parseTags(part)
		if err != nil {
			return nil, err
		}
		out = append(out, tags)
	}
	if len(out) == 0 {
		return nil, errors.New("must specify at least one tag configuration")
	}
	return out, nil
}
