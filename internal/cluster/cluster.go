package cluster

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/raesene/baremetalvmm/internal/hypervisor"
	"github.com/raesene/baremetalvmm/internal/vm"
)

type State string

const (
	StateCreating State = "creating"
	StateRunning  State = "running"
	StateStopped  State = "stopped"
	StateError    State = "error"
)

// Distro identifies the Kubernetes distribution used for a cluster.
const (
	DistroKubeadm   = "kubeadm"
	DistroOpenShift = "openshift"
)

const (
	CNICilium = "cilium"
	CNICalico = "calico"
)

// NormalizeDistro maps user-supplied cluster type values (including friendly
// aliases) to a canonical distro, defaulting to kubeadm for unknown values.
func NormalizeDistro(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case DistroOpenShift, "microshift", "ocp", "okd":
		return DistroOpenShift
	default:
		return DistroKubeadm
	}
}

type Cluster struct {
	Name           string    `json:"name"`
	State          State     `json:"state"`
	StatusMessage  string    `json:"status_message,omitempty"`
	Distro         string    `json:"distro,omitempty"`
	CNI            string    `json:"cni,omitempty"`
	K8sVersion     string    `json:"k8s_version"`
	OpenShiftVer   string    `json:"openshift_version,omitempty"`
	ControlPlaneVM string    `json:"control_plane_vm"`
	WorkerVMs      []string  `json:"worker_vms"`
	AdminVM        string    `json:"admin_vm,omitempty"`
	ControlPlaneIP string    `json:"control_plane_ip"`
	PodSubnet      string    `json:"pod_subnet"`
	ServiceSubnet  string    `json:"service_subnet"`
	JoinToken      string    `json:"join_token,omitempty"`
	JoinCAHash     string    `json:"join_ca_hash,omitempty"`
	CPUs           int       `json:"cpus"`
	MemoryMB       int       `json:"memory_mb"`
	DiskSizeMB     int       `json:"disk_size_mb"`
	SSHKeyPath     string    `json:"ssh_key_path"`
	Image          string    `json:"image,omitempty"`
	Kernel         string    `json:"kernel,omitempty"`
	CreatedAt      time.Time `json:"created_at"`
	// Nested runs the nodes under Cloud Hypervisor with hardware
	// virtualization exposed, so they can run VMs themselves (Kata
	// Containers, KubeVirt). The admin workstation stays on Firecracker.
	Nested bool `json:"nested,omitempty"`
}

// NormalizeCNI lowercases a CNI name and fills in the default. Unknown names
// are kept, for validate.CNI to refuse.
func NormalizeCNI(s string) string {
	if s = strings.ToLower(strings.TrimSpace(s)); s != "" {
		return s
	}
	return CNICilium
}

func NewCluster(name string, workers int, k8sVersion, distro, cni string) *Cluster {
	if distro == "" {
		distro = DistroKubeadm
	}
	if cni == "" {
		cni = CNICilium
	}
	c := &Cluster{
		Name:           name,
		State:          StateCreating,
		Distro:         distro,
		CNI:            cni,
		K8sVersion:     k8sVersion,
		ControlPlaneVM: fmt.Sprintf("%s-control-plane", name),
		PodSubnet:      "10.244.0.0/16",
		ServiceSubnet:  "10.96.0.0/12",
		CPUs:           2,
		MemoryMB:       4096,
		DiskSizeMB:     10240,
		CreatedAt:      time.Now(),
	}
	// MicroShift is single-node by design; never create worker VMs.
	if distro != DistroOpenShift {
		for i := 1; i <= workers; i++ {
			c.WorkerVMs = append(c.WorkerVMs, fmt.Sprintf("%s-worker-%d", name, i))
		}
	}
	return c
}

func (c *Cluster) AllVMs() []string {
	vms := []string{c.ControlPlaneVM}
	vms = append(vms, c.WorkerVMs...)
	if c.AdminVM != "" {
		vms = append(vms, c.AdminVM)
	}
	return vms
}

// ClusterVMs returns only the Kubernetes cluster VMs (control plane + workers),
// excluding the admin workstation.
func (c *Cluster) ClusterVMs() []string {
	vms := []string{c.ControlPlaneVM}
	vms = append(vms, c.WorkerVMs...)
	return vms
}

// ConfigureNodeVM sets the backend of one of the cluster's VMs: nodes of a
// nested cluster run nested under Cloud Hypervisor, everything else
// (including the admin workstation) under the default backend.
func (c *Cluster) ConfigureNodeVM(v *vm.VM) {
	if c.Nested && v.Name != c.AdminVM {
		v.Backend = hypervisor.CloudHypervisor
		v.Nested = true
	}
}

// CheckVMNames returns an error if any VM the cluster would create already
// exists. Check before saving a new cluster: creating the VMs would overwrite
// the existing one's record, and deleting the cluster would delete it.
func (c *Cluster) CheckVMNames(vmsDir string) error {
	for _, name := range c.AllVMs() {
		if vm.Exists(vmsDir, name) {
			return fmt.Errorf("cluster '%s' needs a VM named '%s', which already exists", c.Name, name)
		}
	}
	return nil
}

func (c *Cluster) SetError(msg string) {
	c.State = StateError
	c.StatusMessage = msg
}

func (c *Cluster) Save(clusterDir string) error {
	path := filepath.Join(clusterDir, c.Name+".json")
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to marshal cluster config: %w", err)
	}

	tmpFile, err := os.CreateTemp(clusterDir, ".cluster-*.tmp")
	if err != nil {
		return fmt.Errorf("failed to create temp file: %w", err)
	}
	tmpPath := tmpFile.Name()

	if _, err := tmpFile.Write(data); err != nil {
		tmpFile.Close()
		os.Remove(tmpPath)
		return fmt.Errorf("failed to write cluster config: %w", err)
	}
	if err := tmpFile.Chmod(0600); err != nil {
		tmpFile.Close()
		os.Remove(tmpPath)
		return fmt.Errorf("failed to set file permissions: %w", err)
	}
	if err := tmpFile.Sync(); err != nil {
		tmpFile.Close()
		os.Remove(tmpPath)
		return fmt.Errorf("failed to sync cluster config: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		os.Remove(tmpPath)
		return fmt.Errorf("failed to close temp file: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		os.Remove(tmpPath)
		return fmt.Errorf("failed to rename temp file: %w", err)
	}
	return nil
}

func Load(clusterDir, name string) (*Cluster, error) {
	path := filepath.Join(clusterDir, name+".json")
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("failed to read cluster config: %w", err)
	}
	var c Cluster
	if err := json.Unmarshal(data, &c); err != nil {
		return nil, fmt.Errorf("failed to unmarshal cluster config: %w", err)
	}
	return &c, nil
}

func List(clusterDir string) ([]*Cluster, error) {
	entries, err := os.ReadDir(clusterDir)
	if err != nil {
		if os.IsNotExist(err) {
			return []*Cluster{}, nil
		}
		return nil, err
	}
	var clusters []*Cluster
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".json" {
			continue
		}
		name := entry.Name()[:len(entry.Name())-5]
		c, err := Load(clusterDir, name)
		if err != nil {
			continue
		}
		clusters = append(clusters, c)
	}
	return clusters, nil
}

func Delete(clusterDir, name string) error {
	path := filepath.Join(clusterDir, name+".json")
	return os.Remove(path)
}

func Exists(clusterDir, name string) bool {
	path := filepath.Join(clusterDir, name+".json")
	_, err := os.Stat(path)
	return err == nil
}
