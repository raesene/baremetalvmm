package image

import (
	"compress/gzip"
	"crypto/sha256"
	"debug/elf"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// ImportDockerImage imports a Docker image as a VMM rootfs
// It exports the Docker image, creates an ext4 filesystem, and configures it for Firecracker
func (m *Manager) ImportDockerImage(dockerImage, imageName string, sizeMB int) error {
	if sizeMB == 0 {
		sizeMB = 2048 // Default 2GB
	}

	destPath := filepath.Join(m.RootfsDir, imageName+".ext4")

	// Check if image already exists
	if _, err := os.Stat(destPath); err == nil {
		return fmt.Errorf("image '%s' already exists at %s", imageName, destPath)
	}

	fmt.Printf("Importing Docker image '%s' as '%s'...\n", dockerImage, imageName)

	// Create a temporary directory for the export
	tmpDir, err := os.MkdirTemp("", "vmm-import-*")
	if err != nil {
		return fmt.Errorf("failed to create temp directory: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	exportDir := filepath.Join(tmpDir, "rootfs")
	if err := os.MkdirAll(exportDir, 0755); err != nil {
		return fmt.Errorf("failed to create export directory: %w", err)
	}

	// Step 1: Create a container from the image and export it
	engine, err := containerEngine()
	if err != nil {
		return err
	}
	fmt.Printf("  Exporting image with %s...\n", engine)
	containerID, err := runCmdOutput(engine, "create", dockerImage)
	if err != nil {
		return fmt.Errorf("failed to create container from image: %w", err)
	}
	containerID = strings.TrimSpace(containerID)
	defer exec.Command(engine, "rm", containerID).Run()

	// Export and extract in one step
	exportCmd := exec.Command(engine, "export", containerID)
	tarCmd := exec.Command("tar", "-xf", "-", "-C", exportDir)
	tarCmd.Stdin, _ = exportCmd.StdoutPipe()
	tarCmd.Stderr = os.Stderr

	if err := tarCmd.Start(); err != nil {
		return fmt.Errorf("failed to start tar: %w", err)
	}
	if err := exportCmd.Run(); err != nil {
		return fmt.Errorf("failed to export container: %w", err)
	}
	if err := tarCmd.Wait(); err != nil {
		return fmt.Errorf("failed to extract export: %w", err)
	}
	removeContainerMarkers(exportDir)

	// Step 2: Install systemd and SSH if not present
	fmt.Println("  Configuring rootfs for Firecracker...")
	if err := configureRootfsForFirecracker(exportDir); err != nil {
		return fmt.Errorf("failed to configure rootfs: %w", err)
	}

	// Step 3: Create the ext4 image
	fmt.Printf("  Creating %dMB ext4 image...\n", sizeMB)
	if err := createExt4Image(destPath, exportDir, sizeMB); err != nil {
		return fmt.Errorf("failed to create ext4 image: %w", err)
	}

	fmt.Printf("Successfully imported '%s' as '%s'\n", dockerImage, imageName)
	fmt.Printf("  Image path: %s\n", destPath)
	return nil
}

// configureRootfsForFirecracker prepares a rootfs for Firecracker boot
func configureRootfsForFirecracker(rootfsDir string) error {
	// Check if this looks like a Debian/Ubuntu system
	if _, err := os.Stat(filepath.Join(rootfsDir, "etc", "debian_version")); err != nil {
		if _, err := os.Stat(filepath.Join(rootfsDir, "etc", "apt")); err != nil {
			return fmt.Errorf("only Debian/Ubuntu-based images are currently supported")
		}
	}

	// Create necessary directories
	dirs := []string{
		"dev", "proc", "sys", "run", "tmp",
		"var/run", "var/log",
	}
	for _, dir := range dirs {
		os.MkdirAll(filepath.Join(rootfsDir, dir), 0755)
	}

	// Mount required filesystems for chroot
	mounts := []struct {
		source string
		target string
		fstype string
		flags  string
	}{
		{"/dev", filepath.Join(rootfsDir, "dev"), "", "--bind"},
		{"/dev/pts", filepath.Join(rootfsDir, "dev", "pts"), "", "--bind"},
		{"/proc", filepath.Join(rootfsDir, "proc"), "proc", ""},
		{"/sys", filepath.Join(rootfsDir, "sys"), "sysfs", ""},
	}

	// Ensure dev/pts exists
	os.MkdirAll(filepath.Join(rootfsDir, "dev", "pts"), 0755)

	var mountedPaths []string
	cleanup := func() {
		// Unmount in reverse order
		for i := len(mountedPaths) - 1; i >= 0; i-- {
			exec.Command("umount", "-l", mountedPaths[i]).Run()
		}
	}
	defer cleanup()

	for _, m := range mounts {
		var cmd *exec.Cmd
		if m.flags == "--bind" {
			cmd = exec.Command("mount", "--bind", m.source, m.target)
		} else {
			cmd = exec.Command("mount", "-t", m.fstype, m.fstype, m.target)
		}
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("failed to mount %s: %w", m.target, err)
		}
		mountedPaths = append(mountedPaths, m.target)
	}

	// Copy resolv.conf for DNS during package installation
	resolvConf := filepath.Join(rootfsDir, "etc", "resolv.conf")
	os.Remove(resolvConf) // Remove if it's a symlink
	if err := copyFile("/etc/resolv.conf", resolvConf); err != nil {
		// Create a basic one if copy fails
		os.WriteFile(resolvConf, []byte("nameserver 8.8.8.8\n"), 0644)
	}

	// Update package lists and install required packages
	fmt.Println("  Installing systemd and openssh-server (this may take a while)...")

	// Set DEBIAN_FRONTEND to avoid interactive prompts
	env := []string{
		"DEBIAN_FRONTEND=noninteractive",
		"PATH=/usr/sbin:/usr/bin:/sbin:/bin",
	}

	// Run apt-get update
	updateCmd := exec.Command("chroot", rootfsDir, "apt-get", "update", "-qq")
	updateCmd.Env = append(os.Environ(), env...)
	updateCmd.Stdout = os.Stdout
	updateCmd.Stderr = os.Stderr
	if err := updateCmd.Run(); err != nil {
		return fmt.Errorf("apt-get update failed: %w", err)
	}

	// Install systemd, openssh-server, and essential networking tools
	packages := []string{
		"systemd",
		"systemd-sysv",
		"openssh-server",
		"iproute2",
		"iputils-ping",
		"dbus",
	}

	installCmd := exec.Command("chroot", rootfsDir, "apt-get", "install", "-qq", "-y", "--no-install-recommends")
	installCmd.Args = append(installCmd.Args, packages...)
	installCmd.Env = append(os.Environ(), env...)
	installCmd.Stdout = os.Stdout
	installCmd.Stderr = os.Stderr
	if err := installCmd.Run(); err != nil {
		return fmt.Errorf("apt-get install failed: %w", err)
	}

	// Clean up apt cache to reduce image size
	cleanCmd := exec.Command("chroot", rootfsDir, "apt-get", "clean")
	cleanCmd.Env = append(os.Environ(), env...)
	cleanCmd.Run()

	// Remove apt lists to save space
	os.RemoveAll(filepath.Join(rootfsDir, "var", "lib", "apt", "lists"))

	// Configure systemd for Firecracker
	// Enable serial console on ttyS0
	serialConf := `[Unit]
Description=Serial Console on ttyS0
After=systemd-user-sessions.service

[Service]
ExecStart=/sbin/agetty -o '-p -- \\u' --keep-baud 115200,38400,9600 ttyS0 xterm-256color
Type=idle
Restart=always
RestartSec=0
UtmpIdentifier=ttyS0
TTYPath=/dev/ttyS0
TTYReset=yes
TTYVHangup=yes

[Install]
WantedBy=multi-user.target
`
	serialServicePath := filepath.Join(rootfsDir, "etc", "systemd", "system", "serial-getty@ttyS0.service")
	os.MkdirAll(filepath.Dir(serialServicePath), 0755)
	os.WriteFile(serialServicePath, []byte(serialConf), 0644)

	// Enable the serial console service
	wantsDir := filepath.Join(rootfsDir, "etc", "systemd", "system", "multi-user.target.wants")
	os.MkdirAll(wantsDir, 0755)
	os.Symlink("/etc/systemd/system/serial-getty@ttyS0.service",
		filepath.Join(wantsDir, "serial-getty@ttyS0.service"))

	// Enable SSH service
	sshWantsDir := filepath.Join(rootfsDir, "etc", "systemd", "system", "sshd.service.wants")
	os.MkdirAll(sshWantsDir, 0755)
	// SSH might be named ssh or sshd depending on the distro
	sshServiceLink := filepath.Join(wantsDir, "ssh.service")
	if _, err := os.Stat(filepath.Join(rootfsDir, "lib", "systemd", "system", "ssh.service")); err == nil {
		os.Symlink("/lib/systemd/system/ssh.service", sshServiceLink)
	} else {
		os.Symlink("/lib/systemd/system/sshd.service", sshServiceLink)
	}

	// Configure SSH to allow root login with keys
	sshdConfig := filepath.Join(rootfsDir, "etc", "ssh", "sshd_config")
	if data, err := os.ReadFile(sshdConfig); err == nil {
		content := string(data)
		// Ensure PermitRootLogin is set to prohibit-password (key-only)
		if !strings.Contains(content, "PermitRootLogin") {
			content += "\nPermitRootLogin prohibit-password\n"
		} else {
			content = strings.ReplaceAll(content, "PermitRootLogin no", "PermitRootLogin prohibit-password")
			content = strings.ReplaceAll(content, "#PermitRootLogin", "PermitRootLogin")
		}
		os.WriteFile(sshdConfig, []byte(content), 0644)
	}

	// Create /etc/fstab
	fstab := `# /etc/fstab - VMM generated
/dev/vda / ext4 defaults 0 1
`
	os.WriteFile(filepath.Join(rootfsDir, "etc", "fstab"), []byte(fstab), 0644)

	// Set hostname
	os.WriteFile(filepath.Join(rootfsDir, "etc", "hostname"), []byte("vmm-guest\n"), 0644)

	// Configure networking - let kernel ip= parameter handle it, but ensure interface comes up
	// Create a simple network configuration that works with the kernel ip= parameter
	networkConf := `[Match]
Name=eth0

[Network]
DHCP=no
`
	networkDir := filepath.Join(rootfsDir, "etc", "systemd", "network")
	os.MkdirAll(networkDir, 0755)
	os.WriteFile(filepath.Join(networkDir, "10-eth0.network"), []byte(networkConf), 0644)

	// Enable systemd-networkd
	os.Symlink("/lib/systemd/system/systemd-networkd.service",
		filepath.Join(wantsDir, "systemd-networkd.service"))

	// Set root password to empty (will use SSH keys)
	// This is done by setting the password field to empty in /etc/shadow
	shadowPath := filepath.Join(rootfsDir, "etc", "shadow")
	if data, err := os.ReadFile(shadowPath); err == nil {
		lines := strings.Split(string(data), "\n")
		for i, line := range lines {
			if strings.HasPrefix(line, "root:") {
				parts := strings.SplitN(line, ":", 3)
				if len(parts) >= 3 {
					// Set password to '*' (locked but allows SSH key login)
					lines[i] = "root:*:" + parts[2]
				}
			}
		}
		os.WriteFile(shadowPath, []byte(strings.Join(lines, "\n")), 0640)
	}

	return nil
}

// createExt4Image creates an ext4 image file from a directory
func createExt4Image(imagePath, sourceDir string, sizeMB int) error {
	// Create a sparse file
	if err := exec.Command("truncate", "-s", fmt.Sprintf("%dM", sizeMB), imagePath).Run(); err != nil {
		return fmt.Errorf("failed to create image file: %w", err)
	}

	// Create ext4 filesystem
	mkfsCmd := exec.Command("mkfs.ext4", "-F", "-L", "rootfs", imagePath)
	if output, err := mkfsCmd.CombinedOutput(); err != nil {
		os.Remove(imagePath)
		return fmt.Errorf("failed to create ext4 filesystem: %w: %s", err, string(output))
	}

	// Mount the image
	mountPoint, err := os.MkdirTemp("", "vmm-mount-*")
	if err != nil {
		os.Remove(imagePath)
		return fmt.Errorf("failed to create mount point: %w", err)
	}
	defer os.RemoveAll(mountPoint)

	mountCmd := exec.Command("mount", "-o", "loop", imagePath, mountPoint)
	if output, err := mountCmd.CombinedOutput(); err != nil {
		os.Remove(imagePath)
		return fmt.Errorf("failed to mount image: %w: %s", err, string(output))
	}
	defer exec.Command("umount", mountPoint).Run()

	// Copy files from source directory to mounted image
	// Use tar to preserve permissions and special files
	tarCreate := exec.Command("tar", "-cf", "-", "-C", sourceDir, ".")
	tarExtract := exec.Command("tar", "-xf", "-", "-C", mountPoint)
	tarExtract.Stdin, _ = tarCreate.StdoutPipe()

	if err := tarExtract.Start(); err != nil {
		return fmt.Errorf("failed to start tar extract: %w", err)
	}
	if err := tarCreate.Run(); err != nil {
		return fmt.Errorf("failed to create tar: %w", err)
	}
	if err := tarExtract.Wait(); err != nil {
		return fmt.Errorf("failed to extract tar: %w", err)
	}

	return nil
}

// containerEngine returns the CLI used to export images: docker, or podman
// (the default on Fedora and RHEL), whose create/export/rm commands match.
func containerEngine() (string, error) {
	for _, name := range []string{"docker", "podman"} {
		if _, err := exec.LookPath(name); err == nil {
			return name, nil
		}
	}
	return "", errors.New("image import needs docker or podman, and neither was found in PATH")
}

// removeContainerMarkers deletes the files docker (/.dockerenv) and podman
// (/run/.containerenv) add to every exported container. Left in a rootfs they
// make systemd-detect-virt report a container inside the VM, so systemd skips
// container-unsafe setup such as mounting securityfs, and AppArmor won't start.
func removeContainerMarkers(rootfsDir string) {
	for _, marker := range []string{".dockerenv", "run/.containerenv"} {
		os.Remove(filepath.Join(rootfsDir, marker))
	}
}

// runCmdOutput runs a command and returns its output
func runCmdOutput(name string, args ...string) (string, error) {
	cmd := exec.Command(name, args...)
	output, err := cmd.Output()
	if err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok {
			return "", fmt.Errorf("%s: %s", err, string(exitErr.Stderr))
		}
		return "", err
	}
	return string(output), nil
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

// ghRelease represents a GitHub release (subset of fields we need)
type ghRelease struct {
	TagName string    `json:"tag_name"`
	Assets  []ghAsset `json:"assets"`
}

// ghAsset represents a GitHub release asset
type ghAsset struct {
	Name               string    `json:"name"`
	BrowserDownloadURL string    `json:"browser_download_url"`
	UpdatedAt          time.Time `json:"updated_at"`
}

// findLatestKernelURL queries GitHub releases for the latest kernel-* release
// and returns the download URL for the vmlinux.bin asset.
// Returns empty string if no kernel release is found.
func findLatestKernelURL() string {
	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Get(GitHubAPI)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return ""
	}

	var releases []ghRelease
	if err := json.NewDecoder(resp.Body).Decode(&releases); err != nil {
		return ""
	}

	// Find the first (most recent) release with a kernel-* tag
	for _, rel := range releases {
		if !strings.HasPrefix(rel.TagName, "kernel-") {
			continue
		}
		for _, asset := range rel.Assets {
			if asset.Name == DefaultKernelName {
				return asset.BrowserDownloadURL
			}
		}
	}

	return ""
}

// findLatestRootfsURL queries GitHub releases for the latest rootfs-* release
// and returns the download URL for the rootfs.ext4.gz asset.
// Returns empty string if no rootfs release is found.
func findLatestRootfsURL() string {
	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Get(GitHubAPI)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return ""
	}

	var releases []ghRelease
	if err := json.NewDecoder(resp.Body).Decode(&releases); err != nil {
		return ""
	}

	// Find the first (most recent) release with a rootfs-* tag
	for _, rel := range releases {
		if !strings.HasPrefix(rel.TagName, "rootfs-") {
			continue
		}
		for _, asset := range rel.Assets {
			if asset.Name == "rootfs.ext4.gz" {
				return asset.BrowserDownloadURL
			}
		}
	}

	return ""
}

