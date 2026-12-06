package lifecycle

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/raesene/baremetalvmm/internal/config"
	"github.com/raesene/baremetalvmm/internal/hypervisor"
	"github.com/raesene/baremetalvmm/internal/image"
	"github.com/raesene/baremetalvmm/internal/validate"
	"github.com/raesene/baremetalvmm/internal/vm"
)

// Resources are the sizes Resize can change. Zero leaves a value as it is.
type Resources struct {
	CPUs       int
	MemoryMB   int
	DiskSizeMB int
}

// ErrVMRunning is returned when a VM has to be stopped first.
var ErrVMRunning = errors.New("stop the VM first")

// ErrDiskShrink is returned for a disk size below the VM's current disk.
var ErrDiskShrink = errors.New("disks can only grow")

// ErrInvalidResources matches (errors.Is) a request with no sizes in it or a
// size outside the limits. The error's message is the validation message.
var ErrInvalidResources = errors.New("invalid resources")

type invalidError struct{ error }

func (e invalidError) Unwrap() error      { return e.error }
func (invalidError) Is(target error) bool { return target == ErrInvalidResources }

// Resize changes a stopped VM's vCPUs, memory and disk size and saves it.
// Neither backend can resize a running guest, so a running VM is refused;
// the new CPU and memory sizes apply from its next start. A disk that
// already exists is grown in place (never shrunk). A VM that has never
// started has no disk yet, so its first start creates one at the new size.
//
// It returns a description of each value that changed, empty when the VM
// already had the sizes asked for.
func Resize(cfg *config.Config, v *vm.VM, want Resources) ([]string, error) {
	if want == (Resources{}) {
		return nil, invalidError{errors.New("nothing to change: give a CPU count, memory or disk size")}
	}
	if want.CPUs != 0 {
		if err := validate.CPUs(want.CPUs); err != nil {
			return nil, invalidError{err}
		}
	}
	if want.MemoryMB != 0 {
		if err := validate.MemoryMB(want.MemoryMB); err != nil {
			return nil, invalidError{err}
		}
	}
	if want.DiskSizeMB != 0 {
		if err := validate.DiskSizeMB(want.DiskSizeMB); err != nil {
			return nil, invalidError{err}
		}
	}

	hypervisor.UpdateVMState(v)
	switch v.State {
	case vm.StateRunning, vm.StateStarting, vm.StateStopping:
		return nil, fmt.Errorf("VM '%s' is %s: %w", v.Name, v.State, ErrVMRunning)
	}

	var changed []string

	// The disk goes first: it is the step that can fail part way, and the
	// record shouldn't claim new CPU or memory sizes if it does.
	if want.DiskSizeMB != 0 {
		grown, err := resizeDisk(cfg, v, want.DiskSizeMB)
		if err != nil {
			return nil, err
		}
		if grown || want.DiskSizeMB != v.DiskSizeMB {
			changed = append(changed, fmt.Sprintf("disk %d → %d MB", v.DiskSizeMB, want.DiskSizeMB))
			v.DiskSizeMB = want.DiskSizeMB
		}
	}
	if want.CPUs != 0 && want.CPUs != v.CPUs {
		changed = append(changed, fmt.Sprintf("vCPUs %d → %d", v.CPUs, want.CPUs))
		v.CPUs = want.CPUs
	}
	if want.MemoryMB != 0 && want.MemoryMB != v.MemoryMB {
		changed = append(changed, fmt.Sprintf("memory %d → %d MB", v.MemoryMB, want.MemoryMB))
		v.MemoryMB = want.MemoryMB
	}

	if len(changed) == 0 {
		return nil, nil
	}
	if err := v.Save(cfg.GetPaths().VMs); err != nil {
		return nil, fmt.Errorf("failed to save VM: %w", err)
	}
	return changed, nil
}

// resizeDisk grows the VM's rootfs to sizeMB if it exists, reporting whether
// it did. The image file is what the guest sees, so it is checked rather than
// the recorded size, which can be smaller when the image was bigger than the
// size asked for at create time.
func resizeDisk(cfg *config.Config, v *vm.VM, sizeMB int) (bool, error) {
	path := RootfsPath(cfg, v)
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		// Never started: the first start creates the disk at this size.
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("failed to stat rootfs: %w", err)
	}
	currentMB := int((info.Size() + 1024*1024 - 1) / (1024 * 1024))
	if sizeMB < currentMB {
		return false, fmt.Errorf("VM '%s' has a %d MB disk and %w", v.Name, currentMB, ErrDiskShrink)
	}
	if sizeMB == currentMB {
		return false, nil
	}
	if err := image.GrowRootfs(path, sizeMB); err != nil {
		return false, err
	}
	return true, nil
}

// RootfsPath is where a VM's rootfs image lives, whether or not it has been
// created yet.
func RootfsPath(cfg *config.Config, v *vm.VM) string {
	if v.RootfsPath != "" {
		return v.RootfsPath
	}
	return filepath.Join(cfg.GetPaths().VMs, v.Name+".ext4")
}
