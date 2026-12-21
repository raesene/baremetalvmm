package filelock

import (
	"bufio"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestMain lets the test binary act as another process: with LOCK_COUNT set
// it adds one to a counter file that many times under the lock, and with
// LOCK_HOLD it takes the lock, says so and waits to be killed.
func TestMain(m *testing.M) {
	path := os.Getenv("LOCK_PATH")
	if path == "" {
		os.Exit(m.Run())
	}
	if n, err := strconv.Atoi(os.Getenv("LOCK_COUNT")); err == nil {
		for range n {
			if err := addOne(path); err != nil {
				panic(err)
			}
		}
		return
	}
	if _, err := Acquire(path, "holding on", time.Minute, nil); err != nil {
		panic(err)
	}
	_, _ = os.Stdout.WriteString("locked\n")
	// A child, as a hypervisor would be, mustn't keep the lock
	child := exec.Command("sleep", "30")
	_ = child.Start()
	time.Sleep(time.Minute)
}

// addOne does a read, change and write that loses updates if interleaved.
func addOne(path string) error {
	release, err := Acquire(path, "counting", time.Minute, nil)
	if err != nil {
		return err
	}
	defer release()
	counter := path + ".count"
	data, _ := os.ReadFile(counter)
	n, _ := strconv.Atoi(string(data))
	time.Sleep(time.Millisecond)
	return os.WriteFile(counter, []byte(strconv.Itoa(n+1)), 0o600)
}

func otherProcess(path string, env ...string) *exec.Cmd {
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(append(os.Environ(), "LOCK_PATH="+path), env...)
	cmd.Stderr = os.Stderr
	return cmd
}

func TestExcludesProcessesAndGoroutines(t *testing.T) {
	path := filepath.Join(t.TempDir(), "locks", "x.lock")
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			if err := otherProcess(path, "LOCK_COUNT=10").Run(); err != nil {
				t.Error(err)
			}
		})
		wg.Go(func() {
			for range 10 {
				if err := addOne(path); err != nil {
					t.Error(err)
				}
			}
		})
	}
	wg.Wait()
	if data, err := os.ReadFile(path + ".count"); err != nil || string(data) != "80" {
		t.Errorf("counted %s (%v), want 80", data, err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("lock file left behind (%v)", err)
	}
}

func TestReportsHolderAndSurvivesItsDeath(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.lock")
	holder := otherProcess(path)
	out, err := holder.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := holder.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Process.Kill() }()
	if line, err := bufio.NewReader(out).ReadString('\n'); err != nil || line != "locked\n" {
		t.Fatalf("holder said %q, %v", line, err)
	}

	told := ""
	_, err = Acquire(path, "mine", quietWait+200*time.Millisecond, func(h string) { told = h })
	var busy *BusyError
	want := "holding on (PID " + strconv.Itoa(holder.Process.Pid) + ")"
	if !errors.As(err, &busy) || busy.Holder != want || told != want {
		t.Fatalf("err = %v, told %q, want %q", err, told, want)
	}

	if err := holder.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_, _ = holder.Process.Wait()
	release, err := Acquire(path, "mine", 5*time.Second, nil)
	if err != nil {
		t.Fatalf("lock still held after its holder was killed: %v", err)
	}
	if data, _ := os.ReadFile(path); !strings.HasPrefix(string(data), "mine (PID ") {
		t.Errorf("lock file says %q", data)
	}
	release()
}

func TestRefusesSymlink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	if err := os.WriteFile(target, []byte("precious"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(dir, "x.lock")); err != nil {
		t.Fatal(err)
	}
	if _, err := Acquire(filepath.Join(dir, "x.lock"), "mine", 0, nil); err == nil {
		t.Error("followed a symlink")
	}
	if data, _ := os.ReadFile(target); string(data) != "precious" {
		t.Errorf("target is now %q", data)
	}
}
