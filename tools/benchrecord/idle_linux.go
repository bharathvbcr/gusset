//go:build linux

package main

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

func readCPUIdle() (float64, error) {
	idle1, total1, err := readProcStat()
	if err != nil {
		return 0, err
	}
	time.Sleep(500 * time.Millisecond)
	idle2, total2, err := readProcStat()
	if err != nil {
		return 0, err
	}
	totalDelta := total2 - total1
	if totalDelta == 0 {
		return 0, fmt.Errorf("zero CPU jiffies elapsed in /proc/stat")
	}
	idleDelta := idle2 - idle1
	return (float64(idleDelta) / float64(totalDelta)) * 100.0, nil
}

func readProcStat() (idle, total uint64, err error) {
	data, err := os.ReadFile("/proc/stat")
	if err != nil {
		return 0, 0, fmt.Errorf("read /proc/stat: %w", err)
	}
	for _, line := range strings.Split(string(data), "\n") {
		if !strings.HasPrefix(line, "cpu ") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 5 {
			return 0, 0, fmt.Errorf("malformed /proc/stat cpu line: %q", line)
		}
		var vals []uint64
		for _, f := range fields[1:] {
			v, perr := strconv.ParseUint(f, 10, 64)
			if perr != nil {
				return 0, 0, fmt.Errorf("parse /proc/stat field %q: %w", f, perr)
			}
			vals = append(vals, v)
			total += v
		}
		// fields[1:] = user, nice, system, idle, iowait, irq, softirq, steal...
		idle = vals[3]
		if len(vals) > 4 {
			idle += vals[4] // iowait
		}
		return idle, total, nil
	}
	return 0, 0, fmt.Errorf("no aggregate cpu line in /proc/stat")
}
