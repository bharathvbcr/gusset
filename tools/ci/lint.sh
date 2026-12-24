#!/bin/sh
# lint.sh — the one lint pipeline. `make lint` and the CI "Lint & Boundary
# Audits" job both run exactly this, so passing it locally means passing there.
#
# usage: tools/ci/lint.sh [step ...]     run the named steps (default: all)
#        tools/ci/lint.sh install        install the pinned Go and Cargo tools
#        tools/ci/lint.sh list           print the step names
#
# Every step runs even when an earlier one failed, because the failure this
# replaces was a broken staticcheck silently skipping govulncheck, the
# forbidden-pattern audit and cargo-deny. The summary names each step as
# PASS, FAIL or SKIPPED, and the exit status is non-zero for anything but PASS,
# with one decided exception: version-parity, when the release tag does not
# exist yet, is reported as `NOT VERIFIED (release window)` and does not fail
# the run (DECISIONS.md 2026-11-06 chose warn-and-pass so the release PR is not
# blocked). It is never summarised as PASS, and the closing line says so.
#
# That exception is an explicit signal, not an exit code: step_version_parity
# sets lint_not_verified to its own name, and the loop honours it for the step
# named version-parity only. Every other step's non-zero status is FAIL, whatever
# its value: govulncheck exits 3 for "vulnerabilities found", and a code is the
# tool's to define, not ours.
# A tool that is missing, or not the pinned version, is a FAIL with the command
# that fixes it, never a quiet pass. The only way to skip a step is to say so:
#
#     LINT_SKIP="govulncheck cargo-deny" tools/ci/lint.sh
#
# which is reported as SKIPPED (explicit) and still exits non-zero, so an
# incomplete run cannot be mistaken for a clean one. CI never sets LINT_SKIP.

# run_step dispatches step_* dynamically via $fn, so shellcheck cannot see
# static callers for the step functions or their helpers.
# shellcheck disable=SC2329

set -u

here=$(cd "$(dirname "$0")" && pwd)
repo_root=$(cd "$here/../.." && pwd)
cd "${LINT_ROOT:-$repo_root}" || exit 1
# shellcheck source=tools/ci/versions.env
. "$here/versions.env"

lint_not_verified=

STEPS="gofmt go-vet gussetvet staticcheck govulncheck forbidden-patterns version-parity shellcheck cargo-clippy cargo-fmt cargo-deny"

gobin=$(go env GOBIN 2>/dev/null)
if [ -z "$gobin" ]; then
	gopath=$(go env GOPATH 2>/dev/null)
	[ -n "$gopath" ] && gobin="$gopath/bin"
fi
[ -n "$gobin" ] && PATH="$gobin:$PATH"
export PATH

run_cigate() {
	(cd "$repo_root" && go run ./tools/ci/cigate "$@")
}

# need <tool> <wanted version substring> <install command>
need() {
	if ! command -v "$1" >/dev/null 2>&1; then
		echo "$1 is not installed; run: $3 (or tools/ci/lint.sh install)" >&2
		return 1
	fi
	have=$("$1" "$4" 2>&1 | head -3 | tr '\n' ' ')
	case $have in
	*"$2"*) return 0 ;;
	esac
	echo "$1 is not the pinned $2 (found: $have); run: $3 (or tools/ci/lint.sh install)" >&2
	return 1
}

