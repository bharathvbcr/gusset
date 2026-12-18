//go:build unix && cgo

package gussetcheck

import (
	"context"

	"github.com/bharathvbcr/gusset"
)

func runNative(ctx context.Context, cfg *config) (Report, error) {
	if err := ctx.Err(); err != nil {
		return Report{Linked: true, ABIVersion: gusset.ExpectedAbiVersion}, err
	}

	report := Report{
		Linked:     true,
		ABIVersion: gusset.ExpectedAbiVersion,
	}

	stackBytes, err := gusset.SelfTest()
	report.LiveRustBytes = gusset.Stats().LiveBytes
	if err != nil {
		return report, err
	}

	report.PanicContained = true
	report.PoisonEnforced = true
	report.WorkerStackBytes = stackBytes

	if cfg.engineCheck != nil {
		checkErr := cfg.engineCheck(ctx)
		ok := checkErr == nil
		report.EngineCheckOK = &ok
		report.LiveRustBytes = gusset.Stats().LiveBytes
		if checkErr != nil {
			return report, checkErr
		}
	}

	return report, nil
}
