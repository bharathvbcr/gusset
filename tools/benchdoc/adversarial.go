package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/bharathvbcr/gusset/tools/internal/benchfile"
	"github.com/bharathvbcr/gusset/tools/internal/docblock"
)

const (
	advResultsDir = "bench/results/adversarial"
	choosingPath  = "docs/choosing.md"
	advBlockName  = "ADVBENCH"
	stormSVGPath  = "docs/img/adversarial-storm.svg"
	soakSVGPath   = "docs/img/adversarial-soak.svg"
)

type advSoakPoint struct {
	Type          string  `json:"type"`
	ElapsedS      float64 `json:"elapsed_s"`
	RSSBytes      uint64  `json:"rss_bytes"`
	RustLiveBytes uint64  `json:"rust_live_bytes"`
	P99NS         int64   `json:"p99_ns"`
	Goroutines    int     `json:"goroutines"`
	OSThreads     uint64  `json:"os_threads"`
}

func runAdversarial(check bool) error {
	if _, err := os.Stat(advResultsDir); os.IsNotExist(err) {
		return nil
	}

	stormFile, err := parseAdvFile(advResultsDir, "storm-*.txt")
	if err != nil {
		return err
	}
	streamFile, err := parseAdvFile(advResultsDir, "stream-*.txt")
	if err != nil {
		return err
	}
	panicFile, err := parseAdvFile(advResultsDir, "panic-*.txt")
	if err != nil {
		return err
	}
	gcFile, err := parseAdvFile(advResultsDir, "gc-*.txt")
	if err != nil {
		return err
	}
	soakFile, err := parseAdvFile(advResultsDir, "soak-*.txt")
	if err != nil {
		return err
	}

	soakPoints, err := readSoakJSONL(filepath.Join(advResultsDir, "soak-gusset.jsonl"))
	if err != nil {
		return err
	}

	stormSVG := renderStormSVG(stormFile)
	soakSVG := renderSoakSVG(soakPoints)
	mdBlock := renderAdversarialMarkdown(stormFile, streamFile, panicFile, gcFile, soakFile)

	choosingRaw, err := os.ReadFile(choosingPath)
	if err != nil {
		return fmt.Errorf("read %s: %w", choosingPath, err)
	}
	updatedDoc, err := docblock.Replace(string(choosingRaw), choosingPath, advBlockName, mdBlock)
	if err != nil {
		return err
	}

	targets := []struct {
		path string
		want string
	}{
		{choosingPath, updatedDoc},
		{stormSVGPath, stormSVG},
		{soakSVGPath, soakSVG},
	}

	var stale []string
	for _, t := range targets {
		cur, err := os.ReadFile(t.path)
		if err == nil && string(cur) == t.want {
			continue
		}
		stale = append(stale, t.path)
		if !check {
			if err := os.MkdirAll(filepath.Dir(t.path), 0o755); err != nil {
				return err
			}
			if err := os.WriteFile(t.path, []byte(t.want), 0o644); err != nil {
				return err
			}
		}
	}

	if check {
		if len(stale) > 0 {
			return fmt.Errorf("adversarial docs out of date (%s); run `make docs` and commit the result", strings.Join(stale, ", "))
		}
		fmt.Printf("benchdoc: %s and adversarial charts match %s\n", choosingPath, advResultsDir)
		return nil
	}
	if len(stale) == 0 {
		fmt.Printf("benchdoc: %s and adversarial charts already match %s\n", choosingPath, advResultsDir)
	} else {
		fmt.Printf("benchdoc: regenerated %s from %s\n", strings.Join(stale, ", "), advResultsDir)
	}
	return nil
}

func parseAdvFile(dir, pattern string) (*benchfile.File, error) {
	matches, err := filepath.Glob(filepath.Join(dir, pattern))
	if err != nil {
		return nil, err
	}
	sort.Strings(matches)
	if len(matches) == 0 {
		return nil, fmt.Errorf("no adversarial results matching %s in %s; run `make bench-adversarial`", pattern, dir)
	}
	if len(matches) > 1 {
		return nil, fmt.Errorf("found %d files matching %s in %s; keep exactly one committed platform copy", len(matches), pattern, dir)
	}
	f, err := benchfile.Parse(matches[0])
	if err != nil {
		return nil, err
	}
	if err := f.RequireProvenance(); err != nil {
		return nil, err
	}
	return f, nil
}

