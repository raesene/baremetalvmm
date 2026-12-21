package lifecycle

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/raesene/baremetalvmm/internal/cluster"
	"github.com/raesene/baremetalvmm/internal/image"
	"github.com/raesene/baremetalvmm/internal/network"
	"github.com/raesene/baremetalvmm/internal/vm"
)

func TestEditVMLosesNoChanges(t *testing.T) {
	cfg, _ := testVM(t)
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Go(func() {
			err := EditVM(cfg, "r1", "testing", Options{}, func(v *vm.VM) error {
				v.DNSServers = append(v.DNSServers, fmt.Sprintf("1.1.1.%d", i))
				return nil
			})
			if err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if v, err := vm.Load(cfg.GetPaths().VMs, "r1"); err != nil || len(v.DNSServers) != 20 {
		t.Errorf("%d of 20 changes kept (%v)", len(v.DNSServers), err)
	}
}

// Of several creates that conflict, one wins.
func TestConcurrentCreates(t *testing.T) {
	cfg := testConfig(t)
	try := func(spec func(i int) VMSpec) (created int) {
		var wg sync.WaitGroup
		var mu sync.Mutex
		for i := range 10 {
			wg.Go(func() {
				if _, err := CreateVM(cfg, spec(i)); err == nil {
					mu.Lock()
					created++
					mu.Unlock()
				}
			})
		}
		wg.Wait()
		return created
	}
	if n := try(func(int) VMSpec { return VMSpec{Name: "same", Resources: smallVM} }); n != 1 {
		t.Errorf("%d VMs created with one name", n)
	}
	pf := []vm.PortForward{{HostPort: 8080, GuestPort: 80, Protocol: "tcp"}}
	if n := try(func(i int) VMSpec {
		return VMSpec{Name: fmt.Sprintf("p%d", i), Resources: smallVM, PortForwards: pf}
	}); n != 1 {
		t.Errorf("%d VMs created with one host port", n)
	}
}

func TestConcurrentIPAllocation(t *testing.T) {
	cfg := testConfig(t)
	netMgr := network.NewManager("vmm-test", "172.16.0.0/16", "172.16.0.1", "")
	var wg sync.WaitGroup
	ips := make([]string, 20)
	for i := range ips {
		wg.Go(func() {
			v := vm.NewVM(fmt.Sprintf("v%d", i))
			if err := allocateIP(cfg, netMgr, v, Options{}); err != nil {
				t.Error(err)
			}
			ips[i] = v.IPAddress
		})
	}
	wg.Wait()
	seen := map[string]bool{}
	for _, ip := range ips {
		if seen[ip] {
			t.Errorf("%s allocated twice", ip)
		}
		seen[ip] = true
	}
}

// An operation that waited acts on the VM as it is now, not as it was loaded.
func TestOperationsReloadTheRecord(t *testing.T) {
	h, cfg := newFakeHost(t), testConfig(t)
	paths := cfg.GetPaths()
	loaded := h.runningVM(t, cfg, "a", 2)
	if err := EditVM(cfg, "a", "testing", Options{}, func(v *vm.VM) error {
		v.AutoStart = false
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := Stop(cfg, loaded, Options{}); err != nil {
		t.Fatal(err)
	}
	if v, err := vm.Load(paths.VMs, "a"); err != nil || v.AutoStart || v.State != vm.StateStopped {
		t.Errorf("the stop undid the change: %+v (%v)", v, err)
	}
	if err := Stop(cfg, loaded, Options{}); !errors.Is(err, ErrNotRunning) {
		t.Errorf("second stop: %v", err)
	}

	// Deleted, then created again with the same name
	stale := *loaded
	if err := Delete(cfg, loaded, Options{}); err != nil {
		t.Fatal(err)
	}
	if _, err := Resize(cfg, &stale, Resources{CPUs: 4}, Options{}); !errors.Is(err, ErrNotFound) {
		t.Errorf("resize after delete: %v", err)
	}
	if vm.Exists(paths.VMs, "a") {
		t.Fatal("the resize brought the VM back")
	}
	h.runningVM(t, cfg, "a", 3)
	if err := Delete(cfg, &stale, Options{Force: true}); !errors.Is(err, ErrNotFound) || !vm.Exists(paths.VMs, "a") {
		t.Errorf("a new VM with the same name was deleted: %v", err)
	}
}

func TestRunningNeedsForce(t *testing.T) {
	h, cfg := newFakeHost(t), testConfig(t)
	v := h.runningVM(t, cfg, "a", 2)
	stale := *v
	stale.State = vm.StateStopped // as loaded before someone else started it
	if err := Delete(cfg, &stale, Options{}); !errors.Is(err, ErrVMRunning) {
		t.Errorf("delete: %v", err)
	}
	// Start would download these if they were missing
	imgMgr := image.NewManager(cfg.GetPaths().Kernels, cfg.GetPaths().Rootfs)
	for _, path := range []string{imgMgr.GetDefaultKernelPath(), imgMgr.GetDefaultRootfsPath()} {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := Start(cfg, v, Options{}); !errors.Is(err, ErrVMRunning) {
		t.Errorf("start: %v", err)
	}
	cl := testCluster(t, h, cfg)
	if _, err := DeleteCluster(cfg, cl, Options{}); !errors.Is(err, ErrVMRunning) {
		t.Errorf("cluster delete: %v", err)
	}
	if len(h.stopped) != 0 {
		t.Errorf("stopped %v", h.stopped)
	}
}

func TestBusyVMNamesWhoHasIt(t *testing.T) {
	cfg, v := testVM(t)
	defer func(old time.Duration) { lockWait = old }(lockWait)
	lockWait = 100 * time.Millisecond
	err := WithVM(cfg, v.Name, "copying its disk", Options{}, func(*vm.VM) error {
		_, err := Resize(cfg, v, Resources{CPUs: 2}, Options{})
		return err
	})
	if !errors.Is(err, ErrBusy) || !strings.Contains(err.Error(), fmt.Sprintf("copying its disk (PID %d)", os.Getpid())) {
		t.Errorf("err = %v", err)
	}
}

// Deleting a cluster while it is being provisioned mustn't leave provisioning
// to save its record again when it fails.
func TestProvisioningDoesNotReviveDeletedCluster(t *testing.T) {
	h, cfg := newFakeHost(t), testConfig(t)
	paths := cfg.GetPaths()
	cl := testCluster(t, h, cfg)
	for _, name := range cl.AllVMs() {
		if err := EditVM(cfg, name, "testing", Options{}, func(v *vm.VM) error {
			v.State = vm.StateStopped
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	start := func(*vm.VM) error {
		other := *cl
		if _, err := DeleteCluster(cfg, &other, Options{Force: true}); err != nil {
			t.Error(err)
		}
		return errors.New("its VM has gone")
	}
	if err := ProvisionCluster(cfg, cl, start, Options{}); !errors.Is(err, ErrNotFound) {
		t.Errorf("err = %v, want ErrNotFound", err)
	}
	if cluster.Exists(paths.Clusters, cl.Name) {
		t.Error("the cluster's record came back")
	}
}
