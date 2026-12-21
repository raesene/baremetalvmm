package image

import (
	"debug/elf"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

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
	exportRoot, err := os.OpenRoot(exportDir)
	if err != nil {
		return fmt.Errorf("failed to open export: %w", err)
	}
	removeContainerMarkers(exportRoot)
	_ = exportRoot.Close()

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
	defer os.Remove(mountPoint) // not RemoveAll: if umount fails, the image is still mounted here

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