step_gofmt() {
	# The files git would commit (tracked plus untracked, minus ignored), not
	# whatever is on disk: `gofmt -l .` also walked target/, where local
	# scratch copies of the tree failed a check about the repository.
	#
	# One path per invocation, NUL from git ls-files through xargs -0. A pipe
	# into `grep -v` made grep's status the step's, so a parse error (stderr
	# only, empty stdout) exited 0. BSD xargs also returns 0 when the utility
	# exits 1, so the result is the log file, not xargs' status. bench/seed
	# stays excluded, matching the old `grep -v '^bench/seed/'`.
	list=$(mktemp) || {
		echo "gofmt: cannot create a temp file; the step did not run" >&2
		return 1
	}
	log=$(mktemp) || {
		rm -f "$list"
		echo "gofmt: cannot create a temp file; the step did not run" >&2
		return 1
	}
	if ! git ls-files -z --cached --others --exclude-standard -- '*.go' >"$list"; then
		rm -f "$list" "$log"
		echo "git ls-files failed; gofmt did not run" >&2
		return 1
	fi
	if [ ! -s "$list" ]; then
		rm -f "$list" "$log"
		return 0
	fi
	# xargs appends each path after the fixed arguments, so $1 is the log
	# and $2 is the file. (The other way round writes gofmt's status into
	# the source and leaves the log empty, which then looks like "did not run".)
	xargs -0 -n 1 sh -c '
		log=$1
		path=$2
		case "$path" in
		bench/seed/*) exit 0 ;;
		esac
		err=$(mktemp) || {
			echo "gofmt: cannot create a temp file; the step did not run" >>"$log"
			exit 1
		}
		# "--" so a tracked file named -ok.go is a path, not a flag.
		out=$(gofmt -l -- "$path" 2>"$err")
		status=$?
		if [ -s "$err" ] || [ "$status" -ne 0 ]; then
			echo "gofmt: $path" >>"$log"
			cat "$err" >>"$log"
			rm -f "$err"
			exit 1
		fi
		rm -f "$err"
		if [ -n "$out" ]; then
			printf "%s\n" "$path" >>"$log"
			exit 1
		fi
	' _ "$log" <"$list"
	xstatus=$?
	rm -f "$list"
	if [ -s "$log" ]; then
		echo "gofmt needed for:"
		cat "$log"
		rm -f "$log"
		return 1
	fi
	rm -f "$log"
	if [ "$xstatus" -ne 0 ]; then
		echo "gofmt did not run (xargs exit $xstatus)" >&2
		return 1
	fi
}

step_go_vet() { run_cigate lint -no-summary -root "$PWD" -versions "$here/versions.env" go-vet; }

# R5/R4/R1 enforcer.
step_gussetvet() { run_cigate lint -no-summary -root "$PWD" -versions "$here/versions.env" gussetvet; }

step_staticcheck() {
	need staticcheck "(${STATICCHECK_VERSION#v})" "go install honnef.co/go/tools/cmd/staticcheck@$STATICCHECK_VERSION" -version || return 1
	run_cigate lint -no-summary -root "$PWD" -versions "$here/versions.env" staticcheck
}

step_govulncheck() {
	need govulncheck "govulncheck@$GOVULNCHECK_VERSION" "go install golang.org/x/vuln/cmd/govulncheck@$GOVULNCHECK_VERSION" -version || return 1
	run_cigate lint -no-summary -root "$PWD" -versions "$here/versions.env" govulncheck
}

# Forbidden-pattern audit (R13 and the GODEBUG ban).
#
# Scoped to tracked *.go, *.rs, and go.mod files: grepping the whole tree matched the
# rules as written in AGENTS.md and docs/PLAN.md, and failed on every commit. A
# gate that can never pass trains people to ignore a red job.
#
# R4 is deliberately NOT checked here. A blanket `grep -F C.free` cannot tell a
# call from prose about the rule; gussetvet strips comments, carries an
# allowlist for the one package permitted the deliberate violation, and reports
# file:line. Two enforcers for one rule means the cruder one eventually fires on
# the stricter one's source.
step_forbidden_patterns() {
	fail=0
	# check <pattern> <message> [code-only]: with code-only, a hit on a line that
	# is a // comment is prose about the rule (gusset.go's package doc names the
	# thing it is not), not a use of it. Never for a pattern that is itself a
	# comment directive, such as //go:linkname.
	#
	# git grep exits 0 on a hit, 1 on none and 2 or more on an error. The
	# audit used to pipe tracked paths through xargs, which folds grep's 1 (no
	# match, the normal case) and 2 (could not read, the broken case) into one
	# status 123, so the only safe reading was to ignore it and a failed grep
	# looked like a clean tree. Anything above 1 is now a FAIL.
	check() {
		rc=0
		hits=$(git grep -nF -e "$1" -- '*.go' '*.rs' ':(glob)**/go.mod') || rc=$?
		if [ "$rc" -gt 1 ]; then
			echo "::error::the forbidden-pattern audit could not search for '$1' (git grep exit $rc); it did not run"
			fail=1
			return
		fi
		if [ -n "$hits" ] && [ "${3:-}" = code-only ]; then
			hits=$(printf '%s\n' "$hits" | grep -vE '^[^:]+:[0-9]+:[[:space:]]*//')
		fi
		if [ -n "$hits" ]; then
			echo "::error::$2"
			echo "$hits"
			fail=1
		fi
	}
	check '//go:linkname' 'linkname forbidden (R13)'
	check 'asmcgocall' 'asmcgocall forbidden (R13)' code-only
	check 'purego' 'purego forbidden (R13)' code-only
	check 'cgocheck=0' 'GODEBUG cgocheck=0 forbidden'
	check 'invalidptr=0' 'GODEBUG invalidptr=0 forbidden'
	# //nolint is golangci-lint syntax; staticcheck ignores it, so the
	# suppression silently does nothing. Use `//lint:ignore <CHECK> <reason>`.
	check '//nolint' '//nolint is not honored by staticcheck; use //lint:ignore <CHECK> <reason>'
	return "$fail"
}

