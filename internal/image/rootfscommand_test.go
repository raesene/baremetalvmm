package image

import (
	"bufio"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
)

const (
	inNamespaceEnv = "VMM_TEST_IN_NAMESPACE" // set in the copy of the test that may mount
	importerEnv    = "VMM_TEST_IMPORTER"     // set in the copy that stands in for a killed vmm
)

// Two overlapping imports used to unmount the host's /dev/pts. The mounts of a
// rootfs command must never reach the host, whichever way the command ends.
// This needs root, and runs in its own mount namespace where /dev is a fake.
func TestRootfsCommandLeavesHostMountsAlone(t *testing.T) {
	if dir := os.Getenv(importerEnv); dir != "" {
		runtime.LockOSThread()
		cmd := rootfsCommand(dir, "/bin/sh", "-c", holdScript)
		cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
		_ = cmd.Run()
		return
	}
	if os.Getuid() != 0 {
		t.Skip("needs root")
	}
	if os.Getenv(inNamespaceEnv) == "" {
		cmd := exec.Command("unshare", "--mount", "--propagation", "private",
			os.Args[0], "-test.run=^"+t.Name()+"$", "-test.v")
		cmd.Env = append(os.Environ(), inNamespaceEnv+"=1")
		output, err := cmd.CombinedOutput()
		t.Logf("%s", output)
		if err != nil {
			t.Fatal(err)
		}
		return
	}

	// Held commands are killed when the thread that started them ends
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	fakeHostDev(t)
	first, second := testRootfs(t), testRootfs(t)
	before := readFile(t, "/proc/self/mountinfo")
	check := func(when string) {
		t.Helper()
		if after := readFile(t, "/proc/self/mountinfo"); after != before {
			t.Errorf("%s, the host's mounts are\n%s\nwant\n%s", when, after, before)
		}
		if _, err := os.Stat("/dev/pts/host"); err != nil {
			t.Errorf("%s, the host's /dev/pts is gone: %v", when, err)
		}
	}

	for name, order := range map[string][2]int{"first ends first": {0, 1}, "last ends first": {1, 0}} {
		held := []*heldCommand{hold(t, rootfsCommand(first, "/bin/sh", "-c", holdScript))}
		check(name + ": during one")
		held = append(held, hold(t, rootfsCommand(second, "/bin/sh", "-c", holdScript)))
		check(name + ": during both")
		for _, i := range order {
			if err := held[i].finish(); err != nil {
				t.Errorf("%s: %v", name, err)
			}
			check(name + ": after one ended")
		}
	}

	if err := rootfsCommand(first, "/bin/sh", "-c", "exit 3").Run(); err == nil || err.Error() != "exit status 3" {
		t.Errorf("a failing command returned %v, want its exit status", err)
	}
	check("after a failure")

	// Kill vmm itself: what it was running must die with it
	importer := exec.Command(os.Args[0], "-test.run=^"+t.Name()+"$")
	importer.Env = append(os.Environ(), importerEnv+"="+first)
	killed := hold(t, importer)
	check("before the kill")
	_ = importer.Process.Kill()
	if !killed.outputEnds(10 * time.Second) {
		t.Error("the command outlived the killed vmm")
	}
	_ = killed.finish()
	check("after the kill")
}

// The image's package scripts get a working /dev, but not the host's.
func TestRootfsCommandDev(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("needs root")
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	dir := testRootfs(t)
	output, err := rootfsCommand(dir, "/bin/sh", "-c",
		`echo x >/dev/null && echo /dev/* && echo /dev/pts/* && echo $$ && : <>/dev/ptmx`).CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, output)
	}
	want := "/dev/fd /dev/full /dev/null /dev/ptmx /dev/pts /dev/random /dev/shm /dev/stderr /dev/stdin /dev/stdout /dev/tty /dev/urandom /dev/zero\n/dev/pts/ptmx\n"
	if got := string(output); !strings.HasPrefix(got, want) {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
	if entries, err := os.ReadDir(filepath.Join(dir, "dev")); err != nil || len(entries) != 0 {
		t.Errorf("left in the rootfs's /dev: %v, %v", entries, err)
	}

	// A symlink would have it mount on the host's directory
	if err := os.Remove(filepath.Join(dir, "dev")); err != nil {
		t.Fatal(err)
	}
	mustSymlink(t, "/dev", filepath.Join(dir, "dev"))
	if output, err := rootfsCommand(dir, "/bin/sh", "-c", ":").CombinedOutput(); err == nil || !strings.Contains(string(output), "not a directory") {
		t.Errorf("with /dev a symlink: %v: %s", err, output)
	}
}

