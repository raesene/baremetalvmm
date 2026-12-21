package image

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	// GitHub repo for kernel releases
	GitHubRepo = "raesene/baremetalvmm"
	GitHubAPI  = "https://api.github.com/repos/" + GitHubRepo + "/releases"

	// Fallback kernel URL - used if GitHub API query fails
	FallbackKernelURL = "https://s3.amazonaws.com/spec.ccfc.min/img/quickstart_guide/x86_64/kernels/vmlinux.bin"

	// Fallback rootfs URL (Firecracker quickstart, Ubuntu 18.04)
	FallbackRootfsURL = "https://s3.amazonaws.com/spec.ccfc.min/img/quickstart_guide/x86_64/rootfs/bionic.rootfs.ext4"

	DefaultKernelName = "vmlinux.bin"
	DefaultRootfsName = "rootfs.ext4"
)

// Manager handles kernel and rootfs image management
type Manager struct {
	KernelDir string
	RootfsDir string
}

// NewManager creates a new image manager
func NewManager(kernelDir, rootfsDir string) *Manager {
	return &Manager{
		KernelDir: kernelDir,
		RootfsDir: rootfsDir,
	}
}

// GetDefaultKernelPath returns the path to the default kernel
func (m *Manager) GetDefaultKernelPath() string {
	return filepath.Join(m.KernelDir, DefaultKernelName)
}

// GetDefaultRootfsPath returns the path to the default rootfs
func (m *Manager) GetDefaultRootfsPath() string {
	return filepath.Join(m.RootfsDir, DefaultRootfsName)
}

// GetKernelPath returns the full path to a kernel
// If name is empty, returns the default kernel path
func (m *Manager) GetKernelPath(name string) string {
	if name == "" {
		return m.GetDefaultKernelPath()
	}
	return filepath.Join(m.KernelDir, name)
}

// KernelExists checks if a kernel with the given name exists
func (m *Manager) KernelExists(name string) bool {
	path := filepath.Join(m.KernelDir, name)
	_, err := os.Stat(path)
	return err == nil
}

// DeleteKernel removes a custom kernel
func (m *Manager) DeleteKernel(name string) error {
	// Prevent deleting the default kernel
	if name == DefaultKernelName {
		return fmt.Errorf("cannot delete the default kernel '%s'", DefaultKernelName)
	}

	path := filepath.Join(m.KernelDir, name)
	if _, err := os.Stat(path); os.IsNotExist(err) {
		return fmt.Errorf("kernel '%s' not found", name)
	}

	return os.Remove(path)
}

// GetImagePath returns the path to a named image
func (m *Manager) GetImagePath(imageName string) string {
	return filepath.Join(m.RootfsDir, imageName+".ext4")
}

// ImageExists checks if a named image exists
func (m *Manager) ImageExists(imageName string) bool {
	_, err := os.Stat(m.GetImagePath(imageName))
	return err == nil
}

// DeleteImage removes a named image
func (m *Manager) DeleteImage(imageName string) error {
	path := m.GetImagePath(imageName)
	if _, err := os.Stat(path); os.IsNotExist(err) {
		return fmt.Errorf("image '%s' not found", imageName)
	}
	return os.Remove(path)
}

// FindSecurityRootfs returns the name of the newest security-* rootfs image
// available locally, or empty string if none found.
func (m *Manager) FindSecurityRootfs() string {
	entries, err := os.ReadDir(m.RootfsDir)
	if err != nil {
		return ""
	}
	var latest string
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if strings.HasPrefix(name, "security-") && strings.HasSuffix(name, ".ext4") {
			trimmed := strings.TrimSuffix(name, ".ext4")
			if trimmed > latest {
				latest = trimmed
			}
		}
	}
	return latest
}

// KernelInfo contains information about a kernel
type KernelInfo struct {
	Name        string    // Kernel name (filename without path)
	Path        string    // Full path to the kernel
	Size        int64     // Size in bytes
	ModTime     time.Time // Last modification time
	IsDefault   bool      // Whether this is the default kernel
	Description string    // Human-readable description of kernel purpose
}

type RootfsInfo struct {
	Name        string    // Display name (filename without .ext4)
	FileName    string    // Actual filename
	Path        string    // Full path to the rootfs
	Size        int64     // Size in bytes
	ModTime     time.Time // Last modification time
	IsDefault   bool      // Whether this is the default rootfs
	Description string    // Human-readable description of rootfs purpose
}

// ListKernels returns all available kernels
func (m *Manager) ListKernels() ([]string, error) {
	return listFiles(m.KernelDir)
}

