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
	"syscall"

	"github.com/raesene/baremetalvmm/scripts"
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
	unlock, err := m.lockImages("importing kernel '" + name + "'")
	if err != nil {
		return err
	}
	defer unlock()
	if err := writeImage(destPath, func(tmp string) error { return copyFile(srcPath, tmp) }); err != nil {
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
	defer func() { _ = f.Close() }()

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
	// Not RemoveAll: nothing should be mounted in here, but if something is,
	// its contents must survive this
	defer func() {
		if output, err := exec.Command("rm", "-rf", "--one-file-system", tmpDir).CombinedOutput(); err != nil {
			fmt.Fprintf(os.Stderr, "Warning: failed to remove %s: %v: %s\n", tmpDir, err, output)
		}
	}()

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
	root, err := os.OpenRoot(exportDir)
	if err != nil {
		return fmt.Errorf("failed to open export: %w", err)
	}
	defer func() { _ = root.Close() }()
	removeContainerMarkers(root)

	// Step 2: Install systemd and SSH if not present
	fmt.Println("  Configuring rootfs for Firecracker...")
	if err := configureRootfsForFirecracker(root); err != nil {
		return fmt.Errorf("failed to configure rootfs: %w", err)
	}

	// A mount left in the rootfs would be missing from the image, or worse,
	// be the host's
	mountinfo, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return fmt.Errorf("failed to check for mounts: %w", err)
	}
	if err := checkNoMounts(string(mountinfo), exportDir); err != nil {
		return fmt.Errorf("rootfs is not ready to copy: %w", err)
	}

	// Step 3: Create the ext4 image
	fmt.Printf("  Creating %dMB ext4 image...\n", sizeMB)
	unlock, err := m.lockImages("importing image '" + imageName + "'")
	if err != nil {
		return err
	}
	defer unlock()
	if m.ImageExists(imageName) { // created while this was working
		return fmt.Errorf("image '%s' already exists at %s", imageName, destPath)
	}
	if err := writeImage(destPath, func(tmp string) error { return createExt4Image(tmp, exportDir, sizeMB) }); err != nil {
		return fmt.Errorf("failed to create ext4 image: %w", err)
	}

	fmt.Printf("Successfully imported '%s' as '%s'\n", dockerImage, imageName)
	fmt.Printf("  Image path: %s\n", destPath)
	return nil
}

// configureRootfsForFirecracker prepares a container's filesystem at root to
// boot as a VM. It runs the image's own apt-get as root, so importing an image
// means trusting it. Its files are still only written through root, since a
// symlink to an absolute path would otherwise lead to the host's file.
func configureRootfsForFirecracker(root *os.Root) error {
	if _, err := root.Stat("etc/debian_version"); err != nil {
		if _, err := root.Stat("etc/apt"); err != nil {
			return errors.New("only Debian/Ubuntu-based images are currently supported")
		}
	}
	if err := installGuestPackages(root); err != nil {
		return err
	}
	return configureGuest(root)
}

