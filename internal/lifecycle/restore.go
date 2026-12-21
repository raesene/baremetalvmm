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

// CreateSnapshot snapshots a running VM, which is paused meanwhile, and then
// resumes it, or with stop, stops it.
func CreateSnapshot(cfg *config.Config, v *vm.VM, snapName string, stopAfter bool, opts Options) (*snapshot.Metadata, error) {
	unlock, err := lockVM(cfg, v, "taking a snapshot", opts)
	if err != nil {
		return nil, err
	}
	defer unlock()

	hv, err := hypervisor.SnapshotterFor(v)
	if err != nil {
		return nil, invalid(err)
	}
	if v.State != vm.StateRunning {
		return nil, kindError{fmt.Errorf("VM '%s' is not running (state: %s)", v.Name, v.State), ErrNotRunning}
	}
	snapMgr := snapshot.NewManager(cfg.GetPaths().Snapshots)
	if snapMgr.Exists(v.Name, snapName) {
		return nil, kindError{fmt.Errorf("snapshot '%s' already exists for VM '%s'", snapName, v.Name), ErrExists}
	}

	opts.progress(fmt.Sprintf("Creating snapshot '%s' of VM '%s' (this pauses the VM briefly)...", snapName, v.Name))
	meta, err := snapMgr.Create(context.Background(), hv, v, snapName, !stopAfter)
	if err != nil {
		return nil, fmt.Errorf("failed to create snapshot: %w", err)
	}
	if stopAfter {
		// Create left the VM paused
		if err := stop(cfg, v, opts); err != nil {
			return meta, fmt.Errorf("snapshot created, but %w", err)
		}
	}
	return meta, nil
}

// DeleteSnapshot deletes one of a VM's snapshots.
func DeleteSnapshot(cfg *config.Config, vmName, snapName string, opts Options) error {
	unlock, err := lockVMName(cfg, vmName, "deleting a snapshot", opts)
	if err != nil {
		return err
	}
	defer unlock()
	return snapshot.NewManager(cfg.GetPaths().Snapshots).Delete(vmName, snapName)
}

// RestoreSnapshot rolls a VM back to one of its snapshots. With opts.Force a
// running VM is stopped first. With start it resumes from the snapshot's memory;
// otherwise only the disks are restored and the VM is left stopped.
//
// Whatever can be checked is checked before the VM is stopped. After that a
// failure leaves the VM in the error state.
func RestoreSnapshot(cfg *config.Config, v *vm.VM, snapName string, start bool, opts Options) error {
	unlock, err := lockVM(cfg, v, "restoring a snapshot", opts)
	if err != nil {
		return err
	}
	defer unlock()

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
	if v.State == vm.StateRunning {
		if !opts.Force {
			return kindError{fmt.Errorf("VM '%s' is running", v.Name), ErrVMRunning}
		}
		if err := stop(cfg, v, opts); err != nil {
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
