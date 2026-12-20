package main

import (
	"strings"
	"testing"
)

func TestCgoFuncPragmasSatisfyR5AndR1(t *testing.T) {
	ffi, list := writeModule(t, map[string]string{
		"bindings.go": `package shim

//cgo:func myservice_engine_init noescape nocallback
func myserviceEngineInit()
`,
	})

	var stdout, stderr strings.Builder
	if code := realMain([]string{"-exports", list, ffi}, &stdout, &stderr); code != 0 {
		t.Fatalf("inline //cgo:func noescape nocallback: exit %d, want 0; stderr:\n%s", code, stderr.String())
	}
}

func TestCgoFuncPragmasWithSeparateDirectiveLines(t *testing.T) {
	ffi, list := writeModule(t, map[string]string{
		"bindings.go": `package shim

//cgo:noescape
//cgo:nocallback
//cgo:func myservice_engine_init
func myserviceEngineInit()
`,
	})

	var stdout, stderr strings.Builder
	if code := realMain([]string{"-exports", list, ffi}, &stdout, &stderr); code != 0 {
		t.Fatalf("stacked //cgo:noescape + //cgo:nocallback + //cgo:func: exit %d, want 0; stderr:\n%s", code, stderr.String())
	}
}

func TestCgoFuncPragmasMissingDirectivesAreReported(t *testing.T) {
	ffi, list := writeModule(t, map[string]string{
		"bindings.go": `package shim

//cgo:func myservice_engine_init
func myserviceEngineInit()
`,
	})

	var stdout, stderr strings.Builder
	code := realMain([]string{"-exports", list, ffi}, &stdout, &stderr)
	got := stderr.String()
	if code != 1 {
		t.Fatalf("missing directives on //cgo:func: exit %d, want 1; stdout:\n%s\nstderr:\n%s", code, stdout.String(), got)
	}
	for _, want := range []string{
		"missing '#cgo noescape myservice_engine_init'",
		"missing '#cgo nocallback myservice_engine_init'",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	if strings.Contains(got, "R1:") {
		t.Errorf("//cgo:func must satisfy R1 wrapper check; got:\n%s", got)
	}
}

func TestCgoFuncPragmasRespectPrefixExactnessAndSpaceComments(t *testing.T) {
	exports := []string{"gusset_cancel", "gusset_cancel_all"}
	dir := t.TempDir()
	write(t, dir, "bindings.go", `package ffi

// cgo:func gusset_cancel noescape nocallback
//cgo:func gusset_cancel_all noescape nocallback
//cgo:func gusset_cancel
func gussetCancel()
func gussetCancelAll()
`)

	v, err := checkDirectives(buildContext(nil), dir, exports)
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Join(v, "\n")
	if len(v) != 2 ||
		!strings.Contains(got, "'#cgo noescape gusset_cancel'") ||
		!strings.Contains(got, "'#cgo nocallback gusset_cancel'") {
		t.Fatalf("want gusset_cancel missing both directives (space comment ignored, prefix exact), got:\n%s", got)
	}
}
