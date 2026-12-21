package lifecycle

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/raesene/baremetalvmm/internal/cluster"
	"github.com/raesene/baremetalvmm/internal/config"
	"github.com/raesene/baremetalvmm/internal/filelock"
	"github.com/raesene/baremetalvmm/internal/hypervisor"
	"github.com/raesene/baremetalvmm/internal/sshkey"
	"github.com/raesene/baremetalvmm/internal/vm"
)

// The CLI, vmm-web and autostart can all act at once, so everything that
// changes state takes a lock. There are four kinds, and one may only be taken
// while holding those before it in this list, so that they can't deadlock:
//
//   - cluster: starting, stopping or deleting a cluster, and saving its record
//   - VM: any operation on a VM. Never two VMs at a time.
//   - records: brief, for what is shared between VMs: which names, IPs and
//     host ports are taken, vmm's SSH key and the user's kubeconfig
//   - network (in network.Manager): brief, for the host's bridge and firewall
//
// An operation waits for the lock, so what its caller loaded may be out of
// date by the time it has it. lockVM and lockCluster therefore reload the
// record, and conditions such as "is it running" are checked after that.

// lockWait is how long to wait for a lock. It outlasts a slow VM shutdown.
var lockWait = 60 * time.Second

func lock(cfg *config.Config, file, what, op string, opts Options) (func(), error) {
	release, err := filelock.Acquire(filepath.Join(cfg.GetPaths().Locks, file+".lock"), op, lockWait, func(holder string) {
		opts.progress(fmt.Sprintf("Waiting for %s: %s", what, holder))
	})
	var busy *filelock.BusyError
	if errors.As(err, &busy) {
		return nil, kindError{fmt.Errorf("%s is busy: %s hasn't finished; try again later", what, busy.Holder), ErrBusy}
	}
	return release, err
}

func lockRecords(cfg *config.Config, op string, opts Options) (func(), error) {
	return lock(cfg, "records", "vmm's records", op, opts)
}

func lockVMName(cfg *config.Config, name, op string, opts Options) (func(), error) {
	return lock(cfg, "vm-"+name, fmt.Sprintf("VM '%s'", name), op, opts)
}

// lockVM locks a VM and brings v up to date with its record and process. op
// describes the operation to anyone kept waiting, such as "vmm stop".
func lockVM(cfg *config.Config, v *vm.VM, op string, opts Options) (func(), error) {
	unlock, err := lockVMName(cfg, v.Name, op, opts)
	if err != nil {
		return nil, err
	}
	current, err := loadVM(cfg, v.Name)
	if err == nil && current.ID != v.ID {
		err = kindError{fmt.Errorf("VM '%s' has been deleted and created again", v.Name), ErrNotFound}
	}
	if err != nil {
		unlock()
		return nil, err
	}
	*v = *current
	return unlock, nil
}

// loadVM returns a VM's record with its current state.
func loadVM(cfg *config.Config, name string) (*vm.VM, error) {
	v, err := vm.Load(cfg.GetPaths().VMs, name)
	if errors.Is(err, os.ErrNotExist) {
		return nil, kindError{fmt.Errorf("VM '%s' not found", name), ErrNotFound}
	}
	if err != nil {
		return nil, err
	}
	hypervisor.UpdateVMState(v)
	return v, nil
}

// WithVM runs fn while nothing else can act on the named VM, giving it the
// VM's record and current state. fn mustn't call the operations in this
// package that lock the VM themselves.
func WithVM(cfg *config.Config, name, op string, opts Options, fn func(v *vm.VM) error) error {
	unlock, err := lockVMName(cfg, name, op, opts)
	if err != nil {
		return err
	}
	defer unlock()
	v, err := loadVM(cfg, name)
	if err != nil {
		return err
	}
	return fn(v)
}

// EditVM is WithVM for changing the VM's record, which it saves if edit
// succeeds. Never load, change and save a record without it: a change made by
// someone else in between would be lost.
func EditVM(cfg *config.Config, name, op string, opts Options, edit func(v *vm.VM) error) error {
	return WithVM(cfg, name, op, opts, func(v *vm.VM) error {
		if err := edit(v); err != nil {
			return err
		}
		if err := v.Save(cfg.GetPaths().VMs); err != nil {
			return fmt.Errorf("failed to save VM: %w", err)
		}
		return nil
	})
}

// lockCluster locks a cluster and returns its current record.
func lockCluster(cfg *config.Config, cl *cluster.Cluster, op string, opts Options) (*cluster.Cluster, func(), error) {
	unlock, err := lock(cfg, "cluster-"+cl.Name, fmt.Sprintf("cluster '%s'", cl.Name), op, opts)
	if err != nil {
		return nil, nil, err
	}
	paths := cfg.GetPaths()
	if !cluster.Exists(paths.Clusters, cl.Name) {
		unlock()
		return nil, nil, kindError{fmt.Errorf("cluster '%s' has been deleted", cl.Name), ErrNotFound}
	}
	current, err := cluster.Load(paths.Clusters, cl.Name)
	if err == nil && !current.CreatedAt.Equal(cl.CreatedAt) {
		err = kindError{fmt.Errorf("cluster '%s' has been deleted and created again", cl.Name), ErrNotFound}
	}
	if err != nil {
		unlock()
		return nil, nil, err
	}
	return current, unlock, nil
}

// ensureManagedKey creates vmm's SSH key if this is its first use. Unlocked,
// two first uses at once could each make one, and the VM given the key that
// was then replaced couldn't be logged in to.
func ensureManagedKey(cfg *config.Config, opts Options) error {
	unlock, err := lockRecords(cfg, "creating vmm's SSH key", opts)
	if err != nil {
		return err
	}
	defer unlock()
	return sshkey.EnsureKeyPair(cfg.GetPaths().SSH)
}

// MergeKubeconfig adds a cluster to the user's kubeconfig, and
// removeKubeconfigContext takes it out again.
func MergeKubeconfig(cfg *config.Config, name, kubeconfig string, opts Options) error {
	unlock, err := lockRecords(cfg, "updating the kubeconfig", opts)
	if err != nil {
		return err
	}
	defer unlock()
	return cluster.MergeKubeconfig(name, kubeconfig)
}

func removeKubeconfigContext(cfg *config.Config, name string, opts Options) error {
	unlock, err := lockRecords(cfg, "updating the kubeconfig", opts)
	if err != nil {
		return err
	}
	defer unlock()
	return cluster.RemoveKubeconfigContext(name)
}
