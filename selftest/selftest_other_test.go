//go:build !unix || !cgo

package selftest_test

import (
	"context"
	"errors"
	"testing"

	"github.com/bharathvbcr/gusset/selftest"
)

func TestRun_ReturnsErrNotLinked(t *testing.T) {
	if err := selftest.Run(context.Background()); !errors.Is(err, selftest.ErrNotLinked) {
		t.Fatalf("selftest.Run = %v, want selftest.ErrNotLinked", err)
	}
}
