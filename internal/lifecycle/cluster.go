package lifecycle

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/raesene/baremetalvmm/internal/cluster"
	"github.com/raesene/baremetalvmm/internal/config"
	"github.com/raesene/baremetalvmm/internal/hypervisor"
	"github.com/raesene/baremetalvmm/internal/image"
	"github.com/raesene/baremetalvmm/internal/sshkey"
	"github.com/raesene/baremetalvmm/internal/validate"
	"github.com/raesene/baremetalvmm/internal/vm"
)

// DefaultOpenShiftVersion is the MicroShift version clusters get when none is
// given.
const DefaultOpenShiftVersion = "4.20"

// ClusterSpec describes a cluster to create.
type ClusterSpec struct {
	Name    string
	Distro  string // cluster.DistroKubeadm or cluster.DistroOpenShift
	CNI     string
	Workers int // ignored for OpenShift, which is single-node
	// Resources are per node. Use ClusterDefaults for any not asked for.
	Resources
	K8sVersion       string // exact or minor, "" to go by Image or the default
	OpenShiftVersion string // "" for DefaultOpenShiftVersion
	Image            string // "" for the k8s rootfs matching K8sVersion
	Kernel           string // "" for the best installed kernel for the distro
	// SSHPublicKey is added to the VMs alongside vmm's managed key.
	SSHPublicKey string
	// SSHKeyPath is the private key to provision with, "" for the managed key.
	SSHKeyPath       string
	Nested           bool
	AdminWorkstation bool
}

// StartFunc boots one of a cluster's VMs, so a caller can wrap Start.
type StartFunc func(v *vm.VM) error

// ClusterDefaults returns the default node size for a distribution.
func ClusterDefaults(distro string) Resources {
	if distro == cluster.DistroOpenShift {
		return Resources{CPUs: 4, MemoryMB: 8192, DiskSizeMB: 20480}
	}
	return Resources{CPUs: 2, MemoryMB: 4096, DiskSizeMB: 10240}
}

// OrDefaults fills in the sizes that are zero from d.
func (r Resources) OrDefaults(d Resources) Resources {
	if r.CPUs == 0 {
		r.CPUs = d.CPUs
	}
	if r.MemoryMB == 0 {
		r.MemoryMB = d.MemoryMB
	}
	if r.DiskSizeMB == 0 {
		r.DiskSizeMB = d.DiskSizeMB
	}
	return r
}

// check validates what can be without looking at the host.
func (s *ClusterSpec) check() error {
	if err := validate.ClusterName(s.Name); err != nil {
		return err
	}
	if err := validate.CNI(s.CNI); err != nil {
		return err
	}
	if s.Workers < 0 {
		return fmt.Errorf("invalid worker count %d", s.Workers)
	}
	if err := s.checkSizes(); err != nil {
		return err
	}
	kind, minimum := "Kubernetes", Resources{CPUs: 2, MemoryMB: 2048}
	if s.Distro == cluster.DistroOpenShift {
		kind, minimum = "OpenShift", Resources{CPUs: 2, MemoryMB: 4096, DiskSizeMB: 10240}
		if err := validate.OpenShiftVersion(s.OpenShiftVersion); err != nil {
			return err
		}
	} else if s.K8sVersion != "" {
		if err := validate.K8sVersionOrMinor(s.K8sVersion); err != nil {
			return err
		}
	}
	if s.CPUs < minimum.CPUs {
		return fmt.Errorf("%s requires at least %d CPUs (got %d)", kind, minimum.CPUs, s.CPUs)
	}
	if s.MemoryMB < minimum.MemoryMB {
		return fmt.Errorf("%s requires at least %d MB memory (got %d)", kind, minimum.MemoryMB, s.MemoryMB)
	}
	if s.DiskSizeMB < minimum.DiskSizeMB {
		return fmt.Errorf("%s requires at least %d MB disk (got %d)", kind, minimum.DiskSizeMB, s.DiskSizeMB)
	}
	return nil
}

