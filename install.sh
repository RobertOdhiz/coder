#!/bin/sh
# Install coder on Linux or macOS.
#
#   curl -fsSL https://raw.githubusercontent.com/RobertOdhiz/coder/main/install.sh | sh
#
# Every release's checksums.txt is signed with the coder release key, whose
# public half is pinned below. This script installs nothing unless the
# signature verifies AND the archive matches its signed checksum, so an
# altered download, mirror or release is refused.
#
# Environment:
#   CODER_INSTALL_DIR   where to put the binary (default: ~/.local/bin)
#   CODER_VERSION       release tag to install, e.g. v0.2.0 (default: latest)
#   CODER_DOWNLOAD_URL  https:// mirror holding the release files (they are
#                       verified against the pinned key all the same)
#
# The whole script is a function called on the last line, so a download
# cut off part-way runs nothing.

set -eu

# BEGIN CODER PUBLIC KEY (do not edit by hand; see scripts/rotate-signing-key.sh)
CODER_PUBLIC_KEY='-----BEGIN PUBLIC KEY-----
MFkwEwYHKoZIzj0CAQYIKoZIzj0DAQcDQgAE+Ue2X1fdXse4/Bp+tmgn0mXGH5iA
cUKZOVC1RyG22NNvjXFDQGiebX0WRW0Ixp5KFfQgPQ1L9vV8MQizqbhgPA==
-----END PUBLIC KEY-----
'
# END CODER PUBLIC KEY

coder_install() {
  REPO="RobertOdhiz/coder"
  INSTALL_DIR="${CODER_INSTALL_DIR:-$HOME/.local/bin}"
  VERSION="${CODER_VERSION:-latest}"

  say() { printf '%s\n' "$*"; }
  die() { printf 'error: %s\n' "$*" >&2; exit 1; }

  case "$VERSION" in
    latest) ;;
    v[0-9]*.[0-9]*.[0-9]*) case "$VERSION" in *[!0-9A-Za-z.-]*) die "invalid CODER_VERSION: $VERSION" ;; esac ;;
    *) die "invalid CODER_VERSION: $VERSION (expected e.g. v0.2.0)" ;;
  esac

  case "$(uname -s)" in
    Linux) os=linux ;;
    Darwin) os=darwin ;;
    *) die "unsupported OS $(uname -s); on Windows use install.ps1" ;;
  esac
  case "$(uname -m)" in
    x86_64 | amd64) arch=amd64 ;;
    arm64 | aarch64) arch=arm64 ;;
    *) die "unsupported CPU $(uname -m)" ;;
  esac

  command -v openssl >/dev/null 2>&1 || die "openssl is needed to verify the download's signature"

  # HTTPS only, TLS 1.2 or newer, also across redirects.
  if command -v curl >/dev/null 2>&1; then
    fetch() { curl --proto '=https' --tlsv1.2 -fsSL --retry 2 "$1" -o "$2"; }
  elif command -v wget >/dev/null 2>&1; then
    fetch() { wget --https-only --secure-protocol=TLSv1_2 -qO "$2" "$1"; }
  else
    die "need curl or wget"
  fi

  if [ -n "${CODER_DOWNLOAD_URL:-}" ]; then
    case "$CODER_DOWNLOAD_URL" in
      https://*) base="${CODER_DOWNLOAD_URL%/}" ;;
      *) die "CODER_DOWNLOAD_URL must be an https:// URL" ;;
    esac
  elif [ "$VERSION" = latest ]; then
    base="https://github.com/$REPO/releases/latest/download"
  else
    base="https://github.com/$REPO/releases/download/$VERSION"
  fi
  archive="coder_${os}_${arch}.tar.gz"

  tmp="$(mktemp -d)"
  trap 'rm -rf "$tmp"' EXIT INT TERM

  say "downloading $archive"
  fetch "$base/$archive" "$tmp/$archive" || die "could not download $archive (is there a release for $os/$arch?)"
  fetch "$base/checksums.txt" "$tmp/checksums.txt" || die "could not download checksums.txt"
  fetch "$base/checksums.txt.sig" "$tmp/checksums.txt.sig" || die "could not download checksums.txt.sig; refusing to install an unsigned release"

  # 1. The checksums must be signed by the coder release key.
  printf '%s\n' "$CODER_PUBLIC_KEY" > "$tmp/coder.pub"
  if ! openssl dgst -sha256 -verify "$tmp/coder.pub" -signature "$tmp/checksums.txt.sig" "$tmp/checksums.txt" >/dev/null 2>&1; then
    die "signature verification FAILED: checksums.txt was not signed by the coder release key. Nothing was installed."
  fi

  # 2. The archive must match its signed checksum.
  expected="$(awk -v f="$archive" '$2 == f || $2 == "*"f { print $1; exit }' "$tmp/checksums.txt")"
  case "$expected" in
    [0-9a-f]*) [ "${#expected}" -eq 64 ] || die "malformed checksum for $archive" ;;
    *) die "$archive is not listed in the signed checksums" ;;
  esac
  if command -v sha256sum >/dev/null 2>&1; then
    actual="$(sha256sum "$tmp/$archive" | cut -d' ' -f1)"
  else
    actual="$(shasum -a 256 "$tmp/$archive" | cut -d' ' -f1)"
  fi
  [ "$expected" = "$actual" ] || die "checksum mismatch for $archive: the download was altered or corrupted. Nothing was installed."
  say "signature and checksum verified"

  # 3. Extract only the coder binary and install it.
  tar -xzf "$tmp/$archive" -C "$tmp" coder || die "coder binary missing from $archive"
  [ -f "$tmp/coder" ] && [ ! -L "$tmp/coder" ] || die "unexpected archive contents"
  mkdir -p "$INSTALL_DIR"
  install -m 0755 "$tmp/coder" "$INSTALL_DIR/coder.new"
  mv -f "$INSTALL_DIR/coder.new" "$INSTALL_DIR/coder"

  say "installed coder to $INSTALL_DIR/coder"
  say "update later with: coder -update (verified the same way)"

  case ":$PATH:" in
    *":$INSTALL_DIR:"*) ;;
    *) say ""
       say "$INSTALL_DIR is not on your PATH. Add this to your shell profile:"
       say "  export PATH=\"$INSTALL_DIR:\$PATH\"" ;;
  esac

  if ! command -v ollama >/dev/null 2>&1; then
    say ""
    say "coder needs Ollama to run models locally: https://ollama.com/download"
    say "then pull a model, for example: ollama pull qwen2.5-coder:7b"
  fi
}

coder_install "$@"