# The release version is typed once, in Cargo.toml's [workspace.package]; the
# Makefile reads it through `cargo pkgid`. Four files cannot read it and say it
# again, so each must agree with Cargo.toml:
#   CHANGELOG.md      the newest `## [x.y.z]` heading ([Unreleased] ones skipped)
#   SECURITY.md       the one supported row `vx.y.z` and the `< vx.y.z` row
#   install.sh        GUSSET_DEFAULT_REF="vx.y.z", the tag a piped install clones
#                     (and GUSSET_DEFAULT_COMMIT, its commit; see vp_baked_commit)
#   docs/adoption.md  the gusset_core git dependency's tag = "vx.y.z"
# Each must yield exactly one x.y.z: an input this cannot read is a FAIL, not a
# match nobody checked.
#
# vp_semver_le <a> <b>: true when x.y.z triple <a> <= <b>.
vp_semver_le() {
	awk -v a="$1" -v b="$2" 'BEGIN {
		split(a, x, "."); split(b, y, ".");
		for (i = 1; i <= 3; i++) {
			if (x[i] + 0 < y[i] + 0) exit 0;
			if (x[i] + 0 > y[i] + 0) exit 1;
		}
		exit 0;
	}'
}

# vp_check <what> <values>: <values> is what the input said, one per line.
vp_check() {
	vp_n=$(printf '%s' "$2" | grep -c '')
	if [ "$vp_n" -ne 1 ]; then
		echo "::error::version-parity: $1: found $vp_n values, want exactly one: $(printf '%s' "$2" | tr '\n' ' ')"
		return 1
	fi
	if ! printf '%s\n' "$2" | grep -Eq '^[0-9]+\.[0-9]+\.[0-9]+$'; then
		echo "::error::version-parity: $1: '$2' is not x.y.z"
		return 1
	fi
	if [ -n "$vp_want" ] && [ "$2" != "$vp_want" ]; then
		echo "::error::version-parity: $1 says $2, expected $vp_want"
		return 1
	fi
	echo "  $1: $2"
}

