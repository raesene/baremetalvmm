package image

import (
	"os"
	"path/filepath"
	"testing"
)

// Images can have absolute symlinks, which must not lead to the host.
func TestConfigureGuestStaysInTheImage(t *testing.T) {
	host, dir := t.TempDir(), t.TempDir()
	mustWrite(t, filepath.Join(host, "hostname"), "the-host\n")
	for _, d := range []string{"etc/ssh", "usr/lib/systemd/system"} {
		mustMkdir(t, filepath.Join(dir, d))
	}
	mustSymlink(t, "usr/lib", filepath.Join(dir, "lib"))
	mustSymlink(t, filepath.Join(host, "hostname"), filepath.Join(dir, "etc/hostname"))
	mustWrite(t, filepath.Join(dir, "usr/lib/systemd/system/ssh.service"), "")
	mustWrite(t, filepath.Join(dir, "etc/ssh/sshd_config"), "#PermitRootLogin no\nPort 22\n")
	mustWrite(t, filepath.Join(dir, "etc/shadow"), "root::1:0\nrooty:x:1:0\n")
	if err := os.Chmod(filepath.Join(dir, "etc/shadow"), 0640); err != nil {
		t.Fatal(err)
	}

	for range 2 { // what is already set up is fine
		if err := configureGuest(openRoot(t, dir)); err != nil {
			t.Fatal(err)
		}
	}
	if got := readFile(t, filepath.Join(host, "hostname")); got != "the-host\n" {
		t.Errorf("host file is now %q", got)
	}
	for name, want := range map[string]string{
		"etc/hostname":        "vmm-guest\n",
		"etc/ssh/sshd_config": "PermitRootLogin prohibit-password\nPort 22\n",
		"etc/shadow":          "root:*:1:0\nrooty:x:1:0\n",
	} {
		if got := readFile(t, filepath.Join(dir, name)); got != want {
			t.Errorf("%s is %q, want %q", name, got, want)
		}
	}
	if fi, err := os.Stat(filepath.Join(dir, "etc/shadow")); err != nil || fi.Mode().Perm() != 0640 {
		t.Errorf("etc/shadow: %v, %v", fi.Mode(), err)
	}
	for link, want := range map[string]string{
		"ssh.service":                "/lib/systemd/system/ssh.service",
		"systemd-networkd.service":   "/lib/systemd/system/systemd-networkd.service",
		"serial-getty@ttyS0.service": "/etc/systemd/system/serial-getty@ttyS0.service",
	} {
		if got, err := os.Readlink(filepath.Join(dir, "etc/systemd/system/multi-user.target.wants", link)); err != nil || got != want {
			t.Errorf("%s -> %q (%v), want %q", link, got, err, want)
		}
	}
}
