package pitfalls_test

import (
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"errors"
	"io"
	"runtime"
	"runtime/pprof"
	"slices"
	"testing"
)

// procmemBytes is what a procmem profile attributes to Go memory and to
// anonymous non-Go memory, which is where Rust's allocations are counted.
type procmemBytes struct {
	goMem, nonGo int64
}

// readProcmem takes one procmem profile and sums its samples. Go 1.28 writes
// only the gzipped pprof encoding (debug=0) for it.
func readProcmem(t *testing.T, prof *pprof.Profile) procmemBytes {
	t.Helper()
	// The runtime samples RSS and its own totals when a collection ends, and
	// reports them until the next one.
	runtime.GC()
	var out bytes.Buffer
	if err := prof.WriteTo(&out, 0); err != nil {
		t.Fatalf("procmem WriteTo failed: %v", err)
	}
	zr, err := gzip.NewReader(&out)
	if err != nil {
		t.Fatalf("procmem profile is not gzip: %v", err)
	}
	raw, err := io.ReadAll(zr)
	if err != nil {
		t.Fatalf("procmem profile: %v", err)
	}
	samples, err := parsePprof(raw)
	if err != nil {
		t.Fatalf("procmem profile: %v", err)
	}
	var sum procmemBytes
	for _, s := range samples {
		switch {
		case slices.Contains(s.frames, "[Go Memory]"):
			sum.goMem += s.value
		case slices.Contains(s.frames, "[File & Shared]"):
		case slices.Contains(s.frames, "[Non-Go Memory]"):
			sum.nonGo += s.value
		}
	}
	return sum
}

type pprofSample struct {
	frames []string
	value  int64
}

// parsePprof reads the parts of a pprof Profile message this package needs:
// each sample's first value and the function names on its stack.
func parsePprof(raw []byte) ([]pprofSample, error) {
	type rawSample struct{ locs, values []uint64 }
	var samples []rawSample
	var strs []string
	locFuncs := map[uint64][]uint64{}
	funcName := map[uint64]uint64{}
	err := pbFields(raw, func(field int, v uint64, b []byte) error {
		switch field {
		case 2: // sample
			var s rawSample
			err := pbFields(b, func(field int, v uint64, b []byte) error {
				var err error
				switch field {
				case 1:
					s.locs, err = pbRepeated(s.locs, v, b)
				case 2:
					s.values, err = pbRepeated(s.values, v, b)
				}
				return err
			})
			samples = append(samples, s)
			return err
		case 4: // location
			var id uint64
			var funcs []uint64
			err := pbFields(b, func(field int, v uint64, b []byte) error {
				switch field {
				case 1:
					id = v
				case 4: // line
					return pbFields(b, func(field int, v uint64, _ []byte) error {
						if field == 1 {
							funcs = append(funcs, v)
						}
						return nil
					})
				}
				return nil
			})
			locFuncs[id] = funcs
			return err
		case 5: // function
			var id, name uint64
			err := pbFields(b, func(field int, v uint64, _ []byte) error {
				switch field {
				case 1:
					id = v
				case 2:
					name = v
				}
				return nil
			})
			funcName[id] = name
			return err
		case 6: // string_table
			strs = append(strs, string(b))
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	out := make([]pprofSample, 0, len(samples))
	for _, s := range samples {
		if len(s.values) == 0 {
			return nil, errors.New("a sample has no value")
		}
		ps := pprofSample{value: int64(s.values[0])}
		for _, loc := range s.locs {
			for _, fn := range locFuncs[loc] {
				name := funcName[fn]
				if name >= uint64(len(strs)) {
					return nil, errors.New("a function name is outside the string table")
				}
				ps.frames = append(ps.frames, strs[name])
			}
		}
		out = append(out, ps)
	}
	return out, nil
}

var errPprofCut = errors.New("truncated protobuf field")

// pbFields calls fn for each field of a protobuf message: v for a varint, b for
// a length-delimited field.
func pbFields(msg []byte, fn func(field int, v uint64, b []byte) error) error {
	for len(msg) > 0 {
		key, n := binary.Uvarint(msg)
		if n <= 0 {
			return errPprofCut
		}
		msg = msg[n:]
		var v uint64
		var b []byte
		switch key & 7 {
		case 0, 2:
			if v, n = binary.Uvarint(msg); n <= 0 {
				return errPprofCut
			}
			msg = msg[n:]
			if key&7 == 2 {
				if v > uint64(len(msg)) {
					return errPprofCut
				}
				b, msg = msg[:v:v], msg[v:]
			}
		default:
			return errors.New("unexpected protobuf wire type")
		}
		if err := fn(int(key>>3), v, b); err != nil {
			return err
		}
	}
	return nil
}

// pbRepeated appends a repeated varint field, packed (b set) or not.
func pbRepeated(dst []uint64, v uint64, b []byte) ([]uint64, error) {
	if b == nil {
		return append(dst, v), nil
	}
	for len(b) > 0 {
		x, n := binary.Uvarint(b)
		if n <= 0 {
			return nil, errPprofCut
		}
		dst, b = append(dst, x), b[n:]
	}
	return dst, nil
}

// The goroutine profile uses the same encoding on every Go version, so the decoder
// is tested where the procmem profile does not exist.
func TestParsePprof_ReadsAGoroutineProfile(t *testing.T) {
	var out bytes.Buffer
	if err := pprof.Lookup("goroutine").WriteTo(&out, 0); err != nil {
		t.Fatal(err)
	}
	zr, err := gzip.NewReader(&out)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := io.ReadAll(zr)
	if err != nil {
		t.Fatal(err)
	}
	samples, err := parsePprof(raw)
	if err != nil {
		t.Fatal(err)
	}
	const self = "github.com/bharathvbcr/gusset/tests/pitfalls_test.TestParsePprof_ReadsAGoroutineProfile"
	if !slices.ContainsFunc(samples, func(s pprofSample) bool { return s.value >= 1 && slices.Contains(s.frames, self) }) {
		t.Fatalf("no sample names %s: %+v", self, samples)
	}
	if _, err := parsePprof(raw[:len(raw)-1]); err == nil {
		t.Fatal("a truncated profile parsed")
	}
}
