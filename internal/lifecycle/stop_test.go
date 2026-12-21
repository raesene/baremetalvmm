package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/raesene/baremetalvmm/internal/cluster"
	"github.com/raesene/baremetalvmm/internal/config"
	"github.com/raesene/baremetalvmm/internal/sshkey"
	"github.com/raesene/baremetalvmm/internal/vm"
)

// fakeHost stands in for the host's network and hypervisor processes.
type fakeHost struct {
	mu           sync.Mutex
	taps         map[string]bool
	forwards     map[string]bool
	restricted   map[string]bool // by IP
	stopped      []string        // in the order they finished
	unstoppable  map[string]bool
	onTerminate  func(name string)
	forwardError error
}

func forwardKey(hostPort, guestPort int, ip, proto string) string {
	return fmt.Sprintf("%d>%s:%d/%s", hostPort, ip, guestPort, proto)
}

func (h *fakeHost) AddPortForward(hp, gp int, ip, proto string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.forwards[forwardKey(hp, gp, ip, proto)] = true
	return nil
}

func (h *fakeHost) RemovePortForward(hp, gp int, ip, proto string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.forwards, forwardKey(hp, gp, ip, proto))
	return h.forwardError
}

func (h *fakeHost) PortForwardActive(hp, gp int, ip, proto string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.forwards[forwardKey(hp, gp, ip, proto)]
}
func (h *fakeHost) PortForwardLegacy(int, int, string, string) bool { return false }

func (h *fakeHost) TapExists(name string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.taps[name]
}

func (h *fakeHost) DeleteTap(name string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.taps, name)
	return nil
}

func (h *fakeHost) SetLocalNetworkRestriction(restrict bool, _, _, ip string) error {
	h.restricted[ip] = restrict
	return nil
}

func newFakeHost(t *testing.T) *fakeHost {
	t.Helper()
	h := &fakeHost{
		taps: map[string]bool{}, forwards: map[string]bool{},
		restricted: map[string]bool{}, unstoppable: map[string]bool{},
	}
	oldTerminate, oldNet := terminate, newHostNet
	t.Cleanup(func() { terminate, newHostNet = oldTerminate, oldNet })
	newHostNet = func(*config.Config) hostNet { return h }
	terminate = func(_ context.Context, v *vm.VM) error {
		if h.onTerminate != nil {
			h.onTerminate(v.Name)
		}
		h.mu.Lock()
		defer h.mu.Unlock()
		if h.unstoppable[v.Name] {
			return errors.New("process survived")
		}
		h.stopped = append(h.stopped, v.Name)
		v.PID = 0
		return nil
	}
	return h
}

