package image

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func openRoot(t *testing.T, dir string) *os.Root {
	t.Helper()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { root.Close() })
	return root
}

func mustMkdir(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatal(err)
	}
}

func mustWrite(t *testing.T, path, data string) {
	t.Helper()
	mustMkdir(t, filepath.Dir(path))
	if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
}

func mustSymlink(t *testing.T, target, link string) {
	t.Helper()
	mustMkdir(t, filepath.Dir(link))
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// A guest that points one of the files vmm writes at a host file must get a
// plain file of its own instead, with the host's left alone.
func TestGuestFileSymlinksDontReachHost(t *testing.T) {
	const secret = "host contents\n"
	for name, write := range map[string]func(root *os.Root) error{
		"etc/resolv.conf": func(root *os.Root) error { return writeResolvConf(root, nil) },
		"etc/fstab": func(root *os.Root) error {
			return writeMountFstab(root, []MountEntry{{Device: "/dev/vdb", MountPath: "/mnt/code"}})
		},
	} {
		t.Run(name, func(t *testing.T) {
			host, guest := t.TempDir(), t.TempDir()
			target := filepath.Join(host, "passwd")
			mustWrite(t, target, secret)
			mustSymlink(t, target, filepath.Join(guest, name))

			if err := write(openRoot(t, guest)); err != nil {
				t.Fatal(err)
			}
			if got := readFile(t, target); got != secret {
				t.Errorf("host file changed to %q", got)
			}
			fi, err := os.Lstat(filepath.Join(guest, name))
			if err != nil || !fi.Mode().IsRegular() {
				t.Fatalf("guest file is not a regular file: %v %v", fi, err)
			}
			if got := readFile(t, filepath.Join(guest, name)); strings.Contains(got, secret) {
				t.Errorf("host contents copied into the guest: %q", got)
			}
		})
	}
}

// A symlinked directory can't be replaced safely, so the write is refused.
func TestGuestDirSymlinksDontReachHost(t *testing.T) {
	for name, tc := range map[string]struct {
		link  string
		write func(root *os.Root) error
	}{
		"etc for DNS":   {"etc", func(root *os.Root) error { return writeResolvConf(root, nil) }},
		"etc for unit":  {"etc", installPowerButtonService},
		"root's .ssh":   {"root/.ssh", func(root *os.Root) error { return writeAuthorizedKeys(root, "ssh-ed25519 AAAA x") }},
		"root home":     {"root", func(root *os.Root) error { return writeAuthorizedKeys(root, "ssh-ed25519 AAAA x") }},
		"mount parents": {"mnt", func(root *os.Root) error { return writeMountFstab(root, []MountEntry{{MountPath: "/mnt/code"}}) }},
	} {
		t.Run(name, func(t *testing.T) {
			host, guest := t.TempDir(), t.TempDir()
			mustSymlink(t, host, filepath.Join(guest, tc.link))
			if err := tc.write(openRoot(t, guest)); err == nil {
				t.Error("write through a symlink out of the guest succeeded")
			}
			entries, err := os.ReadDir(host)
			if err != nil || len(entries) != 0 {
				t.Errorf("host directory written to: %v %v", entries, err)
			}
		})
	}
}

// Ordinary images link resolv.conf to systemd-resolved's file, which only
// exists once the guest is running, and may use relative directory links.
func TestGuestWritesFollowInternalLinks(t *testing.T) {
	guest := t.TempDir()
	mustSymlink(t, "../run/systemd/resolve/stub-resolv.conf", filepath.Join(guest, "etc/resolv.conf"))
	mustMkdir(t, filepath.Join(guest, "data/mounts"))
	mustSymlink(t, "data/mounts", filepath.Join(guest, "mnt"))

	root := openRoot(t, guest)
	if err := writeResolvConf(root, []string{"9.9.9.9"}); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, filepath.Join(guest, "etc/resolv.conf")); !strings.Contains(got, "nameserver 9.9.9.9\n") {
		t.Errorf("resolv.conf = %q", got)
	}
	if err := writeMountFstab(root, []MountEntry{{Device: "/dev/vdb", MountPath: "/mnt/code"}}); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(filepath.Join(guest, "data/mounts/code")); err != nil || !fi.IsDir() {
		t.Errorf("mount directory not created through the link: %v", err)
	}
}

