package ci_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Owner branches run on a self-hosted runner that keeps the checkout, .git
// included, from one job to the next but empties RUNNER_TEMP. A worktree added
// under RUNNER_TEMP is therefore gone from disk and still registered when the
// next job starts, and a plain `git worktree add` at the same path refuses:
//
//	fatal: '.../_temp/base' is a missing but already registered worktree
//
// That failed the R15 job (run 50872936555) with nothing wrong in the change
// under test. A job killed while git was still populating the worktree leaves
// the registration locked as well, which one --force does not override.

// worktreeAdds returns every `git worktree add` command in a workflow.
func worktreeAdds(lines []string) []string {
	var adds []string
	for _, l := range logicalLines(lines) {
		s := strings.TrimSpace(l.text)
		if strings.HasPrefix(s, "git worktree add ") {
			adds = append(adds, s)
		}
	}
	return adds
}

// toyGitEnv is the caller's environment without the GIT_* variables a hook or a
// linked worktree sets, which would point these commands at the real repository.
func toyGitEnv(extra ...string) []string {
	var env []string
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "GIT_") {
			env = append(env, kv)
		}
	}
	return append(env, extra...)
}

func TestWorktreeAddsSurviveAPersistentCheckout(t *testing.T) {
	found := 0
	for name, lines := range workflows(t) {
		for _, add := range worktreeAdds(lines) {
			found++
			t.Run(name, func(t *testing.T) {
				repo, tmp := t.TempDir(), filepath.Join(t.TempDir(), "temp")
				env := toyGitEnv("RUNNER_TEMP="+tmp, "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1")
				runBounded(t, repo, env, "git", "init", "-q")
				runBounded(t, repo, env, "git", "-c", "user.name=t", "-c", "user.email=t@example.invalid",
					"commit", "-q", "--allow-empty", "-m", "base")
				env = append(env, "BASE_SHA="+runBounded(t, repo, env, "git", "rev-parse", "HEAD"))

				base := filepath.Join(tmp, "base")
				job := func() {
					t.Helper()
					// What the runner does between jobs.
					if err := os.RemoveAll(tmp); err != nil {
						t.Fatal(err)
					}
					if err := os.MkdirAll(tmp, 0o755); err != nil {
						t.Fatal(err)
					}
					runBounded(t, repo, env, "bash", "-euo", "pipefail", "-c", add)
					if _, err := os.Stat(filepath.Join(base, ".git")); err != nil {
						t.Fatalf("%q left no worktree at $RUNNER_TEMP/base: %v", add, err)
					}
				}
				job()
				job()
				runBounded(t, repo, env, "git", "worktree", "lock", base)
				job()
			})
		}
	}
	if found == 0 {
		t.Fatal("no workflow runs `git worktree add`: the bench job changed shape and this test checks nothing")
	}
}
