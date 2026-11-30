#!/bin/sh
# Create (or rotate) the coder release-signing key.
#
#   scripts/rotate-signing-key.sh
#
# 1. Generates a new ECDSA P-256 key pair in a private temporary folder.
# 2. Stores the private key as the CODER_SIGNING_KEY secret of the GitHub
#    repository (needs the gh CLI, logged in with admin rights on the repo).
# 3. Writes the public key into every place that verifies releases:
#      internal/update/signing.pub   (compiled into coder for -update)
#      install.sh                    (pinned key block)
#      install.ps1                   (pinned key, as raw X||Y)
# 4. Deletes the private key from disk. It exists only as the GitHub secret;
#    if it is ever exposed, run this script again and publish a new release.
#
# Commit the changed files afterwards. Releases published before a rotation
# keep verifying only with the old key, so tell users to reinstall.
set -eu

repo_root=$(cd "$(dirname "$0")/.." && pwd)
cd "$repo_root"

command -v openssl >/dev/null || { echo "openssl is required" >&2; exit 1; }
command -v gh >/dev/null || { echo "the gh CLI is required (https://cli.github.com)" >&2; exit 1; }

umask 077
work=$(mktemp -d)
cleanup() {
  # Overwrite before deleting; the key must not linger on disk.
  [ -f "$work/signing.pem" ] && dd if=/dev/urandom of="$work/signing.pem" bs=1 count=512 conv=notrunc 2>/dev/null || true
  rm -rf "$work"
}
trap cleanup EXIT INT TERM

openssl ecparam -name prime256v1 -genkey -noout -out "$work/signing.pem"
openssl ec -in "$work/signing.pem" -pubout -out "$work/signing.pub" 2>/dev/null

# Self-check before touching anything: sign and verify a test message.
printf 'coder' > "$work/msg"
openssl dgst -sha256 -sign "$work/signing.pem" -out "$work/msg.sig" "$work/msg"
openssl dgst -sha256 -verify "$work/signing.pub" -signature "$work/msg.sig" "$work/msg" >/dev/null

fail() { echo "error: $*" >&2; exit 1; }

# Update every pinned copy of the public key first, and check they agree,
# before storing the secret: a failure must not leave them out of step.
cp "$work/signing.pub" internal/update/signing.pub || fail "could not write internal/update/signing.pub"

# install.sh: replace the PEM between the markers (read from a file;
# awk -v cannot hold multi-line values portably).
awk -v keyfile="$work/signing.pub" '
  /^# BEGIN CODER PUBLIC KEY/ {
    print
    first = 1
    while ((getline line < keyfile) > 0) {
      if (first) { printf "CODER_PUBLIC_KEY='"'"'%s\n", line; first = 0 } else { printf "%s\n", line }
    }
    close(keyfile)
    skip = 1
    next
  }
  /^# END CODER PUBLIC KEY/ { print "'"'"'"; skip = 0 }
  !skip { print }
' install.sh > "$work/install.sh" || fail "could not update install.sh"
cat "$work/install.sh" > install.sh

# install.ps1: the raw public point X||Y (last 64 bytes of the DER key).
xy=$(openssl ec -pubin -in "$work/signing.pub" -outform DER 2>/dev/null | tail -c 64 | od -An -v -tx1 | tr -d ' \n')
[ ${#xy} -eq 128 ] || fail "unexpected public key format"
sed "s/^\\\$CoderPublicKeyXY = '[0-9a-f]*'/\$CoderPublicKeyXY = '$xy'/" install.ps1 > "$work/install.ps1" || fail "could not update install.ps1"
cat "$work/install.ps1" > install.ps1

# Cross-check all three.
sed -n "/^CODER_PUBLIC_KEY='/,/^-----END PUBLIC KEY-----/p" install.sh | sed "s/^CODER_PUBLIC_KEY='//" > "$work/from-sh.pub"
cmp -s "$work/from-sh.pub" "$work/signing.pub" || fail "install.sh does not hold the new key"
grep -q "^\\\$CoderPublicKeyXY = '$xy'" install.ps1 || fail "install.ps1 does not hold the new key"
cmp -s internal/update/signing.pub "$work/signing.pub" || fail "internal/update/signing.pub does not hold the new key"

gh secret set CODER_SIGNING_KEY < "$work/signing.pem" || fail "could not store the secret; the files were updated, so re-run this script"
echo "stored the private key as the CODER_SIGNING_KEY repository secret"

fp=$(openssl ec -pubin -in "$work/signing.pub" -outform DER 2>/dev/null | openssl dgst -sha256 | awk '{print $NF}')
echo "public key written (and cross-checked) in internal/update/signing.pub, install.sh and install.ps1"
echo "fingerprint (SHA-256 of the public key): $fp"
# README.md shows the fingerprint for people verifying by hand.
if grep -q '^[0-9a-f]\{64\}$' README.md; then
  sed "s/^[0-9a-f]\{64\}\$/$fp/" README.md > "$work/README.md" && cat "$work/README.md" > README.md
  echo "updated the fingerprint in README.md"
fi
echo "next: commit these files, then tag a release (git tag v0.1.0 && git push --tags)"
