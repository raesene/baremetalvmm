package lifecycle

import (
	"fmt"

	"github.com/raesene/baremetalvmm/internal/config"
	"github.com/raesene/baremetalvmm/internal/portforward"
	"github.com/raesene/baremetalvmm/internal/vm"
)

// AddPortForward adds a forward to a VM and, if the VM is running, installs it
// at once. It returns the VM, and whether the forward is live. A forward that
// can't be added is ErrInvalid, and also portforward.ErrExists if the VM
// already has it.
func AddPortForward(cfg *config.Config, name string, pf vm.PortForward, opts Options) (v *vm.VM, live bool, err error) {
	err = WithVM(cfg, name, "adding a port forward", opts, func(current *vm.VM) error {
		v = current
		// Held until the VM is saved, so nobody else can take the host port
		unlock, err := lockRecords(cfg, "adding a port forward", opts)
		if err != nil {
			return err
		}
		defer unlock()

		vmsDir := cfg.GetPaths().VMs
		all, err := vm.List(vmsDir)
		if err != nil {
			return fmt.Errorf("failed to list VMs: %w", err)
		}
		netMgr := newHostNet(cfg)
		if live, err = portforward.Add(netMgr, all, v, pf); err != nil {
			return invalid(err)
		}
		if err := v.Save(vmsDir); err != nil {
			if live {
				if rerr := netMgr.RemovePortForward(pf.HostPort, pf.GuestPort, v.IPAddress, pf.Protocol); rerr != nil {
					opts.warn("failed to remove the unsaved port forward: %v", rerr)
				}
			}
			return fmt.Errorf("failed to save VM: %w", err)
		}
		return nil
	})
	return v, live, err
}

// RemovePortForward removes a forward from a VM and the firewall. An empty
// protocol matches either, if only one forward has those ports.
func RemovePortForward(cfg *config.Config, name string, hostPort, guestPort int, protocol string, opts Options) (removed vm.PortForward, err error) {
	err = EditVM(cfg, name, "removing a port forward", opts, func(v *vm.VM) error {
		i, err := portforward.Find(v, hostPort, guestPort, protocol)
		if err != nil {
			return invalid(err)
		}
		if removed, err = portforward.Remove(newHostNet(cfg), v, i); err != nil {
			return fmt.Errorf("failed to remove firewall rules: %w", err)
		}
		return nil
	})
	return removed, err
}

// ApplyPortForwards reinstalls a running VM's forwards in the firewall and
// returns the VM.
func ApplyPortForwards(cfg *config.Config, name string, opts Options) (v *vm.VM, err error) {
	err = WithVM(cfg, name, "applying port forwards", opts, func(current *vm.VM) error {
		v = current
		if v.State != vm.StateRunning {
			return kindError{fmt.Errorf("VM '%s' is not running; its forwards are applied when it starts", name), ErrNotRunning}
		}
		if err := portforward.Apply(newHostNet(cfg), v); err != nil {
			return fmt.Errorf("failed to apply port forwards: %w", err)
		}
		return nil
	})
	return v, err
}
