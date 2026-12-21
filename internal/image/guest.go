package image

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// This file edits VM root filesystems from the host. Whoever is root in a
// guest controls everything on its disk, and vmm runs as root on the host, so
// a plain os.WriteFile under the mount point would follow a guest's symlink
// (/etc/resolv.conf -> /etc/passwd) to a host file. All access goes through
// an os.Root, which refuses any path that leaves the guest filesystem.

// DefaultDNSServers are used when no custom DNS servers are specified
var DefaultDNSServers = []string{"8.8.8.8", "8.8.4.4", "1.1.1.1"}

// GuestSupport describes what a VM's rootfs offers the guest kernel.
type GuestSupport struct {
	// AppArmor is true if the rootfs has apparmor_parser. On an AppArmor
	// kernel without it, containerd and Docker can't load their profiles
	// and fail to create containers, so the VM should boot with apparmor=0.
	AppArmor bool
}

// withGuestFS mounts a rootfs image, runs fn on it and unmounts it again. A
// failed unmount is an error: the image must not be booted while mounted.
func withGuestFS(rootfsPath string, fn func(root *os.Root) error) (err error) {
	mountPoint, err := os.MkdirTemp("", "vmm-rootfs-*")
	if err != nil {
		return fmt.Errorf("failed to create mount point: %w", err)
	}
	// Not RemoveAll: if the unmount fails, the guest's files are still here.
	defer os.Remove(mountPoint)

	// nodev: a device node on the guest's disk must not reach a host device.
	if output, err := exec.Command("mount", "-o", "loop,nodev,nosuid,noexec", rootfsPath, mountPoint).CombinedOutput(); err != nil {
		return fmt.Errorf("failed to mount rootfs: %w: %s", err, string(output))
	}
	defer func() {
		if output, uerr := exec.Command("umount", mountPoint).CombinedOutput(); uerr != nil {
			err = errors.Join(err, fmt.Errorf("failed to unmount rootfs: %w: %s", uerr, string(output)))
		}
	}()

	root, err := os.OpenRoot(mountPoint)
	if err != nil {
		return fmt.Errorf("failed to open rootfs: %w", err)
	}
	defer func() { _ = root.Close() }()
	return fn(root)
}

// readGuestFile returns a guest file's contents, or nil if it doesn't exist.
// Anything that isn't a regular file inside the guest (a symlink out of it, a
// FIFO) counts as absent; writeGuestFile replaces it.
func readGuestFile(root *os.Root, name string) ([]byte, error) {
	if fi, err := root.Stat(name); err != nil || !fi.Mode().IsRegular() {
		return nil, nil //nolint:nilerr // unreadable as a guest file means absent
	}
	return root.ReadFile(name)
}

// writeGuestFile writes a guest file, replacing whatever is at name if it
// isn't a regular file inside the guest, such as a symlink to a host path.
func writeGuestFile(root *os.Root, name string, data []byte, perm os.FileMode) error {
	if fi, err := root.Stat(name); err != nil || !fi.Mode().IsRegular() {
		if _, err := root.Lstat(name); err == nil {
			if err := root.Remove(name); err != nil {
				return err
			}
		}
	}
	return root.WriteFile(name, data, perm)
}

// PrepareRootfs readies a VM's rootfs for boot and reports what it offers.
// It removes container markers that images built before v0.17.1 still carry.
func PrepareRootfs(rootfsPath string) (GuestSupport, error) {
	var support GuestSupport
	err := withGuestFS(rootfsPath, func(root *os.Root) error {
		support = prepareRootfsDir(root)
		return nil
	})
	return support, err
}

// prepareRootfsDir is PrepareRootfs on the mounted rootfs at root.
func prepareRootfsDir(root *os.Root) GuestSupport {
	removeContainerMarkers(root)
	return GuestSupport{AppArmor: hasGuestFile(root.Name(), "usr/sbin/apparmor_parser") || hasGuestFile(root.Name(), "sbin/apparmor_parser")}
}

