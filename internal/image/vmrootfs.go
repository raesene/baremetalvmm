package image

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

// rootfsTmpSuffix marks a VM rootfs that is still being copied.
const rootfsTmpSuffix = ".tmp"

// CreateVMRootfs creates a copy of the rootfs for a specific VM with the specified size
// If imageName is empty, uses the default rootfs; otherwise uses the named image
func (m *Manager) CreateVMRootfs(vmName string, vmDir string, diskSizeMB int, imageName string) (string, error) {
	var srcPath string
	if imageName != "" {
		srcPath = m.GetImagePath(imageName)
	} else {
		srcPath = m.GetDefaultRootfsPath()
	}
	dstPath := filepath.Join(vmDir, vmName+".ext4")
	tmpPath := dstPath + rootfsTmpSuffix

	// Check if VM rootfs already exists
	if _, err := os.Stat(dstPath); err == nil {
		return dstPath, nil
	}

	// Check if source exists
	if _, err := os.Stat(srcPath); err != nil {
		if imageName != "" {
			return "", fmt.Errorf("image '%s' not found at %s: %w", imageName, srcPath, err)
		}
		return "", fmt.Errorf("default rootfs not found at %s: %w", srcPath, err)
	}

	// Copy the rootfs
	if imageName != "" {
		fmt.Printf("Creating rootfs for VM '%s' from image '%s'...\n", vmName, imageName)
	} else {
		fmt.Printf("Creating rootfs for VM '%s'...\n", vmName)
	}
	// Copy and resize under a temporary name. A later start reuses whatever
	// is at dstPath as is, so a copy that failed or was interrupted part way
	// must never appear there.
	if err := copyFile(srcPath, tmpPath); err != nil {
		os.Remove(tmpPath)
		return "", fmt.Errorf("failed to copy rootfs: %w", err)
	}
	if diskSizeMB > 0 {
		if err := GrowRootfs(tmpPath, diskSizeMB); err != nil {
			os.Remove(tmpPath)
			return "", err
		}
	}
	if err := os.Rename(tmpPath, dstPath); err != nil {
		os.Remove(tmpPath)
		return "", fmt.Errorf("failed to move rootfs into place: %w", err)
	}

	return dstPath, nil
}

// GrowRootfs grows an ext4 image file and its filesystem to sizeMB. It never
// shrinks: an image already at least that size is left alone. The image must
// not be in use by a running VM.
func GrowRootfs(path string, sizeMB int) error {
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("failed to stat rootfs: %w", err)
	}
	if int64(sizeMB)*1024*1024 <= info.Size() {
		return nil
	}
	fmt.Printf("Resizing rootfs to %d MB...\n", sizeMB)

	// Expand the file to the desired size
	truncateCmd := exec.Command("truncate", "-s", fmt.Sprintf("%dM", sizeMB), path)
	if output, err := truncateCmd.CombinedOutput(); err != nil {
		return fmt.Errorf("failed to expand rootfs file: %w: %s", err, string(output))
	}

	// resize2fs wants a freshly checked filesystem. Best effort: if the check
	// finds something it can't fix, resize2fs refuses and says so.
	e2fsckCmd := exec.Command("e2fsck", "-f", "-y", path)
	e2fsckCmd.Run()

	// Resize the ext4 filesystem to fill the file
	resize2fsCmd := exec.Command("resize2fs", path)
	if output, err := resize2fsCmd.CombinedOutput(); err != nil {
		return fmt.Errorf("failed to resize filesystem: %w: %s%s", err, string(output), unsupportedFeatureHint(string(output)))
	}
	return nil
}

// unsupportedFeatureHint explains resize2fs's "unsupported feature(s)" error.
// Rootfs releases built on Ubuntu 26.04 runners before the build scripts
// stripped it have orphan_file, which needs e2fsprogs 1.47 or later.
func unsupportedFeatureHint(output string) string {
	if !strings.Contains(output, "unsupported feature") {
		return ""
	}
	return "\nThe image uses ext4 features this host's e2fsprogs is too old for " +
		"(rootfs releases from late October 2026 have orphan_file, which needs e2fsprogs 1.47+). " +
		"Re-pull the image with 'vmm image pull' to get a compatible build, or upgrade e2fsprogs."
}

