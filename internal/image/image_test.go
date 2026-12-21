package image

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestGetImagePath(t *testing.T) {
	m := &Manager{RootfsDir: "/var/lib/vmm/rootfs"}

	tests := []struct {
		name string
		want string
	}{
		{"ubuntu-base", "/var/lib/vmm/rootfs/ubuntu-base.ext4"},
		{"k8s-1.30", "/var/lib/vmm/rootfs/k8s-1.30.ext4"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := m.GetImagePath(tt.name)
			if got != tt.want {
				t.Errorf("GetImagePath(%q) = %q, want %q", tt.name, got, tt.want)
			}
		})
	}
}

func TestGetKernelPath(t *testing.T) {
	m := &Manager{KernelDir: "/var/lib/vmm/kernels"}

	t.Run("empty name returns default", func(t *testing.T) {
		got := m.GetKernelPath("")
		want := filepath.Join("/var/lib/vmm/kernels", DefaultKernelName)
		if got != want {
			t.Errorf("GetKernelPath('') = %q, want %q", got, want)
		}
	})

	t.Run("named kernel", func(t *testing.T) {
		got := m.GetKernelPath("k8s-kernel")
		if got != "/var/lib/vmm/kernels/k8s-kernel" {
			t.Errorf("GetKernelPath('k8s-kernel') = %q", got)
		}
	})
}

func TestGetDefaultPaths(t *testing.T) {
	m := &Manager{
		KernelDir: "/var/lib/vmm/kernels",
		RootfsDir: "/var/lib/vmm/rootfs",
	}

	kernelPath := m.GetDefaultKernelPath()
	if kernelPath != filepath.Join("/var/lib/vmm/kernels", DefaultKernelName) {
		t.Errorf("GetDefaultKernelPath() = %q", kernelPath)
	}

	rootfsPath := m.GetDefaultRootfsPath()
	if rootfsPath != filepath.Join("/var/lib/vmm/rootfs", DefaultRootfsName) {
		t.Errorf("GetDefaultRootfsPath() = %q", rootfsPath)
	}
}

func TestDescribeKernel(t *testing.T) {
	tests := []struct {
		name      string
		isDefault bool
		wantSub   string
	}{
		{"k8s-kernel", false, "Kubernetes"},
		{"cifs-vuln-kernel", false, "CIFS"},
		{"security-kernel", false, "Security"},
		{"debug-kernel", false, "Debug"},
		{"minimal-kernel", false, "Minimal"},
		{"custom-kernel", false, "Custom"},
		{"vmlinux.bin", true, "Default"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := describeKernel(tt.name, tt.isDefault)
			if got == "" {
				t.Error("description should not be empty")
			}
			// Just verify it returns something meaningful
			if len(got) < 5 {
				t.Errorf("description too short: %q", got)
			}
		})
	}
}

func TestDescribeRootfs(t *testing.T) {
	tests := []struct {
		name      string
		isDefault bool
	}{
		{"k8s-1.30", false},
		{"security-rootfs", false},
		{"minimal-rootfs", false},
		{"custom-image", false},
		{"rootfs.ext4", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := describeRootfs(tt.name, tt.isDefault)
			if got == "" {
				t.Error("description should not be empty")
			}
		})
	}
}

func TestInstallMountService(t *testing.T) {
	root := t.TempDir()
	unit := filepath.Join(root, "etc/systemd/system", mountServiceName)
	link := filepath.Join(root, "etc/systemd/system/multi-user.target.wants", mountServiceName)

	// Enabling twice must not fail on the existing symlink.
	for range 2 {
		if err := installMountService(openRoot(t, root), true); err != nil {
			t.Fatalf("enable: %v", err)
		}
	}
	if target, err := os.Readlink(link); err != nil || target != "/etc/systemd/system/"+mountServiceName {
		t.Errorf("wants symlink = %q, %v", target, err)
	}
	if data, err := os.ReadFile(unit); err != nil || !strings.Contains(string(data), "ExecStart=/bin/mount -a") {
		t.Errorf("unit not written: %v", err)
	}

	if err := installMountService(openRoot(t, root), false); err != nil {
		t.Fatalf("disable: %v", err)
	}
	for _, p := range []string{unit, link} {
		if _, err := os.Lstat(p); !os.IsNotExist(err) {
			t.Errorf("%s still present after disable", p)
		}
	}
	if err := installMountService(openRoot(t, root), false); err != nil {
		t.Errorf("disable with nothing installed: %v", err)
	}
}

func TestInstallPowerButtonService(t *testing.T) {
	root := t.TempDir()

	// Every start reinstalls it, so a second install must not fail.
	for range 2 {
		if err := installPowerButtonService(openRoot(t, root)); err != nil {
			t.Fatalf("install: %v", err)
		}
	}
	info, err := os.Stat(filepath.Join(root, powerButtonScriptPath))
	if err != nil || info.Mode().Perm()&0111 == 0 {
		t.Fatalf("script missing or not executable: %v", err)
	}
	unit, err := os.ReadFile(filepath.Join(root, "etc/systemd/system", powerButtonServiceName))
	if err != nil || !strings.Contains(string(unit), "ExecStart="+powerButtonScriptPath) {
		t.Errorf("unit not written: %v", err)
	}
	link := filepath.Join(root, "etc/systemd/system/multi-user.target.wants", powerButtonServiceName)
	if _, err := os.Readlink(link); err != nil {
		t.Errorf("unit not enabled: %v", err)
	}
}

func TestRemoveContainerMarkers(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "run"), 0755); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{".dockerenv", "run/.containerenv", "keep"} {
		if err := os.WriteFile(filepath.Join(dir, f), nil, 0644); err != nil {
			t.Fatal(err)
		}
	}

	removeContainerMarkers(openRoot(t, dir))
	removeContainerMarkers(openRoot(t, dir)) // missing markers are not an error

	for _, f := range []string{".dockerenv", "run/.containerenv"} {
		if _, err := os.Stat(filepath.Join(dir, f)); !os.IsNotExist(err) {
			t.Errorf("%s still present (err=%v)", f, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "keep")); err != nil {
		t.Errorf("unrelated file removed: %v", err)
	}
}

func TestPrepareRootfsDir(t *testing.T) {
	write := func(t *testing.T, root, rel string) {
		t.Helper()
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, nil, 0755); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("apparmor userspace", func(t *testing.T) {
		root := t.TempDir()
		write(t, root, "usr/sbin/apparmor_parser")
		write(t, root, ".dockerenv")
		if got := prepareRootfsDir(openRoot(t, root)); !got.AppArmor {
			t.Error("AppArmor = false, want true")
		}
		if _, err := os.Stat(filepath.Join(root, ".dockerenv")); !os.IsNotExist(err) {
			t.Error(".dockerenv not removed")
		}
	})

	t.Run("no apparmor userspace", func(t *testing.T) {
		if got := prepareRootfsDir(openRoot(t, t.TempDir())); got.AppArmor {
			t.Error("AppArmor = true, want false")
		}
	})

	t.Run("absolute sbin symlink is not followed", func(t *testing.T) {
		// /sbin -> /usr/sbin in the guest would resolve against the host.
		root := t.TempDir()
		host := t.TempDir()
		write(t, host, "apparmor_parser")
		if err := os.Symlink(host, filepath.Join(root, "sbin")); err != nil {
			t.Fatal(err)
		}
		if got := prepareRootfsDir(openRoot(t, root)); got.AppArmor {
			t.Error("AppArmor = true through a symlink, want false")
		}
	})
}