// rootfsCommand returns a command that runs in the root filesystem at dir, in
// its own mount and PID namespaces (see scripts/rootfs-chroot.sh), so nothing
// it does to mounts reaches the host. It is killed if vmm dies, or if the
// calling thread ends: hold runtime.LockOSThread until it has finished.
func rootfsCommand(dir string, args ...string) *exec.Cmd {
	cmd := exec.Command("sh", append([]string{"-c", scripts.RootfsChroot, "rootfs-chroot.sh", dir}, args...)...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	return cmd
}

// checkNoMounts returns an error if anything is mounted at or below dir,
// according to mountinfo (the contents of /proc/self/mountinfo).
func checkNoMounts(mountinfo, dir string) error {
	unescape := strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`)
	for line := range strings.Lines(mountinfo) {
		fields := strings.Fields(line)
		if len(fields) < 5 {
			continue
		}
		if target := unescape.Replace(fields[4]); target == dir || strings.HasPrefix(target, dir+"/") {
			return fmt.Errorf("%s is still mounted", target)
		}
	}
	return nil
}

// installGuestPackages installs what a VM needs and a container image lacks.
func installGuestPackages(root *os.Root) error {
	for _, dir := range []string{"dev", "proc", "sys", "run", "tmp", "var/run", "var/log"} {
		// Often there, and var/run is usually a link to /run
		if _, err := root.Lstat(dir); err == nil {
			continue
		}
		if err := root.MkdirAll(dir, 0755); err != nil {
			return fmt.Errorf("failed to create %s: %w", dir, err)
		}
	}

	// DNS for the package installation
	resolvConf, err := os.ReadFile("/etc/resolv.conf")
	if err != nil {
		resolvConf = []byte("nameserver 8.8.8.8\n")
	}
	_ = root.Remove("etc/resolv.conf") // often a symlink
	if err := writeGuestFile(root, "etc/resolv.conf", resolvConf, 0644); err != nil {
		return fmt.Errorf("failed to write resolv.conf: %w", err)
	}

	fmt.Println("  Installing systemd and openssh-server (this may take a while)...")
	apt := func(args ...string) error {
		// The command is killed when the thread that started it ends
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		cmd := rootfsCommand(root.Name(), append([]string{"apt-get"}, args...)...)
		cmd.Env = append(os.Environ(), "DEBIAN_FRONTEND=noninteractive", "PATH=/usr/sbin:/usr/bin:/sbin:/bin")
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		return cmd.Run()
	}
	if err := apt("update", "-qq"); err != nil {
		return fmt.Errorf("apt-get update failed: %w", err)
	}
	if err := apt("install", "-qq", "-y", "--no-install-recommends",
		"systemd", "systemd-sysv", "openssh-server", "iproute2", "iputils-ping", "dbus"); err != nil {
		return fmt.Errorf("apt-get install failed: %w", err)
	}
	// Only to make the image smaller
	_ = apt("clean")
	_ = root.RemoveAll("var/lib/apt/lists")
	return nil
}

const serialConsoleUnit = `[Unit]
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

// guestNetworkConf only brings eth0 up: the kernel's ip= parameter sets its
// address.
const guestNetworkConf = `[Match]
Name=eth0

[Network]
DHCP=no
`

// configureGuest sets up the console, SSH, network and root account of the
// filesystem at root.
func configureGuest(root *os.Root) error {
	if err := installUnit(root, "serial-getty@ttyS0.service", serialConsoleUnit, true); err != nil {
		return err
	}
	// SSH might be named ssh or sshd depending on the distro
	ssh := "sshd.service"
	if _, err := root.Stat("lib/systemd/system/ssh.service"); err == nil {
		ssh = "ssh.service"
	}
	for link, unit := range map[string]string{"ssh.service": ssh, "systemd-networkd.service": "systemd-networkd.service"} {
		// Installing the package usually enabled it already
		err := root.Symlink("/lib/systemd/system/"+unit, "etc/systemd/system/multi-user.target.wants/"+link)
		if err != nil && !errors.Is(err, os.ErrExist) {
			return fmt.Errorf("failed to enable %s: %w", unit, err)
		}
	}

	if err := root.MkdirAll("etc/systemd/network", 0755); err != nil {
		return fmt.Errorf("failed to create network configuration: %w", err)
	}
	for name, content := range map[string]string{
		"etc/fstab":                           "# /etc/fstab - VMM generated\n/dev/vda / ext4 defaults 0 1\n",
		"etc/hostname":                        "vmm-guest\n",
		"etc/systemd/network/10-eth0.network": guestNetworkConf,
	} {
		if err := writeGuestFile(root, name, []byte(content), 0644); err != nil {
			return fmt.Errorf("failed to write %s: %w", name, err)
		}
	}
	if err := editGuestFile(root, "etc/ssh/sshd_config", permitRootKeys); err != nil {
		return err
	}
	return editGuestFile(root, "etc/shadow", lockRootPassword)
}

// editGuestFile changes a guest file, if it exists, keeping its permissions.
func editGuestFile(root *os.Root, name string, edit func(string) string) error {
	data, err := readGuestFile(root, name)
	if err == nil && data != nil {
		err = writeGuestFile(root, name, []byte(edit(string(data))), 0600)
	}
	if err != nil {
		return fmt.Errorf("failed to edit %s: %w", name, err)
	}
	return nil
}

// permitRootKeys makes an sshd_config allow root to log in with a key only.
func permitRootKeys(conf string) string {
	if !strings.Contains(conf, "PermitRootLogin") {
		return conf + "\nPermitRootLogin prohibit-password\n"
	}
	conf = strings.ReplaceAll(conf, "PermitRootLogin no", "PermitRootLogin prohibit-password")
	return strings.ReplaceAll(conf, "#PermitRootLogin", "PermitRootLogin")
}

// lockRootPassword sets root's password in /etc/shadow to '*', which none
// matches but which still allows logins with an SSH key.
func lockRootPassword(shadow string) string {
	lines := strings.Split(shadow, "\n")
	for i, line := range lines {
		if parts := strings.SplitN(line, ":", 3); len(parts) == 3 && parts[0] == "root" {
			lines[i] = "root:*:" + parts[2]
		}
	}
	return strings.Join(lines, "\n")
}

// createExt4Image creates an ext4 image file from a directory
func createExt4Image(imagePath, sourceDir string, sizeMB int) (err error) {
	if output, err := exec.Command("truncate", "-s", fmt.Sprintf("%dM", sizeMB), imagePath).CombinedOutput(); err != nil {
		return fmt.Errorf("failed to create image file: %w: %s", err, output)
	}
	if output, err := exec.Command("mkfs.ext4", "-F", "-L", "rootfs", imagePath).CombinedOutput(); err != nil {
		return fmt.Errorf("failed to create ext4 filesystem: %w: %s", err, output)
	}

	mountPoint, err := os.MkdirTemp("", "vmm-mount-*")
	if err != nil {
		return fmt.Errorf("failed to create mount point: %w", err)
	}
	defer os.Remove(mountPoint) // not RemoveAll: if umount fails, the image is still mounted here
	if output, err := exec.Command("mount", "-o", "loop", imagePath, mountPoint).CombinedOutput(); err != nil {
		return fmt.Errorf("failed to mount image: %w: %s", err, output)
	}
	defer func() {
		if output, uerr := exec.Command("umount", mountPoint).CombinedOutput(); uerr != nil {
			err = errors.Join(err, fmt.Errorf("failed to unmount image: %w: %s", uerr, output))
		}
	}()

	// tar preserves permissions and special files
	tarCreate := exec.Command("tar", "--one-file-system", "-cf", "-", "-C", sourceDir, ".")
	tarExtract := exec.Command("tar", "-xf", "-", "-C", mountPoint)
	tarExtract.Stderr = os.Stderr // says when the image is too small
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
	output, err := exec.Command(name, args...).Output()
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return "", fmt.Errorf("%w: %s", err, exitErr.Stderr)
	}
	return string(output), err
}
