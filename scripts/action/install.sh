#!/usr/bin/env bash
# GitHub Action step: put a trikor binary on the runner. Downloads the release that matches the
# action's own tag (or the version input) and verifies it against the release's checksums.txt.
# Inputs (env): INPUT_BINARY, INPUT_VERSION, ACTION_REF, RUNNER_OS, RUNNER_ARCH, RUNNER_TEMP.
set -euo pipefail

fail() { echo "::error title=trikor action::$*"; exit 1; }

if [ -n "${INPUT_BINARY:-}" ]; then
  [ -f "$INPUT_BINARY" ] && [ -x "$INPUT_BINARY" ] || fail "binary: $INPUT_BINARY is not an executable file"
  echo "bin=$INPUT_BINARY" >> "$GITHUB_OUTPUT"
  exit 0
fi

case "${RUNNER_OS:-}" in
  Linux) os=linux ;;
  macOS) os=darwin ;;
  *) fail "this action supports Linux and macOS runners (got ${RUNNER_OS:-unknown})" ;;
esac
case "${RUNNER_ARCH:-}" in
  X64) arch=amd64 ;;
  ARM64) arch=arm64 ;;
  *) fail "unsupported runner architecture ${RUNNER_ARCH:-unknown}" ;;
esac

semver='^[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.]+)?$'
version="${INPUT_VERSION:-}"
if [ -z "$version" ]; then
  ref="${ACTION_REF:-}"
  [[ "${ref#v}" =~ $semver ]] || fail "pin the action to a release tag (uses: trikorai/trikor@v0.3.0) or set the version input (ref is '${ref}')"
  version="$ref"
fi
version="${version#v}"
[[ "$version" =~ $semver ]] || fail "version '$version' is not a release version (like 0.3.0)"

base="${TRIKOR_DOWNLOAD_BASE:-https://github.com/trikorai/trikor/releases/download}"
archive="trikor_${version}_${os}_${arch}.tar.gz"
dir="$(mktemp -d "${RUNNER_TEMP:-/tmp}/trikor.XXXXXX")"
curl -fsSL --retry 3 -o "$dir/$archive" "$base/v$version/$archive" || fail "download $archive from release v$version"
curl -fsSL --retry 3 -o "$dir/checksums.txt" "$base/v$version/checksums.txt" || fail "download checksums.txt from release v$version"

want="$(awk -v f="$archive" '$2 == f { print $1 }' "$dir/checksums.txt")"
[ -n "$want" ] || fail "$archive is not listed in checksums.txt"
if command -v sha256sum >/dev/null; then
  got="$(sha256sum "$dir/$archive" | awk '{print $1}')"
else
  got="$(shasum -a 256 "$dir/$archive" | awk '{print $1}')"
fi
[ "$got" = "$want" ] || fail "checksum mismatch for $archive (want $want, got $got)"

tar -xzf "$dir/$archive" -C "$dir" trikor
chmod +x "$dir/trikor"
echo "$dir" >> "$GITHUB_PATH"
echo "bin=$dir/trikor" >> "$GITHUB_OUTPUT"
echo "trikor $version installed ($os/$arch, checksum verified)"
