// Command cigate is Gusset's unified, stdlib-only CI gate CLI.
//
//	cigate lint [list|install|step...]
//	cigate test-filtered [-min-passed N] [-kind auto|go|go-bin|cargo] [-env K=V]... -- <cmd> [args...]
//	cigate install-pc -in TEMPLATE -out DEST -libdir DIR -includedir DIR -version VER
package main

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, "usage: cigate <lint|test-filtered|install-pc> [args...]")
		return 2
	}
	switch args[0] {
	case "lint":
		return runLint(args[1:], stdout, stderr)
	case "test-filtered":
		return runTestFiltered(args[1:], stdout, stderr)
	case "install-pc":
		return runInstallPC(args[1:], stdout, stderr)
	default:
		fmt.Fprintf(stderr, "cigate: unknown subcommand %q (want lint, test-filtered, or install-pc)\n", args[0])
		return 2
	}
}

// resolveGoBin resolves GOBIN, falling back to GOPATH/bin, using the provided
// environment. It returns "" if neither can be determined.
func resolveGoBin(env []string) string {
	if v := getEnv(env, "GOBIN"); v != "" {
		return v
	}
	if gobin := goEnv(env, "GOBIN"); gobin != "" {
		return gobin
	}
	if gp := getEnv(env, "GOPATH"); gp != "" {
		first := filepath.SplitList(gp)[0]
		if first != "" {
			return filepath.Join(first, "bin")
		}
	}
	if gp := goEnv(env, "GOPATH"); gp != "" {
		first := filepath.SplitList(gp)[0]
		if first != "" {
			return filepath.Join(first, "bin")
		}
	}
	return ""
}

func goEnv(env []string, key string) string {
	cmd := exec.Command(resolveCmd(env, "go"), "env", key)
	cmd.Env = env
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// prependGoBin resolves GOBIN (with GOPATH/bin fallback) and prepends it to
// PATH in a copy of env so pinned tools shadow system binaries.
func prependGoBin(env []string) []string {
	gobin := resolveGoBin(env)
	if gobin == "" {
		return append([]string(nil), env...)
	}
	return prependPath(env, gobin)
}

// prependPath returns a copy of env with dir prepended to PATH.
func prependPath(env []string, dir string) []string {
	if dir == "" {
		return append([]string(nil), env...)
	}
	out := make([]string, 0, len(env)+1)
	found := false
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok && k == "PATH" {
			found = true
			if v == "" {
				out = append(out, "PATH="+dir)
			} else {
				out = append(out, "PATH="+dir+string(os.PathListSeparator)+v)
			}
			continue
		}
		out = append(out, kv)
	}
	if !found {
		out = append(out, "PATH="+dir)
	}
	return out
}

func getEnv(env []string, key string) string {
	prefix := key + "="
	var val string
	for _, kv := range env {
		if strings.HasPrefix(kv, prefix) {
			val = kv[len(prefix):]
		}
	}
	return val
}

func setEnv(env []string, key, val string) []string {
	prefix := key + "="
	out := make([]string, 0, len(env)+1)
	replaced := false
	for _, kv := range env {
		if strings.HasPrefix(kv, prefix) {
			if !replaced {
				out = append(out, prefix+val)
				replaced = true
			}
			continue
		}
		out = append(out, kv)
	}
	if !replaced {
		out = append(out, prefix+val)
	}
	return out
}
