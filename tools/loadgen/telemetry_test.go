package main

import (
	"errors"
	"io"
	"strings"
	"testing"
	"testing/iotest"
)

// A read that stops partway must surface as its own error, not as a missing
// line and not as whatever was parsed before it stopped.
func TestHostParsersReportScanErrors(t *testing.T) {
	errRead := errors.New("read failed")
	parsers := []struct {
		name   string
		prefix string
		parse  func(io.Reader) error
	}{
		{"top", "CPU usage: 1.0% user, 2.0% sys, 97.0% idle\n", func(r io.Reader) error {
			_, err := parseTopIdle(r)
			return err
		}},
		{"proc stat", "intr 1 2 3\n", func(r io.Reader) error {
			_, _, err := parseProcStatCPU(r)
			return err
		}},
		{"proc status", "Name:\tloadgen\n", func(r io.Reader) error {
			_, err := parseVmRSS(r)
			return err
		}},
	}
	for _, p := range parsers {
		t.Run(p.name, func(t *testing.T) {
			r := io.MultiReader(strings.NewReader(p.prefix), iotest.ErrReader(errRead))
			if err := p.parse(r); !errors.Is(err, errRead) {
				t.Errorf("read error: got %v, want %v", err, errRead)
			}
		})
	}
}

func TestHostParsersReadTheirLine(t *testing.T) {
	idle, err := parseTopIdle(strings.NewReader(
		"CPU usage: 1.0% user, 2.0% sys, 97.0% idle\nCPU usage: 50.0% user, 8.5% sys, 41.5% idle\n"))
	if err != nil || idle != 41.5 {
		t.Errorf("parseTopIdle = %v, %v; want the last sample, 41.5", idle, err)
	}
	cpuIdle, total, err := parseProcStatCPU(strings.NewReader("cpu  10 20 30 40 5\ncpu0 1 1 1 1 1\n"))
	if err != nil || cpuIdle != 40 || total != 105 {
		t.Errorf("parseProcStatCPU = %d, %d, %v; want 40, 105", cpuIdle, total, err)
	}
	rss, err := parseVmRSS(strings.NewReader("Name:\tx\nVmRSS:\t    2048 kB\n"))
	if err != nil || rss != 2048*1024 {
		t.Errorf("parseVmRSS = %d, %v; want %d", rss, err, 2048*1024)
	}
	for name, err := range map[string]error{
		"top":         second(parseTopIdle(strings.NewReader("load\n"))),
		"proc status": second(parseVmRSS(strings.NewReader("Name:\tx\n"))),
	} {
		if err == nil {
			t.Errorf("%s: input without its line gave no error", name)
		}
	}
	if _, _, err := parseProcStatCPU(strings.NewReader("intr 1\n")); err == nil {
		t.Error("proc stat: input without its line gave no error")
	}
}

func second[T any](_ T, err error) error { return err }
