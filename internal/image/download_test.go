package image

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

// assetServer serves content at /asset, and at /asset.sha256 the given status
// and, if that is 200, the checksum sum.
func assetServer(t *testing.T, content []byte, status int, sum string) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/asset" {
			_, _ = w.Write(content)
			return
		}
		w.WriteHeader(status)
		_, _ = fmt.Fprintf(w, "%s  asset\n", sum)
	}))
	t.Cleanup(srv.Close)
	return srv.URL + "/asset"
}

func TestDownloadVerifiesBeforeReplacing(t *testing.T) {
	var zipped bytes.Buffer
	gz := gzip.NewWriter(&zipped)
	_, _ = gz.Write([]byte("new"))
	_ = gz.Close()
	sum := func(b []byte) string { return fmt.Sprintf("%x", sha256.Sum256(b)) }

	for _, tt := range []struct {
		name    string
		content []byte
		gzipped bool
		status  int
		sum     string
		ok      bool
	}{
		{"kernel", []byte("new"), false, 200, sum([]byte("new")), true},
		{"rootfs", zipped.Bytes(), true, 200, sum(zipped.Bytes()), true},
		{"no checksum published", []byte("new"), false, 404, "", true},
		{"wrong kernel", []byte("bad"), false, 200, sum([]byte("new")), false},
		{"checksum of the decompressed rootfs", zipped.Bytes(), true, 200, sum([]byte("new")), false},
		{"truncated rootfs", zipped.Bytes()[:zipped.Len()-4], true, 404, "", false},
		{"checksum unavailable", []byte("new"), false, 500, "", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			m := NewManager(filepath.Join(t.TempDir(), "kernels"), filepath.Join(t.TempDir(), "rootfs"))
			dest, pull := filepath.Join(m.KernelDir, "x"), m.DownloadKernelFromRelease
			if tt.gzipped {
				dest, pull = m.GetImagePath("x"), m.DownloadRootfsFromRelease
			}
			mustMkdir(t, filepath.Dir(dest))
			mustWrite(t, dest, "old")
			err := pull(assetServer(t, tt.content, tt.status, tt.sum), "x")
			want := "new"
			if !tt.ok {
				want = "old"
			}
			if got := readFile(t, dest); (err == nil) != tt.ok || got != want {
				t.Errorf("err = %v, file is %q, want %q", err, got, want)
			}
			for _, dir := range []string{m.KernelDir, m.RootfsDir} {
				if left, _ := filepath.Glob(filepath.Join(dir, ".*")); len(left) != 0 {
					t.Errorf("left behind: %v", left)
				}
			}
		})
	}
}

// The fallback image has no checksum, so it can't stand in for one that
// failed its own.
func TestDefaultRootfsMismatchDoesNotFallBack(t *testing.T) {
	var zipped bytes.Buffer
	_ = gzip.NewWriter(&zipped).Close()
	url := assetServer(t, zipped.Bytes(), 200, "00")
	releases := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode([]ghRelease{{TagName: "rootfs-24.04-20260101", Assets: []ghAsset{
			{Name: "rootfs.ext4.gz", BrowserDownloadURL: url},
		}}})
	}))
	defer releases.Close()
	defer func(old string) { releasesURL = old }(releasesURL)
	releasesURL = releases.URL

	dest := filepath.Join(t.TempDir(), "rootfs.ext4")
	if err := downloadDefaultRootfs(dest); !errors.Is(err, errChecksumMismatch) || fileExists(dest) {
		t.Errorf("err = %v, want a checksum mismatch", err)
	}
}

func TestConcurrentDownloadsOfOneKernel(t *testing.T) {
	content := bytes.Repeat([]byte("kernel"), 200000)
	url := assetServer(t, content, 404, "")
	m := NewManager(t.TempDir(), t.TempDir())
	var wg sync.WaitGroup
	for range 5 {
		wg.Go(func() {
			if err := m.DownloadKernelFromRelease(url, "k"); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if got, err := os.ReadFile(filepath.Join(m.KernelDir, "k")); err != nil || !bytes.Equal(got, content) {
		t.Errorf("downloaded %d bytes (%v), want %d", len(got), err, len(content))
	}
}

func TestUnfinishedImagesAreNotListed(t *testing.T) {
	m := NewManager(t.TempDir(), t.TempDir())
	if err := writeImage(m.GetImagePath("x"), func(tmp string) error {
		mustWrite(t, tmp, "half")
		if images, err := m.ListRootfsWithInfo(); err != nil || len(images) != 0 {
			t.Errorf("listed %v (%v)", images, err)
		}
		return errors.New("interrupted")
	}); err == nil || m.ImageExists("x") {
		t.Errorf("err = %v", err)
	}
}