func TestCheckNoMounts(t *testing.T) {
	const mountinfo = `22 1 8:1 / / rw,relatime shared:1 - ext4 /dev/sda1 rw
30 22 0:5 / /tmp/a/rootfs/dev rw shared:2 - devtmpfs udev rw
31 22 0:5 / /tmp/with\040space/dev rw shared:2 - devtmpfs udev rw
`
	for dir, mounted := range map[string]bool{
		"/tmp/a/rootfs":     true,
		"/tmp/a/rootfs/dev": true,
		"/tmp/a/root":       false,
		"/tmp/b":            false,
		"/tmp/with space":   true,
	} {
		if err := checkNoMounts(mountinfo, dir); (err != nil) != mounted {
			t.Errorf("%s: %v, want mounted %v", dir, err, mounted)
		}
	}
}

// fakeHostDev hides /dev, in this mount namespace only, behind a tmpfs that is
// shared like systemd's /dev, with another one at /dev/pts.
func fakeHostDev(t *testing.T) {
	t.Helper()
	run := func(args ...string) {
		t.Helper()
		if output, err := exec.Command(args[0], args[1:]...).CombinedOutput(); err != nil {
			t.Fatalf("%v: %v: %s", args, err, output)
		}
	}
	if err := syscall.Mount("tmpfs", "/dev", "tmpfs", 0, ""); err != nil {
		t.Fatal(err)
	}
	for name, minor := range map[string]int{"null": 3, "zero": 5, "random": 8, "urandom": 9} {
		if err := syscall.Mknod("/dev/"+name, syscall.S_IFCHR|0666, 1<<8|minor); err != nil {
			t.Fatal(err)
		}
	}
	mustMkdir(t, "/dev/pts")
	run("mount", "-t", "tmpfs", "tmpfs", "/dev/pts")
	mustWrite(t, "/dev/pts/host", "")
	run("mount", "--make-rshared", "/")
}

var libraryPath = regexp.MustCompile(`/\S+`)

// testRootfs returns a root filesystem with just enough to run /bin/sh.
func testRootfs(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, d := range []string{"dev", "proc", "sys"} {
		mustMkdir(t, filepath.Join(dir, d))
	}
	libraries, err := exec.Command("ldd", "/bin/sh").Output()
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range append(libraryPath.FindAllString(string(libraries), -1), "/bin/sh") {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		dest := filepath.Join(dir, file)
		if err := os.MkdirAll(filepath.Dir(dest), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dest, data, 0755); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// holdScript says when it is running, then waits for its input to end.
const holdScript = "echo ready; read line; exit 0"

type heldCommand struct {
	cmd   *exec.Cmd
	stdin io.Closer
	ended chan struct{} // closed once nothing has the output open
}

// hold starts a command that runs holdScript and returns once it is running.
func hold(t *testing.T, cmd *exec.Cmd) *heldCommand {
	t.Helper()
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stdout, cmd.Stderr = w, os.Stderr
	err = cmd.Start()
	_ = w.Close()
	if err != nil {
		t.Fatal(err)
	}
	r := bufio.NewReader(stdout)
	if line, err := r.ReadString('\n'); line != "ready\n" {
		t.Fatalf("command said %q: %v", line, err)
	}
	h := &heldCommand{cmd: cmd, stdin: stdin, ended: make(chan struct{})}
	go func() {
		_, _ = io.Copy(io.Discard, r)
		_ = stdout.Close()
		close(h.ended)
	}()
	return h
}

func (h *heldCommand) outputEnds(timeout time.Duration) bool {
	select {
	case <-h.ended:
		return true
	case <-time.After(timeout):
		return false
	}
}

func (h *heldCommand) finish() error {
	_ = h.stdin.Close()
	return h.cmd.Wait()
}
