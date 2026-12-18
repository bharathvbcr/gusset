#!/usr/bin/env bash
# ==============================================================================
# Fail-closed E2E acceptance test runner for gusset (tests/e2e, tiers 1-5).
#
# Every number it prints is measured on this run: top-level tests passed, failed,
# and skipped per tier come from `go test -count=1 -v ./tests/e2e`. The status is
# PASSED only when go test exits 0, no test fails, total passed is non-zero, and
# every requested tier ran at least one test (a tier that ran nothing fails the
# run); otherwise the go test output is printed and the script exits non-zero.
# ==============================================================================
set -uo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_DIR="$(cd "${SCRIPT_DIR}/.." && pwd)"

TIER="all"
VERBOSE=false
JSON_OUTPUT=false

usage() {
  echo "Usage: $0 [--tier <1|2|3|4|5|all>] [-v|--verbose] [--json]"
  echo ""
  echo "  --tier <1|2|3|4|5|all>  run one acceptance tier (default: all)"
  echo "  -v, --verbose           stream go test -v output"
  echo "  --json                  print the summary as JSON (stdout is only the JSON; go test output"
  echo "                          from -v goes to stderr)"
  echo ""
  echo "Environment:"
  echo "  GUSSET_ACCEPTANCE_FILTER  override the go test -run filter of the chosen tiers (for testing"
  echo "                            this script); a tier that then runs no test fails the run"
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --tier)
      [[ $# -ge 2 ]] || { usage >&2; exit 2; }
      TIER="$2"
      shift 2
      ;;
    -v|--verbose) VERBOSE=true; shift ;;
    --json) JSON_OUTPUT=true; shift ;;
    -h|--help) usage; exit 0 ;;
    *) echo "Unknown option: $1" >&2; usage >&2; exit 2 ;;
  esac
done

case "${TIER}" in
  1|2|3|4|5) TEST_FILTER="^TestTier${TIER}_" ; TIERS=("${TIER}") ;;
  all) TEST_FILTER="^TestTier[1-5]_" ; TIERS=(1 2 3 4 5) ;;
  *) echo "invalid tier '${TIER}': choose 1, 2, 3, 4, 5 or all" >&2; exit 2 ;;
esac

TEST_FILTER="${GUSSET_ACCEPTANCE_FILTER:-${TEST_FILTER}}"

cd "${REPO_DIR}"

RUNTIME_FINGERPRINT="$("${REPO_DIR}/tools/ci/runtime_fingerprint.sh")"
if [[ ! "${RUNTIME_FINGERPRINT}" =~ ^[0-9a-f]{16}$ ]]; then
  echo "runtime_fingerprint.sh returned invalid digest: '${RUNTIME_FINGERPRINT}'" >&2
  exit 1
fi

OUT="$(mktemp -t gusset-e2e.XXXXXX)"
trap 'rm -f "${OUT}"' EXIT

count() { grep -c -E "$1" "${OUT}" || true; }

SECONDS=0
if [[ "${VERBOSE}" == true ]]; then
  # With --json, stdout carries only the JSON, so the stream goes to stderr.
  if [[ "${JSON_OUTPUT}" == true ]]; then
    go test -count=1 -v -run "${TEST_FILTER}" ./tests/e2e 2>&1 | tee "${OUT}" >&2
  else
    go test -count=1 -v -run "${TEST_FILTER}" ./tests/e2e 2>&1 | tee "${OUT}"
  fi
  TEST_EXIT_CODE=${PIPESTATUS[0]}
else
  go test -count=1 -v -run "${TEST_FILTER}" ./tests/e2e > "${OUT}" 2>&1
  TEST_EXIT_CODE=$?
fi
DURATION_S=${SECONDS}

TOTAL_PASS=0; TOTAL_FAIL=0; TOTAL_SKIP=0
declare -a ROWS=()
EMPTY_TIERS=""
for t in "${TIERS[@]}"; do
  p=$(count "^--- PASS: TestTier${t}_")
  f=$(count "^--- FAIL: TestTier${t}_")
  s=$(count "^--- SKIP: TestTier${t}_")
  ROWS+=("$t $p $f $s")
  # A tier that ran nothing proved nothing, whatever the other tiers did.
  if [[ $((p + f + s)) -eq 0 ]]; then EMPTY_TIERS="${EMPTY_TIERS:+${EMPTY_TIERS} }${t}"; fi
  TOTAL_PASS=$((TOTAL_PASS + p)); TOTAL_FAIL=$((TOTAL_FAIL + f))
  TOTAL_SKIP=$((TOTAL_SKIP + s))
done

if [[ "${TEST_EXIT_CODE}" -eq 0 && "${TOTAL_FAIL}" -eq 0 && "${TOTAL_PASS}" -gt 0 && -z "${EMPTY_TIERS}" ]]; then
  STATUS="PASSED"
else
  STATUS="FAILED"
fi

if [[ "${JSON_OUTPUT}" == true ]]; then
  printf '{\n  "status": "%s",\n  "tier": "%s",\n  "go_test_exit_code": %d,\n  "duration_s": %d,\n  "runtime_fingerprint": "%s",\n  "tiers": [' \
    "${STATUS}" "${TIER}" "${TEST_EXIT_CODE}" "${DURATION_S}" "${RUNTIME_FINGERPRINT}"
  sep=""
  for row in "${ROWS[@]}"; do
    read -r t p f s <<< "${row}"
    printf '%s\n    {"tier": %d, "tests_passed": %d, "tests_failed": %d, "tests_skipped": %d}' \
      "${sep}" "$t" "$p" "$f" "$s"
    sep=","
  done
  printf '\n  ],\n  "totals": {"tests_passed": %d, "tests_failed": %d, "tests_skipped": %d}\n}\n' \
    "${TOTAL_PASS}" "${TOTAL_FAIL}" "${TOTAL_SKIP}"
  [[ "${STATUS}" == "PASSED" ]] || exit 1
  exit 0
fi

echo "gusset acceptance tests (tests/e2e), tier ${TIER}, fingerprint ${RUNTIME_FINGERPRINT}, $(go version)"
printf '%-8s %8s %8s %8s\n' "Tier" "Passed" "Failed" "Skipped"
for row in "${ROWS[@]}"; do
  read -r t p f s <<< "${row}"
  printf '%-8s %8d %8d %8d\n' "$t" "$p" "$f" "$s"
done
printf '%-8s %8d %8d %8d\n' "Total" "${TOTAL_PASS}" "${TOTAL_FAIL}" "${TOTAL_SKIP}"
echo "Duration: ${DURATION_S}s"

if [[ "${STATUS}" == "PASSED" ]]; then
  echo "PASSED"
  exit 0
fi
if [[ -n "${EMPTY_TIERS}" ]]; then
  echo "FAILED (tier(s) ${EMPTY_TIERS} ran no tests; go test exit code ${TEST_EXIT_CODE})"
else
  echo "FAILED (go test exit code ${TEST_EXIT_CODE})"
fi
[[ "${VERBOSE}" == true ]] || cat "${OUT}"
exit 1
