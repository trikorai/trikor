#!/usr/bin/env bash
# GitHub Action step: put a trikor binary on the runner. Downloads the release that matches the
# action's own tag (or the version input), verifies checksums.txt's keyless cosign signature
# (trikor's release workflow, that exact tag), then the archive against checksums.txt.
# Inputs (env): INPUT_BINARY, INPUT_VERSION, INPUT_VERIFY_SIGNATURE, ACTION_REF, RUNNER_OS,
# RUNNER_ARCH, RUNNER_TEMP. TRIKOR_DOWNLOAD_BASE and TRIKOR_COSIGN_DOWNLOAD_BASE are test hooks.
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

verify="${INPUT_VERIFY_SIGNATURE:-true}"
[ "$verify" = true ] || [ "$verify" = false ] || fail "verify-signature must be true or false (got '$verify')"

# cosign pinned for runners that lack it; the SHA-256s are cosign v3.1.7's release checksums,
# cross-checked against each binary's Sigstore signature.
cosign_version=v3.1.7
cosign_sha256() {
  case "$1" in
    linux-amd64) echo 51c91de4d1a42872db0067b48518175e8cb08f6c1d53c21bdc8cb1c552f53afe ;;
    linux-arm64) echo c84ae4e7cf6e53144927a255cc74f160d737d916332d2e78eec681ec33b90977 ;;
    darwin-amd64) echo 95e7b4de8ede9874d7e3550e80ba792341490fa6ad33b8dd704dec9fa86943b6 ;;
    darwin-arm64) echo b631fe3891235e5359c0564b789b958862b36cb16ef476954caac7e57c150522 ;;
  esac
}

sha256() {
  if command -v sha256sum >/dev/null; then
    sha256sum "$1" | awk '{print $1}'
  else
    shasum -a 256 "$1" | awk '{print $1}'
  fi
}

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

verified="checksum verified; signature not verified (verify-signature: false)"
if [ "$verify" = true ]; then
  curl -fsSL --retry 3 -o "$dir/checksums.txt.sigstore.json" "$base/v$version/checksums.txt.sigstore.json" ||
    fail "download checksums.txt.sigstore.json from release v$version (needed to verify the signature)"
  cosign="$(command -v cosign || true)"
  if [ -n "${TRIKOR_COSIGN_DOWNLOAD_BASE:-}" ] || [ -z "$cosign" ]; then
    cbase="${TRIKOR_COSIGN_DOWNLOAD_BASE:-https://github.com/sigstore/cosign/releases/download}"
    cosign="$dir/cosign"
    curl -fsSL --retry 3 -o "$cosign" "$cbase/$cosign_version/cosign-$os-$arch" || fail "download cosign $cosign_version"
    [ "$(sha256 "$cosign")" = "$(cosign_sha256 "$os-$arch")" ] || fail "cosign checksum mismatch: refusing to use the downloaded cosign"
    chmod +x "$cosign"
  fi
  "$cosign" verify-blob "$dir/checksums.txt" --bundle "$dir/checksums.txt.sigstore.json" \
    --certificate-identity "https://github.com/trikorai/trikor/.github/workflows/release.yml@refs/tags/v$version" \
    --certificate-oidc-issuer https://token.actions.githubusercontent.com >/dev/null 2>&1 ||
    fail "signature verification failed for checksums.txt of release v$version: refusing to install"
  verified="checksum and signature verified"
fi

want="$(awk -v f="$archive" '$2 == f { print $1 }' "$dir/checksums.txt")"
[ -n "$want" ] || fail "$archive is not listed in checksums.txt"
got="$(sha256 "$dir/$archive")"
[ "$got" = "$want" ] || fail "checksum mismatch for $archive (want $want, got $got)"

tar -xzf "$dir/$archive" -C "$dir" trikor
chmod +x "$dir/trikor"
echo "$dir" >> "$GITHUB_PATH"
echo "bin=$dir/trikor" >> "$GITHUB_OUTPUT"
echo "trikor $version installed ($os/$arch, $verified)"
