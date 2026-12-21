package vm

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
)

// State represents the current state of a VM
type State string

const (
	StateCreated  State = "created"
	StateStarting State = "starting"
	StateRunning  State = "running"
	StateStopping State = "stopping"
	StateStopped  State = "stopped"
	StateError    State = "error"
)

// VM represents a microVM instance
type VM struct {
	ID           string        `json:"id"`
	Name         string        `json:"name"`
	State        State         `json:"state"`
	CPUs         int           `json:"cpus"`
	MemoryMB     int           `json:"memory_mb"`
	DiskSizeMB   int           `json:"disk_size_mb"`
	Image        string        `json:"image,omitempty"`
	Kernel       string        `json:"kernel,omitempty"` // Custom kernel name (empty = default)
	KernelPath   string        `json:"kernel_path"`
	RootfsPath   string        `json:"rootfs_path"`
	IPAddress    string        `json:"ip_address"`
	TapDevice    string        `json:"tap_device"`
	MacAddress   string        `json:"mac_address"`
	SSHPort      int           `json:"ssh_port"`
	SSHPublicKey string        `json:"ssh_public_key,omitempty"`
	DNSServers   []string      `json:"dns_servers,omitempty"`
	SocketPath   string        `json:"socket_path"`
	PID          int           `json:"pid"`
	AutoStart    bool          `json:"auto_start"`
	CreatedAt    time.Time     `json:"created_at"`
	StartedAt    time.Time     `json:"started_at,omitempty"`
	PortForwards []PortForward `json:"port_forwards,omitempty"`
	Mounts       []Mount       `json:"mounts,omitempty"`
	// Backend is the hypervisor the VM runs under. Empty means Firecracker,
	// which is what every VM created before backends existed uses.
	Backend string `json:"backend,omitempty"`
	// Nested exposes hardware virtualization to the guest so it can run its
	// own VMs. Only backends other than Firecracker support it.
	Nested bool `json:"nested,omitempty"`
	// RestrictLocalNetworks keeps the VM off the host, the host's local
	// networks and other VMs, leaving it internet access only.
	RestrictLocalNetworks bool `json:"restrict_local_networks,omitempty"`
}

// PortForward represents a port forwarding rule
type PortForward struct {
	HostPort  int    `json:"host_port"`
	GuestPort int    `json:"guest_port"`
	Protocol  string `json:"protocol"` // tcp or udp
}

// Mount represents a host directory mount configuration
type Mount struct {
	HostPath  string `json:"host_path"`  // Path on host to mount
	GuestTag  string `json:"guest_tag"`  // Tag/name for mount point (/mnt/<tag>)
	ReadOnly  bool   `json:"read_only"`  // Whether mount is read-only
	ImagePath string `json:"image_path"` // Path to the ext4 image created from host dir
}

// LaunchConfig is everything a hypervisor backend needs to boot a VM.
type LaunchConfig struct {
	SocketPath  string
	KernelPath  string
	RootfsPath  string
	CPUs        int
	MemoryMB    int
	TapDevice   string
	MacAddress  string
	KernelArgs  string
	LogPath     string
	IPAddress   string
	Gateway     string
	Subnet      string
	MountDrives []MountDrive
	// Nested exposes VMX/SVM to the guest.
	Nested bool
	// ExtraKernelArgs are appended to the kernel command line.
	ExtraKernelArgs string
}

// IPBootArg returns the kernel argument that configures the guest's eth0
// statically (with a leading space), or "" if the VM has no address:
// ip=<client-ip>::<gateway-ip>:<netmask>::eth0:off
func (c *LaunchConfig) IPBootArg() string {
	if c.IPAddress == "" || c.Gateway == "" {
		return ""
	}
	return fmt.Sprintf(" ip=%s::%s:%s::eth0:off", c.IPAddress, c.Gateway, netmaskFromCIDR(c.Subnet))
}