step_version_parity() {
	for f in Cargo.toml CHANGELOG.md SECURITY.md install.sh docs/adoption.md; do
		if [ ! -f "$f" ]; then
			echo "::error::version-parity: $f is missing; the check did not run"
			return 1
		fi
	done
	vp_release_tag=0
	if [ "${GITHUB_REF_TYPE:-}" = "tag" ] || [ "${GUSSET_RELEASE_TAG:-0}" = "1" ]; then
		vp_release_tag=1
	fi
	vp_want=""
	vp_cargo=$(sed -n '/^\[workspace\.package\]/,/^\[/s/^version = "\([^"]*\)"$/\1/p' Cargo.toml)
	vp_cargo_n=$(printf '%s' "$vp_cargo" | grep -c '')
	if [ "$vp_cargo_n" -ne 1 ]; then
		echo "::error::version-parity: Cargo.toml [workspace.package] version: found $vp_cargo_n values, want exactly one"
		return 1
	fi
	vp_is_dev=0
	if printf '%s\n' "$vp_cargo" | grep -Eq '^[0-9]+\.[0-9]+\.[0-9]+-dev$'; then
		if [ "$vp_release_tag" -eq 1 ]; then
			echo "::error::version-parity: release tag cannot use pre-release version '$vp_cargo'"
			return 1
		fi
		vp_is_dev=1
		echo "  Cargo.toml [workspace.package] version: $vp_cargo (pre-release dev branch)"
	else
		vp_check "Cargo.toml [workspace.package] version" "$vp_cargo" || return 1
		vp_want=$vp_cargo
	fi
	fail=0
	vp_changelog=$(grep -E '^## \[[0-9]' CHANGELOG.md | head -n 1 | sed 's/^## \[\([^]]*\)\].*/\1/')
	if [ "$vp_is_dev" -eq 1 ]; then
		vp_check "CHANGELOG.md newest release heading" "$vp_changelog" || return 1
		vp_cargo_base=${vp_cargo%-dev}
		if ! vp_semver_le "$vp_changelog" "$vp_cargo_base"; then
			echo "::error::version-parity: CHANGELOG.md newest release ($vp_changelog) is ahead of Cargo.toml ($vp_cargo)"
			return 1
		fi
		vp_want=$vp_changelog
	else
		vp_check "CHANGELOG.md newest release heading" "$vp_changelog" || fail=1
	fi
	# shellcheck disable=SC2016
	vp_check "SECURITY.md supported row" \
		"$(sed -n 's/^| *`v\([^`]*\)` *| *:white_check_mark: *|.*/\1/p' SECURITY.md)" || fail=1
	# shellcheck disable=SC2016
	vp_check "SECURITY.md unsupported row" \
		"$(sed -n 's/^| *`< *v\([^`]*\)` *| *:x: *|.*/\1/p' SECURITY.md)" || fail=1
	vp_check "install.sh GUSSET_DEFAULT_REF" \
		"$(sed -n 's/^GUSSET_DEFAULT_REF="v\([^"]*\)"$/\1/p' install.sh)" || fail=1
	vp_check "docs/adoption.md gusset_core version/tag" \
		"$(sed -n -e 's/^gusset_core = {.* version = "\([^"]*\)".*/\1/p' -e 's/^gusset_core = {.* git = .*tag = "v\([^"]*\)".*/\1/p' docs/adoption.md)" || fail=1
	vp_release_window=0
	vp_baked_commit || fail=1
	[ "$fail" -eq 0 ] || return 1
	# Only a step that otherwise verified everything may ask to be summarised as
	# not verified; the loop reads this variable for this step's name alone.
	[ "$vp_release_window" -eq 0 ] || lint_not_verified=version-parity
	return 0
}

# install.sh's GUSSET_DEFAULT_COMMIT is the commit a default install of
# GUSSET_DEFAULT_REF must resolve to. It must be one 40-hex commit and equal the
# tag's commit. The tag is read from this checkout, else from origin with a
# read-only `git ls-remote` (a CI checkout has no tags). If origin cannot be
# asked, the commit was not verified and that is a FAIL. If origin answers and
# has no such tag, this is the release window (the release PR bumps the version
# before the tag exists): a ::warning:: and set vp_release_window, which the
# step turns into the NOT VERIFIED (release window) summary line without failing
# the run. Release order: bump the version and GUSSET_DEFAULT_REF, tag, then
# bake the tag's commit (DECISIONS.md).
vp_baked_commit() {
	vp_ref=$(sed -n 's/^GUSSET_DEFAULT_REF="\([^"]*\)"$/\1/p' install.sh)
	vp_sha=$(sed -n 's/^GUSSET_DEFAULT_COMMIT="\([^"]*\)"$/\1/p' install.sh)
	if [ "$(printf '%s' "$vp_sha" | grep -c '')" -ne 1 ] || ! printf '%s\n' "$vp_sha" | grep -Eq '^[0-9a-f]{40}$'; then
		echo "::error::version-parity: install.sh GUSSET_DEFAULT_COMMIT: '$vp_sha' is not exactly one 40-hex commit"
		return 1
	fi
	vp_where="this checkout"
	vp_tagged=$(git rev-parse -q --verify "refs/tags/$vp_ref^{commit}" 2>/dev/null) || vp_tagged=""
	if [ -z "$vp_tagged" ]; then
		vp_where="origin"
		if ! vp_remote=$(GIT_TERMINAL_PROMPT=0 git ls-remote --tags origin "refs/tags/$vp_ref" "refs/tags/$vp_ref^{}" 2>&1); then
			echo "::error::version-parity: install.sh GUSSET_DEFAULT_COMMIT $vp_sha was not verified: tag $vp_ref is not in this checkout and origin could not be asked: $vp_remote"
			return 1
		fi
		# The peeled line is the commit of an annotated tag; a lightweight tag has only the first.
		vp_tagged=$(printf '%s\n' "$vp_remote" | awk -v r="refs/tags/$vp_ref" '$2 == r "^{}" { p = $1 } $2 == r { t = $1 } END { print (p != "" ? p : t) }')
		if [ -z "$vp_tagged" ]; then
			echo "::warning::version-parity: install.sh GUSSET_DEFAULT_COMMIT $vp_sha NOT VERIFIED: tag $vp_ref exists neither here nor on origin (the release window; bake the tag's commit after tagging)"
			echo "  install.sh GUSSET_DEFAULT_COMMIT: $vp_sha (NOT VERIFIED: no tag $vp_ref yet)"
			vp_release_window=1
			return 0
		fi
	fi
	if [ "$vp_tagged" != "$vp_sha" ]; then
		echo "::error::version-parity: install.sh GUSSET_DEFAULT_COMMIT $vp_sha, but tag $vp_ref is $vp_tagged ($vp_where)"
		return 1
	fi
	echo "  install.sh GUSSET_DEFAULT_COMMIT: $vp_sha (= $vp_ref, from $vp_where)"
}

step_shellcheck() {
	need shellcheck "version: $SHELLCHECK_VERSION" "tools/ci/lint.sh install" --version || return 1
	list=$(mktemp) || {
		echo "shellcheck: cannot create a temp file; the step did not run" >&2
		return 1
	}
	if ! git ls-files -z -- '*.sh' >"$list"; then
		rm -f "$list"
		echo "git ls-files failed; shellcheck did not run" >&2
		return 1
	fi
	if [ ! -s "$list" ]; then
		rm -f "$list"
		return 0
	fi
	xargs -0 shellcheck -x -- <"$list"
	sc_rc=$?
	rm -f "$list"
	return "$sc_rc"
}

# --all-targets: without it clippy skips test targets, and the R3
# disallowed-method rules go unenforced in exactly the code most likely to
# reach for unwrap.
step_cargo_clippy() { run_cigate lint -no-summary -root "$PWD" -versions "$here/versions.env" cargo-clippy; }

step_cargo_fmt() { run_cigate lint -no-summary -root "$PWD" -versions "$here/versions.env" cargo-fmt; }

# All standalone Cargo manifests (root, fuzz, examples, bench) are checked with
# the root deny.toml config; a failure in one must not hide the others.
step_cargo_deny() {
	need cargo-deny "cargo-deny $CARGO_DENY_VERSION" "cargo install cargo-deny --locked --version $CARGO_DENY_VERSION" --version || return 1
	run_cigate lint -no-summary -root "$PWD" -versions "$here/versions.env" cargo-deny
}

install_shellcheck() {
	os=$(uname -s)
	arch=$(uname -m)
	if [ "$os" != Linux ] || [ "$arch" != x86_64 ]; then
		echo "install_shellcheck: automatic install supports Linux x86_64 (found $os $arch); install shellcheck $SHELLCHECK_VERSION manually" >&2
		return 1
	fi
	tmp=$(mktemp -d) || {
		echo "install_shellcheck: cannot create temp dir" >&2
		return 1
	}
	url="https://github.com/koalaman/shellcheck/releases/download/v${SHELLCHECK_VERSION}/shellcheck-v${SHELLCHECK_VERSION}.linux.x86_64.tar.xz"
	archive="$tmp/shellcheck.tar.xz"
	if ! curl -fsSL -o "$archive" "$url"; then
		rm -rf "$tmp"
		return 1
	fi
	if ! printf '%s  %s\n' "$SHELLCHECK_SHA256_LINUX_X86_64" "$archive" | sha256sum -c -; then
		rm -rf "$tmp"
		return 1
	fi
	if ! tar -xJf "$archive" -C "$tmp"; then
		rm -rf "$tmp"
		return 1
	fi
	mkdir -p "$gobin" || {
		rm -rf "$tmp"
		return 1
	}
	if ! cp "$tmp/shellcheck-v${SHELLCHECK_VERSION}/shellcheck" "$gobin/shellcheck" || ! chmod 0755 "$gobin/shellcheck"; then
		rm -rf "$tmp"
		return 1
	fi
	rm -rf "$tmp"
}

install_tools() {
	# Independent: a failed staticcheck install must not leave cargo-deny
	# uninstalled, or its step would fail for a reason that is not its own.
	failed=0
	go install "honnef.co/go/tools/cmd/staticcheck@$STATICCHECK_VERSION" || failed=1
	go install "golang.org/x/vuln/cmd/govulncheck@$GOVULNCHECK_VERSION" || failed=1
	cargo install cargo-deny --locked --version "$CARGO_DENY_VERSION" || failed=1
	install_shellcheck || failed=1
	return "$failed"
}

run_step() {
	fn="step_$(printf '%s' "$1" | tr '-' '_')"
	case " $STEPS " in
	*" $1 "*) ;;
	*)
		echo "lint.sh: unknown step '$1' (steps: $STEPS)" >&2
		return 2
		;;
	esac
	$fn
}

case ${1:-} in
install)
	install_tools
	exit $?
	;;
