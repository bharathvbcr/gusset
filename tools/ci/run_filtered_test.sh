#!/bin/sh
# run_filtered_test.sh — fail-closed wrapper for filtered Go and Cargo test
# commands. Both `go test -run <pat>` and `cargo test <pat>` exit 0 when zero
# tests match the filter, turning a renamed test into a silent green gate.
#
# usage: tools/ci/run_filtered_test.sh [--go|--cargo] <command> [args ...]
#
# Runs <command>, streams its combined output live while capturing it, preserves
# its exact exit status on failure, and fails with exit 1 when zero tests
# actually passed. Strictly POSIX sh so it runs on Linux, macOS and Alpine musl.

set -eu

mode=""
case "${1:-}" in
--go)
	mode="go"
	shift
	;;
--cargo)
	mode="cargo"
	shift
	;;
--)
	shift
	;;
esac

if [ $# -eq 0 ]; then
	echo "usage: tools/ci/run_filtered_test.sh [--go|--cargo] <command> [args ...]" >&2
	exit 2
fi

if [ -z "$mode" ]; then
	case "$1" in
	cargo|*/cargo)
		mode="cargo"
		;;
	go|*/go|*.test)
		mode="go"
		;;
	*)
		echo "run_filtered_test.sh: cannot infer runner from '$1'; pass --go or --cargo" >&2
		exit 2
		;;
	esac
fi

tmpdir=$(mktemp -d) || exit 1
trap 'rm -rf "$tmpdir"' EXIT HUP INT TERM
out="$tmpdir/out.txt"
fifo="$tmpdir/fifo"
mkfifo "$fifo" || exit 1

tee "$out" <"$fifo" &
tee_pid=$!

rc=0
"$@" >"$fifo" 2>&1 || rc=$?
wait "$tee_pid" || true

if [ "$rc" -ne 0 ]; then
	exit "$rc"
fi

case "$mode" in
go)
	if grep -qE '(testing: warning: no tests to run|\[no tests to run\])' "$out"; then
		echo "::error::filtered Go test matched zero tests: $*" >&2
		exit 1
	fi
	passed=$(grep -cE '^--- PASS: ' "$out" || true)
	if [ "$passed" -eq 0 ]; then
		echo "::error::filtered Go test reported zero passing tests (ensure -v / -test.v is set): $*" >&2
		exit 1
	fi
	echo "run_filtered_test: $passed Go test(s) passed"
	;;
cargo)
	passed=$(awk '
		/test result: ok\. [0-9]+ passed;/ {
			for (i = 1; i <= NF; i++) {
				if ($i == "passed;" && i > 1 && $(i-1) ~ /^[0-9]+$/) {
					sum += $(i-1)
				}
			}
		}
		END { print sum + 0 }
	' "$out")
	if [ "$passed" -eq 0 ]; then
		echo "::error::filtered Cargo test executed zero passing tests: $*" >&2
		exit 1
	fi
	echo "run_filtered_test: $passed Cargo test(s) passed"
	;;
esac
