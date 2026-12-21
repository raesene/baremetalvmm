package lifecycle

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/raesene/baremetalvmm/internal/config"
	"github.com/raesene/baremetalvmm/internal/vm"
)

// testVM returns a stopped VM saved in a fresh data dir. Its socket path
// points into that dir, so no process on the host can match it.
func testVM(t *testing.T) (*config.Config, *vm.VM) {
	t.Helper()
	cfg := config.DefaultConfig()
	cfg.DataDir = t.TempDir()
	paths := cfg.GetPaths()
	if err := os.MkdirAll(paths.VMs, 0o700); err != nil {
		t.Fatal(err)
	}
	v := vm.NewVM("r1")
	v.SocketPath = filepath.Join(cfg.DataDir, "r1.sock")
	v.State = vm.StateStopped
	if err := v.Save(paths.VMs); err != nil {
		t.Fatal(err)
	}
	return cfg, v
}

func TestResizeCPUAndMemory(t *testing.T) {
	cfg, v := testVM(t)

	changed, err := Resize(cfg, v, Resources{CPUs: 4, MemoryMB: 2048}, Options{})
	if err != nil {
		t.Fatalf("Resize: %v", err)
	}
	if len(changed) != 2 {
		t.Errorf("changed = %q, want vCPUs and memory", changed)
	}

	saved, err := vm.Load(cfg.GetPaths().VMs, "r1")
	if err != nil {
		t.Fatal(err)
	}
	if saved.CPUs != 4 || saved.MemoryMB != 2048 {
		t.Errorf("saved %d vCPUs / %d MB, want 4 / 2048", saved.CPUs, saved.MemoryMB)
	}

	// Asking for the sizes it already has changes nothing.
	changed, err = Resize(cfg, saved, Resources{CPUs: 4}, Options{})
	if err != nil || len(changed) != 0 {
		t.Errorf("no-op resize: changed=%q err=%v", changed, err)
	}
}

func TestResizeRejectsInvalid(t *testing.T) {
	cfg, v := testVM(t)
	for _, want := range []Resources{
		{},
		{CPUs: 33},
		{CPUs: -1},
		{MemoryMB: 64},
		{DiskSizeMB: 100},
	} {
		if _, err := Resize(cfg, v, want, Options{}); !errors.Is(err, ErrInvalidResources) {
			t.Errorf("%+v: got %v, want ErrInvalidResources", want, err)
		}
	}
	if v.CPUs != 1 || v.MemoryMB != 512 {
		t.Errorf("VM changed by rejected requests: %d vCPUs / %d MB", v.CPUs, v.MemoryMB)
	}
}

// A VM that has never started has no disk yet: the record changes and the
// first start creates the disk at that size, so it can shrink too.
func TestResizeDiskBeforeFirstStart(t *testing.T) {
	cfg, v := testVM(t)
	if _, err := Resize(cfg, v, Resources{DiskSizeMB: 4096}, Options{}); err != nil {
		t.Fatalf("grow: %v", err)
	}
	if _, err := Resize(cfg, v, Resources{DiskSizeMB: 512}, Options{}); err != nil {
		t.Fatalf("shrink: %v", err)
	}
	if v.DiskSizeMB != 512 {
		t.Errorf("DiskSizeMB = %d, want 512", v.DiskSizeMB)
	}
}

func TestResizeGrowsExistingDisk(t *testing.T) {
	for _, tool := range []string{"mkfs.ext4", "e2fsck", "resize2fs", "truncate", "dumpe2fs"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not installed", tool)
		}
	}
	cfg, v := testVM(t)
	rootfs := RootfsPath(cfg, v)
	if out, err := exec.Command("truncate", "-s", "300M", rootfs).CombinedOutput(); err != nil {
		t.Fatalf("truncate: %v: %s", err, out)
	}
	if out, err := exec.Command("mkfs.ext4", "-q", "-F", rootfs).CombinedOutput(); err != nil {
		t.Fatalf("mkfs.ext4: %v: %s", err, out)
	}
	v.DiskSizeMB = 300

	// Shrinking an existing disk is refused and leaves it alone.
	if _, err := Resize(cfg, v, Resources{DiskSizeMB: 256, CPUs: 2}, Options{}); !errors.Is(err, ErrDiskShrink) {
		t.Fatalf("shrink: got %v, want ErrDiskShrink", err)
	}
	if v.CPUs != 1 {
		t.Errorf("CPUs changed by a failed resize: %d", v.CPUs)
	}

	if _, err := Resize(cfg, v, Resources{DiskSizeMB: 512}, Options{}); err != nil {
		t.Fatalf("grow: %v", err)
	}
	info, err := os.Stat(rootfs)
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() != 512<<20 {
		t.Errorf("rootfs is %d bytes, want %d", info.Size(), 512<<20)
	}
	// The filesystem must fill the file, not just the file grow.
	out, err := exec.Command("dumpe2fs", "-h", rootfs).CombinedOutput()
	if err != nil {
		t.Fatalf("dumpe2fs: %v: %s", err, out)
	}
	var blocks, blockSize string
	for _, line := range strings.Split(string(out), "\n") {
		if f := strings.SplitN(line, ":", 2); len(f) == 2 {
			switch strings.TrimSpace(f[0]) {
			case "Block count":
				blocks = strings.TrimSpace(f[1])
			case "Block size":
				blockSize = strings.TrimSpace(f[1])
			}
		}
	}
	n, _ := strconv.Atoi(blocks)
	size, _ := strconv.Atoi(blockSize)
	if n*size != 512<<20 {
		t.Errorf("filesystem is %s blocks of %s bytes, want 512 MB", blocks, blockSize)
	}
	if v.DiskSizeMB != 512 {
		t.Errorf("DiskSizeMB = %d, want 512", v.DiskSizeMB)
	}
}