list)
	echo "$STEPS"
	exit 0
	;;
esac

# shellcheck disable=SC2086
[ $# -gt 0 ] || set -- $STEPS

# A local run may use any Go at or above go.mod's line, so the compiler a run
# used is part of its result.
echo "toolchain: $(go version)"

summary=""
status=0
not_verified=0
for s in "$@"; do
	case " ${LINT_SKIP:-} " in
	*" $s "*)
		echo "== $s: SKIPPED (explicit, LINT_SKIP)"
		summary="$summary$s SKIPPED (explicit)\n"
		status=1
		continue
		;;
	esac
	echo "== $s"
	lint_not_verified=
	if run_step "$s"; then
		if [ "$s" = version-parity ] && [ "$lint_not_verified" = version-parity ]; then
			summary="$summary$s NOT VERIFIED (release window)\n"
			not_verified=1
		else
			summary="$summary$s PASS\n"
		fi
	else
		summary="$summary$s FAIL\n"
		status=1
	fi
done

printf '\nlint summary\n'
printf '%b' "$summary"
if [ $status -ne 0 ]; then
	echo "lint: NOT clean; at least one step failed or was skipped" >&2
elif [ $not_verified -ne 0 ]; then
	echo "lint: no step failed, but at least one is NOT VERIFIED (release window); it is not a PASS" >&2
else
	echo "lint: every step passed"
fi
exit $status