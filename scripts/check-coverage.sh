#!/usr/bin/env bash
# Ratchet gate: per-package statement coverage must not drop below the values
# recorded in coverage-baseline.txt. Raise the baseline when coverage grows;
# never lower it just to make a failing build pass.
set -euo pipefail

here="$(cd "$(dirname "$0")" && pwd)"
baseline="$here/coverage-baseline.txt"
if [[ ! -f "$baseline" ]]; then
  echo "::error::missing $baseline"
  exit 1
fi

declare -A min=()
while read -r pkg pct; do
  [[ -z "${pkg:-}" || "$pkg" == \#* ]] && continue
  min["$pkg"]="$pct"
done <"$baseline"

raw="$(mktemp)"
# -p=1 and -cpu=4 are load-bearing, not tuning. The queue package has statements
# on CAS-lost / stale-read retry paths, and the number of times those windows open
# depends on how many test binaries and OS threads compete for cores. Measurements
# on the same tree (golang:1.27.5, 24-core host):
#
#   -p=default -cpu=default, 24 busy loops  -> 94.9-96.6%
#   -p=1 -cpu=1                             -> 94.9%
#   -p=1 -cpu=4, 24 busy loops              -> 99.1-100%
#
# So it is the pinned GOMAXPROCS that opens the retry windows; -p=1 removes the
# other packages' binaries from the contest so the result no longer depends on
# runner size. Both are required: keeping only -p=1 still leaves GOMAXPROCS at
# NumCPU, and keeping only -cpu=4 still lets other test binaries steal cores.
# Keep -cpu a single value: with a list such as -cpu=1,4, go test re-runs every
# test in the same process, and packages holding a global registry (reason) panic
# on the second pass.
if ! go test -cover ./... -count=1 -p=1 -cpu=4 >"$raw" 2>&1; then
  cat "$raw"
  echo "::error::go test -cover failed"
  exit 1
fi

failed=0
while read -r pkg pct; do
  want="${min[$pkg]:-}"
  if [[ -z "$want" ]]; then
    echo "note: $pkg has no coverage baseline (new package), currently ${pct}%"
    continue
  fi
  if ! awk -v a="$pct" -v b="$want" 'BEGIN { exit !(a + 0 >= b + 0) }'; then
    echo "::error::$pkg coverage ${pct}% is below baseline ${want}%"
    failed=1
  fi
done < <(grep 'coverage:' "$raw" |
  sed -E 's/^ok[[:space:]]+([^[:space:]]+)[[:space:]].*coverage: ([0-9.]+)%.*/\1 \2/')

if ((failed)); then
  echo "Coverage ratchet failed"
  exit 1
fi
echo "Coverage ratchet OK"
