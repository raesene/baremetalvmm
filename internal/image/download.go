package image

import (
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/raesene/baremetalvmm/internal/filelock"
)

// errChecksumMismatch means a download isn't what was published.
var errChecksumMismatch = errors.New("checksum mismatch")

// EnsureDefaultImages downloads default kernel and rootfs if not present
func (m *Manager) EnsureDefaultImages() error {
	kernelPath, rootfsPath := m.GetDefaultKernelPath(), m.GetDefaultRootfsPath()
	if fileExists(kernelPath) && fileExists(rootfsPath) {
		return nil
	}
	unlock, err := m.lockImages("downloading the default images")
	if err != nil {
		return err
	}
	defer unlock()

	// Whoever had the lock may have downloaded them
	if !fileExists(kernelPath) {
		if err := downloadDefaultKernel(kernelPath); err != nil {
			return fmt.Errorf("failed to download kernel: %w", err)
		}
	}
	if !fileExists(rootfsPath) {
		if err := downloadDefaultRootfs(rootfsPath); err != nil {
			return fmt.Errorf("failed to download rootfs: %w", err)
		}
	}
	return nil
}

func downloadDefaultKernel(dest string) error {
	fmt.Println("Downloading default kernel...")
	url := latestAssetURL("kernel-", DefaultKernelName)
	if url != "" {
		fmt.Println("  Found kernel in GitHub releases")
	} else {
		fmt.Println("  GitHub releases unavailable, using fallback URL")
		url = FallbackKernelURL
	}
	if err := download(url, dest, false); err != nil {
		return err
	}
	fmt.Println("Kernel downloaded successfully")
	return nil
}

func downloadDefaultRootfs(dest string) error {
	fmt.Println("Downloading default rootfs (this may take a while)...")
	url := latestAssetURL("rootfs-", "rootfs.ext4.gz")
	var err error
	if url != "" {
		fmt.Println("  Found rootfs in GitHub releases")
		err = download(url, dest, true)
		// The fallback has no checksum, so it is no answer to a bad one
		if errors.Is(err, errChecksumMismatch) {
			return err
		}
		if err != nil {
			fmt.Printf("  GitHub download failed (%v)\n", err)
		}
	}
	if url == "" || err != nil {
		fmt.Println("  Using fallback URL")
		if err := download(FallbackRootfsURL, dest, false); err != nil {
			return err
		}
	}
	fmt.Println("Rootfs downloaded successfully")
	return nil
}

// DownloadKernelFromRelease downloads a kernel from a GitHub release URL,
// replacing any local one of that name once it is complete and verified.
func (m *Manager) DownloadKernelFromRelease(url, localName string) error {
	return m.downloadRelease(url, filepath.Join(m.KernelDir, localName), false)
}

// DownloadRootfsFromRelease downloads a gzipped rootfs from a GitHub release
// URL, replacing any local one of that name once it is complete and verified.
func (m *Manager) DownloadRootfsFromRelease(url, localName string) error {
	return m.downloadRelease(url, m.GetImagePath(localName), true)
}

func (m *Manager) downloadRelease(url, dest string, gzipped bool) error {
	unlock, err := m.lockImages("downloading " + filepath.Base(dest))
	if err != nil {
		return err
	}
	defer unlock()
	return download(url, dest, gzipped)
}

// lockImages makes everything that adds a kernel or image take turns: two
// writing the same one would share a temporary file, and the second usually
// finds it already there. A VM's lock may be held meanwhile, but none taken.
func (m *Manager) lockImages(op string) (unlock func(), err error) {
	return filelock.Acquire(filepath.Join(m.KernelDir, ".images.lock"), op, 30*time.Minute, func(holder string) {
		fmt.Printf("Waiting for another image operation: %s\n", holder)
	})
}

// writeImage creates or replaces the file at dest with what fill writes to
// the path it is given, a hidden file beside it. A fill that fails or is
// interrupted leaves dest as it was.
func writeImage(dest string, fill func(tmp string) error) error {
	dir, name := filepath.Split(dest)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return fmt.Errorf("failed to create image directory: %w", err)
	}
	tmp := filepath.Join(dir, "."+name+".tmp")
	defer os.Remove(tmp) // gone already if it succeeded
	os.Remove(tmp)       // left by an interrupted one
	if err := fill(tmp); err != nil {
		return err
	}
	return os.Rename(tmp, dest)
}

// download fetches url to dest, decompressing it if gzipped. It must match
// its published checksum, if it has one, before dest is touched.
func download(url, dest string, gzipped bool) error {
	want, err := fetchChecksum(url)
	if err != nil {
		return fmt.Errorf("failed to get checksum: %w", err)
	}
	err = writeImage(dest, func(tmp string) error {
		got, err := fetch(url, tmp, gzipped)
		if err != nil {
			return err
		}
		if want != "" && !strings.EqualFold(got, want) {
			return fmt.Errorf("%w: expected %s, got %s", errChecksumMismatch, want, got)
		}
		return nil
	})
	if err != nil {
		return err
	}
	if want == "" {
		fmt.Println("  Warning: no checksum file available, skipping integrity verification")
	} else {
		fmt.Println("  Checksum verified")
	}
	return nil
}

// fetch downloads url to path, decompressing it if gzipped, and returns the
// SHA256 hash of what was downloaded, before decompression.
func fetch(url, path string, gzipped bool) (string, error) {
	resp, err := http.Get(url)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("bad status: %s", resp.Status)
	}

	hasher := sha256.New()
	body := io.TeeReader(resp.Body, hasher)
	content := body
	if gzipped {
		gz, err := gzip.NewReader(body)
		if err != nil {
			return "", fmt.Errorf("failed to create gzip reader: %w", err)
		}
		defer gz.Close()
		content = gz
	}

	out, err := os.Create(path)
	if err != nil {
		return "", err
	}
	if _, err := io.Copy(out, content); err != nil {
		out.Close()
		return "", fmt.Errorf("download failed: %w", err)
	}
	if err := out.Close(); err != nil {
		return "", err
	}
	return hex.EncodeToString(hasher.Sum(nil)), nil
}

// fetchChecksum returns the hex SHA256 hash published beside an asset as
// <url>.sha256, or "" if there is none, as for older releases. Failing to
// find out is an error, so a download is never left unverified by accident.
func fetchChecksum(assetURL string) (string, error) {
	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Get(assetURL + ".sha256")
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound, http.StatusForbidden: // S3 can answer 403 for a missing file
		return "", nil
	default:
		return "", fmt.Errorf("bad status: %s", resp.Status)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 256))
	if err != nil {
		return "", err
	}
	// Format: "<hash>  <filename>\n"
	parts := strings.Fields(string(data))
	if len(parts) == 0 {
		return "", errors.New("empty checksum file")
	}
	return parts[0], nil
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
