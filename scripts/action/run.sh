#!/usr/bin/env bash
# GitHub Action step: run `trikor check`, write the Markdown report and step summary, and emit
# file annotations. It never fails the step itself: the exit code goes to the exit-code output so
# the comment step runs first, and the action's last step exits with it.
# Inputs (env): TRIKOR_BIN, INPUT_PATHS, INPUT_BASE, INPUT_BEFORE, INPUT_FAIL_ON, INPUT_CONFIG,
# GITHUB_BASE_REF.
set -uo pipefail

report="${RUNNER_TEMP:-/tmp}/trikor-check.md"
echo "report=$report" >> "$GITHUB_OUTPUT"

finish() { # finish <exit code>
  cat "$report" >> "$GITHUB_STEP_SUMMARY"
  echo "exit-code=$1" >> "$GITHUB_OUTPUT"
  exit 0
}

refuse() { # input problems: report them like a check that could not run
  printf '## ⚠️ trikor check could not run\n\n%s\n' "$*" > "$report"
  echo "::error title=trikor check::$*"
  finish 2
}

base="${INPUT_BASE:-}"
before="${INPUT_BEFORE:-}"
[ -n "$base" ] && [ -n "$before" ] && refuse "set base or before, not both"
if [ -z "$base" ] && [ -z "$before" ] && [ -n "${GITHUB_BASE_REF:-}" ]; then
  base="origin/$GITHUB_BASE_REF"
fi

args=(check)
for v in "$base" "$before" "${INPUT_FAIL_ON:-}" "${INPUT_CONFIG:-}"; do
  case "$v" in -*) refuse "input '$v' must not start with '-'" ;; esac
done
paths=()
while IFS= read -r p; do
  p="${p#"${p%%[![:space:]]*}"}"; p="${p%"${p##*[![:space:]]}"}" # trim
  [ -z "$p" ] && continue
  case "$p" in -*) refuse "path '$p' must not start with '-'" ;; esac
  paths+=("$p")
done <<< "${INPUT_PATHS:-.}"
[ ${#paths[@]} -eq 0 ] && paths=(.)

if [ -n "$base" ]; then
  # check --base needs the merge base: unshallow a depth-1 checkout and fetch the base branch.
  if [ "$(git rev-parse --is-shallow-repository 2>/dev/null)" = "true" ]; then
    git fetch --quiet --no-tags --unshallow origin || true
  fi
  if ! git rev-parse --verify --quiet "$base^{commit}" >/dev/null && [[ "$base" == origin/* ]]; then
    git fetch --quiet --no-tags origin "+refs/heads/${base#origin/}:refs/remotes/$base" 2>/dev/null || true
  fi
  git rev-parse --verify --quiet "$base^{commit}" >/dev/null || refuse "base ref $base not found (use actions/checkout with fetch-depth: 0)"
  args+=(--base "$base")
fi
[ -n "$before" ] && args+=(--before "$before")
[ -n "${INPUT_FAIL_ON:-}" ] && args+=(--fail-on "$INPUT_FAIL_ON")
[ -n "${INPUT_CONFIG:-}" ] && args+=(--config "$INPUT_CONFIG")

errfile="$(mktemp)"
"$TRIKOR_BIN" "${args[@]}" -o md -- "${paths[@]}" > "$report" 2> "$errfile"
code=$?
if [ "$code" -eq 2 ]; then
  { printf '## ⚠️ trikor check could not run\n\n~~~\n'; tail -n 20 "$errfile"; printf '~~~\n'; } > "$report"
  cat "$errfile" >&2
  finish 2
fi
# Annotations on the changed lines (and the plain report in the log).
"$TRIKOR_BIN" "${args[@]}" -o github -- "${paths[@]}" 2>/dev/null
finish "$code"
