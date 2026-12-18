package vetcore

import (
	"bufio"
	"errors"
	"fmt"
	"go/build"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// CrossFreeAllowed lists the explicit relative file paths permitted to call
// C.free or libc free()/realloc().
//
// `tests/cgoprobe` frees memory it malloc'd itself, and holds the deliberate
// cross-free that the ASan job runs as a negative test. Both are the point of
// that package, so they are named here by explicit relative path rather than
// excluded by a pattern that would silently exempt future files.
var CrossFreeAllowed = map[string]bool{
	filepath.Join("tests", "cgoprobe", "probe.go"):     true,
	filepath.Join("tests", "cgoprobe", "crossfree.go"): true,
}

// IsCrossFreeAllowed reports whether rel (relative to module root) is in the
// explicit R4 allowlist.
func IsCrossFreeAllowed(rel string) bool {
	return CrossFreeAllowed[filepath.Clean(rel)]
}

// buildTag is what a //go:build expression accepts as a tag.
var buildTag = regexp.MustCompile(`^[A-Za-z0-9_.]+$`)

// ParseTags splits a -tags value on commas, as go build does, dropping empty
// entries. Anything that is not a tag is a usage error.
func ParseTags(s string) ([]string, error) {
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

// BuildContext is go/build's default context (GOOS, GOARCH, cgo, release
// tags) with tags added.
func BuildContext(tags []string) *build.Context {
	ctx := build.Default
	ctx.BuildTags = append(append([]string(nil), build.Default.BuildTags...), tags...)
	return &ctx
}

// ModuleRoot returns the directory of the nearest go.mod at or above dir.
func ModuleRoot(dir string) (string, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", fmt.Errorf("cannot resolve %s: %w", dir, err)
	}
	for d := abs; ; d = filepath.Dir(d) {
		if _, err := os.Stat(filepath.Join(d, "go.mod")); err == nil {
			return d, nil
		} else if !os.IsNotExist(err) {
			return "", fmt.Errorf("cannot stat %s: %w", filepath.Join(d, "go.mod"), err)
		}
		if filepath.Dir(d) == d {
			return "", fmt.Errorf("no go.mod at or above %s, so there is no module to scan", abs)
		}
	}
}

// ReadLines reads all lines from path.
func ReadLines(path string) ([]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	var lines []string
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		lines = append(lines, scanner.Text())
	}
	return lines, scanner.Err()
}

// ReadExports reads the export list at path: one symbol per line, blank lines
// and '#' comments dropped. A list with no symbol is an error.
func ReadExports(path string) ([]string, error) {
	lines, err := ReadLines(path)
	if err != nil {
		return nil, fmt.Errorf("failed to read %s: %w", path, err)
	}
	var out []string
	for _, l := range lines {
		l = strings.TrimSpace(l)
		if l == "" || strings.HasPrefix(l, "#") {
			continue
		}
		out = append(out, l)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no exports listed in %s; nothing was checked", path)
	}
	return out, nil
}

// CleanEnv returns os.Environ() with any -toolexec / --toolexec flag (both
// -toolexec=X and space-separated -toolexec X forms) removed from GOFLAGS so
// in-process go/packages or go env calls never trigger recursive -toolexec
// loops.
func CleanEnv() []string {
	return CleanEnvFrom(os.Environ())
}

// CleanEnvFrom sanitizes GOFLAGS in the provided environment slice.
func CleanEnvFrom(environ []string) []string {
	env := make([]string, 0, len(environ))
	for _, e := range environ {
		if val, ok := strings.CutPrefix(e, "GOFLAGS="); ok {
			sanitized := SanitizeGOFLAGS(val)
			if sanitized != "" {
				env = append(env, "GOFLAGS="+sanitized)
			}
			continue
		}
		env = append(env, e)
	}
	return env
}

// SanitizeGOFLAGS strips -toolexec=X, --toolexec=X, -toolexec X, and
// --toolexec X from a GOFLAGS value while preserving all other flags and
// quoting.
func SanitizeGOFLAGS(val string) string {
	tokens := splitGOFLAGS(val)
	var kept []string
	for i := 0; i < len(tokens); i++ {
		tok := tokens[i]
		unquoted := unquoteToken(tok)
		if unquoted == "-toolexec" || unquoted == "--toolexec" {
			// Skip the following argument as well if present.
			if i+1 < len(tokens) {
				i++
			}
			continue
		}
		if strings.HasPrefix(unquoted, "-toolexec=") || strings.HasPrefix(unquoted, "--toolexec=") {
			continue
		}
		kept = append(kept, tok)
	}
	return strings.Join(kept, " ")
}

// splitGOFLAGS splits a GOFLAGS string on ASCII whitespace while keeping
// single- and double-quoted segments intact (matching Go's cmd/go/internal/quoted).
func splitGOFLAGS(s string) []string {
	var tokens []string
	var cur strings.Builder
	var quote byte
	inToken := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if quote != 0 {
			cur.WriteByte(c)
			if c == quote {
				quote = 0
			}
			continue
		}
		switch c {
		case ' ', '\t', '\n', '\r':
			if inToken {
				tokens = append(tokens, cur.String())
				cur.Reset()
				inToken = false
			}
		case '\'', '"':
			quote = c
			cur.WriteByte(c)
			inToken = true
		default:
			cur.WriteByte(c)
			inToken = true
		}
	}
	if inToken {
		tokens = append(tokens, cur.String())
	}
	return tokens
}

func unquoteToken(tok string) string {
	var out strings.Builder
	var quote byte
	for i := 0; i < len(tok); i++ {
		c := tok[i]
		if quote != 0 {
			if c == quote {
				quote = 0
				continue
			}
			out.WriteByte(c)
			continue
		}
		if c == '\'' || c == '"' {
			quote = c
			continue
		}
		out.WriteByte(c)
	}
	return out.String()
}

// replaceTarget matches the local-directory right-hand side of a go.mod replace
// directive, in the single-line and the block form.
var replaceTarget = regexp.MustCompile(`=>\s*"?(\.{1,2}/[^\s"]*|\.)"?\s*(//.*)?$`)

// ReplacedDirs returns the directories root's go.mod replaces a module with.
func ReplacedDirs(root string) (map[string]bool, error) {
	lines, err := ReadLines(filepath.Join(root, "go.mod"))
	if errors.Is(err, os.ErrNotExist) {
		return map[string]bool{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read go.mod in %s: %w", root, err)
	}
	dirs := map[string]bool{}
	for _, line := range lines {
		if m := replaceTarget.FindStringSubmatch(strings.TrimSpace(line)); m != nil {
			dirs[filepath.Join(root, filepath.FromSlash(m[1]))] = true
		}
	}
	return dirs, nil
}