// downloadAndDecompressGzip downloads a gzipped file and decompresses it to destPath
func (m *Manager) downloadAndDecompressGzip(url, destPath string) error {
	// Ensure directory exists
	dir := filepath.Dir(destPath)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}

	// Create temp file
	tmpPath := destPath + ".tmp"
	out, err := os.Create(tmpPath)
	if err != nil {
		return err
	}
	defer func() {
		out.Close()
		os.Remove(tmpPath) // Clean up temp file on error
	}()

	// Download
	resp, err := http.Get(url)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("bad status: %s", resp.Status)
	}

	// Decompress gzip stream
	gzReader, err := gzip.NewReader(resp.Body)
	if err != nil {
		return fmt.Errorf("failed to create gzip reader: %w", err)
	}
	defer gzReader.Close()

	if _, err := io.Copy(out, gzReader); err != nil {
		return fmt.Errorf("failed to decompress: %w", err)
	}

	out.Close()

	// Rename to final path
	return os.Rename(tmpPath, destPath)
}

// downloadAndDecompressGzipVerified downloads a gzipped file, decompresses it,
// and verifies the SHA256 checksum of the compressed stream matches expectedHash.
func (m *Manager) downloadAndDecompressGzipVerified(url, destPath, expectedHash string) error {
	// Ensure directory exists
	dir := filepath.Dir(destPath)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}

	// Create temp file
	tmpPath := destPath + ".tmp"
	out, err := os.Create(tmpPath)
	if err != nil {
		return err
	}
	defer func() {
		out.Close()
		os.Remove(tmpPath) // Clean up temp file on error
	}()

	// Download
	resp, err := http.Get(url)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("bad status: %s", resp.Status)
	}

	// Hash the compressed stream using TeeReader
	hasher := sha256.New()
	compressedReader := io.TeeReader(resp.Body, hasher)

	// Decompress gzip stream from the tee reader
	gzReader, err := gzip.NewReader(compressedReader)
	if err != nil {
		return fmt.Errorf("failed to create gzip reader: %w", err)
	}
	defer gzReader.Close()

	if _, err := io.Copy(out, gzReader); err != nil {
		return fmt.Errorf("failed to decompress: %w", err)
	}

	// Verify checksum of the compressed data
	actualHash := hex.EncodeToString(hasher.Sum(nil))
	if actualHash != expectedHash {
		return fmt.Errorf("checksum mismatch: expected %s, got %s", expectedHash, actualHash)
	}

	out.Close()

	// Rename to final path
	return os.Rename(tmpPath, destPath)
}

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

