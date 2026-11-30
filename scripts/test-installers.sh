#!/bin/sh
# Tests install.sh against fake releases served over HTTPS: a correctly
# signed one must install; tampered archives, tampered checksums, forged
# or missing signatures, plain-HTTP mirrors and malformed versions must be
# refused with nothing installed. Uses a throwaway key, never the real one.
#
#   scripts/test-installers.sh
set -eu

root=$(cd "$(dirname "$0")/.." && pwd)
w=$(mktemp -d)
srv=""
cleanup() { [ -n "$srv" ] && kill "$srv" 2>/dev/null; rm -rf "$w"; }
trap cleanup EXIT INT TERM
cd "$w"

sha() { if command -v sha256sum >/dev/null; then sha256sum "$@"; else shasum -a 256 "$@"; fi; }

openssl ecparam -name prime256v1 -genkey -noout -out key.pem
openssl ec -in key.pem -pubout -out key.pub 2>/dev/null
openssl ecparam -name prime256v1 -genkey -noout -out other.pem

# A copy of install.sh pinned to the throwaway key.
awk -v keyfile="key.pub" '
  /^# BEGIN CODER PUBLIC KEY/ {
    print; first = 1
    while ((getline line < keyfile) > 0) {
      if (first) { printf "CODER_PUBLIC_KEY='"'"'%s\n", line; first = 0 } else { printf "%s\n", line }
    }
    skip = 1; next
  }
  /^# END CODER PUBLIC KEY/ { print "'"'"'"; skip = 0 }
  !skip { print }
' "$root/install.sh" > install.sh

case "$(uname -s)" in Linux) os=linux ;; Darwin) os=darwin ;; esac
case "$(uname -m)" in x86_64 | amd64) arch=amd64 ;; *) arch=arm64 ;; esac
archive="coder_${os}_${arch}.tar.gz"

mkdir -p pkg rel/good
printf '#!/bin/sh\necho coder-test-binary\n' > pkg/coder && chmod +x pkg/coder
tar -czf "rel/good/$archive" -C pkg coder
(cd rel/good && sha "$archive" > checksums.txt && openssl dgst -sha256 -sign ../../key.pem -out checksums.txt.sig checksums.txt)

for v in tampered-archive tampered-checksums forged-signature no-signature; do cp -R rel/good "rel/$v"; done
printf 'x' >> "rel/tampered-archive/$archive"
# Flip the first hex digit (to a different one, whatever it was).
awk 'NR == 1 { c = substr($0, 1, 1); $0 = (c == "0" ? "1" : "0") substr($0, 2) } { print }' rel/good/checksums.txt > rel/tampered-checksums/checksums.txt
cmp -s rel/good/checksums.txt rel/tampered-checksums/checksums.txt && { echo "test setup: checksums were not changed" >&2; exit 1; }
openssl dgst -sha256 -sign other.pem -out rel/forged-signature/checksums.txt.sig rel/forged-signature/checksums.txt
rm rel/no-signature/checksums.txt.sig

openssl req -x509 -newkey rsa:2048 -nodes -keyout tls.key -out tls.crt -days 1 -subj "/CN=localhost" \
  -addext "subjectAltName=DNS:localhost,IP:127.0.0.1" 2>/dev/null
cat > serve.py <<'EOF'
import http.server, ssl, sys, os
ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
ctx.load_cert_chain(sys.argv[2], sys.argv[3])  # before chdir: relative paths
os.chdir(sys.argv[1])
s = http.server.ThreadingHTTPServer(("127.0.0.1", int(sys.argv[4])), http.server.SimpleHTTPRequestHandler)
s.socket = ctx.wrap_socket(s.socket, server_side=True)
s.serve_forever()
EOF
port=18443
python3 serve.py rel tls.crt tls.key $port 2>/dev/null &
srv=$!
i=0
until curl -fs --cacert tls.crt "https://localhost:$port/good/checksums.txt" >/dev/null; do
  i=$((i + 1)); [ $i -lt 50 ] || { echo "server did not start" >&2; exit 1; }; sleep 0.2
done

failures=0
check() { # name, expected (ok|refused), extra env...
  name=$1 want=$2; shift 2
  rm -rf inst
  if env CURL_CA_BUNDLE="$w/tls.crt" CODER_INSTALL_DIR="$w/inst" "$@" sh install.sh >log 2>&1; then got=ok; else got=refused; fi
  if [ "$got" = ok ] && [ "$(inst/coder 2>/dev/null)" != coder-test-binary ]; then got=broken; fi
  if [ "$got" = refused ] && [ -e inst/coder ]; then got="refused-but-installed"; fi
  if [ "$got" = "$want" ]; then
    printf 'ok    %-20s %s\n' "$name" "$want"
  else
    printf 'FAIL  %-20s want %s, got %s\n' "$name" "$want" "$got"; sed 's/^/      /' log
    failures=$((failures + 1))
  fi
}

base="https://localhost:$port"
check good ok CODER_DOWNLOAD_URL="$base/good"
check tampered-archive refused CODER_DOWNLOAD_URL="$base/tampered-archive"
check tampered-checksums refused CODER_DOWNLOAD_URL="$base/tampered-checksums"
check forged-signature refused CODER_DOWNLOAD_URL="$base/forged-signature"
check no-signature refused CODER_DOWNLOAD_URL="$base/no-signature"
check http-mirror refused CODER_DOWNLOAD_URL="http://localhost:$port/good"
check bad-version refused CODER_VERSION='v1;touch pwned'
[ ! -e pwned ] || { echo "FAIL  version injection ran a command"; failures=$((failures + 1)); }

[ $failures -eq 0 ] || { echo "$failures installer check(s) failed"; exit 1; }
echo "all installer checks passed"
