// Package cliexit defines the uniform 4-level CLI exit contract shared by all
// Gusset Go tools:
//
//	0 (Clean)    clean run or -h/-help
//	1 (Failed)   operational failure (I/O, parse error, external tool failure, timeout)
//	2 (Usage)    usage error (unknown/conflicting flags, bad values, extra arguments)
//	3 (Findings) check findings or policy/gate violations
//
// When multiple errors or exit codes are combined, operational failures (Failed)
// strictly outrank findings (Findings), because a broken run cannot be reported
// as a clean or findings-only verdict.
package cliexit

import (
	"errors"
	"flag"
	"fmt"
	"io"
)

// Process exit status codes for Gusset CLI tools.
const (
	Clean    = 0
	Failed   = 1
	Usage    = 2
	Findings = 3
)

// Error attaches a CLI exit code to an underlying error.
type Error struct {
	Code int
	Err  error
}

func (e *Error) Error() string {
	if e == nil || e.Err == nil {
		return ""
	}
	return e.Err.Error()
}

func (e *Error) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// FailedErr wraps err with exit code Failed (1). Returns nil if err is nil.
func FailedErr(err error) error {
	if err == nil {
		return nil
	}
	return &Error{Code: Failed, Err: err}
}

// Failedf constructs a formatted error with exit code Failed (1).
func Failedf(format string, args ...any) error {
	return &Error{Code: Failed, Err: fmt.Errorf(format, args...)}
}

// UsageErr wraps err with exit code Usage (2). Returns nil if err is nil.
func UsageErr(err error) error {
	if err == nil {
		return nil
	}
	return &Error{Code: Usage, Err: err}
}

// Usagef constructs a formatted error with exit code Usage (2).
func Usagef(format string, args ...any) error {
	return &Error{Code: Usage, Err: fmt.Errorf(format, args...)}
}

// FindingsErr wraps err with exit code Findings (3). Returns nil if err is nil.
func FindingsErr(err error) error {
	if err == nil {
		return nil
	}
	return &Error{Code: Findings, Err: err}
}

// Findingsf constructs a formatted error with exit code Findings (3).
func Findingsf(format string, args ...any) error {
	return &Error{Code: Findings, Err: fmt.Errorf(format, args...)}
}

// rank orders exit codes by severity so Combine is associative and commutative:
// Failed (1) > Usage (2) > Findings (3) > Clean (0).
func rank(code int) int {
	switch code {
	case Clean:
		return 0
	case Findings:
		return 1
	case Usage:
		return 2
	case Failed:
		return 3
	default:
		// Any unrecognized non-zero exit code is treated as an operational failure.
		return 3
	}
}

// Combine merges multiple exit codes according to the contract precedence:
// Failed (1) outranks Usage (2), which outranks Findings (3), which outranks Clean (0).
func Combine(codes ...int) int {
	best := Clean
	bestRank := 0
	for _, c := range codes {
		r := rank(c)
		if r > bestRank {
			best = c
			bestRank = r
		}
	}
	return best
}

// Code classifies err into a CLI exit code.
//
//   - nil and flag.ErrHelp classify as Clean (0).
//   - *Error values classify by their Code field.
//   - Joined errors (implementing Unwrap() []error) combine the classifications
//     of all child errors using Combine, so an operational failure (Failed)
//     outranks Findings regardless of order.
//   - Any other non-nil error classifies as Failed (1).
func Code(err error) int {
	if err == nil || errors.Is(err, flag.ErrHelp) {
		return Clean
	}
	return classify(err)
}

func classify(err error) int {
	if err == nil {
		return Clean
	}
	if errors.Is(err, flag.ErrHelp) {
		return Clean
	}
	// Check for multi-error first so joined errors combine all branches rather
	// than letting errors.As pick only the first matching *Error.
	if multi, ok := err.(interface{ Unwrap() []error }); ok {
		code := Clean
		for _, child := range multi.Unwrap() {
			code = Combine(code, classify(child))
		}
		return code
	}
	if ce, ok := errors.AsType[*Error](err); ok {
		return ce.Code
	}
	return Failed
}

// NewFlagSet creates a flag.FlagSet configured with flag.ContinueOnError and
// discarded default output so callers control stdout/stderr routing.
func NewFlagSet(name string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	return fs
}

// ParseFlags parses args using fs with flag.ContinueOnError semantics.
//
// When -h or -help is passed (flag.ErrHelp), usage is written to stdout (using
// the provided usage callback, or fs.PrintDefaults if usage is nil) and
// (true, nil) is returned so the caller can exit with Clean (0).
//
// When an unknown flag or bad flag value is encountered, ParseFlags returns
// (false, UsageErr(err)) without writing to stdout or stderr itself.
func ParseFlags(fs *flag.FlagSet, args []string, stdout io.Writer, usage func(io.Writer)) (help bool, err error) {
	fs.SetOutput(io.Discard)
	fs.Usage = func() {}
	err = fs.Parse(args)
	if err == nil {
		return false, nil
	}
	if errors.Is(err, flag.ErrHelp) {
		if usage != nil {
			usage(stdout)
		} else {
			fs.SetOutput(stdout)
			fs.PrintDefaults()
		}
		return true, nil
	}
	return false, UsageErr(err)
}