// EnsureDefaultImages downloads default kernel and rootfs if not present
func (m *Manager) EnsureDefaultImages() error {
	kernelPath := filepath.Join(m.KernelDir, DefaultKernelName)
	rootfsPath := filepath.Join(m.RootfsDir, DefaultRootfsName)

	// Download kernel if not exists
	if _, err := os.Stat(kernelPath); os.IsNotExist(err) {
		fmt.Println("Downloading default kernel...")

		// Try GitHub releases first, fall back to static URL
		kernelURL := findLatestKernelURL()
		if kernelURL != "" {
			fmt.Println("  Found kernel in GitHub releases")
		} else {
			fmt.Println("  GitHub releases unavailable, using fallback URL")
			kernelURL = FallbackKernelURL
		}

		// Try to fetch checksum (best-effort)
		expectedHash, checksumErr := m.fetchChecksum(kernelURL)

		if err := m.downloadFile(kernelURL, kernelPath); err != nil {
			return fmt.Errorf("failed to download kernel: %w", err)
		}

		if checksumErr != nil {
			fmt.Println("  Warning: no checksum file available, skipping integrity verification")
		} else {
			if err := verifyFileChecksum(kernelPath, expectedHash); err != nil {
				os.Remove(kernelPath)
				return fmt.Errorf("kernel download integrity check failed: %w", err)
			}
			fmt.Println("  Checksum verified")
		}

		fmt.Println("Kernel downloaded successfully")
	}

	// Download rootfs if not exists
	if _, err := os.Stat(rootfsPath); os.IsNotExist(err) {
		fmt.Println("Downloading default rootfs (this may take a while)...")

		// Try GitHub releases first (gzipped), fall back to S3 URL
		rootfsURL := findLatestRootfsURL()
		if rootfsURL != "" {
			fmt.Println("  Found rootfs in GitHub releases")

			// Try to fetch checksum (best-effort)
			expectedHash, checksumErr := m.fetchChecksum(rootfsURL)

			if checksumErr != nil {
				// No checksum, download without verification
				if err := m.downloadAndDecompressGzip(rootfsURL, rootfsPath); err != nil {
					fmt.Printf("  GitHub download failed (%v), trying fallback URL\n", err)
					rootfsURL = ""
				} else {
					fmt.Println("  Warning: no checksum file available, skipping integrity verification")
				}
			} else {
				// Checksum available, download with verification
				if err := m.downloadAndDecompressGzipVerified(rootfsURL, rootfsPath, expectedHash); err != nil {
					fmt.Printf("  GitHub download failed (%v), trying fallback URL\n", err)
					rootfsURL = ""
				} else {
					fmt.Println("  Checksum verified")
				}
			}
		}

		if rootfsURL == "" {
			fmt.Println("  Using fallback URL")
			if err := m.downloadFile(FallbackRootfsURL, rootfsPath); err != nil {
				return fmt.Errorf("failed to download rootfs: %w", err)
			}
		}

		fmt.Println("Rootfs downloaded successfully")
	}

	return nil
}

