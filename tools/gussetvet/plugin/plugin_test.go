package plugin_test

import (
	"testing"

	"github.com/bharathvbcr/gusset/tools/gussetvet/plugin"
	"github.com/golangci/plugin-module-register/register"
)

func TestPluginRegistrationAndAnalyzers(t *testing.T) {
	newPlugin, err := register.GetPlugin("gussetvet")
	if err != nil {
		t.Fatalf("register.GetPlugin(\"gussetvet\"): %v", err)
	}
	p, err := newPlugin(map[string]any{"check_tests": false})
	if err != nil {
		t.Fatalf("New plugin: %v", err)
	}
	if mode := p.GetLoadMode(); mode != register.LoadModeTypesInfo {
		t.Fatalf("GetLoadMode() = %q, want %q", mode, register.LoadModeTypesInfo)
	}
	got, err := p.BuildAnalyzers()
	if err != nil {
		t.Fatalf("BuildAnalyzers(): %v", err)
	}
	wantNames := map[string]bool{
		"gussetr5":     true,
		"gussetr4":     true,
		"gussetr1":     true,
		"gussetbuf":    true,
		"gussetsubmit": true,
	}
	if len(got) != len(wantNames) {
		t.Fatalf("got %d analyzers, want %d", len(got), len(wantNames))
	}
	for _, a := range got {
		if !wantNames[a.Name] {
			t.Errorf("unexpected analyzer %q", a.Name)
		}
		delete(wantNames, a.Name)
	}
	if len(wantNames) > 0 {
		t.Errorf("missing analyzers: %v", wantNames)
	}

	// Ensure direct plugin.New works with nil settings.
	p2, err := plugin.New(nil)
	if err != nil {
		t.Fatalf("plugin.New(nil): %v", err)
	}
	if _, err := p2.BuildAnalyzers(); err != nil {
		t.Fatalf("p2.BuildAnalyzers(): %v", err)
	}
}
