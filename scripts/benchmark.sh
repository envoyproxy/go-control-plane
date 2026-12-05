#!/usr/bin/env bash
#
# Runs the Go benchmarks of the root module.
#
#   scripts/benchmark.sh run            runs the benchmarks of the working tree
#   scripts/benchmark.sh compare BASE   compares the working tree with the commit BASE
#
# Environment variables:
#   BENCH      benchmark regular expression (default: .)
#   COUNT      number of runs of each benchmark (default: 10)
#   PKG        packages to benchmark (default: ./pkg/...)
#   PROFILE    if 1, "run" also writes CPU and memory profiles (PKG must name one package)
#   BENCHSTAT  path to the benchstat binary that "compare" uses
set -euo pipefail

ROOT=$(git rev-parse --show-toplevel)
OUT_DIR="${ROOT}/bench"
BENCH="${BENCH:-.}"
COUNT="${COUNT:-10}"
PKG="${PKG:-./pkg/...}"
PROFILE="${PROFILE:-0}"
BENCHSTAT="${BENCHSTAT:-benchstat}"

# label prints the part of a file name that identifies the working tree: the branch and the
# short commit, with "-dirty" if the working tree has changes.
label() {
	local branch sha
	branch=$(git -C "${ROOT}" rev-parse --abbrev-ref HEAD | tr '/' '-')
	sha=$(git -C "${ROOT}" rev-parse --short HEAD)
	if [[ -n $(git -C "${ROOT}" status --porcelain --untracked-files=no) ]]; then
		sha="${sha}-dirty"
	fi
	echo "${branch}-${sha}"
}

# bench runs the benchmarks in directory $1 with -count=$2. Other arguments go to go test.
bench() {
	local dir=$1 count=$2
	shift 2
	# PKG can name more than one package, so it is not quoted.
	# shellcheck disable=SC2086
	(cd "${dir}" && go test -run='^$' -bench="${BENCH}" -benchmem -count="${count}" "$@" ${PKG})
}

run() {
	local out flags=()
	mkdir -p "${OUT_DIR}"
	out="${OUT_DIR}/$(label).txt"
	if [[ "${PROFILE}" == "1" ]]; then
		# go test keeps the test binary when it writes a profile. Write it to OUT_DIR.
		flags+=(-o "${OUT_DIR}/bench.test" -cpuprofile="${OUT_DIR}/cpu.out" -memprofile="${OUT_DIR}/mem.out")
	fi
	bench "${ROOT}" "${COUNT}" "${flags[@]+"${flags[@]}"}" | tee "${out}"
	echo "Results: ${out}"
	if [[ "${PROFILE}" == "1" ]]; then
		echo "Profiles: ${OUT_DIR}/cpu.out ${OUT_DIR}/mem.out (open with: go tool pprof <file>)"
	fi
}

# BASE_DIR is the temporary worktree of the base commit. It is global, so that the EXIT trap
# can remove it after compare returns.
BASE_DIR=""

remove_base_dir() {
	if [[ -n "${BASE_DIR}" ]]; then
		git -C "${ROOT}" worktree remove --force "${BASE_DIR}"
	fi
}

compare() {
	local base=$1 base_sha base_out head_out i
	base_sha=$(git -C "${ROOT}" rev-parse --short "${base}^{commit}")
	BASE_DIR=$(mktemp -d)
	trap remove_base_dir EXIT
	git -C "${ROOT}" worktree add --quiet --detach "${BASE_DIR}" "${base_sha}"

	mkdir -p "${OUT_DIR}"
	base_out="${OUT_DIR}/base-${base_sha}.txt"
	head_out="${OUT_DIR}/$(label).txt"
	: >"${base_out}"
	: >"${head_out}"

	# Alternate the runs, so that a change in machine load affects both sides the same way.
	for ((i = 1; i <= COUNT; i++)); do
		echo "Run ${i} of ${COUNT}"
		bench "${BASE_DIR}" 1 >>"${base_out}"
		bench "${ROOT}" 1 >>"${head_out}"
	done

	"${BENCHSTAT}" "base=${base_out}" "head=${head_out}"
}

case "${1:-}" in
run)
	run
	;;
compare)
	compare "${2:-main}"
	;;
*)
	echo "usage: $0 run | compare [BASE]" >&2
	exit 2
	;;
esac