// GetDefaultKernelPath returns the path to the default kernel
func (m *Manager) GetDefaultKernelPath() string {
	return filepath.Join(m.KernelDir, DefaultKernelName)
}

// GetDefaultRootfsPath returns the path to the default rootfs
func (m *Manager) GetDefaultRootfsPath() string {
	return filepath.Join(m.RootfsDir, DefaultRootfsName)
}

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
	if err := copyFile(srcPath, dstPath); err != nil {
		return "", fmt.Errorf("failed to copy rootfs: %w", err)
	}

	// Resize the rootfs if a size was specified. On failure the copy is
	// removed: a later start would otherwise reuse it as is and boot with
	// the unresized disk.
	if diskSizeMB > 0 {
		if err := GrowRootfs(dstPath, diskSizeMB); err != nil {
			os.Remove(dstPath)
			return "", err
		}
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

	fmt.Printf("Snapshotting VM '%s' rootfs as image '%s'...\n", vmName, imageName)

	if err := copyFile(srcPath, dstPath); err != nil {
		os.Remove(dstPath)
		return fmt.Errorf("failed to copy rootfs: %w", err)
	}

	// Run e2fsck before resize to ensure filesystem consistency
	fsckCmd := exec.Command("e2fsck", "-f", "-y", dstPath)
	if output, err := fsckCmd.CombinedOutput(); err != nil {
		// e2fsck returns 1 if it fixed errors, which is fine
		if exitErr, ok := err.(*exec.ExitError); ok && exitErr.ExitCode() > 1 {
			os.Remove(dstPath)
			return fmt.Errorf("filesystem check failed: %w: %s", err, string(output))
		}
	}

	// Shrink the filesystem to minimum size
	fmt.Println("Shrinking image to minimum size...")
	resizeCmd := exec.Command("resize2fs", "-M", dstPath)
	if output, err := resizeCmd.CombinedOutput(); err != nil {
		os.Remove(dstPath)
		return fmt.Errorf("failed to shrink filesystem: %w: %s", err, string(output))
	}

	// Truncate the file to match the shrunk filesystem size
	// resize2fs -M shrinks the filesystem but not the file
	blockCountCmd := exec.Command("dumpe2fs", "-h", dstPath)
	blockCountOutput, err := blockCountCmd.CombinedOutput()
	if err == nil {
		var blockCount, blockSize int64
		for _, line := range strings.Split(string(blockCountOutput), "\n") {
			if strings.HasPrefix(line, "Block count:") {
				fmt.Sscanf(strings.TrimPrefix(line, "Block count:"), "%d", &blockCount)
			}
			if strings.HasPrefix(line, "Block size:") {
				fmt.Sscanf(strings.TrimPrefix(line, "Block size:"), "%d", &blockSize)
			}
		}
		if blockCount > 0 && blockSize > 0 {
			newSize := blockCount * blockSize
			if err := os.Truncate(dstPath, newSize); err == nil {
				fmt.Printf("Truncated image file to %d MB\n", newSize/(1024*1024))
			}
		}
	}

	info, _ := os.Stat(dstPath)
	sizeMB := float64(info.Size()) / (1024 * 1024)
	fmt.Printf("Snapshot saved as '%s' (%.1f MB)\n", imageName, sizeMB)
	fmt.Printf("Use with: vmm create <name> --image %s\n", imageName)

	return nil
}

// ListKernels returns all available kernels
func (m *Manager) ListKernels() ([]string, error) {
	return listFiles(m.KernelDir)
}

// ListRootfs returns all available rootfs images
func (m *Manager) ListRootfs() ([]string, error) {
	return listFiles(m.RootfsDir)
}

// fetchChecksum tries to download a .sha256 checksum file for the given asset URL.
// Returns the hex-encoded SHA256 hash string, or an error if the checksum file
// is not available or cannot be parsed. Missing checksum files (HTTP 404) are
// expected for older releases and should be handled gracefully by callers.
func (m *Manager) fetchChecksum(assetURL string) (string, error) {
	checksumURL := assetURL + ".sha256"
	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Get(checksumURL)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("checksum file not found (HTTP %d)", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 256))
	if err != nil {
		return "", err
	}
	// Format: "<hash>  <filename>\n"
	parts := strings.Fields(strings.TrimSpace(string(data)))
	if len(parts) == 0 {
		return "", fmt.Errorf("empty checksum file")
	}
	return parts[0], nil
}

// verifyFileChecksum computes the SHA256 hash of the file at path and compares
// it against the expected hex-encoded hash. Returns an error on mismatch.
func verifyFileChecksum(path, expected string) error {
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("failed to open file for checksum verification: %w", err)
	}
	defer f.Close()

	hasher := sha256.New()
	if _, err := io.Copy(hasher, f); err != nil {
		return fmt.Errorf("failed to compute checksum: %w", err)
	}

	actual := hex.EncodeToString(hasher.Sum(nil))
	if actual != expected {
		return fmt.Errorf("checksum mismatch: expected %s, got %s", expected, actual)
	}
	return nil
}

