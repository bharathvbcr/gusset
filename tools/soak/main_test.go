package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"
)

func TestEvaluateThresholds(t *testing.T) {
	cfg := config{
		MaxRSSGrowthMiB:       64,
		MaxFDGrowth:           8,
		MaxLiveBytesGrowthMiB: 16,
		MaxP99DriftRatio:      4.0,
		P99Floor:              20 * time.Millisecond,
		StallTimeout:          5 * time.Second,
	}
	base := sample{
		RSSMiB:        50,
		OpenFDs:       20,
		LiveBytes:     4 << 20,
		P99NS:         int64(5 * time.Millisecond),
		SinceLastComp: 10 * time.Millisecond,
	}

	t.Run("clean", func(t *testing.T) {
		cur := sample{
			RSSMiB:        60,
			OpenFDs:       22,
			LiveBytes:     6 << 20,
			P99NS:         int64(15 * time.Millisecond),
			SinceLastComp: 100 * time.Millisecond,
		}
		if v := evaluateThresholds(base, cur, cfg); len(v) != 0 {
			t.Fatalf("unexpected violations: %v", v)
		}
	})

	t.Run("rss growth breach", func(t *testing.T) {
		cur := base
		cur.RSSMiB = base.RSSMiB + 80
		v := evaluateThresholds(base, cur, cfg)
		if len(v) != 1 || !strings.Contains(v[0], "RSS grew") {
			t.Fatalf("got %v, want RSS growth violation", v)
		}
	})

	t.Run("fd leak breach", func(t *testing.T) {
		cur := base
		cur.OpenFDs = base.OpenFDs + 12
		v := evaluateThresholds(base, cur, cfg)
		if len(v) != 1 || !strings.Contains(v[0], "open FDs grew") {
			t.Fatalf("got %v, want FD leak violation", v)
		}
	})

	t.Run("live bytes breach", func(t *testing.T) {
		cur := base
		cur.LiveBytes = base.LiveBytes + (20 << 20)
		v := evaluateThresholds(base, cur, cfg)
		if len(v) != 1 || !strings.Contains(v[0], "Rust LiveBytes grew") {
			t.Fatalf("got %v, want LiveBytes violation", v)
		}
	})

	t.Run("ring stall breach", func(t *testing.T) {
		cur := base
		cur.SinceLastComp = 6 * time.Second
		v := evaluateThresholds(base, cur, cfg)
		if len(v) != 1 || !strings.Contains(v[0], "ring stall") {
			t.Fatalf("got %v, want ring stall violation", v)
		}
	})

	t.Run("p99 drift breach", func(t *testing.T) {
		cur := base
		cur.P99NS = int64(30 * time.Millisecond)
		v := evaluateThresholds(base, cur, cfg)
		if len(v) != 1 || !strings.Contains(v[0], "rolling p99 latency drifted") {
			t.Fatalf("got %v, want p99 drift violation", v)
		}
	})
}

func TestRunSoakShortClean(t *testing.T) {
	var buf bytes.Buffer
	cfg := config{
		Duration:              2 * time.Second,
		Interval:              500 * time.Millisecond,
		PoolSize:              2,
		Concurrency:           8,
		MaxRSSGrowthMiB:       128,
		MaxFDGrowth:           16,
		MaxLiveBytesGrowthMiB: 32,
		MaxP99DriftRatio:      10.0,
		P99Floor:              100 * time.Millisecond,
		StallTimeout:          2 * time.Second,
	}
	if err := runSoak(context.Background(), cfg, &buf); err != nil {
		t.Fatalf("runSoak clean failed: %v\n%s", err, buf.String())
	}
	if !strings.Contains(buf.String(), "soak: PASS") {
		t.Fatalf("expected PASS summary in output:\n%s", buf.String())
	}
}

func TestRunSoakInjectedFDLeakFails(t *testing.T) {
	var buf bytes.Buffer
	cfg := config{
		Duration:              3 * time.Second,
		Interval:              500 * time.Millisecond,
		PoolSize:              2,
		Concurrency:           4,
		MaxRSSGrowthMiB:       128,
		MaxFDGrowth:           4,
		MaxLiveBytesGrowthMiB: 32,
		MaxP99DriftRatio:      10.0,
		P99Floor:              100 * time.Millisecond,
		StallTimeout:          2 * time.Second,
		InjectLeak:            "fd",
	}
	err := runSoak(context.Background(), cfg, &buf)
	if err == nil {
		t.Fatalf("expected injected FD leak to fail soak:\n%s", buf.String())
	}
	if !strings.Contains(err.Error(), "open FDs grew") {
		t.Fatalf("got error %q, want open FDs grew", err.Error())
	}
}
