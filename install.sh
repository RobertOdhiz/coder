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

  # Colour, a progress bar and the banner only on a terminal: piped output
  # and CI logs stay plain. NO_COLOR=1 turns it off too.
  fancy=""
  if [ -t 1 ] && [ -z "${NO_COLOR:-}" ] && [ "${TERM:-dumb}" != dumb ]; then
    fancy=1
  fi
  if [ -n "$fancy" ]; then
    e=$(printf '\033')
    teal="$e[38;5;43m" green="$e[38;5;42m" red="$e[38;5;203m" dim="$e[2m" bold="$e[1m" off="$e[0m"
  else
    teal="" green="" red="" dim="" bold="" off=""
  fi
  pad=""
  [ -n "$fancy" ] && pad="  "
  say() { printf '%s%s\n' "$pad" "$*"; }
  ok() { printf '  %s✓%s %s\n' "$green" "$off" "$*"; }
  die() {
    [ -n "$fancy" ] && printf '\r\033[K\033[?25h' >&2
    printf '%serror:%s %s\n' "$red" "$off" "$*" >&2
    exit 1
  }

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
  fetcher=wget
  if command -v curl >/dev/null 2>&1; then
    fetcher=curl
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
  trap 'rm -rf "$tmp"; [ -n "$fancy" ] && printf "\033[?25h"' EXIT INT TERM

  if [ -n "$fancy" ]; then
    printf '\n  %s◆ coder%s %sinstaller%s\n\n' "$teal$bold" "$off" "$dim" "$off"
  fi

  # download URL FILE LABEL: with a live progress bar on a terminal.
  download() {
    if [ -z "$fancy" ] || [ "$fetcher" != curl ]; then
      say "downloading $3"
      fetch "$1" "$2"
      return
    fi
    # The size, for the percentage; unknown (0) if the lookup fails.
    heads=$(curl --proto '=https' --tlsv1.2 -fsSLI "$1" 2>/dev/null) || heads=""
    total=$(printf '%s\n' "$heads" | tr -d '\r' | awk 'tolower($1) == "content-length:" { n = $2 } END { print n + 0 }')
    fetch "$1" "$2" 2>"$tmp/fetch.err" &
    pid=$!
    printf '\033[?25l'
    frames='⠋⠙⠹⠸⠼⠴⠦⠧⠇⠏'
    i=0
    while kill -0 "$pid" 2>/dev/null; do
      bar "$(file_size "$2")" "$total" "$(printf '%s' "$frames" | cut -b$((i % 10 * 3 + 1))-$((i % 10 * 3 + 3)))" "$3"
      i=$((i + 1))
      sleep 0.1
    done
    if wait "$pid"; then
      printf '\r\033[K\033[?25h'
      ok "downloaded $3 $dim($(mb "$(file_size "$2")") MB)$off"
    else
      return 1
    fi
  }
  file_size() { if [ -f "$1" ]; then wc -c < "$1" | tr -d ' '; else echo 0; fi; }
  mb() { awk -v n="$1" 'BEGIN { printf "%.1f", n / 1048576 }'; }
  # bar DONE TOTAL SPINNER LABEL
  bar() {
    if [ "$2" -gt 0 ]; then
      width=28
      filled=$(( $1 * width / $2 ))
      [ "$filled" -gt "$width" ] && filled=$width
      full="" rest="" n=0
      while [ $n -lt "$filled" ]; do full="${full}█"; n=$((n + 1)); done
      while [ $n -lt "$width" ]; do rest="${rest}░"; n=$((n + 1)); done
      printf '\r  %s%s%s downloading %s  %s%s%s%s%s  %3d%%  %s%s / %s MB%s\033[K' \
        "$teal" "$3" "$off" "$4" "$teal" "$full" "$dim" "$rest" "$off" $(( $1 * 100 / $2 )) "$dim" "$(mb "$1")" "$(mb "$2")" "$off"
    else
      printf '\r  %s%s%s downloading %s  %s%s MB%s\033[K' "$teal" "$3" "$off" "$4" "$dim" "$(mb "$1")" "$off"
    fi
  }

  download "$base/$archive" "$tmp/$archive" "$archive" || die "could not download $archive (is there a release for $os/$arch?)"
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
  if [ -n "$fancy" ]; then
    ok "signature verified $dim(coder release key)$off"
    ok "checksum matches"
  else
    say "signature and checksum verified"
  fi

  # 3. Extract only the coder binary and install it.
  tar -xzf "$tmp/$archive" -C "$tmp" coder || die "coder binary missing from $archive"
  [ -f "$tmp/coder" ] && [ ! -L "$tmp/coder" ] || die "unexpected archive contents"
  mkdir -p "$INSTALL_DIR"
  install -m 0755 "$tmp/coder" "$INSTALL_DIR/coder.new"
  mv -f "$INSTALL_DIR/coder.new" "$INSTALL_DIR/coder"

  if [ -n "$fancy" ]; then
    ok "installed to $INSTALL_DIR/coder"
    banner
  else
    say "installed coder to $INSTALL_DIR/coder"
  fi
  say "${dim}update later with: coder -update (verified the same way)$off"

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

# banner prints the coder logo in a teal gradient, a line at a time.
banner() {
  version=$("$INSTALL_DIR/coder" -version 2>/dev/null | awk '{ print $2 }') || version=""
  case "$version" in [0-9]*) version="v$version" ;; esac
  printf '\n'
  n=0
  for line in \
    '   ██████  ██████  ██████  ███████ ██████ ' \
    '  ██      ██    ██ ██   ██ ██      ██   ██' \
    '  ██      ██    ██ ██   ██ █████   ██████ ' \
    '  ██      ██    ██ ██   ██ ██      ██   ██' \
    '   ██████  ██████  ██████  ███████ ██   ██'; do
    set -- 51 50 44 43 37
    shift $n
    printf '%s[38;5;%sm%s%s\n' "$e" "$1" "$line" "$off"
    n=$((n + 1))
    sleep 0.04
  done
  printf '\n  %scoder %s is installed.%s %sA local coding agent that checks its own work.%s\n\n' "$bold" "$version" "$off" "$dim" "$off"
  printf '  Start it in a project:  %scd your-project && coder%s\n\n' "$teal" "$off"
}

coder_install "$@"
