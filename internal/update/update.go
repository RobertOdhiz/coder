// Package update verifies and installs coder releases. Every release's
// checksums.txt is signed with the project's ECDSA P-256 key; the public
// key is compiled into coder (and pinned in install.sh / install.ps1), so
// a release whose files or checksums were altered is rejected before
// anything is installed.
package update

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ecdsa"
	"crypto/sha256"
	"crypto/x509"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"
)

// Repo is where releases are published.
const Repo = "RobertOdhiz/coder"

//go:embed signing.pub
var publicKeyPEM []byte

var errNotFound = errors.New("not found")

// Size limits for downloads, against oversized or malicious responses.
const (
	maxArchive = 100 << 20
	maxSmall   = 1 << 20
	maxBinary  = 200 << 20
)

// PublicKey returns the pinned release-signing key.
func PublicKey() (*ecdsa.PublicKey, error) { return parseKey(publicKeyPEM) }

func parseKey(p []byte) (*ecdsa.PublicKey, error) {
	block, _ := pem.Decode(p)
	if block == nil {
		return nil, errors.New("no PEM public key")
	}
	k, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return nil, err
	}
	ec, ok := k.(*ecdsa.PublicKey)
	if !ok {
		return nil, errors.New("signing key is not ECDSA")
	}
	return ec, nil
}

// Fingerprint is the SHA-256 of the public key (DER), for display.
func Fingerprint(pub *ecdsa.PublicKey) string {
	der, _ := x509.MarshalPKIXPublicKey(pub)
	sum := sha256.Sum256(der)
	return hex.EncodeToString(sum[:])
}

// VerifySignature checks an ASN.1 ECDSA signature over SHA-256(data), as
// produced by `openssl dgst -sha256 -sign`.
func VerifySignature(pub *ecdsa.PublicKey, data, sig []byte) error {
	sum := sha256.Sum256(data)
	if !ecdsa.VerifyASN1(pub, sum[:], sig) {
		return errors.New("signature verification failed: the release checksums were not signed by the coder release key")
	}
	return nil
}

var reSumLine = regexp.MustCompile(`^([0-9a-f]{64})\s+\*?(\S+)$`)

// Checksum finds name's SHA-256 in a checksums.txt.
func Checksum(sums []byte, name string) (string, error) {
	for _, l := range strings.Split(string(sums), "\n") {
		if m := reSumLine.FindStringSubmatch(strings.TrimSpace(l)); m != nil && m[2] == name {
			return m[1], nil
		}
	}
	return "", fmt.Errorf("%s is not listed in checksums.txt", name)
}

// Verify checks that sums is signed by pub and that archive matches its
// listed checksum. Nothing should be installed unless it returns nil.
func Verify(pub *ecdsa.PublicKey, sums, sig []byte, name string, archive []byte) error {
	if err := VerifySignature(pub, sums, sig); err != nil {
		return err
	}
	want, err := Checksum(sums, name)
	if err != nil {
		return err
	}
	got := sha256.Sum256(archive)
	if hex.EncodeToString(got[:]) != want {
		return fmt.Errorf("checksum mismatch for %s: the download was altered or corrupted", name)
	}
	return nil
}

// ArchiveName is the release archive for this platform.
func ArchiveName() string {
	ext := ".tar.gz"
	if runtime.GOOS == "windows" {
		ext = ".zip"
	}
	return fmt.Sprintf("coder_%s_%s%s", runtime.GOOS, runtime.GOARCH, ext)
}

// binaryName is the executable inside an archive: Windows releases are
// zips holding coder.exe, the others tarballs holding coder.
func binaryName(archive string) string {
	if strings.HasSuffix(archive, ".zip") {
		return "coder.exe"
	}
	return "coder"
}

// Extract returns the coder binary from a release archive. Only that one
// top-level entry is read; nothing else in the archive is touched.
func Extract(name string, archive []byte) ([]byte, error) {
	want := binaryName(name)
	if strings.HasSuffix(name, ".zip") {
		zr, err := zip.NewReader(bytes.NewReader(archive), int64(len(archive)))
		if err != nil {
			return nil, err
		}
		for _, f := range zr.File {
			if f.Name == want {
				rc, err := f.Open()
				if err != nil {
					return nil, err
				}
				defer rc.Close()
				return readCapped(rc, maxBinary)
			}
		}
		return nil, fmt.Errorf("%s not found in %s", want, name)
	}
	gz, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		return nil, err
	}
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return nil, fmt.Errorf("%s not found in %s", want, name)
		}
		if err != nil {
			return nil, err
		}
		if h.Name == want && h.Typeflag == tar.TypeReg {
			return readCapped(tr, maxBinary)
		}
	}
}

func readCapped(r io.Reader, max int64) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > max {
		return nil, errors.New("download is larger than allowed")
	}
	return b, nil
}

// client only follows HTTPS redirects and has timeouts.
var client = &http.Client{
	Timeout: 5 * time.Minute,
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if req.URL.Scheme != "https" {
			return errors.New("refusing a non-HTTPS redirect")
		}
		if len(via) > 5 {
			return errors.New("too many redirects")
		}
		return nil
	},
}

func get(ctx context.Context, url string, max int64) ([]byte, error) {
	if !strings.HasPrefix(url, "https://") {
		return nil, errors.New("refusing a non-HTTPS download")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "coder-updater")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, errNotFound
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s: %s", url, resp.Status)
	}
	return readCapped(resp.Body, max)
}

var reTag = regexp.MustCompile(`^v\d+\.\d+\.\d+(-[0-9A-Za-z.]+)?$`)