// runningVM saves a VM with everything a VM can leave on the host. Its
// backend is unknown to this build, so its recorded state is taken as is
// rather than checked against real processes.
func (h *fakeHost) runningVM(t *testing.T, cfg *config.Config, name string, n int) *vm.VM {
	t.Helper()
	paths := cfg.GetPaths()
	v := vm.NewVM(name)
	v.Backend = "test"
	v.State = vm.StateRunning
	v.TapDevice = "tap-" + name
	v.IPAddress = fmt.Sprintf("172.16.0.%d", n)
	v.PortForwards = []vm.PortForward{{HostPort: 8000 + n, GuestPort: 80, Protocol: "tcp"}}
	v.Mounts = []vm.Mount{{HostPath: "/srv", GuestTag: "data"}}
	v.RestrictLocalNetworks = true
	v.SocketPath = filepath.Join(paths.Sockets, name+".sock")
	h.taps[v.TapDevice] = true
	h.restricted[v.IPAddress] = true
	_ = h.AddPortForward(8000+n, 80, v.IPAddress, "tcp")

	for _, f := range []string{
		filepath.Join(paths.VMs, name+".ext4"),
		filepath.Join(paths.Mounts, name+"-data.ext4"),
		filepath.Join(paths.Snapshots, name, "s1", "memory"),
		v.SocketPath,
	} {
		if err := os.MkdirAll(filepath.Dir(f), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := v.Save(paths.VMs); err != nil {
		t.Fatal(err)
	}
	return v
}

func testConfig(t *testing.T) *config.Config {
	t.Helper()
	cfg := config.DefaultConfig()
	cfg.DataDir = t.TempDir()
	if err := cfg.EnsureDirectories(); err != nil {
		t.Fatal(err)
	}
	return cfg
}

// filesNamed lists the files and directories under the data dir with name in
// their path.
func filesNamed(t *testing.T, cfg *config.Config, name string) []string {
	t.Helper()
	var found []string
	err := filepath.WalkDir(cfg.DataDir, func(path string, _ os.DirEntry, err error) error {
		if rel, _ := filepath.Rel(cfg.DataDir, path); strings.Contains(rel, name) {
			found = append(found, rel)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return found
}

func TestStopAllStopsTogetherAndReportsEach(t *testing.T) {
	h, cfg := newFakeHost(t), testConfig(t)
	a, b, c := h.runningVM(t, cfg, "a", 2), h.runningVM(t, cfg, "b", 3), h.runningVM(t, cfg, "c", 4)
	h.unstoppable["b"] = true

	// Each terminate waits for all three to have begun
	var begun sync.WaitGroup
	begun.Add(3)
	h.onTerminate = func(string) { begun.Done(); begun.Wait() }

	errs := StopAll(cfg, []*vm.VM{a, b, c}, Options{})
	if errs[0] != nil || errs[1] == nil || errs[2] != nil {
		t.Fatalf("errs = %v, want only b's", errs)
	}
	for name, want := range map[string]vm.State{"a": vm.StateStopped, "b": vm.StateRunning, "c": vm.StateStopped} {
		if v, err := vm.Load(cfg.GetPaths().VMs, name); err != nil || v.State != want {
			t.Errorf("%s saved as %+v (%v), want %s", name, v, err, want)
		}
	}
	// b may still be running, so it keeps its network
	if len(h.taps) != 1 || !h.taps["tap-b"] || len(h.forwards) != 1 {
		t.Errorf("left taps %v, forwards %v, want b's only", h.taps, h.forwards)
	}
}

func TestStopSucceedsWithCleanupWarnings(t *testing.T) {
	h, cfg := newFakeHost(t), testConfig(t)
	v := h.runningVM(t, cfg, "a", 2)
	h.forwardError = errors.New("iptables busy")
	var warnings []string
	if err := Stop(cfg, v, Options{Warn: func(m string) { warnings = append(warnings, m) }}); err != nil {
		t.Fatal(err)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "iptables busy") {
		t.Errorf("warnings = %v", warnings)
	}
}

func TestDeleteLeavesNothingBehind(t *testing.T) {
	for _, state := range []vm.State{vm.StateRunning, vm.StateStopped, vm.StateError} {
		h, cfg := newFakeHost(t), testConfig(t)
		v := h.runningVM(t, cfg, "gone", 2)
		v.State = state
		if err := v.Save(cfg.GetPaths().VMs); err != nil {
			t.Fatal(err)
		}
		if err := Delete(cfg, v, Options{Force: true}); err != nil {
			t.Fatalf("%s: %v", state, err)
		}
		if left := filesNamed(t, cfg, "gone"); len(left) != 0 {
			t.Errorf("%s: left files %v", state, left)
		}
		if len(h.taps) != 0 || len(h.forwards) != 0 || h.restricted[v.IPAddress] {
			t.Errorf("%s: left taps %v, forwards %v, restrictions %v", state, h.taps, h.forwards, h.restricted)
		}
	}
}

func TestDeleteKeepsVMThatWontStop(t *testing.T) {
	h, cfg := newFakeHost(t), testConfig(t)
	v := h.runningVM(t, cfg, "stuck", 2)
	h.unstoppable["stuck"] = true
	before := filesNamed(t, cfg, "stuck")
	for range 2 { // failing once mustn't make the second try succeed
		if err := Delete(cfg, v, Options{Force: true}); err == nil {
			t.Fatal("deleted a VM whose process is still running")
		}
	}
	if after := filesNamed(t, cfg, "stuck"); !slices.Equal(before, after) {
		t.Errorf("files went from %v to %v", before, after)
	}
}

// testCluster saves a running cluster with a worker and an admin workstation.
func testCluster(t *testing.T, h *fakeHost, cfg *config.Config) *cluster.Cluster {
	t.Helper()
	paths := cfg.GetPaths()
	cl := cluster.NewCluster("kc", 1, "1.37.1", "", "")
	cl.AdminVM = "kc-admin"
	cl.State = cluster.StateRunning
	for i, name := range cl.AllVMs() {
		h.runningVM(t, cfg, name, i+2)
	}
	if err := cl.Save(paths.Clusters); err != nil {
		t.Fatal(err)
	}
	if _, err := sshkey.GenerateClusterKeyPair(paths.SSH, cl.Name); err != nil {
		t.Fatal(err)
	}
	kubeconfig := filepath.Join(t.TempDir(), "config")
	t.Setenv("KUBECONFIG", kubeconfig)
	if err := os.WriteFile(kubeconfig, []byte(`apiVersion: v1
kind: Config
current-context: vmm-kc
clusters: [{name: vmm-kc, cluster: {server: "https://1"}}, {name: prod, cluster: {server: "https://2"}}]
contexts: [{name: vmm-kc, context: {cluster: vmm-kc, user: vmm-kc}}, {name: prod, context: {cluster: prod, user: prod}}]
users: [{name: vmm-kc, user: {token: a}}, {name: prod, user: {token: b}}]
`), 0o600); err != nil {
		t.Fatal(err)
	}
	return cl
}

func TestStopClusterStopsControlPlaneLast(t *testing.T) {
	h, cfg := newFakeHost(t), testConfig(t)
	cl := testCluster(t, h, cfg)
	if err := StopCluster(cfg, cl, Options{}); err != nil {
		t.Fatal(err)
	}
	if len(h.stopped) != 3 || h.stopped[2] != "kc-control-plane" {
		t.Errorf("stopped %v, want the control plane last", h.stopped)
	}
	if got, err := cluster.Load(cfg.GetPaths().Clusters, "kc"); err != nil || got.State != cluster.StateStopped {
		t.Errorf("saved cluster %+v (%v)", got, err)
	}
}

func TestDeleteClusterLeavesNothingBehind(t *testing.T) {
	h, cfg := newFakeHost(t), testConfig(t)
	cl := testCluster(t, h, cfg)
	deleted, err := DeleteCluster(cfg, cl, Options{Force: true})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(deleted, cl.AllVMs()) {
		t.Errorf("deleted = %v", deleted)
	}
	if left := filesNamed(t, cfg, "kc"); len(left) != 0 {
		t.Errorf("left files %v", left)
	}
	if len(h.taps) != 0 || len(h.forwards) != 0 {
		t.Errorf("left taps %v, forwards %v", h.taps, h.forwards)
	}
	data, err := os.ReadFile(os.Getenv("KUBECONFIG"))
	if err != nil || strings.Contains(string(data), "vmm-kc") || !strings.Contains(string(data), "prod") {
		t.Errorf("kubeconfig (%v):\n%s", err, data)
	}
}

// A VM that can't be stopped is reported once, and it and the cluster record
// stay so the delete can be tried again.
func TestDeleteClusterCanBeRetried(t *testing.T) {
	h, cfg := newFakeHost(t), testConfig(t)
	cl := testCluster(t, h, cfg)
	paths := cfg.GetPaths()
	h.unstoppable["kc-worker-1"] = true

	deleted, err := DeleteCluster(cfg, cl, Options{Force: true})
	if err == nil || !strings.Contains(err.Error(), "kc-worker-1") {
		t.Fatalf("err = %v, want one naming the worker", err)
	}
	if !slices.Equal(deleted, []string{"kc-control-plane", "kc-admin"}) {
		t.Errorf("deleted = %v", deleted)
	}
	if !vm.Exists(paths.VMs, "kc-worker-1") || !cluster.Exists(paths.Clusters, "kc") {
		t.Fatal("the running VM or its cluster lost its record")
	}

	delete(h.unstoppable, "kc-worker-1")
	if _, err := DeleteCluster(cfg, cl, Options{Force: true}); err != nil {
		t.Fatalf("retry: %v", err)
	}
	if left := filesNamed(t, cfg, "kc"); len(left) != 0 {
		t.Errorf("left files %v", left)
	}
}