// CreateCluster checks a spec and records the cluster and its VMs, which it
// returns. ProvisionCluster then boots them and installs Kubernetes. A
// Kubernetes rootfs that isn't local yet is downloaded, so this can take a
// while.
func CreateCluster(cfg *config.Config, spec ClusterSpec, opts Options) (*cluster.Cluster, []*vm.VM, error) {
	isOpenShift := spec.Distro == cluster.DistroOpenShift
	spec.CNI = cluster.NormalizeCNI(spec.CNI)
	if isOpenShift {
		if spec.Workers > 0 {
			opts.progress("Note: OpenShift (MicroShift) is single-node; ignoring the worker count")
			spec.Workers = 0
		}
		if spec.OpenShiftVersion == "" {
			spec.OpenShiftVersion = DefaultOpenShiftVersion
		}
	}
	if err := spec.check(); err != nil {
		return nil, nil, invalid(err)
	}

	if err := cfg.EnsureDirectories(); err != nil {
		return nil, nil, fmt.Errorf("failed to create directories: %w", err)
	}
	paths := cfg.GetPaths()
	if cluster.Exists(paths.Clusters, spec.Name) {
		return nil, nil, kindError{fmt.Errorf("cluster '%s' already exists", spec.Name), ErrExists}
	}

	if spec.SSHKeyPath == "" {
		if err := ensureManagedKey(cfg, opts); err != nil {
			return nil, nil, fmt.Errorf("failed to ensure vmm SSH key: %w", err)
		}
		spec.SSHKeyPath = sshkey.PrivateKeyPath(paths.SSH)
		opts.progress("Using vmm-managed SSH key for cluster provisioning")
	}

	cl := cluster.NewCluster(spec.Name, spec.Workers, spec.K8sVersion, spec.Distro, spec.CNI)
	cl.CPUs = spec.CPUs
	cl.MemoryMB = spec.MemoryMB
	cl.DiskSizeMB = spec.DiskSizeMB
	cl.SSHKeyPath = spec.SSHKeyPath
	cl.Nested = spec.Nested
	if spec.AdminWorkstation {
		cl.AdminVM = spec.Name + "-admin"
	}
	// Before downloading anything, and again before saving: see CheckVMNames.
	if err := cl.CheckVMNames(paths.VMs); err != nil {
		return nil, nil, kindError{err, ErrExists}
	}

	imgMgr := image.NewManager(paths.Kernels, paths.Rootfs)
	if err := checkImageAndKernel(imgMgr, spec.Image, spec.Kernel); err != nil {
		return nil, nil, err
	}
	cl.Kernel = spec.Kernel
	if cl.Kernel == "" {
		cl.Kernel = clusterKernel(imgMgr, isOpenShift)
		if cl.Kernel != "" {
			opts.progress(fmt.Sprintf("Using %s (default for %s clusters)", cl.Kernel, cl.Distro))
		}
	}
	if spec.Nested {
		if err := CheckNestedCluster(imgMgr, isOpenShift, cl.Kernel); err != nil {
			return nil, nil, invalid(err)
		}
		opts.progress("Nodes will run nested under cloud-hypervisor")
	}
	var adminImage string
	if spec.AdminWorkstation {
		if adminImage = imgMgr.FindSecurityRootfs(); adminImage == "" {
			return nil, nil, invalid(errors.New("an admin workstation requires a security-* rootfs image (none found; download one with 'vmm image pull security-rootfs')"))
		}
	}

	if isOpenShift {
		// MicroShift is installed onto the base Ubuntu rootfs when the
		// cluster is provisioned.
		cl.OpenShiftVer = spec.OpenShiftVersion
		cl.K8sVersion = ""
		cl.Image = spec.Image
	} else {
		// The image and Kubernetes version must agree: pick one from the other.
		chosen, version, err := cluster.ChooseK8sImage(imgMgr, spec.Image, spec.K8sVersion)
		if err != nil {
			return nil, nil, invalid(err)
		}
		if spec.Image == "" && chosen != "" {
			opts.progress("Using pre-built Kubernetes rootfs: " + chosen)
		}
		cl.Image, cl.K8sVersion = chosen, version
	}

	// Held until everything is saved, so nobody else can take the names
	unlock, err := lockRecords(cfg, "creating cluster '"+spec.Name+"'", opts)
	if err != nil {
		return nil, nil, err
	}
	defer unlock()
	if cluster.Exists(paths.Clusters, spec.Name) {
		return nil, nil, kindError{fmt.Errorf("cluster '%s' already exists", spec.Name), ErrExists}
	}
	if err := cl.CheckVMNames(paths.VMs); err != nil {
		return nil, nil, kindError{err, ErrExists}
	}

	// The workstation gets a key of its own for SSH to the nodes.
	var adminPubKey string
	if spec.AdminWorkstation {
		key, err := sshkey.GenerateClusterKeyPair(paths.SSH, spec.Name)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to create cluster admin SSH key: %w", err)
		}
		adminPubKey = key
		opts.progress(fmt.Sprintf("Admin workstation enabled: %s (image: %s)", cl.AdminVM, adminImage))
	}

	if err := cl.Save(paths.Clusters); err != nil {
		return nil, nil, fmt.Errorf("failed to save cluster config: %w", err)
	}

	var vms []*vm.VM
	for _, name := range cl.AllVMs() {
		vmSpec := VMSpec{
			Name:         name,
			Resources:    spec.Resources,
			Image:        cl.Image,
			Kernel:       cl.Kernel,
			SSHPublicKey: sshkey.JoinKeys(spec.SSHPublicKey, adminPubKey),
		}
		if name == cl.AdminVM {
			vmSpec = VMSpec{
				Name:         name,
				Resources:    Resources{CPUs: 2, MemoryMB: 4096, DiskSizeMB: 20480},
				Image:        adminImage,
				SSHPublicKey: spec.SSHPublicKey,
			}
		}
		v := newVM(paths, vmSpec)
		cl.ConfigureNodeVM(v)
		if err := v.Save(paths.VMs); err != nil {
			err = fmt.Errorf("failed to save VM '%s': %w", name, err)
			cl.SetError(err.Error())
			if serr := cl.Save(paths.Clusters); serr != nil {
				opts.warn("failed to save cluster state: %v", serr)
			}
			return cl, vms, err
		}
		vms = append(vms, v)
	}
	return cl, vms, nil
}

