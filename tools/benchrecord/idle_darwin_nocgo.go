//go:build darwin && !cgo

package main

import "fmt"

func readCPUIdle() (float64, error) {
	return 0, fmt.Errorf("CPU idle sampling on darwin requires cgo (host_statistics)")
}