func readSoakJSONL(path string) ([]advSoakPoint, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open soak telemetry %s: %w", path, err)
	}
	defer f.Close()
	var pts []advSoakPoint
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var p advSoakPoint
		if err := json.Unmarshal([]byte(line), &p); err != nil {
			return nil, fmt.Errorf("parse %s: %w", path, err)
		}
		if p.Type == "sample" {
			pts = append(pts, p)
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if len(pts) < 2 {
		return nil, fmt.Errorf("%s: need at least 2 sample points, got %d", path, len(pts))
	}
	return pts, nil
}

func advMedian(f *benchfile.File, name, unit string) float64 {
	samples := f.ByName[name]
	if len(samples) == 0 {
		return 0
	}
	var vs []float64
	for _, s := range samples {
		if v, ok := s[unit]; ok {
			vs = append(vs, v)
		}
	}
	if len(vs) == 0 {
		return 0
	}
	sort.Float64s(vs)
	n := len(vs)
	if n%2 == 1 {
		return vs[n/2]
	}
	return (vs[n/2-1] + vs[n/2]) / 2
}

func fmtDurNS(ns float64) string {
	switch {
	case ns >= 1e9:
		return fmt.Sprintf("%.2f s", ns/1e9)
	case ns >= 1e6:
		return fmt.Sprintf("%.2f ms", ns/1e6)
	case ns >= 1e3:
		return fmt.Sprintf("%.1f µs", ns/1e3)
	default:
		return fmt.Sprintf("%.0f ns", ns)
	}
}

func fmtBytes(b float64) string {
	switch {
	case b >= 1024*1024:
		return fmt.Sprintf("%.2f MiB", b/(1024*1024))
	case b >= 1024:
		return fmt.Sprintf("%.1f KiB", b/1024)
	default:
		return fmt.Sprintf("%.0f B", b)
	}
}

