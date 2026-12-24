package vm

import (
	"bufio"
	"context"
	"crypto/sha512"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

// Image describes an official cloud image that can be downloaded and verified.
type Image struct {
	Name      string
	Filename  string
	URL       string
	SHA512URL string
	SSHUser   string
}

// Debian13 is the official Debian 13 (trixie) amd64 generic cloud image, matching
// the cloud-init base image used by VPS providers such as Vultr.
var Debian13 = Image{
	Name:      "debian-13",
	Filename:  "debian-13-generic-amd64.qcow2",
	URL:       "https://cloud.debian.org/images/cloud/trixie/latest/debian-13-generic-amd64.qcow2",
	SHA512URL: "https://cloud.debian.org/images/cloud/trixie/latest/SHA512SUMS",
	SSHUser:   "root",
}

// EnsureImage returns the local path to img inside cacheDir, downloading and
// verifying its SHA-512 checksum when not already present.
func EnsureImage(ctx context.Context, img Image, cacheDir string) (string, error) {
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		return "", err
	}
	dst := filepath.Join(cacheDir, img.Filename)
	if st, err := os.Stat(dst); err == nil && st.Size() > 0 {
		return dst, nil
	}

	tmp := dst + ".part"
	if err := downloadFile(ctx, img.URL, tmp); err != nil {
		_ = os.Remove(tmp)
		return "", err
	}
	if img.SHA512URL != "" {
		want, err := fetchSHA512(ctx, img.SHA512URL, img.Filename)
		if err != nil {
			_ = os.Remove(tmp)
			return "", err
		}
		got, err := fileSHA512(tmp)
		if err != nil {
			_ = os.Remove(tmp)
			return "", err
		}
		if !strings.EqualFold(got, want) {
			_ = os.Remove(tmp)
			return "", fmt.Errorf("%w: got %s want %s", ErrChecksumMismatch, got, want)
		}
	}
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		return "", err
	}
	return dst, nil
}

func downloadFile(ctx context.Context, url, dst string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("vm: download %s: HTTP %d", url, resp.StatusCode)
	}
	f, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, resp.Body); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

func fetchSHA512(ctx context.Context, sumsURL, filename string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, sumsURL, nil)
	if err != nil {
		return "", err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("vm: fetch checksums %s: HTTP %d", sumsURL, resp.StatusCode)
	}
	sc := bufio.NewScanner(resp.Body)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) >= 2 && fields[1] == filename {
			return fields[0], nil
		}
	}
	if err := sc.Err(); err != nil {
		return "", err
	}
	return "", fmt.Errorf("vm: checksum for %s not found in %s", filename, sumsURL)
}

func fileSHA512(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha512.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
