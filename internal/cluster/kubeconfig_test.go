package cluster

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDefaultKubeconfigPath(t *testing.T) {
	saveEnv := func(k string) func() {
		v, ok := os.LookupEnv(k)
		return func() {
			if ok {
				os.Setenv(k, v)
			} else {
				os.Unsetenv(k)
			}
		}
	}
	defer saveEnv("KUBECONFIG")()
	defer saveEnv("SUDO_USER")()
	defer saveEnv("HOME")()

	// Explicit KUBECONFIG always wins.
	os.Setenv("KUBECONFIG", "/tmp/custom.conf")
	os.Unsetenv("SUDO_USER")
	if got := defaultKubeconfigPath(); got != "/tmp/custom.conf" {
		t.Errorf("with KUBECONFIG set, got %q, want /tmp/custom.conf", got)
	}

	// sudo to root from a normal user maps to that user's home.
	os.Unsetenv("KUBECONFIG")
	os.Setenv("HOME", "/root")
	os.Setenv("SUDO_USER", "alice")
	if got := defaultKubeconfigPath(); got != "/home/alice/.kube/config" {
		t.Errorf("with SUDO_USER=alice, got %q, want /home/alice/.kube/config", got)
	}

	// HOME unset (vmm-web under systemd): must never collapse to /.kube/config.
	os.Unsetenv("KUBECONFIG")
	os.Unsetenv("SUDO_USER")
	os.Unsetenv("HOME")
	got := defaultKubeconfigPath()
	if !filepath.IsAbs(got) || got == "/.kube/config" || !strings.HasSuffix(got, "/.kube/config") {
		t.Errorf("with HOME unset, got %q; want an absolute <home>/.kube/config (root's home)", got)
	}
}

const newClusterConfig = `apiVersion: v1
kind: Config
clusters: [{name: kubernetes, cluster: {server: "https://172.16.0.2:6443"}}]
contexts: [{name: admin, context: {cluster: kubernetes, user: admin}}]
users: [{name: admin, user: {token: t}}]
`

func TestMergeKubeconfigRefusesInvalidExisting(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config")
	t.Setenv("KUBECONFIG", path)
	const broken = "clusters:\n  - name: prod\n   cluster: {bad indent\n"
	if err := os.WriteFile(path, []byte(broken), 0600); err != nil {
		t.Fatal(err)
	}
	if err := MergeKubeconfig("c1", newClusterConfig); err == nil {
		t.Error("merge into an invalid kubeconfig succeeded")
	}
	if got, _ := os.ReadFile(path); string(got) != broken {
		t.Errorf("existing kubeconfig was changed to %q", got)
	}
	// Provisioning finds out before it touches the nodes
	if err := ProvisionCluster(NewCluster("c1", 0, "", "", ""), nil, []NodeInfo{{Name: "n", IP: "192.0.2.1"}}); err == nil || !strings.Contains(err.Error(), "not valid") {
		t.Errorf("ProvisionCluster error = %v", err)
	}
}

func TestMergeKubeconfigKeepsExisting(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "config")
	t.Setenv("KUBECONFIG", path)
	if err := MergeKubeconfig("c1", newClusterConfig); err != nil {
		t.Fatalf("merge without an existing file: %v", err)
	}
	if err := os.WriteFile(path, []byte("preferences: {colors: true}\nclusters: [{name: prod, cluster: {server: x}}]\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := MergeKubeconfig("c1", newClusterConfig); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(path)
	for _, want := range []string{"colors: true", "name: prod", "name: vmm-c1", "current-context: vmm-c1"} {
		if !strings.Contains(string(got), want) {
			t.Errorf("merged kubeconfig lacks %q:\n%s", want, got)
		}
	}
}