func renderAdversarialMarkdown(storm, stream, panicF, gcF, soak *benchfile.File) string {
	var b strings.Builder
	b.WriteString("<!-- Generated by `make docs` (tools/benchdoc). Do not edit by hand. -->\n\n")

	if storm.Env != nil {
		fmt.Fprintf(&b, "Recorded by `make bench-adversarial` (`bench/seed/go/cmd/advbench` via `bench/record.sh`, exclusive, CPU idle %.1f%% → %.1f%%) on `%s` (`%s`). Each transport ran in its own fresh child process.\n\n",
			storm.Env.IdleBefore, storm.Env.IdleAfter, storm.Env.Raw["uname"], filepath.Base(storm.Path))
	}

	// 1. Open-loop deadline storm
	b.WriteString("#### Open-loop deadline storm (`advbench storm`)\n\n")
	b.WriteString("![Open-loop deadline storm caller release latency and peak OS threads](img/adversarial-storm.svg)\n\n")
	b.WriteString("Fixed arrival rate (200 req/s, 25% pathological 250 ms non-cooperative jobs, 30 ms caller deadline); latencies measured from scheduled arrival time (coordinated-omission-free):\n\n")
	b.WriteString("| Transport | p50 release | p95 release | p99 release | p99.9 release | Peak OS threads | Peak RSS | Timeout rate |\n")
	b.WriteString("| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |\n")
	for _, tr := range []struct{ label, name string }{
		{"**Gusset**", "BenchmarkAdvStorm/Gusset"},
		{"**Raw cgo**", "BenchmarkAdvStorm/RawCgo"},
	} {
		fmt.Fprintf(&b, "| %s | %s | %s | %s | %s | %.0f | %.1f MiB | %.1f%% |\n",
			tr.label,
			fmtDurNS(advMedian(storm, tr.name, "p50-ns/op")),
			fmtDurNS(advMedian(storm, tr.name, "p95-ns/op")),
			fmtDurNS(advMedian(storm, tr.name, "p99-ns/op")),
			fmtDurNS(advMedian(storm, tr.name, "p999-ns/op")),
			advMedian(storm, tr.name, "peak-threads"),
			advMedian(storm, tr.name, "peak-rss-mib"),
			advMedian(storm, tr.name, "timeout-pct"),
		)
	}
	b.WriteString("\n- **Gusset win:** p95/p99/p99.9 caller release latencies stay pinned to the 30 ms deadline and OS threads stay flat at the configured pool size.\n")
	b.WriteString("- **Gusset loss:** When slow non-cooperative jobs saturate the fixed pool, fast requests queue behind them (raising p50 and timeout rate) whereas raw cgo spawns extra OS threads to let fast requests bypass the stuck ones—at the cost of unbounded threads and 8× deadline overruns on every slow call.\n\n")

	// 2. Multi-MiB streaming
	b.WriteString("#### Multi-MiB single-shot and chunked streaming (`advbench stream`)\n\n")
	b.WriteString("4 MiB payload transfers (single-shot vs 256 KiB chunked pipeline, depth 4):\n\n")
	b.WriteString("| Mode | Transport | Throughput | p99 latency | Go heap B/op | Go allocs/op |\n")
	b.WriteString("| --- | --- | ---: | ---: | ---: | ---: |\n")
	for _, row := range []struct{ mode, label, name string }{
		{"Single-shot (4 MiB)", "Gusset `WaitBuffer`", "BenchmarkAdvStream/GussetWaitBuffer/SingleShot"},
		{"Single-shot (4 MiB)", "Gusset `Wait`", "BenchmarkAdvStream/GussetWait/SingleShot"},
		{"Single-shot (4 MiB)", "Raw cgo", "BenchmarkAdvStream/RawCgo/SingleShot"},
		{"Chunked (16 × 256 KiB)", "Gusset `WaitBuffer`", "BenchmarkAdvStream/GussetWaitBuffer/Chunked"},
		{"Chunked (16 × 256 KiB)", "Gusset `Wait`", "BenchmarkAdvStream/GussetWait/Chunked"},
		{"Chunked (16 × 256 KiB)", "Raw cgo", "BenchmarkAdvStream/RawCgo/Chunked"},
	} {
		fmt.Fprintf(&b, "| %s | %s | %.0f MiB/s | %s | %s | %.1f |\n",
			row.mode, row.label,
			advMedian(stream, row.name, "MiB/s"),
			fmtDurNS(advMedian(stream, row.name, "p99-ns/op")),
			fmtBytes(advMedian(stream, row.name, "B/op")),
			advMedian(stream, row.name, "allocs/op"),
		)
	}
	b.WriteString("\n- **Gusset win:** `WaitBuffer` keeps multi-MiB results off the Go heap (~273 B/op single-shot vs 8 MiB/op for raw cgo) and leads in chunked pipelining where Go heap allocation pressure slows raw cgo.\n")
	b.WriteString("- **Gusset loss:** On single-shot 4 MiB transfers, raw cgo achieves higher wall-clock throughput than Gusset `WaitBuffer`, and Gusset `Wait` (which copies the result onto the Go heap) is the slowest of the three.\n\n")

	// 3. Panic injection & handle reopen
	b.WriteString("#### Panic injection and handle-reopen (`advbench panic`)\n\n")
	b.WriteString("5% injected Rust panic rate (`mode 1` vs raw cgo `catch_unwind`):\n\n")
	b.WriteString("| Transport | Overall mean | Normal p99 | Panic + recovery p99 | Handle reopens |\n")
	b.WriteString("| --- | ---: | ---: | ---: | ---: |\n")
	for _, tr := range []struct{ label, name string }{
		{"**Gusset** (poison + reopen)", "BenchmarkAdvPanic/Gusset"},
		{"**Raw cgo** (`catch_unwind`)", "BenchmarkAdvPanic/RawCgo"},
	} {
		fmt.Fprintf(&b, "| %s | %s | %s | %s | %.0f |\n",
			tr.label,
			fmtDurNS(advMedian(panicF, tr.name, "ns/op")),
			fmtDurNS(advMedian(panicF, tr.name, "normal-p99-ns")),
			fmtDurNS(advMedian(panicF, tr.name, "panic-p99-ns")),
			advMedian(panicF, tr.name, "reopens"),
		)
	}
	b.WriteString("\n- **Gusset loss (by design):** Guarded raw cgo `catch_unwind` recovers orders of magnitude faster because it leaves the engine running in place. Gusset poisons the handle (R10), tears down the worker pool, and reopens a clean handle so torn Rust state cannot serve subsequent requests.\n\n")

	// 4. GC pause profiling
	b.WriteString("#### GC pause profiling under FFI load (`advbench gc`)\n\n")
	b.WriteString("Concurrent FFI calls alongside 64 KiB/op Go heap churn (`runtime/metrics` `/gc/pauses:seconds`):\n\n")
	b.WriteString("| Transport | Mean call | Call p99 | GC pause p99 | GC pause max | Peak OS threads |\n")
	b.WriteString("| --- | ---: | ---: | ---: | ---: | ---: |\n")
	for _, tr := range []struct{ label, name string }{
		{"**Gusset**", "BenchmarkAdvGC/Gusset"},
		{"**Raw cgo**", "BenchmarkAdvGC/RawCgo"},
	} {
		fmt.Fprintf(&b, "| %s | %s | %s | %s | %s | %.0f |\n",
			tr.label,
			fmtDurNS(advMedian(gcF, tr.name, "ns/op")),
			fmtDurNS(advMedian(gcF, tr.name, "call-p99-ns")),
			fmtDurNS(advMedian(gcF, tr.name, "gc-pause-p99-ns")),
			fmtDurNS(advMedian(gcF, tr.name, "gc-pause-max-ns")),
			advMedian(gcF, tr.name, "peak-threads"),
		)
	}
	b.WriteString("\n- **Trade-off:** Raw cgo achieves lower mean call latency here, while Gusset exhibits lower call p99 and shorter GC STW pauses under concurrent heap churn.\n\n")

	// 5. 5-minute soak
	b.WriteString("#### 5-minute mixed-load soak (`advbench soak`)\n\n")
	b.WriteString("![5-minute soak RSS, Rust live bytes, and p99 latency stability](img/adversarial-soak.svg)\n\n")
	b.WriteString("| Metric | Measured (5 min mixed load) |\n")
	b.WriteString("| --- | ---: |\n")
	fmt.Fprintf(&b, "| p50 latency | %s |\n", fmtDurNS(advMedian(soak, "BenchmarkAdvSoak/Gusset", "p50-ns/op")))
	fmt.Fprintf(&b, "| p99 latency | %s |\n", fmtDurNS(advMedian(soak, "BenchmarkAdvSoak/Gusset", "p99-ns/op")))
	fmt.Fprintf(&b, "| Peak RSS | %.2f MiB |\n", advMedian(soak, "BenchmarkAdvSoak/Gusset", "peak-rss-mib"))
	fmt.Fprintf(&b, "| RSS drift (baseline → end) | %.2f MiB |\n", advMedian(soak, "BenchmarkAdvSoak/Gusset", "rss-drift-mib"))
	fmt.Fprintf(&b, "| Final Rust live bytes | %s |\n", fmtBytes(advMedian(soak, "BenchmarkAdvSoak/Gusset", "final-rust-live-B")))
	fmt.Fprintf(&b, "| Peak OS threads | %.0f |\n", advMedian(soak, "BenchmarkAdvSoak/Gusset", "peak-threads"))
	fmt.Fprintf(&b, "| p99 latency drift ratio | %.3f× |\n", advMedian(soak, "BenchmarkAdvSoak/Gusset", "p99-drift-ratio"))

	return b.String()
}

