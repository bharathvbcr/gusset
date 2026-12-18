// Package plugin registers the Gusset analyzers as a golangci-lint v2 module
// plugin (https://golangci-lint.run/plugins/module-plugins/).
package plugin

import (
	"github.com/bharathvbcr/gusset/tools/gussetvet/analyzers"
	"github.com/golangci/plugin-module-register/register"
	"golang.org/x/tools/go/analysis"
)

func init() {
	register.Plugin("gussetvet", New)
}

// Settings configures the gussetvet golangci-lint module plugin from .golangci.yml.
type Settings struct {
	Exports    string `json:"exports"`
	CheckTests bool   `json:"check_tests"`
}

// Plugin exposes Gusset's go/analysis analyzers to golangci-lint.
type Plugin struct {
	settings Settings
}

// New constructs the gussetvet golangci-lint module plugin.
func New(settings any) (register.LinterPlugin, error) {
	s, err := register.DecodeSettings[Settings](settings)
	if err != nil {
		return nil, err
	}
	return &Plugin{settings: s}, nil
}

// BuildAnalyzers returns the Gusset R5, R4, R1, Buffer.Bytes(), and Submit
// ticket analyzers.
func (p *Plugin) BuildAnalyzers() ([]*analysis.Analyzer, error) {
	return analyzers.NewAll(analyzers.Config{
		ExportsFile: p.settings.Exports,
		CheckTests:  p.settings.CheckTests,
	}), nil
}

// GetLoadMode requests full type information for Buffer.Bytes(), Submit, and
// cgo function resolution.
func (p *Plugin) GetLoadMode() string {
	return register.LoadModeTypesInfo
}
