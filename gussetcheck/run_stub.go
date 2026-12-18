//go:build !unix || !cgo

package gussetcheck

import "context"

func runNative(_ context.Context, _ *config) (Report, error) {
	return Report{Linked: false}, ErrNotLinked
}