// ListRootfs returns all available rootfs images
func (m *Manager) ListRootfs() ([]string, error) {
	return listFiles(m.RootfsDir)
}

// listFiles returns all files in a directory
func listFiles(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return []string{}, nil
		}
		return nil, err
	}

	var files []string
	for _, entry := range entries {
		if !entry.IsDir() && !strings.HasPrefix(entry.Name(), ".") {
			files = append(files, entry.Name())
		}
	}
	return files, nil
}

// ListKernelsWithInfo returns detailed information about all available kernels
func (m *Manager) ListKernelsWithInfo() ([]KernelInfo, error) {
	entries, err := os.ReadDir(m.KernelDir)
	if err != nil {
		if os.IsNotExist(err) {
			return []KernelInfo{}, nil
		}
		return nil, err
	}

	var kernels []KernelInfo
	for _, entry := range entries {
		if entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
			continue
		}

		info, err := entry.Info()
		if err != nil {
			continue
		}

		isDefault := entry.Name() == DefaultKernelName
		kernels = append(kernels, KernelInfo{
			Name:        entry.Name(),
			Path:        filepath.Join(m.KernelDir, entry.Name()),
			Size:        info.Size(),
			ModTime:     info.ModTime(),
			IsDefault:   isDefault,
			Description: describeKernel(entry.Name(), isDefault),
		})
	}

	return kernels, nil
}

// ListRootfsWithInfo returns detailed information about all available rootfs images
func (m *Manager) ListRootfsWithInfo() ([]RootfsInfo, error) {
	entries, err := os.ReadDir(m.RootfsDir)
	if err != nil {
		if os.IsNotExist(err) {
			return []RootfsInfo{}, nil
		}
		return nil, err
	}

	var images []RootfsInfo
	for _, entry := range entries {
		if entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
			continue
		}

		info, err := entry.Info()
		if err != nil {
			continue
		}

		displayName := entry.Name()
		if strings.HasSuffix(displayName, ".ext4") {
			displayName = displayName[:len(displayName)-5]
		}

		isDefault := entry.Name() == DefaultRootfsName
		images = append(images, RootfsInfo{
			Name:        displayName,
			FileName:    entry.Name(),
			Path:        filepath.Join(m.RootfsDir, entry.Name()),
			Size:        info.Size(),
			ModTime:     info.ModTime(),
			IsDefault:   isDefault,
			Description: describeRootfs(displayName, isDefault),
		})
	}

	return images, nil
}

// describeKernel returns a human-readable description based on naming convention.
// Naming prefixes: k8s- (Kubernetes/Cilium), debug- (debug options), minimal- (stripped-down).
func describeKernel(name string, isDefault bool) string {
	switch {
	case isDefault:
		return "General-purpose VM kernel (Linux 6.18 LTS)"
	case strings.HasPrefix(name, "k8s-"):
		return "Kubernetes cluster kernel (Linux 6.6 LTS, Cilium/BPF)"
	case strings.HasPrefix(name, "nested-"):
		return "Nested virtualization kernel (Linux 6.1 LTS, KVM)"
	case strings.HasPrefix(name, "cifs-vuln-"):
		return "CIFS vuln testing kernel (CVE-2026-46243, Linux 6.12 LTS)"
	case strings.HasPrefix(name, "kasan-"):
		return "KASAN security kernel (memory sanitizer, broad module coverage)"
	case strings.HasPrefix(name, "security-"):
		return "Security testing kernel (Linux 6.12 LTS, broad module coverage)"
	case strings.HasPrefix(name, "debug-"):
		return "Debug kernel (extra logging and debug options)"
	case strings.HasPrefix(name, "minimal-"):
		return "Minimal kernel (reduced feature set)"
	default:
		return "Custom kernel"
	}
}

// describeRootfs returns a human-readable description based on naming convention.
// Naming prefixes: k8s- (Kubernetes), minimal- (stripped-down), custom names fall through.
func describeRootfs(name string, isDefault bool) string {
	switch {
	case isDefault:
		return "Ubuntu 24.04 base image for general-purpose VMs"
	case strings.HasPrefix(name, "k8s-"):
		return "Kubernetes image (kubeadm/containerd pre-installed)"
	case strings.HasPrefix(name, "security-"):
		return "Security testing image (container/K8s security tools)"
	case strings.HasPrefix(name, "dev-"):
		return "Development image (build tools, editors, utilities)"
	case strings.HasPrefix(name, "minimal-"):
		return "Minimal image (reduced package set)"
	default:
		return "Custom image"
	}
}