// clusterKernel picks the installed kernel best suited to a distribution, or
// "" (the default kernel) if none is. MicroShift needs broad module coverage
// for CRI-O and kindnet.
func clusterKernel(imgMgr *image.Manager, openshift bool) string {
	candidates := []string{"k8s-kernel"}
	if openshift {
		candidates = []string{"security-kernel", "k8s-kernel"}
	}
	for _, k := range candidates {
		if imgMgr.KernelExists(k) {
			return k
		}
	}
	return ""
}

// saveCluster saves a cluster being provisioned, unless it has been deleted
// meanwhile (ErrNotFound): saving it then would bring back its record.
func saveCluster(cfg *config.Config, cl *cluster.Cluster, opts Options) error {
	_, unlock, err := lockCluster(cfg, cl, "saving its state", opts)
	if err != nil {
		return err
	}
	defer unlock()
	return cl.Save(cfg.GetPaths().Clusters)
}

// ProvisionCluster boots a created cluster's VMs, installs Kubernetes on them
// and merges the cluster's kubeconfig. start boots each VM; nil means Start.
// On failure the cluster is saved in the error state with the reason, and its
// VMs are left running for debugging.
//
// It takes many minutes and doesn't hold the cluster's lock, so a cluster can
// be deleted without waiting for it. It then returns ErrNotFound.
func ProvisionCluster(cfg *config.Config, cl *cluster.Cluster, start StartFunc, opts Options) error {
	err := provisionCluster(cfg, cl, start, opts)
	if err != nil {
		cl.SetError(err.Error())
	} else {
		cl.State = cluster.StateRunning
		cl.StatusMessage = ""
	}
	if serr := saveCluster(cfg, cl, opts); errors.Is(serr, ErrNotFound) {
		return serr
	} else if serr != nil {
		opts.warn("failed to save cluster state: %v", serr)
	}
	return err
}

func provisionCluster(cfg *config.Config, cl *cluster.Cluster, start StartFunc, opts Options) error {
	paths := cfg.GetPaths()

	opts.progress("Starting all VMs...")
	if _, err := startVMs(cfg, cl, start, opts); err != nil {
		return err
	}
	// The workstation isn't a node, so it is left out of provisioning.
	var nodes []cluster.NodeInfo
	for _, name := range cl.ClusterVMs() {
		v, err := vm.Load(paths.VMs, name)
		if err != nil {
			return fmt.Errorf("failed to load VM '%s': %w", name, err)
		}
		nodes = append(nodes, cluster.NodeInfo{Name: name, IP: v.IPAddress})
	}

	opts.progress("Provisioning the cluster...")
	sshKeys := ClusterSSHKeys(cfg, cl)
	if err := cluster.ProvisionCluster(cl, sshKeys, nodes); err != nil {
		return fmt.Errorf("provisioning failed: %w", err)
	}

	opts.progress("Configuring kubeconfig...")
	kubeconfig, err := cluster.FetchKubeconfig(cl, sshKeys)
	if err != nil {
		return err
	}
	if err := mergeIfExists(cfg, cl, kubeconfig, opts); err != nil {
		return fmt.Errorf("failed to merge kubeconfig: %w", err)
	}

	if cl.AdminVM != "" {
		setUpAdminVM(cfg, cl, sshKeys, kubeconfig, nodes, opts)
	}
	return nil
}