// Where the newest release is looked up. The release page redirect is
// tried first: unlike the API it has no 60-requests-an-hour limit for
// unauthenticated callers, which shared networks use up quickly.
var (
	latestPage = "https://github.com/" + Repo + "/releases/latest"
	latestAPI  = "https://api.github.com/repos/" + Repo + "/releases/latest"
)

// Latest returns the newest release tag.
func Latest(ctx context.Context) (string, error) {
	tag, err := latestFromRedirect(ctx)
	if err == nil || errors.Is(err, errNoRelease) {
		return tag, err
	}
	tag, apiErr := latestFromAPI(ctx)
	if apiErr != nil {
		return "", fmt.Errorf("%v (and via the API: %v)", err, apiErr)
	}
	return tag, nil
}

var errNoRelease = errors.New("no release has been published yet")

// latestFromRedirect reads the tag from where github.com/…/releases/latest
// redirects: …/releases/tag/vX.Y.Z.
func latestFromRedirect(ctx context.Context) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, latestPage, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "coder-updater")
	noFollow := *client
	noFollow.Timeout = 30 * time.Second
	noFollow.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := noFollow.Do(req)
	if err != nil {
		return "", err
	}
	resp.Body.Close()
	if resp.StatusCode < 300 || resp.StatusCode > 399 {
		return "", fmt.Errorf("%s: %s", latestPage, resp.Status)
	}
	loc, err := resp.Location()
	if err != nil {
		return "", err
	}
	if loc.Scheme != "https" {
		return "", errors.New("refusing a non-HTTPS redirect")
	}
	dir, tag := path.Split(strings.TrimSuffix(loc.Path, "/"))
	if !strings.HasSuffix(dir, "/releases/tag/") {
		return "", errNoRelease // GitHub sends repos without releases to …/releases
	}
	if !reTag.MatchString(tag) {
		return "", fmt.Errorf("unexpected release tag %q", tag)
	}
	return tag, nil
}

// latestFromAPI asks the GitHub API, with GITHUB_TOKEN or GH_TOKEN if set
// (which raises the rate limit).
func latestFromAPI(ctx context.Context) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, latestAPI, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "coder-updater")
	req.Header.Set("Accept", "application/vnd.github+json")
	for _, env := range []string{"GITHUB_TOKEN", "GH_TOKEN"} {
		if t := os.Getenv(env); t != "" {
			req.Header.Set("Authorization", "Bearer "+t)
			break
		}
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return "", errNoRelease
	case (resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTooManyRequests) && resp.Header.Get("X-RateLimit-Remaining") == "0":
		return "", errors.New("GitHub's API rate limit for this network is used up; try again within the hour, or set GITHUB_TOKEN")
	case resp.StatusCode != http.StatusOK:
		return "", fmt.Errorf("%s: %s", latestAPI, resp.Status)
	}
	b, err := readCapped(resp.Body, maxSmall)
	if err != nil {
		return "", err
	}
	var r struct {
		Tag string `json:"tag_name"`
	}
	if err := json.Unmarshal(b, &r); err != nil {
		return "", err
	}
	if !reTag.MatchString(r.Tag) {
		return "", fmt.Errorf("unexpected release tag %q", r.Tag)
	}
	return r.Tag, nil
}

// Run updates the running coder to the latest release, verifying the
// signature and checksum first. current is the running version.
func Run(ctx context.Context, current string, log func(string)) error {
	if current == "dev" || current == "" {
		return errors.New("this is a development build; update it with git pull and go build")
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if real, err := filepath.EvalSymlinks(exe); err == nil && real != exe {
		return fmt.Errorf("%s is a link to %s; update the file it points to instead", exe, real)
	}
	tag, err := Latest(ctx)
	if err != nil {
		return fmt.Errorf("checking for updates: %w", err)
	}
	if strings.TrimPrefix(tag, "v") == strings.TrimPrefix(current, "v") {
		log("coder " + current + " is up to date")
		return nil
	}
	pub, err := PublicKey()
	if err != nil {
		return err
	}
	base := "https://github.com/" + Repo + "/releases/download/" + tag + "/"
	name := ArchiveName()
	log("downloading " + name + " (" + tag + ")")
	archive, err := get(ctx, base+name, maxArchive)
	if err != nil {
		return err
	}
	sums, err := get(ctx, base+"checksums.txt", maxSmall)
	if err != nil {
		return err
	}
	sig, err := get(ctx, base+"checksums.txt.sig", maxSmall)
	if err != nil {
		return fmt.Errorf("release %s has no signature; refusing to install it: %w", tag, err)
	}
	if err := Verify(pub, sums, sig, name, archive); err != nil {
		return err
	}
	log("signature and checksum verified")
	bin, err := Extract(name, archive)
	if err != nil {
		return err
	}
	if err := Replace(exe, bin); err != nil {
		return err
	}
	log("updated coder to " + tag)
	return nil
}

// Replace swaps the binary at path for bin atomically: the new file is
// written next to it and renamed into place, so a failure leaves the old
// binary intact.
func Replace(path string, bin []byte) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".coder-update-*")
	if err != nil {
		return fmt.Errorf("cannot write to %s: %w", dir, err)
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(bin); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	tmp.Close()
	if err := os.Chmod(tmp.Name(), 0o755); err != nil {
		return err
	}
	if runtime.GOOS == "windows" {
		// A running .exe cannot be overwritten but can be renamed.
		old := path + ".old"
		os.Remove(old)
		if err := os.Rename(path, old); err != nil {
			return err
		}
		if err := os.Rename(tmp.Name(), path); err != nil {
			os.Rename(old, path)
			return err
		}
		return nil
	}
	return os.Rename(tmp.Name(), path)
}