// Opening a FIFO would hang the start.
func TestGuestFIFOIsReplaced(t *testing.T) {
	guest := t.TempDir()
	mustMkdir(t, filepath.Join(guest, "etc"))
	if err := syscall.Mkfifo(filepath.Join(guest, "etc/fstab"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := writeMountFstab(openRoot(t, guest), []MountEntry{{Device: "/dev/vdb", MountPath: "/mnt/code"}}); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, filepath.Join(guest, "etc/fstab")); !strings.HasPrefix(got, "/dev/vdb /mnt/code") {
		t.Errorf("fstab = %q", got)
	}
}

func TestWriteMountFstabReplacesOldEntries(t *testing.T) {
	guest := t.TempDir()
	mustWrite(t, filepath.Join(guest, "etc/fstab"), "/dev/vda / ext4 defaults 0 1\n/dev/vdb /mnt/old ext4 defaults 0 2 # vmm-mount\n\n")
	root := openRoot(t, guest)
	for range 2 {
		if err := writeMountFstab(root, []MountEntry{{Device: "/dev/vdb", MountPath: "/mnt/new", ReadOnly: true}}); err != nil {
			t.Fatal(err)
		}
	}
	want := "/dev/vda / ext4 defaults 0 1\n/dev/vdb /mnt/new ext4 defaults,nofail,ro 0 2 # vmm-mount\n"
	if got := readFile(t, filepath.Join(guest, "etc/fstab")); got != want {
		t.Errorf("fstab = %q, want %q", got, want)
	}
}

func TestMergeKeys(t *testing.T) {
	image, managed, user := "ssh-rsa IMG a", "ssh-ed25519 VMM vmm", "ssh-ed25519 USR me"
	want := image + "\n" + managed + "\n" + user + "\n"
	got := mergeKeys(image+"\n", managed+"\n"+user)
	if got != want {
		t.Fatalf("first start: %q, want %q", got, want)
	}
	if again := mergeKeys(got, managed+"\n"+user); again != want {
		t.Errorf("second start: %q, want %q", again, want)
	}
	// Repeats written by earlier versions are cleaned up
	if cleaned := mergeKeys(want+managed+"\n", managed); cleaned != want {
		t.Errorf("cleanup: %q, want %q", cleaned, want)
	}
}

func TestCreateVMRootfsIgnoresInterruptedCopy(t *testing.T) {
	images, vms := t.TempDir(), t.TempDir()
	m := NewManager(t.TempDir(), images)
	mustWrite(t, m.GetDefaultRootfsPath(), "complete image")
	partial := filepath.Join(vms, "v1.ext4"+rootfsTmpSuffix)
	mustWrite(t, partial, "a longer leftover from an interrupted copy")

	path, err := m.CreateVMRootfs("v1", vms, 0, "")
	if err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, path); got != "complete image" {
		t.Errorf("rootfs = %q", got)
	}
	if _, err := os.Stat(partial); !os.IsNotExist(err) {
		t.Errorf("temporary copy left behind: %v", err)
	}
}

func TestCreateVMRootfsFailureLeavesNothing(t *testing.T) {
	images, vms := t.TempDir(), t.TempDir()
	m := NewManager(t.TempDir(), images)
	mustWrite(t, m.GetDefaultRootfsPath(), "not a filesystem, so it can't be resized")
	if _, err := m.CreateVMRootfs("v1", vms, 64, ""); err == nil {
		t.Fatal("resizing a non-filesystem succeeded")
	}
	if entries, _ := os.ReadDir(vms); len(entries) != 0 {
		t.Errorf("left behind: %v", entries)
	}
}
