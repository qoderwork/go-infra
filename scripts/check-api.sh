#!/usr/bin/env bash
# Fail when the working tree introduces a breaking change to the public API.
#
# The baseline is a git revision: the PR base sha, or the previous commit on
# push. apidiff compares exported declarations only, so additive changes
# (new functions, methods, packages) are compatible and pass the gate.
#
# Tool: go install golang.org/x/exp/cmd/apidiff@latest
# (note: golang.org/x/exp/apidiff is the library, not the command)
set -euo pipefail

BASE_REF="${1:-HEAD^}"
ALLOWLIST="${API_BREAK_ALLOWLIST:-scripts/api-break-allowlist.txt}"
MODULE="$(go list -m)"

# Resolve apidiff once and call it by absolute path. Relying on PATH breaks in
# two places: Git Bash on Windows does not resolve `apidiff` to apidiff.exe,
# and `(cd "$tmp/base" && apidiff ...)` runs in a subshell where an exported
# PATH from the parent would still be fine — but pinning the path removes the
# question entirely and gives a clearer error when the tool is missing.
APIDIFF=""
if command -v apidiff >/dev/null 2>&1; then
  APIDIFF="$(command -v apidiff)"
elif [[ -x "$(go env GOPATH)/bin/apidiff.exe" ]]; then
  APIDIFF="$(go env GOPATH)/bin/apidiff.exe"
elif [[ -x "$(go env GOPATH)/bin/apidiff" ]]; then
  APIDIFF="$(go env GOPATH)/bin/apidiff"
fi
if [[ -z "$APIDIFF" ]]; then
  echo "::error::apidiff not found. Install: go install golang.org/x/exp/cmd/apidiff@latest"
  exit 1
fi

tmp="$(mktemp -d)"
cleanup() {
  git worktree remove "$tmp/base" --force >/dev/null 2>&1 || true
  git worktree prune >/dev/null 2>&1 || true
  rm -rf "$tmp" >/dev/null 2>&1 || true
}
trap cleanup EXIT

git worktree add --detach "$tmp/base" "$BASE_REF" >/dev/null
(cd "$tmp/base" && "$APIDIFF" -m -w "$tmp/baseline.api" "$MODULE")

out="$("$APIDIFF" -m -incompatible "$tmp/baseline.api" "$MODULE" 2>&1 || true)"
if [[ -z "$out" ]]; then
  echo "Public API is compatible with $BASE_REF"
  exit 0
fi

# Load the allowlist: one symbol per line, "#" starts a comment.
# An entry is the exact apidiff line without the leading "- ", e.g.
#   ./queue.LockFree: removed
declare -A allowed=()
if [[ -f "$ALLOWLIST" ]]; then
  while IFS= read -r line; do
    line="${line%%#*}"
    line="$(printf '%s' "$line" | sed -e 's/^[[:space:]]*//' -e 's/[[:space:]]*$//')"
    [[ -z "$line" ]] && continue
    allowed["$line"]=1
  done <"$ALLOWLIST"
fi

unexpected=()
while IFS= read -r line; do
  [[ -z "$line" ]] && continue
  # Normalise "- ./queue.LockFree: removed" to "./queue.LockFree: removed".
  norm="$(printf '%s' "$line" | sed -e 's/^- //' -e 's/[[:space:]]*$//')"
  if [[ -z "${allowed[$norm]:-}" ]]; then
    unexpected+=("$line")
  fi
done <<<"$out"

if ((${#unexpected[@]} > 0)); then
  echo "Breaking API change(s) against $BASE_REF:"
  printf '%s\n' "${unexpected[@]}"
  echo
  echo "If this is intentional, add the exact apidiff line (without the leading"
  echo "'- ') to $ALLOWLIST with a reason, bump the minor version, and document"
  echo "the migration."
  exit 1
fi

if ((${#allowed[@]} == 0)); then
  echo "Public API matches the base revision."
  exit 0
fi

echo "Public API matches $BASE_REF except for ${#allowed[@]} allowlisted removal(s):"
for entry in "${!allowed[@]}"; do
  echo "  - $entry"
done | sort