// netmaskFromCIDR derives a dotted-decimal netmask from a CIDR string (e.g. "172.16.0.0/16" -> "255.255.0.0").
func netmaskFromCIDR(cidr string) string {
	_, ipnet, err := net.ParseCIDR(cidr)
	if err != nil {
		return "255.255.0.0" // fallback
	}
	mask := ipnet.Mask
	if len(mask) != 4 {
		return "255.255.0.0"
	}
	return fmt.Sprintf("%d.%d.%d.%d", mask[0], mask[1], mask[2], mask[3])
}

// MountDrive is a mount image attached to a VM after its rootfs, in order
// (/dev/vdb, /dev/vdc, ...).
type MountDrive struct {
	ImagePath string
	Tag       string
	ReadOnly  bool
}

// ConsoleLogPath returns where a VM's serial console output goes, given its
// log path: /var/lib/vmm/logs/myvm.log -> /var/lib/vmm/logs/myvm-console.log.
func ConsoleLogPath(logPath string) string {
	ext := filepath.Ext(logPath)
	return logPath[:len(logPath)-len(ext)] + "-console" + ext
}

// NewVM creates a new VM with default settings
func NewVM(name string) *VM {
	id := uuid.New().String()[:8]
	return &VM{
		ID:         id,
		Name:       name,
		State:      StateCreated,
		CPUs:       1,
		MemoryMB:   512,
		DiskSizeMB: 1024,
		AutoStart:  true,
		CreatedAt:  time.Now(),
	}
}

// GenerateMacAddress generates a MAC address based on the VM ID
func (v *VM) GenerateMacAddress() string {
	// AA:FC:00 prefix (Firecracker convention) + the first 24 bits of the ID,
	// the same part that makes its TAP name unique
	id := strings.ToUpper(v.ID)
	return fmt.Sprintf("AA:FC:00:%s:%s:%s", id[0:2], id[2:4], id[4:6])
}

// Save persists the VM configuration to disk
func (v *VM) Save(vmDir string) error {
	path := filepath.Join(vmDir, v.Name+".json")
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to marshal VM config: %w", err)
	}

	tmpFile, err := os.CreateTemp(vmDir, ".vm-*.tmp")
	if err != nil {
		return fmt.Errorf("failed to create temp file: %w", err)
	}
	tmpPath := tmpFile.Name()

	if _, err := tmpFile.Write(data); err != nil {
		tmpFile.Close()
		os.Remove(tmpPath)
		return fmt.Errorf("failed to write VM config: %w", err)
	}
	if err := tmpFile.Chmod(0600); err != nil {
		tmpFile.Close()
		os.Remove(tmpPath)
		return fmt.Errorf("failed to set file permissions: %w", err)
	}
	if err := tmpFile.Sync(); err != nil {
		tmpFile.Close()
		os.Remove(tmpPath)
		return fmt.Errorf("failed to sync VM config: %w", err)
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

// Load reads a VM configuration from disk
func Load(vmDir, name string) (*VM, error) {
	path := filepath.Join(vmDir, name+".json")
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("failed to read VM config: %w", err)
	}

	var vm VM
	if err := json.Unmarshal(data, &vm); err != nil {
		return nil, fmt.Errorf("failed to unmarshal VM config: %w", err)
	}
	return &vm, nil
}

// Delete removes the VM configuration from disk
func Delete(vmDir, name string) error {
	path := filepath.Join(vmDir, name+".json")
	return os.Remove(path)
}

// List returns all VMs in the given directory
func List(vmDir string) ([]*VM, error) {
	entries, err := os.ReadDir(vmDir)
	if err != nil {
		if os.IsNotExist(err) {
			return []*VM{}, nil
		}
		return nil, err
	}

	var vms []*VM
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".json" {
			continue
		}
		name := entry.Name()[:len(entry.Name())-5] // Remove .json extension
		vm, err := Load(vmDir, name)
		if err != nil {
			continue // Skip invalid configs
		}
		vms = append(vms, vm)
	}
	return vms, nil
}

// Exists checks if a VM with the given name exists
func Exists(vmDir, name string) bool {
	path := filepath.Join(vmDir, name+".json")
	_, err := os.Stat(path)
	return err == nil
}
