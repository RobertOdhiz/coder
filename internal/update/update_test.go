package update

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func tarGz(t *testing.T, files map[string]string) []byte {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, body := range files {
		tw.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Size: int64(len(body)), Typeflag: tar.TypeReg})
		tw.Write([]byte(body))
	}
	tw.Close()
	gz.Close()
	return buf.Bytes()
}

func sign(t *testing.T, k *ecdsa.PrivateKey, data []byte) []byte {
	sum := sha256.Sum256(data)
	sig, err := ecdsa.SignASN1(rand.Reader, k, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	return sig
}

func TestVerifyRejectsTampering(t *testing.T) {
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	other, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	archive := tarGz(t, map[string]string{"coder": "binary", "README.md": "x"})
	h := sha256.Sum256(archive)
	sums := []byte(hex.EncodeToString(h[:]) + "  coder_linux_amd64.tar.gz\n")
	sig := sign(t, key, sums)

	if err := Verify(&key.PublicKey, sums, sig, "coder_linux_amd64.tar.gz", archive); err != nil {
		t.Fatalf("valid release rejected: %v", err)
	}
	cases := map[string]error{
		"tampered archive":   Verify(&key.PublicKey, sums, sig, "coder_linux_amd64.tar.gz", append(append([]byte{}, archive...), 0)),
		"tampered checksums": Verify(&key.PublicKey, bytes.Replace(sums, []byte("linux"), []byte("LINUX"), 1), sig, "coder_linux_amd64.tar.gz", archive),
		"wrong key":          Verify(&other.PublicKey, sums, sig, "coder_linux_amd64.tar.gz", archive),
		"forged signature":   Verify(&key.PublicKey, sums, sign(t, other, sums), "coder_linux_amd64.tar.gz", archive),
		"unlisted archive":   Verify(&key.PublicKey, sums, sig, "coder_darwin_arm64.tar.gz", archive),
	}
	for name, err := range cases {
		if err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

func TestPinnedKeyParses(t *testing.T) {
	pub, err := PublicKey()
	if err != nil {
		t.Fatal(err)
	}
	if len(Fingerprint(pub)) != 64 {
		t.Fatal("fingerprint")
	}
}

func TestExtractOnlyTheBinary(t *testing.T) {
	archive := tarGz(t, map[string]string{"../evil": "x", "coder": "the-binary", "README.md": "r"})
	b, err := Extract("coder_linux_amd64.tar.gz", archive)
	if err != nil || string(b) != "the-binary" {
		t.Fatalf("extract = %q %v", b, err)
	}
	if _, err := Extract("coder_linux_amd64.tar.gz", tarGz(t, map[string]string{"other": "x"})); err == nil {
		t.Fatal("missing binary should fail")
	}
}

func TestReplaceIsAtomic(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "coder")
	os.WriteFile(p, []byte("old"), 0o755)
	if err := Replace(p, []byte("new")); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(p); string(b) != "new" {
		t.Fatalf("binary = %q", b)
	}
	if ents, _ := os.ReadDir(dir); len(ents) > 2 { // .old may remain on Windows
		t.Fatalf("leftover temp files: %v", ents)
	}
}

func TestRunRefusesDevBuilds(t *testing.T) {
	if err := Run(t.Context(), "dev", func(string) {}); err == nil {
		t.Fatal("a dev build must not self-update")
	}
}

func TestExtractFromZip(t *testing.T) {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, body := range map[string]string{"README.md": "r", "coder.exe": "win-binary"} {
		f, _ := zw.Create(name)
		f.Write([]byte(body))
	}
	zw.Close()
	b, err := Extract("coder_windows_amd64.zip", buf.Bytes())
	if err != nil || string(b) != "win-binary" {
		t.Fatalf("extract = %q %v", b, err)
	}
}

// withServers points the release lookups at a test server.
func withServers(t *testing.T, h http.HandlerFunc) {
	t.Helper()
	srv := httptest.NewTLSServer(h)
	t.Cleanup(srv.Close)
	oldClient, oldPage, oldAPI := client, latestPage, latestAPI
	t.Cleanup(func() { client, latestPage, latestAPI = oldClient, oldPage, oldAPI })
	client = srv.Client()
	latestPage, latestAPI = srv.URL+"/RobertOdhiz/coder/releases/latest", srv.URL+"/api/latest"
}

func TestLatestUsesReleaseRedirect(t *testing.T) {
	apiCalls := 0
	withServers(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/latest" {
			apiCalls++
		}
		http.Redirect(w, r, "https://github.com/RobertOdhiz/coder/releases/tag/v0.3.1", http.StatusFound)
	})
	tag, err := Latest(context.Background())
	if err != nil || tag != "v0.3.1" || apiCalls != 0 {
		t.Fatalf("tag %q err %v api calls %d", tag, err, apiCalls)
	}
}

func TestLatestFallsBackToAPI(t *testing.T) {
	withServers(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/latest" {
			fmt.Fprint(w, `{"tag_name":"v0.3.2"}`)
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	})
	if tag, err := Latest(context.Background()); err != nil || tag != "v0.3.2" {
		t.Fatalf("tag %q err %v", tag, err)
	}
}

func TestLatestNoReleaseAndRateLimit(t *testing.T) {
	withServers(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://github.com/RobertOdhiz/coder/releases", http.StatusFound)
	})
	if _, err := Latest(context.Background()); !errors.Is(err, errNoRelease) {
		t.Fatalf("got %v", err)
	}
	withServers(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/latest" {
			w.Header().Set("X-RateLimit-Remaining", "0")
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.WriteHeader(http.StatusBadGateway)
	})
	if _, err := Latest(context.Background()); err == nil || !strings.Contains(err.Error(), "rate limit") {
		t.Fatalf("got %v", err)
	}
}
