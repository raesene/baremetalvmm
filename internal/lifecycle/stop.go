package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"

	"github.com/raesene/baremetalvmm/internal/config"
	"github.com/raesene/baremetalvmm/internal/hypervisor"
	"github.com/raesene/baremetalvmm/internal/image"
	"github.com/raesene/baremetalvmm/internal/mount"
	"github.com/raesene/baremetalvmm/internal/network"
	"github.com/raesene/baremetalvmm/internal/portforward"
	"github.com/raesene/baremetalvmm/internal/snapshot"
	"github.com/raesene/baremetalvmm/internal/vm"
)

// hostNet is the host networking a VM leaves behind when it stops.
type hostNet interface {
	portforward.Rules
	TapExists(name string) bool
	DeleteTap(name string) error
	SetLocalNetworkRestriction(restrict bool, tap, mac, ip string) error
}

// Replaced in tests.
var (
	terminate  = hypervisor.Terminate
	newHostNet = func(cfg *config.Config) hostNet { return newNetManager(cfg) }
)

func newNetManager(cfg *config.Config) *network.Manager {
	return network.NewManager(cfg.BridgeName, cfg.Subnet, cfg.Gateway, cfg.HostInterface)
}

// Stop shuts a running VM down, cleanly if the guest cooperates, and removes
// its TAP device and port forward rules. It returns once the hypervisor
// process is gone. If that can't be stopped the VM is left in the error state,
// still recorded, so the process stays traceable. A VM that isn't running is
// ErrNotRunning.
func Stop(cfg *config.Config, v *vm.VM, opts Options) error {
	unlock, err := lockVM(cfg, v, "stopping", opts)
	if err != nil {
		return err
	}
	defer unlock()
	if v.State != vm.StateRunning {
		return kindError{fmt.Errorf("VM '%s' is not running (state: %s)", v.Name, v.State), ErrNotRunning}
	}
	return stop(cfg, v, opts)
}

// StopAll stops several VMs at once and returns an error, or nil, for each.
// Each can take 30s to shut down cleanly, so one at a time a busy host would
// outlast systemd's stop timeout. Any that turn out not to be running, or to
// have been deleted, are fine as they are.
func StopAll(cfg *config.Config, vms []*vm.VM, opts Options) []error {
	opts = opts.synchronized()
	errs := make([]error, len(vms))
	var wg sync.WaitGroup
	for i, v := range vms {
		wg.Go(func() {
			err := Stop(cfg, v, opts)
			if !errors.Is(err, ErrNotRunning) && !errors.Is(err, ErrNotFound) {
				errs[i] = err
			}
		})
	}
	wg.Wait()
	return errs
}

// stop is Stop for a VM that is locked and running.
func stop(cfg *config.Config, v *vm.VM, opts Options) error {
	save := func(state vm.State) {
		v.State = state
		if err := v.Save(cfg.GetPaths().VMs); err != nil {
			opts.warn("failed to save state of VM '%s': %v", v.Name, err)
		}
	}

	opts.progress(fmt.Sprintf("Stopping VM '%s'...", v.Name))
	save(vm.StateStopping)
	if err := terminate(context.Background(), v); err != nil {
		if hypervisor.Supported(v) != nil {
			// Only the record says this VM is running, as this build can't
			// check for its process. Without that, Delete would orphan it.
			save(vm.StateRunning)
		} else {
			save(vm.StateError)
		}
		return fmt.Errorf("failed to stop VM '%s': %w", v.Name, err)
	}
	releaseNetwork(newHostNet(cfg), v, opts)
	// terminate already cleared the PID and removed the socket
	save(vm.StateStopped)
	return nil
}

// releaseNetwork removes a stopped VM's TAP device and port forward rules.
// Both are set up again by the next start.
func releaseNetwork(netMgr hostNet, v *vm.VM, opts Options) {
	if v.TapDevice != "" && netMgr.TapExists(v.TapDevice) {
		if err := netMgr.DeleteTap(v.TapDevice); err != nil {
			opts.warn("failed to delete TAP device %s: %v", v.TapDevice, err)
		}
	}
	if err := portforward.Clear(netMgr, v); err != nil {
		opts.warn("failed to remove port forwards of VM '%s': %v", v.Name, err)
	}
}

// Delete removes a VM and everything belonging to it on the host: network
// setup, disk, mount images, snapshots and record. Its logs are kept, for
// finding out afterwards what went wrong. With opts.Force a running VM is
// stopped first, and if it can't be, nothing is deleted: the process would be
// orphaned with no record of how to reach it.
func Delete(cfg *config.Config, v *vm.VM, opts Options) error {
	unlock, err := lockVM(cfg, v, "deleting", opts)
	if err != nil {
		return err
	}
	defer unlock()
	paths := cfg.GetPaths()
	netMgr := newHostNet(cfg)

	if v.State == vm.StateRunning {
		if !opts.Force {
			return kindError{fmt.Errorf("VM '%s' is running", v.Name), ErrVMRunning}
		}
		if err := stop(cfg, v, opts); err != nil {
			return fmt.Errorf("%w; VM '%s' not deleted", err, v.Name)
		}
	} else {
		// A VM that crashed never had its network torn down.
		releaseNetwork(netMgr, v, opts)
	}
	if v.RestrictLocalNetworks && v.IPAddress != "" {
		if err := netMgr.SetLocalNetworkRestriction(false, v.TapDevice, v.MacAddress, v.IPAddress); err != nil {
			opts.warn("failed to remove local network restriction: %v", err)
		}
	}

	if err := image.NewManager(paths.Kernels, paths.Rootfs).DeleteVMRootfs(v.Name, paths.VMs); err != nil {
		opts.warn("failed to delete VM rootfs: %v", err)
	}
	if err := mount.NewManager(paths.Mounts).DeleteAllMountImages(v.Name, v.Mounts); err != nil {
		opts.warn("failed to delete mount images: %v", err)
	}
	snapMgr := snapshot.NewManager(paths.Snapshots)
	if snaps, _ := snapMgr.List(v.Name); len(snaps) > 0 {
		opts.progress(fmt.Sprintf("Deleting %d snapshot(s) of VM '%s'...", len(snaps), v.Name))
	}
	if err := snapMgr.DeleteAllForVM(v.Name); err != nil {
		opts.warn("failed to delete snapshots: %v", err)
	}
	if err := os.Remove(v.SocketPath); err != nil && !errors.Is(err, os.ErrNotExist) && v.SocketPath != "" {
		opts.warn("failed to delete API socket: %v", err)
	}
	if err := vm.Delete(paths.VMs, v.Name); err != nil {
		return fmt.Errorf("failed to delete VM: %w", err)
	}
	return nil
}
