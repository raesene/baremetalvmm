package lifecycle

import (
	"fmt"
	"path/filepath"

	"github.com/raesene/baremetalvmm/internal/config"
	"github.com/raesene/baremetalvmm/internal/image"
	"github.com/raesene/baremetalvmm/internal/network"
	"github.com/raesene/baremetalvmm/internal/portforward"
	"github.com/raesene/baremetalvmm/internal/validate"
	"github.com/raesene/baremetalvmm/internal/vm"
)

// VMSpec describes a VM to create. Sizes have no defaults here: the CLI and
// web each fill in their own.
type VMSpec struct {
	Name string
	Resources
	Image  string // "" for the default rootfs
	Kernel string // "" for the default kernel (nested-kernel when Nested)
	// Backend is the hypervisor asked for, "" for the default. See ChooseBackend.
	Backend               string
	Nested                bool
	RestrictLocalNetworks bool
	NoAutoStart           bool
	DNSServers            []string
	SSHPublicKey          string
	PortForwards          []vm.PortForward
	Mounts                []vm.Mount
}

// CreateVM checks a spec and records the VM. Nothing is built on the host
// until its first start.
func CreateVM(cfg *config.Config, spec VMSpec) (*vm.VM, error) {
	if err := validate.VMName(spec.Name); err != nil {
		return nil, invalid(err)
	}
	if err := spec.checkSizes(); err != nil {
		return nil, invalid(err)
	}
	for _, dns := range spec.DNSServers {
		if err := validate.DNSServer(dns); err != nil {
			return nil, invalid(err)
		}
	}
	if spec.RestrictLocalNetworks {
		if err := CheckRestrictedDNS(spec.DNSServers); err != nil {
			return nil, invalid(err)
		}
	}

	if err := cfg.EnsureDirectories(); err != nil {
		return nil, fmt.Errorf("failed to create directories: %w", err)
	}
	paths := cfg.GetPaths()
	// Held until the VM is saved, so nobody else can take its name or ports
	unlock, err := lockRecords(cfg, "creating VM '"+spec.Name+"'", Options{})
	if err != nil {
		return nil, err
	}
	defer unlock()
	if vm.Exists(paths.VMs, spec.Name) {
		return nil, kindError{fmt.Errorf("VM '%s' already exists", spec.Name), ErrExists}
	}

	imgMgr := image.NewManager(paths.Kernels, paths.Rootfs)
	if err := checkImageAndKernel(imgMgr, spec.Image, spec.Kernel); err != nil {
		return nil, err
	}
	spec.Backend, spec.Kernel, err = ChooseBackend(imgMgr, spec.Backend, spec.Nested, spec.Kernel)
	if err != nil {
		return nil, invalid(err)
	}

	if len(spec.PortForwards) > 0 {
		all, err := vm.List(paths.VMs)
		if err != nil {
			return nil, fmt.Errorf("failed to list VMs: %w", err)
		}
		if err := portforward.CheckNew(all, spec.Name, spec.PortForwards); err != nil {
			return nil, invalid(err)
		}
	}

	v := newVM(paths, spec)
	if err := v.Save(paths.VMs); err != nil {
		return nil, fmt.Errorf("failed to save VM config: %w", err)
	}
	return v, nil
}

// newVM builds the record of a checked spec, with the VM's network identity
// and socket path.
func newVM(paths *config.Paths, spec VMSpec) *vm.VM {
	v := vm.NewVM(spec.Name)
	v.CPUs = spec.CPUs
	v.MemoryMB = spec.MemoryMB
	v.DiskSizeMB = spec.DiskSizeMB
	v.Image = spec.Image
	v.Kernel = spec.Kernel
	v.Backend = spec.Backend
	v.Nested = spec.Nested
	v.RestrictLocalNetworks = spec.RestrictLocalNetworks
	v.AutoStart = !spec.NoAutoStart
	v.DNSServers = spec.DNSServers
	v.SSHPublicKey = spec.SSHPublicKey
	v.PortForwards = spec.PortForwards
	v.Mounts = spec.Mounts
	v.MacAddress = v.GenerateMacAddress()
	v.TapDevice = network.GenerateTapName(v.ID)
	v.SocketPath = filepath.Join(paths.Sockets, v.Name+".sock")
	return v
}

// checkImageAndKernel checks that a requested image and kernel, "" for
// neither, are names vmm could have given them and exist.
func checkImageAndKernel(imgMgr *image.Manager, imageName, kernelName string) error {
	if imageName != "" {
		if err := validate.ImageName(imageName); err != nil {
			return invalid(err)
		}
		if !imgMgr.ImageExists(imageName) {
			return invalid(fmt.Errorf("image '%s' not found; 'vmm image list' shows the available images", imageName))
		}
	}
	if kernelName != "" {
		if err := validate.KernelName(kernelName); err != nil {
			return invalid(err)
		}
		if !imgMgr.KernelExists(kernelName) {
			return invalid(fmt.Errorf("kernel '%s' not found; 'vmm kernel list' shows the available kernels", kernelName))
		}
	}
	return nil
}

// checkSizes checks all three sizes are given and within bounds.
func (r Resources) checkSizes() error {
	if err := validate.CPUs(r.CPUs); err != nil {
		return err
	}
	if err := validate.MemoryMB(r.MemoryMB); err != nil {
		return err
	}
	return validate.DiskSizeMB(r.DiskSizeMB)
}
