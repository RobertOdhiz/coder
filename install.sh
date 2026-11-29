#!/bin/sh
# Install coder on Linux or macOS.
#
#   curl -fsSL https://raw.githubusercontent.com/RobertOdhiz/coder/main/install.sh | sh
#
# Environment:
#   CODER_INSTALL_DIR  where to put the binary (default: ~/.local/bin)
#   CODER_VERSION      release tag to install (default: latest)
#   CODER_DOWNLOAD_URL where the release files are (default: GitHub releases;
#                      set it to use a mirror)
set -eu

REPO="RobertOdhiz/coder"
INSTALL_DIR="${CODER_INSTALL_DIR:-$HOME/.local/bin}"
VERSION="${CODER_VERSION:-latest}"

say() { printf '%s\n' "$*"; }
die() { printf 'error: %s\n' "$*" >&2; exit 1; }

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

if command -v curl >/dev/null 2>&1; then
  fetch() { curl -fsSL "$1" -o "$2"; }
elif command -v wget >/dev/null 2>&1; then
  fetch() { wget -qO "$2" "$1"; }
else
  die "need curl or wget"
fi

if [ -n "${CODER_DOWNLOAD_URL:-}" ]; then
  base="${CODER_DOWNLOAD_URL%/}"
elif [ "$VERSION" = latest ]; then
  base="https://github.com/$REPO/releases/latest/download"
else
  base="https://github.com/$REPO/releases/download/$VERSION"
fi
archive="coder_${os}_${arch}.tar.gz"

tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

say "downloading $archive"
if ! fetch "$base/$archive" "$tmp/$archive" 2>/dev/null; then
  # No release published yet: build from source if Go is available.
  if command -v go >/dev/null 2>&1; then
    say "no release found, building from source with go install"
    GOBIN="$INSTALL_DIR" go install "github.com/$REPO/cmd/coder@latest"
    installed=1
  else
    die "no release found for $os/$arch and Go is not installed"
  fi
fi

if [ -z "${installed:-}" ]; then
  fetch "$base/checksums.txt" "$tmp/checksums.txt" || die "could not download checksums.txt"
  expected="$(grep " $archive\$" "$tmp/checksums.txt" | cut -d' ' -f1)"
  [ -n "$expected" ] || die "$archive missing from checksums.txt"
  if command -v sha256sum >/dev/null 2>&1; then
    actual="$(sha256sum "$tmp/$archive" | cut -d' ' -f1)"
  else
    actual="$(shasum -a 256 "$tmp/$archive" | cut -d' ' -f1)"
  fi
  [ "$expected" = "$actual" ] || die "checksum mismatch for $archive"

  tar -xzf "$tmp/$archive" -C "$tmp"
  mkdir -p "$INSTALL_DIR"
  install -m 0755 "$tmp/coder" "$INSTALL_DIR/coder"
fi

say "installed coder to $INSTALL_DIR/coder"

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