// mergeIfExists merges a cluster's kubeconfig unless it has been deleted,
// since nothing would then remove it again.
func mergeIfExists(cfg *config.Config, cl *cluster.Cluster, kubeconfig string, opts Options) error {
	_, unlock, err := lockCluster(cfg, cl, "merging its kubeconfig", opts)
	if err != nil {
		return err
	}
	defer unlock()
	return MergeKubeconfig(cfg, cl.Name, kubeconfig, opts)
}

// setUpAdminVM gives the admin workstation the kubeconfig and SSH access to
// the nodes. The cluster works without either, so failures are warnings.
func setUpAdminVM(cfg *config.Config, cl *cluster.Cluster, sshKeys []string, kubeconfig string, nodes []cluster.NodeInfo, opts Options) {
	paths := cfg.GetPaths()
	v, err := vm.Load(paths.VMs, cl.AdminVM)
	if err != nil {
		opts.warn("failed to load admin workstation %s: %v", cl.AdminVM, err)
		return
	}
	opts.progress(fmt.Sprintf("Copying kubeconfig to admin workstation %s...", cl.AdminVM))
	if err := cluster.CopyKubeconfigToVM(v.IPAddress, sshKeys, kubeconfig, cl.ControlPlaneIP); err != nil {
		opts.warn("failed to copy kubeconfig to admin workstation: %v", err)
	}
	opts.progress(fmt.Sprintf("Installing node SSH access on admin workstation %s...", cl.AdminVM))
	if err := cluster.InstallAdminKey(v.IPAddress, sshKeys, sshkey.ClusterKeyPath(paths.SSH, cl.Name), cl.Name, nodes); err != nil {
		opts.warn("failed to install node SSH access on admin workstation: %v", err)
	}
}

// ClusterSSHKeys returns the private keys for SSH to a cluster's VMs: the key
// that provisioned it, then vmm's managed key (see cluster.SSHKeys).
func ClusterSSHKeys(cfg *config.Config, cl *cluster.Cluster) []string {
	return cluster.SSHKeys(config.ExpandHome(strings.TrimSuffix(cl.SSHKeyPath, ".pub")), cfg.GetPaths().SSH)
}

// startVMs boots those of a cluster's VMs that aren't running, control plane
// first so the kubelets find the API server, and returns when each was
// started.
func startVMs(cfg *config.Config, cl *cluster.Cluster, start StartFunc, opts Options) (map[string]time.Time, error) {
	if start == nil {
		start = func(v *vm.VM) error { return Start(cfg, v, Options{Warn: opts.Warn}) }
	}
	started := map[string]time.Time{}
	for _, name := range cl.AllVMs() {
		v, err := vm.Load(cfg.GetPaths().VMs, name)
		if err != nil {
			return started, fmt.Errorf("VM '%s' of cluster '%s' not found: %w", name, cl.Name, err)
		}
		hypervisor.UpdateVMState(v)
		if v.State == vm.StateRunning {
			opts.progress(fmt.Sprintf("VM '%s' is already running", name))
			continue
		}
		at := time.Now()
		if err := start(v); err != nil && !errors.Is(err, ErrVMRunning) {
			return started, fmt.Errorf("failed to start VM '%s': %w", name, err)
		}
		started[name] = at
		opts.progress(fmt.Sprintf("Started VM '%s' (%s)", name, v.IPAddress))
	}
	return started, nil
}