// downloadFile downloads a file from URL to the specified path
func (m *Manager) downloadFile(url, destPath string) error {
	// Ensure directory exists
	dir := filepath.Dir(destPath)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}

	// Create temp file
	tmpPath := destPath + ".tmp"
	out, err := os.Create(tmpPath)
	if err != nil {
		return err
	}
	defer out.Close()

	// Download
	resp, err := http.Get(url)
	if err != nil {
		os.Remove(tmpPath)
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		os.Remove(tmpPath)
		return fmt.Errorf("bad status: %s", resp.Status)
	}

	// Copy with progress (simple version)
	_, err = io.Copy(out, resp.Body)
	if err != nil {
		os.Remove(tmpPath)
		return err
	}

	// Rename to final path
	return os.Rename(tmpPath, destPath)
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
	defer dstFile.Close()

	_, err = io.Copy(dstFile, srcFile)
	return err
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
		if !entry.IsDir() {
			files = append(files, entry.Name())
		}
	}
	return files, nil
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

// DefaultDNSServers are used when no custom DNS servers are specified
var DefaultDNSServers = []string{"8.8.8.8", "8.8.4.4", "1.1.1.1"}

// GuestSupport describes what a VM's rootfs offers the guest kernel.
type GuestSupport struct {
	// AppArmor is true if the rootfs has apparmor_parser. On an AppArmor
	// kernel without it, containerd and Docker can't load their profiles
	// and fail to create containers, so the VM should boot with apparmor=0.
	AppArmor bool
}

// PrepareRootfs readies a VM's rootfs for boot and reports what it offers.
// It removes container markers that images built before v0.17.1 still carry.
func PrepareRootfs(rootfsPath string) (GuestSupport, error) {
	mountPoint, err := os.MkdirTemp("", "vmm-rootfs-*")
	if err != nil {
		return GuestSupport{}, fmt.Errorf("failed to create mount point: %w", err)
	}
	defer os.RemoveAll(mountPoint)

	if output, err := exec.Command("mount", "-o", "loop", rootfsPath, mountPoint).CombinedOutput(); err != nil {
		return GuestSupport{}, fmt.Errorf("failed to mount rootfs: %w: %s", err, string(output))
	}
	defer func() { _ = exec.Command("umount", mountPoint).Run() }()

	return prepareRootfsDir(mountPoint), nil
}

// prepareRootfsDir is PrepareRootfs on the mounted rootfs at root.
func prepareRootfsDir(root string) GuestSupport {
	removeContainerMarkers(root)
	return GuestSupport{AppArmor: hasGuestFile(root, "usr/sbin/apparmor_parser") || hasGuestFile(root, "sbin/apparmor_parser")}
}

// hasGuestFile reports whether rel exists in the guest filesystem at root.
// It doesn't follow symlinks, which in the guest would resolve on the host
// (on merged-/usr images /sbin is one, and usr/sbin is checked anyway).
func hasGuestFile(root, rel string) bool {
	dir := root
	for _, part := range strings.Split(filepath.Dir(rel), "/") {
		dir = filepath.Join(dir, part)
		if fi, err := os.Lstat(dir); err != nil || !fi.IsDir() {
			return false
		}
	}
	fi, err := os.Lstat(filepath.Join(root, rel))
	return err == nil && fi.Mode().IsRegular()
}

// InjectDNSConfig injects DNS configuration into a rootfs image
// This mounts the ext4 image and writes /etc/resolv.conf
// If dnsServers is empty, default public DNS servers are used
func InjectDNSConfig(rootfsPath string, dnsServers []string) error {
	// Use defaults if no custom servers specified
	if len(dnsServers) == 0 {
		dnsServers = DefaultDNSServers
	}

	// Create a temporary mount point
	mountPoint, err := os.MkdirTemp("", "vmm-rootfs-*")
	if err != nil {
		return fmt.Errorf("failed to create mount point: %w", err)
	}
	defer os.RemoveAll(mountPoint)

	// Mount the rootfs image
	mountCmd := exec.Command("mount", "-o", "loop", rootfsPath, mountPoint)
	if output, err := mountCmd.CombinedOutput(); err != nil {
		return fmt.Errorf("failed to mount rootfs: %w: %s", err, string(output))
	}

	// Ensure we unmount even if there's an error
	defer func() {
		umountCmd := exec.Command("umount", mountPoint)
		umountCmd.Run() // Best effort unmount
	}()

	// Build resolv.conf content
	var resolvConf strings.Builder
	resolvConf.WriteString("# Generated by vmm\n")
	for _, server := range dnsServers {
		resolvConf.WriteString(fmt.Sprintf("nameserver %s\n", server))
	}

	resolvPath := filepath.Join(mountPoint, "etc", "resolv.conf")
	if err := os.WriteFile(resolvPath, []byte(resolvConf.String()), 0644); err != nil {
		return fmt.Errorf("failed to write resolv.conf: %w", err)
	}

	return nil
}

// MountEntry represents a mount point to add to fstab
type MountEntry struct {
	Device    string // e.g., /dev/vdb
	MountPath string // e.g., /mnt/code
	ReadOnly  bool
}

// InjectMountFstab adds mount entries to /etc/fstab in a rootfs image
// This mounts the rootfs, appends fstab entries, and creates mount directories
func InjectMountFstab(rootfsPath string, mounts []MountEntry) error {
	if len(mounts) == 0 {
		return nil
	}

	// Create a temporary mount point
	mountPoint, err := os.MkdirTemp("", "vmm-rootfs-*")
	if err != nil {
		return fmt.Errorf("failed to create mount point: %w", err)
	}
	defer os.RemoveAll(mountPoint)

	// Mount the rootfs image
	mountCmd := exec.Command("mount", "-o", "loop", rootfsPath, mountPoint)
	if output, err := mountCmd.CombinedOutput(); err != nil {
		return fmt.Errorf("failed to mount rootfs: %w: %s", err, string(output))
	}

	// Ensure we unmount even if there's an error
	defer func() {
		umountCmd := exec.Command("umount", mountPoint)
		umountCmd.Run()
	}()

	// Read existing fstab
	fstabPath := filepath.Join(mountPoint, "etc", "fstab")
	existingFstab, err := os.ReadFile(fstabPath)
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("failed to read fstab: %w", err)
	}

	// Remove any existing vmm mount entries (lines containing "# vmm-mount")
	lines := strings.Split(string(existingFstab), "\n")
	var cleanedLines []string
	for _, line := range lines {
		if !strings.Contains(line, "# vmm-mount") {
			cleanedLines = append(cleanedLines, line)
		}
	}
	// Remove trailing empty lines
	for len(cleanedLines) > 0 && cleanedLines[len(cleanedLines)-1] == "" {
		cleanedLines = cleanedLines[:len(cleanedLines)-1]
	}

	// Build new fstab content
	var newFstab strings.Builder
	newFstab.WriteString(strings.Join(cleanedLines, "\n"))
	if len(cleanedLines) > 0 {
		newFstab.WriteString("\n")
	}

	// Add mount entries
	for _, mount := range mounts {
		options := "defaults,nofail"
		if mount.ReadOnly {
			options = "defaults,nofail,ro"
		}
		// Add fstab entry with vmm-mount marker
		newFstab.WriteString(fmt.Sprintf("%s %s ext4 %s 0 2 # vmm-mount\n",
			mount.Device, mount.MountPath, options))

		// Create mount directory
		mountDir := filepath.Join(mountPoint, mount.MountPath)
		if err := os.MkdirAll(mountDir, 0755); err != nil {
			return fmt.Errorf("failed to create mount directory %s: %w", mount.MountPath, err)
		}
	}

	// Write updated fstab
	if err := os.WriteFile(fstabPath, []byte(newFstab.String()), 0644); err != nil {
		return fmt.Errorf("failed to write fstab: %w", err)
	}

	return installMountService(mountPoint, len(mounts) > 0)
}