// DeleteVMRootfs removes a VM's rootfs
func (m *Manager) DeleteVMRootfs(vmName string, vmDir string) error {
	path := filepath.Join(vmDir, vmName+".ext4")
	os.Remove(path + rootfsTmpSuffix) // left by an interrupted first start
	if _, err := os.Stat(path); err == nil {
		return os.Remove(path)
	}
	return nil
}

// SnapshotVMRootfs copies a VM's rootfs to the images directory as a reusable base image.
// The copy is shrunk with resize2fs to minimize disk usage.
func (m *Manager) SnapshotVMRootfs(vmName, vmDir, imageName string) error {
	srcPath := filepath.Join(vmDir, vmName+".ext4")
	if _, err := os.Stat(srcPath); os.IsNotExist(err) {
		return fmt.Errorf("VM '%s' has no rootfs (has it been started?)", vmName)
	}

	dstPath := m.GetImagePath(imageName)
	if _, err := os.Stat(dstPath); err == nil {
		return fmt.Errorf("image '%s' already exists. Delete it first or choose a different name", imageName)
	}

	unlock, err := m.lockImages("saving image '" + imageName + "'")
	if err != nil {
		return err
	}
	defer unlock()
	if m.ImageExists(imageName) { // created while waiting
		return fmt.Errorf("image '%s' already exists. Delete it first or choose a different name", imageName)
	}

	fmt.Printf("Snapshotting VM '%s' rootfs as image '%s'...\n", vmName, imageName)
	if err := writeImage(dstPath, func(tmp string) error {
		if err := copyFile(srcPath, tmp); err != nil {
			return fmt.Errorf("failed to copy rootfs: %w", err)
		}
		return shrinkRootfs(tmp)
	}); err != nil {
		return err
	}

	info, err := os.Stat(dstPath)
	if err != nil {
		return err
	}
	fmt.Printf("Snapshot saved as '%s' (%.1f MB)\n", imageName, float64(info.Size())/(1024*1024))
	fmt.Printf("Use with: vmm create <name> --image %s\n", imageName)
	return nil
}

// shrinkRootfs shrinks an ext4 image file and its filesystem as far as its
// contents allow.
func shrinkRootfs(path string) error {
	// resize2fs wants a freshly checked filesystem
	if output, err := exec.Command("e2fsck", "-f", "-y", path).CombinedOutput(); err != nil {
		// Exit code 1 means it fixed errors, which is fine
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || exitErr.ExitCode() > 1 {
			return fmt.Errorf("filesystem check failed: %w: %s", err, string(output))
		}
	}

	fmt.Println("Shrinking image to minimum size...")
	if output, err := exec.Command("resize2fs", "-M", path).CombinedOutput(); err != nil {
		return fmt.Errorf("failed to shrink filesystem: %w: %s", err, string(output))
	}

	// That shrinks the filesystem but not the file. If this doesn't work the
	// image is only larger than it needs to be.
	output, err := exec.Command("dumpe2fs", "-h", path).CombinedOutput()
	if err != nil {
		return nil //nolint:nilerr // see above
	}
	field := func(name string) int64 {
		for line := range strings.Lines(string(output)) {
			if value, ok := strings.CutPrefix(line, name+":"); ok {
				n, _ := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
				return n
			}
		}
		return 0
	}
	if size := field("Block count") * field("Block size"); size > 0 && os.Truncate(path, size) == nil {
		fmt.Printf("Truncated image file to %d MB\n", size/(1024*1024))
	}
	return nil
}

// copyFile copies a file from src to dst
func copyFile(src, dst string) error {
	srcFile, err := os.Open(src)
	if err != nil {
		return err
	}
	defer srcFile.Close()

	dstFile, err := os.Create(dst)
	if err != nil {
		return err
	}

	if _, err := io.Copy(dstFile, srcFile); err != nil {
		dstFile.Close()
		return err
	}
	return dstFile.Close()
}
