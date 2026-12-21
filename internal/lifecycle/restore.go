package lifecycle

import (
	"context"
	"fmt"
	"path/filepath"

	"github.com/raesene/baremetalvmm/internal/config"
	"github.com/raesene/baremetalvmm/internal/hypervisor"
	"github.com/raesene/baremetalvmm/internal/portforward"
	"github.com/raesene/baremetalvmm/internal/snapshot"
	"github.com/raesene/baremetalvmm/internal/vm"
)

// RestoreSnapshot rolls a VM back to one of its snapshots, stopping it first
// if it is running. With start it resumes from the snapshot's memory;
// otherwise only the disks are restored and the VM is left stopped.
//
// Whatever can be checked is checked before the VM is stopped. After that a
// failure leaves the VM in the error state.
func RestoreSnapshot(cfg *config.Config, v *vm.VM, snapName string, start bool, opts Options) error {
	paths := cfg.GetPaths()
	snapMgr := snapshot.NewManager(paths.Snapshots)
	meta, err := snapMgr.Get(v.Name, snapName)
	if err != nil {
		return kindError{err, ErrNotFound}
	}
	hv, err := hypervisor.SnapshotterFor(v)
	if err != nil {
		return invalid(err)
	}
	if err := meta.Compatible(hv); err != nil {
		return invalid(err)
	}

	// The VM must be stopped before its disks are overwritten.
	hv.UpdateVMState(v)
	if v.State == vm.StateRunning {
		if err := Stop(cfg, v, opts); err != nil {
			return err
		}
	}

	if ver := hv.Version(); ver != "" && meta.BackendVersion != "" && ver != meta.BackendVersion {
		opts.warn("snapshot was taken with %s %s but %s is installed; restore may fail", meta.BackendName(), meta.BackendVersion, ver)
	}
	opts.progress(fmt.Sprintf("Restoring VM '%s' from snapshot '%s'...", v.Name, snapName))

	netMgr := newNetManager(cfg)
	logPath := filepath.Join(paths.Logs, v.Name+".log")
	if _, err := snapMgr.Restore(context.Background(), hv, netMgr, v, snapName, logPath, start); err != nil {
		v.State = vm.StateError
		if serr := v.Save(paths.VMs); serr != nil {
			opts.warn("failed to save VM state: %v", serr)
		}
		return fmt.Errorf("failed to restore snapshot: %w", err)
	}

	if !start {
		v.State = vm.StateStopped
		if err := v.Save(paths.VMs); err != nil {
			return fmt.Errorf("disks restored, but failed to save VM state: %w", err)
		}
		return nil
	}
	if err := v.Save(paths.VMs); err != nil {
		return fmt.Errorf("VM '%s' restored and running (PID %d), but failed to save its state; 'vmm list' may not show it correctly: %w", v.Name, v.PID, err)
	}
	if err := portforward.Apply(netMgr, v); err != nil {
		opts.warn("failed to apply port forwards: %v", err)
	}
	return nil
}
