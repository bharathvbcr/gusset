package benchfile

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// CalibrationTolerance is the maximum relative spread allowed between arms
// calibrating the same deterministic Rust loop (10%).
//
// 10% is wide enough for thermal drift between arms recorded minutes apart and
// narrow enough to catch a contaminated arm running under background load.
const CalibrationTolerance = 0.10

// CheckCalibrationAgreement refuses a dataset whose arms disagree by more than
// CalibrationTolerance about how long an identical, deterministic Rust loop
// takes.
func CheckCalibrationAgreement(m map[string][]Sample) error {
	// iters -> arm -> the interval the name pins the calibration to.
	byIters := map[int]map[string]calibration{}
	for name := range m {
		iters, c, ok := calibratedFromName(name)
		if !ok || iters == 0 {
			continue
		}
		if byIters[iters] == nil {
			byIters[iters] = map[string]calibration{}
		}
		byIters[iters][Arm(name)] = c
	}

	iterList := make([]int, 0, len(byIters))
	for it := range byIters {
		iterList = append(iterList, it)
	}
	sort.Ints(iterList)

	for _, it := range iterList {
		arms := byIters[it]
		if len(arms) < 2 {
			continue
		}
		names := make([]string, 0, len(arms))
		for a := range arms {
			names = append(names, a)
		}
		sort.Strings(names)

		// Each name pins its arm's calibration to an interval, not a point:
		// label() formats with Duration.Microseconds(), which truncates, so
		// "10000it-6us" means [6, 7) µs. The arms are consistent when their
		// intervals share any value.
		loArm, hiArm := names[0], names[0]
		for _, a := range names {
			if arms[a].lo > arms[loArm].lo {
				loArm = a // highest lower bound
			}
			if arms[a].hi < arms[hiArm].hi {
				hiArm = a // lowest upper bound
			}
		}
		loMax, hiMin := arms[loArm].lo, arms[hiArm].hi
		if loMax <= hiMin || hiMin <= 0 {
			continue // the intervals overlap: no arm contradicts another
		}
		if spread := loMax/hiMin - 1; spread > CalibrationTolerance {
			return fmt.Errorf(
				"arms disagree by %.0f%% about how long %d iterations of the same Rust loop "+
					"take: %s calibrated %s, %s calibrated %s. The loop is deterministic, so "+
					"the arms did not run on the same machine conditions and their timings "+
					"cannot be compared. Re-record with `make bench-crossover`",
				spread*100, it,
				hiArm, formatNanos(arms[hiArm].lo), loArm, formatNanos(arms[loArm].lo))
		}
	}
	return nil
}

// calibration is the interval a benchmark name pins its arm's measurement to.
// The name carries a truncated value, so "705us" means [705, 706) µs.
type calibration struct{ lo, hi float64 }

// calibratedFromName pulls the iteration count and the calibrated duration back
// out of a name like "BenchmarkCrossoverSerial/RawCgo/1000000it-709us".
func calibratedFromName(name string) (iters int, c calibration, ok bool) {
	frag := name[strings.LastIndex(name, "/")+1:]
	countStr, durStr, found := strings.Cut(frag, "it-")
	if !found {
		return 0, calibration{}, false
	}
	iters, err := strconv.Atoi(countStr)
	if err != nil {
		return 0, calibration{}, false
	}
	var unit float64
	switch {
	case strings.HasSuffix(durStr, "ns"):
		unit = 1
		durStr = strings.TrimSuffix(durStr, "ns")
	case strings.HasSuffix(durStr, "us"):
		unit = 1000
		durStr = strings.TrimSuffix(durStr, "us")
	default:
		return 0, calibration{}, false
	}
	v, err := strconv.ParseFloat(durStr, 64)
	if err != nil {
		return 0, calibration{}, false
	}
	return iters, calibration{lo: v * unit, hi: (v + 1) * unit}, true
}

func formatNanos(ns float64) string {
	switch {
	case ns >= 1e6:
		return fmt.Sprintf("%.2fms", ns/1e6)
	case ns >= 1e3:
		return fmt.Sprintf("%.0fµs", ns/1e3)
	default:
		return fmt.Sprintf("%.0fns", ns)
	}
}