const mountServiceName = "vmm-mounts.service"

// mountServiceUnit mounts the fstab entries once the guest is up. The rootfs
// images don't ship udev, so systemd never sees /dev/vdX as plugged and skips
// their fstab mounts at boot. "mount -a" leaves mounted filesystems alone, so
// this is a no-op in images that do have udev.
const mountServiceUnit = `# VMM generated: mounts host directories attached with --mount
[Unit]
Description=Mount vmm host directories
After=local-fs.target

[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=/bin/mount -a

[Install]
WantedBy=multi-user.target
`

// installMountService enables vmm-mounts.service in the mounted rootfs at
// root, or removes it when the VM no longer has mounts.
func installMountService(root string, enable bool) error {
	return installUnit(root, mountServiceName, mountServiceUnit, enable)
}

// installUnit writes a systemd unit into the mounted rootfs at root and
// enables it for multi-user.target, or removes it when enable is false.
func installUnit(root, name, unit string, enable bool) error {
	unitPath := filepath.Join(root, "etc", "systemd", "system", name)
	wantsDir := filepath.Join(root, "etc", "systemd", "system", "multi-user.target.wants")
	linkPath := filepath.Join(wantsDir, name)

	os.Remove(linkPath)
	if !enable {
		if err := os.Remove(unitPath); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("failed to remove %s: %w", name, err)
		}
		return nil
	}
	if err := os.MkdirAll(wantsDir, 0755); err != nil {
		return fmt.Errorf("failed to create %s: %w", wantsDir, err)
	}
	if err := os.WriteFile(unitPath, []byte(unit), 0644); err != nil {
		return fmt.Errorf("failed to write %s: %w", name, err)
	}
	if err := os.Symlink("/etc/systemd/system/"+name, linkPath); err != nil {
		return fmt.Errorf("failed to enable %s: %w", name, err)
	}
	return nil
}

const (
	powerButtonServiceName = "vmm-powerbutton.service"
	powerButtonScriptPath  = "/usr/local/sbin/vmm-powerbutton"
)

// powerButtonScript powers the guest off when its ACPI power button is
// pressed, which is how Cloud Hypervisor asks a guest to shut down.
// systemd-logind would do this, but it only watches buttons udev has tagged,
// and the rootfs images have no udev. devtmpfs creates /dev/input/eventN
// without it. Reads from an evdev device must fit a whole event, hence bs.
const powerButtonScript = `#!/bin/sh
# VMM generated: powers off when the ACPI power button is pressed
for dev in /sys/class/input/event*; do
	[ "$(cat "$dev/device/name" 2>/dev/null)" = "Power Button" ] || continue
	# Block until the button sends an event, then shut down cleanly.
	dd if="/dev/input/${dev##*/}" of=/dev/null bs=1024 count=1 status=none && exec systemctl poweroff
done
`

const powerButtonServiceUnit = `# VMM generated: powers off when the ACPI power button is pressed
[Unit]
Description=Power off on the ACPI power button
After=local-fs.target

[Service]
ExecStart=` + powerButtonScriptPath + `

[Install]
WantedBy=multi-user.target
`

// InjectPowerButtonService installs vmm-powerbutton.service into a rootfs
// image, so Cloud Hypervisor can shut the guest down cleanly. It needs a
// guest kernel with the ACPI button and evdev drivers (the nested profile);
// without them it exits at boot and stops fall back to signals.
func InjectPowerButtonService(rootfsPath string) error {
	mountPoint, err := os.MkdirTemp("", "vmm-rootfs-*")
	if err != nil {
		return fmt.Errorf("failed to create mount point: %w", err)
	}
	defer os.RemoveAll(mountPoint)

	if output, err := exec.Command("mount", "-o", "loop", rootfsPath, mountPoint).CombinedOutput(); err != nil {
		return fmt.Errorf("failed to mount rootfs: %w: %s", err, string(output))
	}
	defer func() { _ = exec.Command("umount", mountPoint).Run() }()

	return installPowerButtonService(mountPoint)
}

// installPowerButtonService writes the power button script and unit into
// the mounted rootfs at root.
func installPowerButtonService(root string) error {
	script := filepath.Join(root, powerButtonScriptPath)
	if err := os.MkdirAll(filepath.Dir(script), 0755); err != nil {
		return fmt.Errorf("failed to create %s: %w", filepath.Dir(script), err)
	}
	if err := os.WriteFile(script, []byte(powerButtonScript), 0755); err != nil {
		return fmt.Errorf("failed to write %s: %w", powerButtonScriptPath, err)
	}
	return installUnit(root, powerButtonServiceName, powerButtonServiceUnit, true)
}