// removeContainerMarkers deletes the files docker (/.dockerenv) and podman
// (/run/.containerenv) add to every exported container. Left in a rootfs they
// make systemd-detect-virt report a container inside the VM, so systemd skips
// container-unsafe setup such as mounting securityfs, and AppArmor won't start.
func removeContainerMarkers(root *os.Root) {
	for _, marker := range []string{".dockerenv", "run/.containerenv"} {
		_ = root.Remove(marker)
	}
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

// InjectDNSConfig writes /etc/resolv.conf in a rootfs image. If dnsServers is
// empty, default public DNS servers are used.
func InjectDNSConfig(rootfsPath string, dnsServers []string) error {
	return withGuestFS(rootfsPath, func(root *os.Root) error {
		return writeResolvConf(root, dnsServers)
	})
}

func writeResolvConf(root *os.Root, dnsServers []string) error {
	if len(dnsServers) == 0 {
		dnsServers = DefaultDNSServers
	}
	var conf strings.Builder
	conf.WriteString("# Generated by vmm\n")
	for _, server := range dnsServers {
		fmt.Fprintf(&conf, "nameserver %s\n", server)
	}
	if err := writeGuestFile(root, "etc/resolv.conf", []byte(conf.String()), 0644); err != nil {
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

// InjectMountFstab writes mount entries to /etc/fstab in a rootfs image,
// replacing those from an earlier start, and creates their mount directories.
func InjectMountFstab(rootfsPath string, mounts []MountEntry) error {
	if len(mounts) == 0 {
		return nil
	}
	return withGuestFS(rootfsPath, func(root *os.Root) error {
		return writeMountFstab(root, mounts)
	})
}

func writeMountFstab(root *os.Root, mounts []MountEntry) error {
	existing, err := readGuestFile(root, "etc/fstab")
	if err != nil {
		return fmt.Errorf("failed to read fstab: %w", err)
	}

	// Drop the vmm entries of an earlier start (marked "# vmm-mount")
	var fstab strings.Builder
	if kept := strings.TrimRight(string(existing), "\n"); kept != "" {
		for line := range strings.SplitSeq(kept, "\n") {
			if !strings.Contains(line, "# vmm-mount") {
				fstab.WriteString(line + "\n")
			}
		}
	}

	for _, mount := range mounts {
		options := "defaults,nofail"
		if mount.ReadOnly {
			options = "defaults,nofail,ro"
		}
		fmt.Fprintf(&fstab, "%s %s ext4 %s 0 2 # vmm-mount\n", mount.Device, mount.MountPath, options)

		if err := root.MkdirAll(strings.TrimPrefix(mount.MountPath, "/"), 0755); err != nil {
			return fmt.Errorf("failed to create mount directory %s: %w", mount.MountPath, err)
		}
	}

	if err := writeGuestFile(root, "etc/fstab", []byte(fstab.String()), 0644); err != nil {
		return fmt.Errorf("failed to write fstab: %w", err)
	}
	return installMountService(root, true)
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
func installMountService(root *os.Root, enable bool) error {
	return installUnit(root, mountServiceName, mountServiceUnit, enable)
}

// installUnit writes a systemd unit into the mounted rootfs at root and
// enables it for multi-user.target, or removes it when enable is false.
func installUnit(root *os.Root, name, unit string, enable bool) error {
	const unitDir = "etc/systemd/system"
	const wantsDir = unitDir + "/multi-user.target.wants"
	unitPath := unitDir + "/" + name
	linkPath := wantsDir + "/" + name

	_ = root.Remove(linkPath)
	if !enable {
		if err := root.Remove(unitPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("failed to remove %s: %w", name, err)
		}
		return nil
	}
	if err := root.MkdirAll(wantsDir, 0755); err != nil {
		return fmt.Errorf("failed to create %s: %w", wantsDir, err)
	}
	if err := writeGuestFile(root, unitPath, []byte(unit), 0644); err != nil {
		return fmt.Errorf("failed to write %s: %w", name, err)
	}
	if err := root.Symlink("/"+unitPath, linkPath); err != nil {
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
	return withGuestFS(rootfsPath, installPowerButtonService)
}

// installPowerButtonService writes the power button script and unit into
// the mounted rootfs at root.
func installPowerButtonService(root *os.Root) error {
	script := strings.TrimPrefix(powerButtonScriptPath, "/")
	if err := root.MkdirAll(filepath.Dir(script), 0755); err != nil {
		return fmt.Errorf("failed to create %s: %w", filepath.Dir(script), err)
	}
	if err := writeGuestFile(root, script, []byte(powerButtonScript), 0755); err != nil {
		return fmt.Errorf("failed to write %s: %w", powerButtonScriptPath, err)
	}
	return installUnit(root, powerButtonServiceName, powerButtonServiceUnit, true)
}

// InjectSSHKey adds SSH public keys to root's authorized_keys in a rootfs
// image, alongside any already there.
func InjectSSHKey(rootfsPath, sshPublicKey string) error {
	if sshPublicKey == "" {
		return nil
	}
	return withGuestFS(rootfsPath, func(root *os.Root) error {
		return writeAuthorizedKeys(root, sshPublicKey)
	})
}

func writeAuthorizedKeys(root *os.Root, keys string) error {
	const sshDir = "root/.ssh"
	const authKeysPath = sshDir + "/authorized_keys"
	if err := root.MkdirAll(sshDir, 0700); err != nil {
		return fmt.Errorf("failed to create .ssh directory: %w", err)
	}
	existing, err := readGuestFile(root, authKeysPath)
	if err != nil {
		return fmt.Errorf("failed to read authorized_keys: %w", err)
	}
	if err := writeGuestFile(root, authKeysPath, []byte(mergeKeys(string(existing), keys)), 0600); err != nil {
		return fmt.Errorf("failed to write authorized_keys: %w", err)
	}

	// Ensure correct ownership (root:root = 0:0)
	for _, p := range []string{sshDir, authKeysPath} {
		if err := root.Chown(p, 0, 0); err != nil {
			return fmt.Errorf("failed to set ownership of %s: %w", p, err)
		}
	}
	return nil
}

// mergeKeys joins authorized_keys contents, keeping the first of any repeated
// line. Keys are injected at every start, so without this they pile up.
func mergeKeys(contents ...string) string {
	seen := map[string]bool{}
	var out strings.Builder
	for _, c := range contents {
		for line := range strings.SplitSeq(c, "\n") {
			line = strings.TrimSpace(line)
			if line == "" || seen[line] {
				continue
			}
			seen[line] = true
			out.WriteString(line + "\n")
		}
	}
	return out.String()
}