// StartCluster boots a stopped cluster's VMs. It returns when each one was
// started, which cluster.WaitForNodesAfterStart needs to tell a node's new
// Ready status from the one before it stopped.
func StartCluster(cfg *config.Config, cl *cluster.Cluster, start StartFunc, opts Options) (map[string]time.Time, error) {
	current, unlock, err := lockCluster(cfg, cl, "starting", opts)
	if err != nil {
		return nil, err
	}
	defer unlock()
	*cl = *current
	if cl.State == cluster.StateCreating || cl.ControlPlaneIP == "" {
		return nil, invalid(fmt.Errorf("cluster '%s' was never provisioned (state: %s)", cl.Name, cl.State))
	}
	started, err := startVMs(cfg, cl, start, opts)
	if err != nil {
		return started, err
	}
	cl.State = cluster.StateRunning
	if err := cl.Save(cfg.GetPaths().Clusters); err != nil {
		opts.warn("failed to save cluster state: %v", err)
	}
	return started, nil
}

// StopCluster stops a cluster's VMs: the workers and admin workstation
// together, then the control plane, so the kubelets don't spend their
// shutdown failing to reach it.
func StopCluster(cfg *config.Config, cl *cluster.Cluster, opts Options) error {
	current, unlock, err := lockCluster(cfg, cl, "stopping", opts)
	if err != nil {
		return err
	}
	defer unlock()
	*cl = *current
	if err := stopClusterVMs(cfg, cl, opts); err != nil {
		return fmt.Errorf("cluster '%s' not stopped: %w", cl.Name, err)
	}
	cl.State = cluster.StateStopped
	if err := cl.Save(cfg.GetPaths().Clusters); err != nil {
		opts.warn("failed to save cluster state: %v", err)
	}
	return nil
}

// stopClusterVMs stops those of a cluster's VMs that are running. It tries
// them all, and joins the errors of any that couldn't be stopped.
func stopClusterVMs(cfg *config.Config, cl *cluster.Cluster, opts Options) error {
	first := append([]string{}, cl.WorkerVMs...)
	if cl.AdminVM != "" {
		first = append(first, cl.AdminVM)
	}
	var errs []error
	for _, group := range [][]string{first, {cl.ControlPlaneVM}} {
		var running []*vm.VM
		for _, name := range group {
			v, err := vm.Load(cfg.GetPaths().VMs, name)
			if err != nil {
				opts.warn("VM '%s' not found, skipping", name)
				continue
			}
			hypervisor.UpdateVMState(v)
			if v.State == vm.StateRunning {
				running = append(running, v)
			}
		}
		errs = append(errs, StopAll(cfg, running, opts)...)
	}
	return errors.Join(errs...)
}

// DeleteCluster deletes a cluster, its VMs, its kubeconfig context and its
// admin key, and returns the names of the VMs it deleted. If a VM can't be
// stopped or deleted, that VM and the cluster's record are kept, so deleting
// the cluster can be tried again.
func DeleteCluster(cfg *config.Config, cl *cluster.Cluster, opts Options) ([]string, error) {
	current, unlock, err := lockCluster(cfg, cl, "deleting", opts)
	if err != nil {
		return nil, err
	}
	defer unlock()
	*cl = *current
	if cl.State == cluster.StateRunning && !opts.Force {
		return nil, kindError{fmt.Errorf("cluster '%s' is running", cl.Name), ErrVMRunning}
	}
	opts.Force = true // for its VMs, whatever state they are in
	paths := cfg.GetPaths()

	// Together first, as it is much quicker than one by one in Delete, which
	// retries and reports any that are left.
	if err := stopClusterVMs(cfg, cl, opts); err != nil {
		opts.warn("%v", err)
	}
	var deleted []string
	var errs []error
	for _, name := range cl.AllVMs() {
		v, err := vm.Load(paths.VMs, name)
		if err != nil {
			continue // stopClusterVMs warned about it
		}
		if err := Delete(cfg, v, opts); err != nil && !errors.Is(err, ErrNotFound) {
			errs = append(errs, err)
			continue
		}
		deleted = append(deleted, name)
		opts.progress(fmt.Sprintf("Deleted VM '%s'", name))
	}
	if len(errs) > 0 {
		return deleted, fmt.Errorf("cluster '%s' not deleted: %w", cl.Name, errors.Join(errs...))
	}

	if err := removeKubeconfigContext(cfg, cl.Name, opts); err != nil {
		opts.warn("failed to remove kubeconfig context: %v", err)
	}
	if err := sshkey.RemoveClusterKeyPair(paths.SSH, cl.Name); err != nil {
		opts.warn("failed to remove cluster admin SSH key: %v", err)
	}
	if err := cluster.Delete(paths.Clusters, cl.Name); err != nil {
		return deleted, fmt.Errorf("failed to delete cluster config: %w", err)
	}
	return deleted, nil
}
