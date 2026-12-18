#!/bin/sh
# run-filtered-test.sh — fail-closed wrapper for filtered Go, compiled Go test
# binary, Cargo, and Miri test commands.
#
# Usage:
#   tools/ci/run-filtered-test.sh --mode <go-test|go-bin|cargo-test|cargo-miri> \
#     [--require-pass <ere-pattern>]... -- <command...>
#
# Streams combined stdout/stderr live while capturing a temporary log and fails
# closed if:
#   1. The wrapped command exits non-zero (propagating its exit status).
#   2. Zero tests pass (e.g., a renamed test or changed build tag causes the
#      filter to match nothing).
#   3. Go reports `[no tests to run]`, `[no test files]`, or
#      `testing: warning: no tests to run`.
#   4. Any `--require-pass <ere-pattern>` has no matching pass line in the log.
#
# Written in POSIX sh so it runs on Ubuntu (dash), macOS (/bin/sh), and Alpine
# musl containers (BusyBox ash without bash).

set -eu
if (set -o pipefail) 2>/dev/null; then
  set -o pipefail
fi

usage() {
  echo "usage: $0 --mode <go-test|go-bin|cargo-test|cargo-miri> [--require-pass <pattern>]... -- <command...>" >&2
  exit 2
}

mode=""
tmp_dir=$(mktemp -d "${TMPDIR:-/tmp}/gusset-filtered-test.XXXXXX")
log_file="$tmp_dir/output.log"
status_file="$tmp_dir/exit.status"
require_file="$tmp_dir/require_pass.txt"
: > "$require_file"

cleanup() {
  rm -rf "$tmp_dir"
}
trap cleanup EXIT HUP INT TERM

while [ "$#" -gt 0 ]; do
  case "$1" in
    --mode)
      [ "$#" -ge 2 ] || usage
      mode="$2"
      shift 2
      ;;
    --mode=*)
      mode="${1#--mode=}"
      shift
      ;;
    --require-pass)
      [ "$#" -ge 2 ] || usage
      printf '%s\n' "$2" >> "$require_file"
      shift 2
      ;;
    --require-pass=*)
      printf '%s\n' "${1#--require-pass=}" >> "$require_file"
      shift
      ;;
    --)
      shift
      break
      ;;
    -h|--help)
      usage
      ;;
    *)
      echo "::error::run-filtered-test.sh: unexpected argument '$1' (missing '--' before command?)" >&2
      usage
      ;;
  esac
done

case "$mode" in
  go-test|go-bin|cargo-test|cargo-miri) ;;
  "")
    echo "::error::run-filtered-test.sh: --mode is required" >&2
    usage
    ;;
  *)
    echo "::error::run-filtered-test.sh: unsupported --mode '$mode'" >&2
    usage
    ;;
esac

if [ "$#" -eq 0 ]; then
  echo "::error::run-filtered-test.sh: no command specified after '--'" >&2
  usage
fi

# Run the command, streaming combined output live while capturing the log and
# preserving the exact exit code even on POSIX sh implementations without
# pipefail (such as Ubuntu's dash).
tee_status=0
(
  cmd_rc=0
  "$@" || cmd_rc=$?
  printf '%s\n' "$cmd_rc" > "$status_file"
) 2>&1 | tee "$log_file" || tee_status=$?

if [ ! -s "$status_file" ]; then
  echo "::error::run-filtered-test.sh ($mode): command terminated without reporting exit status" >&2
  exit 1
fi

cmd_status=$(cat "$status_file")
if [ "$cmd_status" -ne 0 ]; then
  exit "$cmd_status"
fi
if [ "$tee_status" -ne 0 ]; then
  echo "::error::run-filtered-test.sh ($mode): tee failed with status $tee_status" >&2
  exit "$tee_status"
fi

case "$mode" in
  go-test|go-bin)
    if grep -qE -- '(\[no tests to run\]|\[no test files\]|testing: warning: no tests to run)' "$log_file"; then
      echo "::error::run-filtered-test.sh ($mode): Go reported no tests to run for command: $*" >&2
      exit 1
    fi
    passed=$(grep -cE -- '^--- PASS: ' "$log_file" || true)
    if [ "$passed" -eq 0 ]; then
      echo "::error::run-filtered-test.sh ($mode): zero '--- PASS:' lines observed (ensure -v / -test.v is set and filter matches tests) for command: $*" >&2
      exit 1
    fi
    while IFS= read -r pat; do
      [ -n "$pat" ] || continue
      if ! grep -qE -- "^--- PASS: (${pat})( |\$)" "$log_file"; then
        echo "::error::run-filtered-test.sh ($mode): required test pattern '${pat}' had no matching '--- PASS:' line" >&2
        exit 1
      fi
    done < "$require_file"
    ;;

  cargo-test|cargo-miri)
    summary_lines=$(grep -cE -- '^test result:' "$log_file" || true)
    if [ "$summary_lines" -eq 0 ]; then
      echo "::error::run-filtered-test.sh ($mode): no 'test result:' summary line observed for command: $*" >&2
      exit 1
    fi
    passed=$(awk '/^test result:/ { for (i = 1; i <= NF; i++) if ($i ~ /^passed;?$/) sum += $(i-1) } END { print sum + 0 }' "$log_file")
    if [ "$passed" -eq 0 ]; then
      echo "::error::run-filtered-test.sh ($mode): zero tests passed (filter matched nothing) for command: $*" >&2
      exit 1
    fi
    while IFS= read -r pat; do
      [ -n "$pat" ] || continue
      if ! grep -qE -- "^test (${pat}) \.\.\. ok\$" "$log_file"; then
        echo "::error::run-filtered-test.sh ($mode): required test pattern '${pat}' had no matching 'test ... ok' line" >&2
        exit 1
      fi
    done < "$require_file"
    ;;
esac

exit 0
