package update

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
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