// InjectSSHKey injects an SSH public key into a rootfs image
// This mounts the ext4 image and writes the key to /root/.ssh/authorized_keys
func InjectSSHKey(rootfsPath, sshPublicKey string) error {
	if sshPublicKey == "" {
		return nil
	}

	// Ensure the key ends with a newline
	sshPublicKey = strings.TrimSpace(sshPublicKey) + "\n"

	// Create a temporary mount point
	mountPoint, err := os.MkdirTemp("", "vmm-rootfs-*")
	if err != nil {
		return fmt.Errorf("failed to create mount point: %w", err)
	}
	defer os.RemoveAll(mountPoint)

	// Mount the rootfs image
	mountCmd := exec.Command("mount", "-o", "loop", rootfsPath, mountPoint)
	if output, err := mountCmd.CombinedOutput(); err != nil {
		return fmt.Errorf("failed to mount rootfs: %w: %s", err, string(output))
	}

	// Ensure we unmount even if there's an error
	defer func() {
		umountCmd := exec.Command("umount", mountPoint)
		umountCmd.Run() // Best effort unmount
	}()

	// Create /root/.ssh directory if it doesn't exist
	sshDir := filepath.Join(mountPoint, "root", ".ssh")
	if err := os.MkdirAll(sshDir, 0700); err != nil {
		return fmt.Errorf("failed to create .ssh directory: %w", err)
	}

	// Merge with any keys already present in the rootfs image
	authKeysPath := filepath.Join(sshDir, "authorized_keys")
	existing, _ := os.ReadFile(authKeysPath)
	merged := strings.TrimSpace(string(existing))
	if merged != "" {
		merged += "\n"
	}
	merged += sshPublicKey
	if err := os.WriteFile(authKeysPath, []byte(merged), 0600); err != nil {
		return fmt.Errorf("failed to write authorized_keys: %w", err)
	}

	// Ensure correct ownership (root:root = 0:0)
	if err := os.Chown(sshDir, 0, 0); err != nil {
		return fmt.Errorf("failed to set .ssh ownership: %w", err)
	}
	if err := os.Chown(authKeysPath, 0, 0); err != nil {
		return fmt.Errorf("failed to set authorized_keys ownership: %w", err)
	}

	return nil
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

// AvailableRelease represents a downloadable asset from GitHub releases
type AvailableRelease struct {
	Tag         string // e.g. "kernel-6.1.172"
	AssetName   string // e.g. "vmlinux.bin"
	DownloadURL string
	LocalName   string // name it will be saved as locally
	Type        string // "kernel" or "rootfs"
	Description string
	Downloaded  bool // whether already present locally
	// Published is when the release asset was last uploaded. Kernels are
	// re-released as -rN and k8s rootfs images replaced in place.
	Published time.Time
	// Outdated is set when the local copy predates Published.
	Outdated bool
}

// fetchReleases returns the project's GitHub releases, newest first.
func fetchReleases() ([]ghRelease, error) {
	client := &http.Client{Timeout: 15 * time.Second}

	var releases []ghRelease
	for page := 1; page <= 5; page++ {
		url := fmt.Sprintf("%s?per_page=100&page=%d", GitHubAPI, page)
		resp, err := client.Get(url)
		if err != nil {
			return nil, fmt.Errorf("failed to query GitHub: %w", err)
		}

		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			return nil, fmt.Errorf("GitHub API returned %s", resp.Status)
		}

		var pageReleases []ghRelease
		if err := json.NewDecoder(resp.Body).Decode(&pageReleases); err != nil {
			resp.Body.Close()
			return nil, fmt.Errorf("failed to parse GitHub response: %w", err)
		}
		resp.Body.Close()

		releases = append(releases, pageReleases...)
		if len(pageReleases) < 100 {
			break
		}
	}
	return releases, nil
}

// ListAvailableReleases queries GitHub for all downloadable kernel and rootfs releases
func (m *Manager) ListAvailableReleases() ([]AvailableRelease, error) {
	releases, err := fetchReleases()
	if err != nil {
		return nil, err
	}
	m.saveReleaseCache(releases)
	return m.availableReleases(releases), nil
}

// availableReleases picks the newest downloadable release of each kernel
// and rootfs (each k8s minor version for k8s rootfs) and compares it with
// the local copy.
func (m *Manager) availableReleases(releases []ghRelease) []AvailableRelease {
	type releaseSpec struct {
		prefix    string
		asset     string
		localName string
		typ       string
		descFn    func(string) string
	}

	// Kernels released for several LTS series: this series gets the
	// spec's local name, the others <local name>-<series>, as their
	// release notes name them.
	defaultSeries := map[string]string{
		"security-kernel-": "6.12",
		"kasan-kernel-":    "6.12",
	}

	specs := []releaseSpec{
		{"kernel-", "vmlinux.bin", DefaultKernelName, "kernel",
			func(tag string) string { return "General-purpose VM kernel (" + tag + ")" }},
		{"k8s-kernel-", "k8s-vmlinux.bin", "k8s-kernel", "kernel",
			func(tag string) string { return "Kubernetes cluster kernel (" + tag + ", Cilium/BPF)" }},
		{"security-kernel-", "security-vmlinux.bin", "security-kernel", "kernel",
			func(tag string) string { return "Security testing kernel (" + tag + ", broad module coverage)" }},
		{"kasan-kernel-", "kasan-vmlinux.bin", "kasan-kernel", "kernel",
			func(tag string) string { return "KASAN security kernel (" + tag + ", memory sanitizer)" }},
		{"nested-kernel-", "nested-vmlinux.bin", "nested-kernel", "kernel",
			func(tag string) string { return "Nested virtualization kernel (" + tag + ", KVM)" }},
		{"cifs-vuln-kernel-", "cifs-vuln-vmlinux.bin", "cifs-vuln-kernel", "kernel",
			func(tag string) string { return "CIFS vuln testing kernel (" + tag + ", CVE-2026-46243)" }},
		{"rootfs-", "rootfs.ext4.gz", "rootfs", "rootfs",
			func(tag string) string { return "Ubuntu 24.04 base rootfs (" + tag + ")" }},
		{"k8s-rootfs-", "k8s-rootfs.ext4.gz", "", "rootfs",
			func(tag string) string { return "Kubernetes rootfs (" + tag + ", kubeadm/containerd)" }},
		{"security-rootfs-", "security-rootfs.ext4.gz", "security-rootfs", "rootfs",
			func(_ string) string { return "Security rootfs (Ubuntu 26.04, container/K8s tools)" }},
		{"dev-rootfs-", "dev-rootfs.ext4.gz", "dev-rootfs", "rootfs",
			func(_ string) string { return "Dev rootfs (Ubuntu 26.04, development tools)" }},
	}

	seen := make(map[string]bool)
	var result []AvailableRelease

	for _, rel := range releases {
		for _, spec := range specs {
			if !strings.HasPrefix(rel.TagName, spec.prefix) {
				continue
			}
			// The newest release of each artifact (each series of a
			// multi-series kernel) wins; releases are newest first.
			seenKey := spec.prefix
			localName := spec.localName
			if def, ok := defaultSeries[spec.prefix]; ok {
				series := kernelSeries(strings.TrimPrefix(rel.TagName, spec.prefix))
				if series == "" {
					continue
				}
				seenKey += series
				if series != def {
					localName += "-" + series
				}
			}
			if localName != "" && seen[seenKey] {
				continue
			}
			for _, asset := range rel.Assets {
				if asset.Name != spec.asset {
					continue
				}
				if localName == "" && spec.prefix == "k8s-rootfs-" {
					version := strings.TrimPrefix(rel.TagName, "k8s-rootfs-")
					localName = "k8s-" + version
					// Only show latest patch per minor version (e.g., latest 1.36.x)
					parts := strings.SplitN(version, ".", 3)
					if len(parts) >= 2 {
						minorKey := spec.prefix + parts[0] + "." + parts[1]
						if seen[minorKey] {
							continue
						}
						seen[minorKey] = true
					}
				}

				localTime, downloaded := m.localModTime(spec.typ, localName)

				result = append(result, AvailableRelease{
					Tag:         rel.TagName,
					AssetName:   asset.Name,
					DownloadURL: asset.BrowserDownloadURL,
					LocalName:   localName,
					Type:        spec.typ,
					Description: spec.descFn(rel.TagName),
					Downloaded:  downloaded,
					Published:   asset.UpdatedAt,
					Outdated:    downloaded && localTime.Before(asset.UpdatedAt),
				})
				seen[seenKey] = true
			}
		}
	}

	return result
}

