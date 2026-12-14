//go:build unix

package main

import (
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
)

// checkExclusive verifies no other Go or Cargo benchmark process is running.
func checkExclusive() error {
	selfPID := os.Getpid()
	out, err := exec.Command("ps", "-eo", "pid=,ppid=,args=").Output()
	if err != nil {
		return fmt.Errorf("check competing benchmarks via ps: %w", err)
	}
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 3 {
			continue
		}
		pid, err := strconv.Atoi(fields[0])
		if err != nil || pid == selfPID {
			continue
		}
		ppid, _ := strconv.Atoi(fields[1])
		if ppid == selfPID {
			continue
		}
		cmd := strings.Join(fields[2:], " ")
		if isCompetingBenchCmd(cmd) {
			return fmt.Errorf("competing benchmark process detected (pid %d): %s", pid, cmd)
		}
	}
	return nil
}

func isCompetingBenchCmd(cmd string) bool {
	if strings.Contains(cmd, "tools/benchrecord") || strings.Contains(cmd, "benchrecord") {
		return false
	}
	if strings.Contains(cmd, "go test") && strings.Contains(cmd, "-bench") {
		return true
	}
	if strings.Contains(cmd, ".test") && strings.Contains(cmd, "-test.bench") {
		return true
	}
	if strings.Contains(cmd, "cargo bench") {
		return true
	}
	return false
}

func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || err == syscall.EPERM
}