// ---------------------------------------------------------------------------
// Minimal zero-dependency SVG charts matching tools/benchplot's visual style.
// ---------------------------------------------------------------------------

func renderStormSVG(storm *benchfile.File) string {
	const (
		w, h    = 760, 320
		colText = "#1f2328"
		colMute = "#57606a"
		colGrid = "#d8dee4"
		colGus  = "#0969da"
		colRaw  = "#cf222e"
		colMark = "#8250df"
	)

	gusP50 := advMedian(storm, "BenchmarkAdvStorm/Gusset", "p50-ns/op") / 1e6
	gusP95 := advMedian(storm, "BenchmarkAdvStorm/Gusset", "p95-ns/op") / 1e6
	gusP99 := advMedian(storm, "BenchmarkAdvStorm/Gusset", "p99-ns/op") / 1e6
	gusP999 := advMedian(storm, "BenchmarkAdvStorm/Gusset", "p999-ns/op") / 1e6
	gusThr := advMedian(storm, "BenchmarkAdvStorm/Gusset", "peak-threads")

	rawP50 := advMedian(storm, "BenchmarkAdvStorm/RawCgo", "p50-ns/op") / 1e6
	rawP95 := advMedian(storm, "BenchmarkAdvStorm/RawCgo", "p95-ns/op") / 1e6
	rawP99 := advMedian(storm, "BenchmarkAdvStorm/RawCgo", "p99-ns/op") / 1e6
	rawP999 := advMedian(storm, "BenchmarkAdvStorm/RawCgo", "p999-ns/op") / 1e6
	rawThr := advMedian(storm, "BenchmarkAdvStorm/RawCgo", "peak-threads")

	maxMS := math.Max(math.Max(gusP999, rawP999), 50)
	maxMS = math.Ceil(maxMS/50) * 50

	var b strings.Builder
	fmt.Fprintf(&b, `<svg xmlns="http://www.w3.org/2000/svg" width="%d" height="%d" viewBox="0 0 %d %d" font-family="-apple-system,Segoe UI,Helvetica,Arial,sans-serif">`, w, h, w, h)
	fmt.Fprintf(&b, `<rect width="%d" height="%d" fill="#ffffff" rx="6"/>`, w, h)
	fmt.Fprintf(&b, `<text x="24" y="26" font-size="15" font-weight="600" fill="%s">Open-loop deadline storm (200 req/s, 25%% 250 ms slow calls, 30 ms deadline)</text>`, colText)
	fmt.Fprintf(&b, `<text x="24" y="44" font-size="11.5" fill="%s">Coordinated-omission-free caller release latency (left) and peak OS threads (right)</text>`, colMute)

	// Left panel: latency bars (x: 64..470, y: 74..268)
	const (
		lx0, lx1 = 64.0, 470.0
		ly0, ly1 = 74.0, 268.0
	)
	for _, frac := range []float64{0, 0.25, 0.5, 0.75, 1.0} {
		y := ly1 - frac*(ly1-ly0)
		fmt.Fprintf(&b, `<line x1="%.1f" y1="%.1f" x2="%.1f" y2="%.1f" stroke="%s" stroke-width="1" stroke-dasharray="3 3"/>`, lx0, y, lx1, y, colGrid)
		fmt.Fprintf(&b, `<text x="%.1f" y="%.1f" font-size="10.5" text-anchor="end" fill="%s">%.0f ms</text>`, lx0-8, y+4, colMute, frac*maxMS)
	}
	// 30 ms deadline line
	dy := ly1 - (30.0/maxMS)*(ly1-ly0)
	fmt.Fprintf(&b, `<line x1="%.1f" y1="%.1f" x2="%.1f" y2="%.1f" stroke="%s" stroke-width="1.4" stroke-dasharray="5 3"/>`, lx0, dy, lx1, dy, colMark)

	groups := []struct {
		label    string
		gus, raw float64
	}{
		{"p50", gusP50, rawP50},
		{"p95", gusP95, rawP95},
		{"p99", gusP99, rawP99},
		{"p99.9", gusP999, rawP999},
	}
	gw := (lx1 - lx0) / float64(len(groups))
	for i, g := range groups {
		cx := lx0 + (float64(i)+0.5)*gw
		bw := 26.0
		gh := (g.gus / maxMS) * (ly1 - ly0)
		rh := (g.raw / maxMS) * (ly1 - ly0)
		fmt.Fprintf(&b, `<rect x="%.1f" y="%.1f" width="%.1f" height="%.1f" fill="%s" rx="2"/>`, cx-bw-3, ly1-gh, bw, math.Max(gh, 1.5), colGus)
		fmt.Fprintf(&b, `<rect x="%.1f" y="%.1f" width="%.1f" height="%.1f" fill="%s" rx="2"/>`, cx+3, ly1-rh, bw, math.Max(rh, 1.5), colRaw)
		fmt.Fprintf(&b, `<text x="%.1f" y="%.1f" font-size="9.5" text-anchor="middle" fill="%s">%.0f</text>`, cx-bw/2-3, ly1-gh-4, colGus, g.gus)
		fmt.Fprintf(&b, `<text x="%.1f" y="%.1f" font-size="9.5" text-anchor="middle" fill="%s">%.0f</text>`, cx+bw/2+3, ly1-rh-4, colRaw, g.raw)
		fmt.Fprintf(&b, `<text x="%.1f" y="%.1f" font-size="11" text-anchor="middle" fill="%s">%s</text>`, cx, ly1+16, colText, g.label)
	}
	fmt.Fprintf(&b, `<line x1="%.1f" y1="%.1f" x2="%.1f" y2="%.1f" stroke="%s" stroke-width="1.2"/>`, lx0, ly1, lx1, ly1, colMute)
	fmt.Fprintf(&b, `<line x1="%.1f" y1="%.1f" x2="%.1f" y2="%.1f" stroke="%s" stroke-width="1.2"/>`, lx0, ly0, lx0, ly1, colMute)
	fmt.Fprintf(&b, `<text x="%.1f" y="302" font-size="11" text-anchor="middle" fill="%s">Caller release latency percentile</text>`, (lx0+lx1)/2, colMute)

	// Right panel: Peak OS threads (x: 540..732, y: 74..268)
	const (
		rx0, rx1 = 540.0, 732.0
	)
	maxT := math.Max(math.Max(gusThr, rawThr), 10)
	maxT = math.Ceil(maxT/10) * 10
	for _, frac := range []float64{0, 0.5, 1.0} {
		y := ly1 - frac*(ly1-ly0)
		fmt.Fprintf(&b, `<line x1="%.1f" y1="%.1f" x2="%.1f" y2="%.1f" stroke="%s" stroke-width="1" stroke-dasharray="3 3"/>`, rx0, y, rx1, y, colGrid)
		fmt.Fprintf(&b, `<text x="%.1f" y="%.1f" font-size="10.5" text-anchor="end" fill="%s">%.0f</text>`, rx0-8, y+4, colMute, frac*maxT)
	}
	tBars := []struct {
		label string
		val   float64
		col   string
	}{
		{"Gusset", gusThr, colGus},
		{"Raw cgo", rawThr, colRaw},
	}
	tw := (rx1 - rx0) / 2.0
	for i, tb := range tBars {
		cx := rx0 + (float64(i)+0.5)*tw
		bw := 44.0
		bh := (tb.val / maxT) * (ly1 - ly0)
		fmt.Fprintf(&b, `<rect x="%.1f" y="%.1f" width="%.1f" height="%.1f" fill="%s" rx="2"/>`, cx-bw/2, ly1-bh, bw, math.Max(bh, 1.5), tb.col)
		fmt.Fprintf(&b, `<text x="%.1f" y="%.1f" font-size="11" font-weight="600" text-anchor="middle" fill="%s">%.0f</text>`, cx, ly1-bh-5, tb.col, tb.val)
		fmt.Fprintf(&b, `<text x="%.1f" y="%.1f" font-size="11" text-anchor="middle" fill="%s">%s</text>`, cx, ly1+16, colText, tb.label)
	}
	fmt.Fprintf(&b, `<line x1="%.1f" y1="%.1f" x2="%.1f" y2="%.1f" stroke="%s" stroke-width="1.2"/>`, rx0, ly1, rx1, ly1, colMute)
	fmt.Fprintf(&b, `<line x1="%.1f" y1="%.1f" x2="%.1f" y2="%.1f" stroke="%s" stroke-width="1.2"/>`, rx0, ly0, rx0, ly1, colMute)
	fmt.Fprintf(&b, `<text x="%.1f" y="302" font-size="11" text-anchor="middle" fill="%s">Peak OS threads</text>`, (rx0+rx1)/2, colMute)

	// Legend top-right (below title line, aligned right)
	fmt.Fprintf(&b, `<rect x="478" y="34" width="262" height="22" fill="#ffffff" stroke="%s" rx="4"/>`, colGrid)
	fmt.Fprintf(&b, `<rect x="486" y="40" width="10" height="10" fill="%s" rx="2"/><text x="500" y="49" font-size="10.5" fill="%s">Gusset</text>`, colGus, colText)
	fmt.Fprintf(&b, `<rect x="550" y="40" width="10" height="10" fill="%s" rx="2"/><text x="564" y="49" font-size="10.5" fill="%s">Raw cgo</text>`, colRaw, colText)
	fmt.Fprintf(&b, `<line x1="622" y1="45" x2="636" y2="45" stroke="%s" stroke-width="1.6" stroke-dasharray="4 2"/><text x="641" y="49" font-size="10.5" fill="%s">30 ms deadline</text>`, colMark, colMark)

	b.WriteString("</svg>\n")
	return b.String()
}