// kernelSeries returns the LTS series of a kernel release version
// ("6.12.113-r3" -> "6.12"), or "".
func kernelSeries(version string) string {
	parts := strings.SplitN(version, ".", 3)
	if len(parts) < 3 {
		return ""
	}
	return parts[0] + "." + parts[1]
}

// FindReleaseURL looks up a release download URL by tag and asset type (kernel or rootfs).
// It queries GitHub for available releases and returns the URL for the matching entry.
func (m *Manager) FindReleaseURL(tag, assetType string) (string, error) {
	releases, err := m.ListAvailableReleases()
	if err != nil {
		return "", fmt.Errorf("failed to list releases: %w", err)
	}
	for _, rel := range releases {
		if rel.Tag == tag && rel.Type == assetType {
			return rel.DownloadURL, nil
		}
	}
	return "", fmt.Errorf("release %q (type %s) not found", tag, assetType)
}

// DownloadKernelFromRelease downloads a kernel from a GitHub release URL
// and verifies its SHA256 checksum if a .sha256 file is available.
func (m *Manager) DownloadKernelFromRelease(url, localName string) error {
	destPath := filepath.Join(m.KernelDir, localName)
	if err := os.MkdirAll(m.KernelDir, 0755); err != nil {
		return fmt.Errorf("failed to create kernel directory: %w", err)
	}

	// Try to fetch checksum (best-effort for old releases)
	expectedHash, checksumErr := m.fetchChecksum(url)

	if err := m.downloadFile(url, destPath); err != nil {
		return err
	}

	if checksumErr != nil {
		fmt.Println("  Warning: no checksum file available, skipping integrity verification")
	} else {
		if err := verifyFileChecksum(destPath, expectedHash); err != nil {
			os.Remove(destPath)
			return fmt.Errorf("kernel download integrity check failed: %w", err)
		}
		fmt.Println("  Checksum verified")
	}

	return nil
}

// DownloadRootfsFromRelease downloads a rootfs from a GitHub release URL (gzipped)
// and verifies its SHA256 checksum if a .sha256 file is available.
// The checksum covers the compressed (.gz) data, not the decompressed content.
func (m *Manager) DownloadRootfsFromRelease(url, localName string) error {
	destPath := filepath.Join(m.RootfsDir, localName+".ext4")
	if err := os.MkdirAll(m.RootfsDir, 0755); err != nil {
		return fmt.Errorf("failed to create rootfs directory: %w", err)
	}

	// Try to fetch checksum (best-effort for old releases)
	expectedHash, checksumErr := m.fetchChecksum(url)

	if checksumErr != nil {
		// No checksum available, download without verification
		if err := m.downloadAndDecompressGzip(url, destPath); err != nil {
			return err
		}
		fmt.Println("  Warning: no checksum file available, skipping integrity verification")
	} else {
		// Checksum available, verify the compressed stream
		if err := m.downloadAndDecompressGzipVerified(url, destPath, expectedHash); err != nil {
			return err
		}
		fmt.Println("  Checksum verified")
	}

	return nil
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

// ImportKernel imports a custom kernel binary
// It validates that the file is a valid ELF executable for the correct architecture
func (m *Manager) ImportKernel(srcPath, name string, force bool) error {
	destPath := filepath.Join(m.KernelDir, name)

	// Check if kernel already exists
	if _, err := os.Stat(destPath); err == nil {
		if !force {
			return fmt.Errorf("kernel '%s' already exists. Use --force to overwrite", name)
		}
	}

	// Validate the kernel is a valid ELF binary
	if err := validateKernelBinary(srcPath); err != nil {
		return fmt.Errorf("invalid kernel binary: %w", err)
	}

	// Ensure kernel directory exists
	if err := os.MkdirAll(m.KernelDir, 0755); err != nil {
		return fmt.Errorf("failed to create kernel directory: %w", err)
	}

	// Copy the kernel
	fmt.Printf("Importing kernel '%s' from %s...\n", name, srcPath)
	if err := copyFile(srcPath, destPath); err != nil {
		return fmt.Errorf("failed to copy kernel: %w", err)
	}

	// Get file info for size
	info, err := os.Stat(destPath)
	if err != nil {
		return fmt.Errorf("failed to stat kernel: %w", err)
	}

	fmt.Printf("Successfully imported kernel '%s'\n", name)
	fmt.Printf("  Path: %s\n", destPath)
	fmt.Printf("  Size: %.2f MB\n", float64(info.Size())/(1024*1024))
	return nil
}

// validateKernelBinary checks that a file is a valid kernel ELF binary
func validateKernelBinary(path string) error {
	// Open the ELF file
	f, err := elf.Open(path)
	if err != nil {
		return fmt.Errorf("not a valid ELF binary: %w", err)
	}
	defer f.Close()

	// Check that it's an executable
	if f.Type != elf.ET_EXEC {
		return fmt.Errorf("not an executable (type: %s)", f.Type)
	}

	// Check architecture matches host
	var expectedArch elf.Machine
	switch runtime.GOARCH {
	case "amd64":
		expectedArch = elf.EM_X86_64
	case "arm64":
		expectedArch = elf.EM_AARCH64
	default:
		return fmt.Errorf("unsupported architecture: %s", runtime.GOARCH)
	}

	if f.Machine != expectedArch {
		return fmt.Errorf("architecture mismatch: kernel is %s, host is %s", f.Machine, expectedArch)
	}

	return nil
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

// KernelExists checks if a kernel with the given name exists
func (m *Manager) KernelExists(name string) bool {
	path := filepath.Join(m.KernelDir, name)
	_, err := os.Stat(path)
	return err == nil
}

// GetKernelPath returns the full path to a kernel
// If name is empty, returns the default kernel path
func (m *Manager) GetKernelPath(name string) string {
	if name == "" {
		return m.GetDefaultKernelPath()
	}
	return filepath.Join(m.KernelDir, name)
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
		if entry.IsDir() {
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
