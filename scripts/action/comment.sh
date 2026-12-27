#!/usr/bin/env bash
# GitHub Action step: create or update ONE pull request comment with the check report, found by
# its first line, the <!-- trikor-check --> marker. It never fails the job: on a fork (read-only
# token) or a refused write it leaves a notice or warning; the annotations and step summary stay.
# Inputs (env): INPUT_COMMENT, REPORT, GITHUB_REPOSITORY, PR_NUMBER, HEAD_REPO, HEAD_SHA, GH_TOKEN.
set -uo pipefail

marker='<!-- trikor-check -->'
max=65000 # GitHub's limit is 65536 characters

[ "${INPUT_COMMENT:-true}" = "true" ] || exit 0
if [ -z "${PR_NUMBER:-}" ]; then
  echo "trikor: not a pull request event; no comment (see the step summary)"
  exit 0
fi
if [ "${HEAD_REPO:-}" != "${GITHUB_REPOSITORY:-}" ]; then
  echo "::notice title=trikor check::pull request from a fork: the token is read-only, so no comment; see the annotations and the step summary"
  exit 0
fi

body="$(mktemp)"
{
  echo "$marker"
  if [ "$(wc -c < "$REPORT")" -gt "$max" ]; then
    head -c "$max" "$REPORT"
    printf '\n\n_… truncated: the full report is in the workflow run summary._\n'
  else
    cat "$REPORT"
  fi
  printf '\n<sub>trikor check for %s · this comment updates on every push</sub>\n' "${HEAD_SHA:0:7}"
} > "$body"

repo="$GITHUB_REPOSITORY"
id="$(gh api --paginate "repos/$repo/issues/$PR_NUMBER/comments" \
  --jq ".[] | select(.body | startswith(\"$marker\")) | .id" 2>/dev/null | head -n 1)"
if [ -n "$id" ]; then
  endpoint=(-X PATCH "repos/$repo/issues/comments/$id")
else
  endpoint=(-X POST "repos/$repo/issues/$PR_NUMBER/comments")
fi
if ! out="$(gh api "${endpoint[@]}" -F "body=@$body" 2>&1 >/dev/null)"; then
  echo "::warning title=trikor check::could not post the PR comment (the job needs permissions: pull-requests: write): ${out//$'\n'/ }"
fi
exit 0
