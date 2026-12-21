package lifecycle

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/raesene/baremetalvmm/internal/cluster"
	"github.com/raesene/baremetalvmm/internal/config"
	"github.com/raesene/baremetalvmm/internal/vm"
)

var smallVM = Resources{CPUs: 1, MemoryMB: 512, DiskSizeMB: 1024}

func addImage(t *testing.T, cfg *config.Config, name string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(cfg.GetPaths().Rootfs, name+".ext4"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestCreateVM(t *testing.T) {
	cfg := testConfig(t)
	paths := cfg.GetPaths()
	pf := []vm.PortForward{{HostPort: 8080, GuestPort: 80, Protocol: "tcp"}}
	v, err := CreateVM(cfg, VMSpec{Name: "v1", Resources: smallVM, NoAutoStart: true, PortForwards: pf})
	if err != nil {
		t.Fatal(err)
	}
	got, err := vm.Load(paths.VMs, "v1")
	if err != nil || got.ID != v.ID || got.AutoStart || got.MacAddress == "" || got.TapDevice == "" ||
		got.SocketPath != filepath.Join(paths.Sockets, "v1.sock") {
		t.Errorf("saved %+v (%v)", got, err)
	}

	for name, tt := range map[string]struct {
		spec VMSpec
		kind error
	}{
		"name taken":    {VMSpec{Name: "v1", Resources: smallVM}, ErrExists},
		"bad name":      {VMSpec{Name: "../v2", Resources: smallVM}, ErrInvalid},
		"no size":       {VMSpec{Name: "v2"}, ErrInvalid},
		"bad DNS":       {VMSpec{Name: "v2", Resources: smallVM, DNSServers: []string{"x"}}, ErrInvalid},
		"local DNS":     {VMSpec{Name: "v2", Resources: smallVM, DNSServers: []string{"10.0.0.1"}, RestrictLocalNetworks: true}, ErrInvalid},
		"no such image": {VMSpec{Name: "v2", Resources: smallVM, Image: "x"}, ErrInvalid},
		"port taken":    {VMSpec{Name: "v2", Resources: smallVM, PortForwards: pf}, ErrInvalid},
	} {
		if _, err := CreateVM(cfg, tt.spec); !errors.Is(err, tt.kind) {
			t.Errorf("%s: err = %v, want kind %v", name, err, tt.kind)
		}
	}
	if vm.Exists(paths.VMs, "v2") {
		t.Error("a refused VM was saved")
	}
}

func TestCreateCluster(t *testing.T) {
	cfg := testConfig(t)
	addImage(t, cfg, "k8s-1.37.1")
	addImage(t, cfg, "security-rootfs")
	spec := ClusterSpec{
		Name: "kc", Distro: cluster.DistroKubeadm, Workers: 1, Image: "k8s-1.37.1",
		Resources: ClusterDefaults(cluster.DistroKubeadm), SSHPublicKey: "ssh-ed25519 USER", AdminWorkstation: true,
	}
	cl, vms, err := CreateCluster(cfg, spec, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if cl.K8sVersion != "1.37.1" || cl.CNI != cluster.CNICilium || len(vms) != 3 {
		t.Errorf("cluster %+v with %d VMs", cl, len(vms))
	}
	node, admin := vms[0], vms[2]
	if node.Image != "k8s-1.37.1" || admin.Image != "security-rootfs" || admin.DiskSizeMB != 20480 {
		t.Errorf("node image %s, admin image %s, disk %d", node.Image, admin.Image, admin.DiskSizeMB)
	}
	// Only the nodes accept the workstation's key
	if admin.SSHPublicKey != "ssh-ed25519 USER" || len(node.SSHPublicKey) <= len(admin.SSHPublicKey) {
		t.Errorf("node keys %q, admin keys %q", node.SSHPublicKey, admin.SSHPublicKey)
	}

	if _, _, err := CreateCluster(cfg, spec, Options{}); !errors.Is(err, ErrExists) {
		t.Errorf("same name again: %v", err)
	}
	for name, change := range map[string]func(*ClusterSpec){
		"negative workers": func(s *ClusterSpec) { s.Workers = -1 },
		"small memory":     func(s *ClusterSpec) { s.MemoryMB = 1024 },
		"bad CNI":          func(s *ClusterSpec) { s.CNI = "flannel" },
		"version mismatch": func(s *ClusterSpec) { s.K8sVersion = "1.36.1" },
		"small OpenShift":  func(s *ClusterSpec) { s.Distro, s.DiskSizeMB = cluster.DistroOpenShift, 4096 },
	} {
		bad := spec
		bad.Name = "bad"
		change(&bad)
		if _, _, err := CreateCluster(cfg, bad, Options{}); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: err = %v, want ErrInvalid", name, err)
		}
	}
	if left := filesNamed(t, cfg, "bad"); len(left) != 0 {
		t.Errorf("refused clusters left %v", left)
	}
}

func TestCreateOpenShiftCluster(t *testing.T) {
	cfg := testConfig(t)
	cl, vms, err := CreateCluster(cfg, ClusterSpec{
		Name: "oc", Distro: cluster.DistroOpenShift, Workers: 2, Resources: ClusterDefaults(cluster.DistroOpenShift),
	}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if len(vms) != 1 || cl.OpenShiftVer != DefaultOpenShiftVersion || cl.K8sVersion != "" || vms[0].MemoryMB != 8192 {
		t.Errorf("cluster %+v, VMs %+v", cl, vms)
	}
}
