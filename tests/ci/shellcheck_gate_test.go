package ci_test

import (
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestShellcheckPinsAreWellFormed(t *testing.T) {
	vars := map[string]string{}
	for _, l := range readLines(t, "../../tools/ci/versions.env") {
		if m := versionsVar.FindStringSubmatch(l); m != nil {
			vars[m[1]] = m[2]
		}
	}
	if v := vars["SHELLCHECK_VERSION"]; !regexp.MustCompile(`^\d+\.\d+\.\d+$`).MatchString(v) {
		t.Errorf("tools/ci/versions.env SHELLCHECK_VERSION=%q, want an exact x.y.z", v)
	}
	if v := vars["SHELLCHECK_SHA256_LINUX_X86_64"]; !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(v) {
		t.Errorf("tools/ci/versions.env SHELLCHECK_SHA256_LINUX_X86_64=%q, want 64 lowercase hex", v)
	}
}

func shellcheckGateProblems(lintSh string) []string {
	var out []string
	for _, c := range []struct{ want, why string }{
		{"step_shellcheck()", "define the shellcheck lint step"},
		{"need shellcheck", "verify the pinned shellcheck binary before running"},
		{"$SHELLCHECK_VERSION", "pin the shellcheck version from tools/ci/versions.env"},
		{"git ls-files -z -- '*.sh'", "scan tracked shell scripts with NUL-delimited paths"},
		{"$SHELLCHECK_SHA256_LINUX_X86_64", "verify downloaded shellcheck archive against pinned SHA-256"},
		{"sha256sum -c -", "check the downloaded shellcheck archive digest before extraction"},
		{"install_shellcheck", "install the pinned shellcheck binary in install_tools"},
	} {
		if !strings.Contains(lintSh, c.want) {
			out = append(out, "tools/ci/lint.sh lacks `"+c.want+"`: "+c.why)
		}
	}
	return out
}

func TestShellcheckGateIsWiredAndPinned(t *testing.T) {
	lintSh := string(mustRead(t, filepath.Join(moduleRoot(t), "tools", "ci", "lint.sh")))
	for _, p := range shellcheckGateProblems(lintSh) {
		t.Error(p)
	}
	found := false
	for _, s := range lintSteps(t) {
		if s == "shellcheck" {
			found = true
			break
		}
	}
	if !found {
		t.Error("tools/ci/lint.sh STEPS does not include shellcheck")
	}
}

func TestPlantedWeakShellcheckGateIsCaught(t *testing.T) {
	weak := "#!/bin/sh\nSTEPS=\"gofmt\"\n"
	if got := shellcheckGateProblems(weak); len(got) != 7 {
		t.Errorf("weak lint.sh: got %d problems %v, want 7", len(got), got)
	}
}
