#!/usr/bin/env bash
# Prints a deterministic 16-hex SHA-256 digest over Gusset's non-test runtime
# sources: root *.go, internal/**/*.go (excluding *_test.go and the generated
# zz_archive_hash.go), internal/ffi/gusset.h, and crates/gusset/src/**/*.rs.
# Nightly Hammer runs and acceptance JSON output record this fingerprint so
# findings stay bound to the exact Go and Rust runtime code without noise from
# test-only edits.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "${root}"

if command -v sha256sum >/dev/null 2>&1; then
  hash_files() { xargs -0 sha256sum; }
  hash_stdin() { sha256sum; }
elif command -v shasum >/dev/null 2>&1; then
  hash_files() { xargs -0 shasum -a 256; }
  hash_stdin() { shasum -a 256; }
else
  echo "runtime_fingerprint.sh: neither sha256sum nor shasum found" >&2
  exit 1
fi

{
  find . -maxdepth 1 -type f -name '*.go' ! -name '*_test.go' -print0
  find internal -type f -name '*.go' ! -name '*_test.go' \
    ! -name 'zz_archive_hash.go' ! -name '.zz_archive_hash.go.*' \
    ! -path '*/testdata/*' -print0
  printf '%s\0' 'internal/ffi/gusset.h'
  find crates/gusset/src -type f -name '*.rs' -print0
} | LC_ALL=C sort -z | hash_files | hash_stdin | cut -c1-16
