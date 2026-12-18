package ci_test

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

func TestCrossIncludesArm64Musl(t *testing.T) {
	mkBytes, err := os.ReadFile("../../Makefile")
	if err != nil {
		t.Fatal(err)
	}
	mk := string(mkBytes)
	if !regexp.MustCompile(`(?m)^CROSS_TARGETS \?=.*\baarch64-unknown-linux-musl\b`).MatchString(mk) {
		t.Error("Makefile CROSS_TARGETS does not include aarch64-unknown-linux-musl")
	}

	crossJob := strings.Join(jobLines(workflows(t)["matrix.yml"], "cross"), "\n")
	if !strings.Contains(crossJob, "aarch64-unknown-linux-musl") {
		t.Error("matrix.yml cross job targets do not include aarch64-unknown-linux-musl")
	}
}

func TestMuslJobRunsFullSuitesWithLeakProfile(t *testing.T) {
	muslLines := jobLines(workflows(t)["matrix.yml"], "musl")
	if len(muslLines) == 0 {
		t.Fatal("matrix.yml has no musl job")
	}
	musl := strings.Join(muslLines, "\n")

	for _, want := range []string{
		"cargo test --locked --workspace",
		"go test -timeout 15m ./...",
		"GUSSET_REQUIRE_LEAK_PROFILE: '1'",
		"llvm-tools",
	} {
		if !strings.Contains(musl, want) {
			t.Errorf("matrix.yml musl job is missing %q", want)
		}
	}
}

func TestDarwinSafetyChecksWired(t *testing.T) {
	lines := workflows(t)["matrix.yml"]

	for _, job := range []string{"cgocheck2", "memlimit"} {
		body := strings.Join(jobLines(lines, job), "\n")
		if body == "" {
			t.Fatalf("matrix.yml has no %s job", job)
		}
		if !strings.Contains(body, "macos-latest") {
			t.Errorf("matrix.yml %s job does not include macos-latest", job)
		}
		if !strings.Contains(body, "components: llvm-tools") {
			t.Errorf("matrix.yml %s job does not install llvm-tools for Darwin Mach-O LTO stripping", job)
		}
	}

	allocAPI := strings.Join(jobLines(lines, "allocator-api"), "\n")
	if allocAPI == "" {
		t.Fatal("matrix.yml has no allocator-api job")
	}
	for _, want := range []string{
		"go test -race -run 'TestInterop'",
		"go test -race -count=1 -timeout 15m .",
	} {
		if !strings.Contains(allocAPI, want) {
			t.Errorf("matrix.yml allocator-api job is missing %q", want)
		}
	}
}
