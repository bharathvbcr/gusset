//go:build unix && cgo

package selftest_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/bharathvbcr/gusset"
	"github.com/bharathvbcr/gusset/selftest"
)

func TestRun_SucceedsOnUnixCgo(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if err := selftest.Run(ctx); err != nil {
		t.Fatalf("selftest.Run failed: %v", err)
	}

	var nilCtx context.Context
	if err := selftest.Run(nilCtx); !errors.Is(err, gusset.ErrNilContext) {
		t.Fatalf("selftest.Run(nil) = %v, want gusset.ErrNilContext", err)
	}
}