func renderSoakSVG(pts []advSoakPoint) string {
	const (
		w, h    = 760, 320
		padL    = 68.0
		padR    = 68.0
		padT    = 66.0
		padB    = 52.0
		colText = "#1f2328"
		colMute = "#57606a"
		colGrid = "#d8dee4"
		colRSS  = "#0969da"
		colP99  = "#1a7f37"
		colLive = "#8250df"
	)

	maxT := pts[len(pts)-1].ElapsedS
	if maxT <= 0 {
		maxT = 1
	}
	maxRSS := 16.0
	maxP99 := 25.0
	for _, p := range pts {
		if r := float64(p.RSSBytes) / (1024 * 1024); r*1.25 > maxRSS {
			maxRSS = math.Ceil((r*1.25)/4) * 4
		}
		if l := float64(p.P99NS) / 1e6; l*1.25 > maxP99 {
			maxP99 = math.Ceil((l*1.25)/5) * 5
		}
	}

	plotW := float64(w) - padL - padR
	plotH := float64(h) - padT - padB
	xOf := func(t float64) float64 { return padL + (t/maxT)*plotW }
	yRSS := func(mib float64) float64 { return padT + (1-mib/maxRSS)*plotH }
	yP99 := func(ms float64) float64 { return padT + (1-ms/maxP99)*plotH }

	var b strings.Builder
	fmt.Fprintf(&b, `<svg xmlns="http://www.w3.org/2000/svg" width="%d" height="%d" viewBox="0 0 %d %d" font-family="-apple-system,Segoe UI,Helvetica,Arial,sans-serif">`, w, h, w, h)
	fmt.Fprintf(&b, `<rect width="%d" height="%d" fill="#ffffff" rx="6"/>`, w, h)
	fmt.Fprintf(&b, `<text x="24" y="26" font-size="15" font-weight="600" fill="%s">5-minute mixed-load soak (Gusset)</text>`, colText)
	fmt.Fprintf(&b, `<text x="24" y="44" font-size="11.5" fill="%s">5 s JSONL windows: RSS &amp; Rust live bytes (left axis), window p99 latency (right axis)</text>`, colMute)

	// Gridlines & Y axes
	for _, frac := range []float64{0, 0.25, 0.5, 0.75, 1.0} {
		y := padT + (1-frac)*plotH
		fmt.Fprintf(&b, `<line x1="%.1f" y1="%.1f" x2="%.1f" y2="%.1f" stroke="%s" stroke-width="1" stroke-dasharray="3 3"/>`, padL, y, float64(w)-padR, y, colGrid)
		fmt.Fprintf(&b, `<text x="%.1f" y="%.1f" font-size="10.5" text-anchor="end" fill="%s">%.0f MiB</text>`, padL-8, y+4, colRSS, frac*maxRSS)
		fmt.Fprintf(&b, `<text x="%.1f" y="%.1f" font-size="10.5" text-anchor="start" fill="%s">%.0f ms</text>`, float64(w)-padR+8, y+4, colP99, frac*maxP99)
	}

	// X ticks
	for _, frac := range []float64{0, 0.25, 0.5, 0.75, 1.0} {
		t := frac * maxT
		x := xOf(t)
		fmt.Fprintf(&b, `<line x1="%.1f" y1="%.1f" x2="%.1f" y2="%.1f" stroke="%s" stroke-width="1"/>`, x, padT+plotH, x, padT+plotH+5, colGrid)
		fmt.Fprintf(&b, `<text x="%.1f" y="%.1f" font-size="10.5" text-anchor="middle" fill="%s">%.0fs</text>`, x, padT+plotH+18, colMute, t)
	}

	// Series paths
	var rssPath, livePath, p99Path strings.Builder
	for i, p := range pts {
		cmd := "L"
		if i == 0 {
			cmd = "M"
		}
		x := xOf(p.ElapsedS)
		fmt.Fprintf(&rssPath, "%s%.1f %.1f ", cmd, x, yRSS(float64(p.RSSBytes)/(1024*1024)))
		fmt.Fprintf(&livePath, "%s%.1f %.1f ", cmd, x, yRSS(float64(p.RustLiveBytes)/(1024*1024)))
		fmt.Fprintf(&p99Path, "%s%.1f %.1f ", cmd, x, yP99(float64(p.P99NS)/1e6))
	}
	fmt.Fprintf(&b, `<path d="%s" fill="none" stroke="%s" stroke-width="2.2" stroke-linejoin="round"/>`, strings.TrimSpace(rssPath.String()), colRSS)
	fmt.Fprintf(&b, `<path d="%s" fill="none" stroke="%s" stroke-width="2.0" stroke-linejoin="round"/>`, strings.TrimSpace(p99Path.String()), colP99)
	fmt.Fprintf(&b, `<path d="%s" fill="none" stroke="%s" stroke-width="2.0" stroke-dasharray="5 3"/>`, strings.TrimSpace(livePath.String()), colLive)

	// Axes
	fmt.Fprintf(&b, `<line x1="%.1f" y1="%.1f" x2="%.1f" y2="%.1f" stroke="%s" stroke-width="1.2"/>`, padL, padT+plotH, float64(w)-padR, padT+plotH, colMute)
	fmt.Fprintf(&b, `<line x1="%.1f" y1="%.1f" x2="%.1f" y2="%.1f" stroke="%s" stroke-width="1.2"/>`, padL, padT, padL, padT+plotH, colMute)
	fmt.Fprintf(&b, `<line x1="%.1f" y1="%.1f" x2="%.1f" y2="%.1f" stroke="%s" stroke-width="1.2"/>`, float64(w)-padR, padT, float64(w)-padR, padT+plotH, colMute)
	fmt.Fprintf(&b, `<text x="%.1f" y="304" font-size="11" text-anchor="middle" fill="%s">Elapsed soak time (seconds)</text>`, padL+plotW/2, colMute)

	// Legend
	fmt.Fprintf(&b, `<rect x="444" y="10" width="296" height="24" fill="#ffffff" stroke="%s" rx="4"/>`, colGrid)
	fmt.Fprintf(&b, `<line x1="454" y1="22" x2="468" y2="22" stroke="%s" stroke-width="2.4"/><text x="473" y="26" font-size="10.5" fill="%s">RSS (MiB)</text>`, colRSS, colText)
	fmt.Fprintf(&b, `<line x1="538" y1="22" x2="552" y2="22" stroke="%s" stroke-width="2.4"/><text x="557" y="26" font-size="10.5" fill="%s">p99 (ms)</text>`, colP99, colText)
	fmt.Fprintf(&b, `<line x1="616" y1="22" x2="630" y2="22" stroke="%s" stroke-width="2.2" stroke-dasharray="4 2"/><text x="635" y="26" font-size="10.5" fill="%s">Rust live (MiB)</text>`, colLive, colText)

	b.WriteString("</svg>\n")
	return b.String()
}
