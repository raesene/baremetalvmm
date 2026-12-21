package web

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/raesene/baremetalvmm/internal/cluster"
	"github.com/raesene/baremetalvmm/internal/hypervisor"
	"github.com/raesene/baremetalvmm/internal/image"
	"github.com/raesene/baremetalvmm/internal/lifecycle"
	"github.com/raesene/baremetalvmm/internal/network"
	"github.com/raesene/baremetalvmm/internal/sshkey"
	"github.com/raesene/baremetalvmm/internal/validate"
	"github.com/raesene/baremetalvmm/internal/vm"
)

func (s *Server) handleClusterList(w http.ResponseWriter, r *http.Request) {
	paths := s.cfg.GetPaths()
	clusters, err := cluster.List(paths.Clusters)
	if err != nil {
		s.renderPage(w, r, "clusters.html", "clusters", map[string]interface{}{
			"Flash":     "Failed to list clusters: " + err.Error(),
			"FlashType": "error",
		})
		return
	}

	s.renderPage(w, r, "clusters.html", "clusters", map[string]interface{}{
		"Clusters": clusters,
	})
}

func (s *Server) handleClusterCreateForm(w http.ResponseWriter, r *http.Request) {
	paths := s.cfg.GetPaths()
	imgMgr := image.NewManager(paths.Kernels, paths.Rootfs)

	kernels, _ := imgMgr.ListKernelsWithInfo()
	images, _ := imgMgr.ListRootfsWithInfo()

	var k8sImages []image.RootfsInfo
	for _, img := range images {
		if strings.HasPrefix(img.Name, "k8s-") {
			k8sImages = append(k8sImages, img)
		}
	}
	hasSecurityImage := imgMgr.FindSecurityRootfs() != ""
	defaults := s.cfg.GetVMDefaults()

	sshKey := ""
	sshKeyPath := ""
	if defaults.SSHKeyPath != "" {
		keyPath := expandHomePath(defaults.SSHKeyPath)
		if data, err := os.ReadFile(keyPath); err == nil {
			sshKey = string(data)
		}
		sshKeyPath = strings.TrimSuffix(defaults.SSHKeyPath, ".pub")
	}

	s.renderPage(w, r, "cluster_create.html", "clusters", map[string]interface{}{
		"Kernels":          kernels,
		"K8sImages":        k8sImages,
		"HasSecurityImage": hasSecurityImage,
		"Defaults": map[string]interface{}{
			"SSHKey":     sshKey,
			"SSHKeyPath": sshKeyPath,
		},
		"DefaultCPUs":   2,
		"DefaultMemory": 4096,
	})
}

func (s *Server) handleClusterCreate(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimSpace(r.FormValue("name"))
	if name == "" {
		s.renderPage(w, r, "cluster_create.html", "clusters", map[string]interface{}{
			"Flash":     "Cluster name is required",
			"FlashType": "error",
		})
		return
	}
	if err := validate.ClusterName(name); err != nil {
		s.renderPage(w, r, "cluster_create.html", "clusters", map[string]interface{}{
			"Flash":     err.Error(),
			"FlashType": "error",
		})
		return
	}

	paths := s.cfg.GetPaths()
	if err := s.cfg.EnsureDirectories(); err != nil {
		s.renderPage(w, r, "cluster_create.html", "clusters", map[string]interface{}{
			"Flash":     "Failed to create directories: " + err.Error(),
			"FlashType": "error",
		})
		return
	}

	if cluster.Exists(paths.Clusters, name) {
		s.renderPage(w, r, "cluster_create.html", "clusters", map[string]interface{}{
			"Flash":     fmt.Sprintf("Cluster '%s' already exists", name),
			"FlashType": "error",
		})
		return
	}

	distro := cluster.NormalizeDistro(r.FormValue("type"))
	isOpenShift := distro == cluster.DistroOpenShift
	openshiftVersion := strings.TrimSpace(r.FormValue("openshift_version"))
	if openshiftVersion == "" {
		openshiftVersion = "4.20"
	}

	workers := formInt(r, "workers", 0)
	cpus := formInt(r, "cpus", 2)
	memory := formInt(r, "memory", 4096)
	disk := formInt(r, "disk", 10240)
	sshKey := strings.TrimSpace(r.FormValue("ssh_key"))
	sshKeyPath := strings.TrimSpace(r.FormValue("ssh_key_path"))
	kernelName := r.FormValue("kernel")
	imageName := r.FormValue("image")
	cni := cluster.NormalizeCNI(r.FormValue("cni"))
	adminWorkstation := r.FormValue("admin_workstation") == "on"
	nested := r.FormValue("nested") == "on"

	if err := validate.CPUs(cpus); err != nil {
		s.renderPage(w, r, "cluster_create.html", "clusters", map[string]interface{}{
			"Flash": err.Error(), "FlashType": "error",
		})
		return
	}
	if err := validate.MemoryMB(memory); err != nil {
		s.renderPage(w, r, "cluster_create.html", "clusters", map[string]interface{}{
			"Flash": err.Error(), "FlashType": "error",
		})
		return
	}
	if err := validate.DiskSizeMB(disk); err != nil {
		s.renderPage(w, r, "cluster_create.html", "clusters", map[string]interface{}{
			"Flash": err.Error(), "FlashType": "error",
		})
		return
	}

	var k8sVersion string
	if isOpenShift {
		if err := validate.OpenShiftVersion(openshiftVersion); err != nil {
			s.renderPage(w, r, "cluster_create.html", "clusters", map[string]interface{}{
				"Flash": err.Error(), "FlashType": "error",
			})
			return
		}
		// OpenShift is single-node; ignore any submitted worker count.
		workers = 0
		if memory < 4096 {
			s.renderPage(w, r, "cluster_create.html", "clusters", map[string]interface{}{
				"Flash": "OpenShift requires at least 4096 MB memory", "FlashType": "error",
			})
			return
		}
		if disk < 10240 {
			s.renderPage(w, r, "cluster_create.html", "clusters", map[string]interface{}{
				"Flash": "OpenShift requires at least 10240 MB disk", "FlashType": "error",
			})
			return
		}
	} else {
		k8sVersion = strings.TrimPrefix(imageName, "k8s-")
		if imageName == "" || k8sVersion == "" {
			s.renderPage(w, r, "cluster_create.html", "clusters", map[string]interface{}{
				"Flash":     "A Kubernetes rootfs image must be selected",
				"FlashType": "error",
			})
			return
		}
		if err := validate.K8sVersion(k8sVersion); err != nil {
			s.renderPage(w, r, "cluster_create.html", "clusters", map[string]interface{}{
				"Flash": err.Error(), "FlashType": "error",
			})
			return
		}
	}

	if sshKeyPath == "" {
		if err := sshkey.EnsureKeyPair(paths.SSH); err != nil {
			s.renderPage(w, r, "cluster_create.html", "clusters", map[string]interface{}{
				"Flash":     "Failed to ensure vmm SSH key: " + err.Error(),
				"FlashType": "error",
			})
			return
		}
		sshKeyPath = sshkey.PrivateKeyPath(paths.SSH)
	}

	if cpus < 2 {
		s.renderPage(w, r, "cluster_create.html", "clusters", map[string]interface{}{
			"Flash":     "Clusters require at least 2 CPUs",
			"FlashType": "error",
		})
		return
	}

	imgMgr := image.NewManager(paths.Kernels, paths.Rootfs)

	cl := cluster.NewCluster(name, workers, k8sVersion, distro, cni)
	cl.CPUs = cpus
	cl.MemoryMB = memory
	cl.DiskSizeMB = disk
	cl.Kernel = kernelName
	cl.SSHKeyPath = sshKeyPath

	if isOpenShift {
		cl.OpenShiftVer = openshiftVersion
		// MicroShift installs on the base Ubuntu rootfs (install-on-provision).
		cl.Image = ""
		if kernelName == "" {
			if imgMgr.KernelExists("security-kernel") {
				cl.Kernel = "security-kernel"
			} else if imgMgr.KernelExists("k8s-kernel") {
				cl.Kernel = "k8s-kernel"
			}
		}
	} else {
		cl.Image = imageName
		if kernelName == "" {
			if imgMgr.KernelExists("k8s-kernel") {
				cl.Kernel = "k8s-kernel"
			}
		}
	}

	if nested {
		if err := lifecycle.CheckNestedCluster(imgMgr, isOpenShift, cl.Kernel); err != nil {
			s.renderPage(w, r, "cluster_create.html", "clusters", map[string]interface{}{
				"Flash": err.Error(), "FlashType": "error",
			})
			return
		}
		cl.Nested = true
	}

	if kernelName != "" {
		if err := checkKernel(imgMgr, kernelName); err != nil {
			s.renderPage(w, r, "cluster_create.html", "clusters", map[string]interface{}{
				"Flash": err.Error(), "FlashType": "error",
			})
			return
		}
	}

	if adminWorkstation {
		cl.AdminVM = name + "-admin"
	}
	if err := cl.CheckVMNames(paths.VMs); err != nil {
		s.renderPage(w, r, "cluster_create.html", "clusters", map[string]interface{}{
			"Flash": err.Error(), "FlashType": "error",
		})
		return
	}

	var adminPubKey string
	if adminWorkstation {
		secImage := imgMgr.FindSecurityRootfs()
		if secImage == "" {
			s.renderPage(w, r, "cluster_create.html", "clusters", map[string]interface{}{
				"Flash":     "Admin workstation requires a security-* rootfs image (none found)",
				"FlashType": "error",
			})
			return
		}
		key, err := sshkey.GenerateClusterKeyPair(paths.SSH, name)
		if err != nil {
			s.renderPage(w, r, "cluster_create.html", "clusters", map[string]interface{}{
				"Flash":     "Failed to create cluster admin SSH key: " + err.Error(),
				"FlashType": "error",
			})
			return
		}
		adminPubKey = key
	}

	if err := cl.Save(paths.Clusters); err != nil {
		s.renderPage(w, r, "cluster_create.html", "clusters", map[string]interface{}{
			"Flash":     "Failed to save cluster config: " + err.Error(),
			"FlashType": "error",
		})
		return
	}
	source := requestSource(r)
	s.recordClusterCreated(cl, source)

	// Create VMs for the cluster
	allVMs := cl.AllVMs()
	for _, vmName := range allVMs {
		newVM := vm.NewVM(vmName)
		if vmName == cl.AdminVM {
			secImage := imgMgr.FindSecurityRootfs()
			newVM.CPUs = 2
			newVM.MemoryMB = 4096
			newVM.DiskSizeMB = 20480
			newVM.Image = secImage
			newVM.Kernel = ""
		} else {
			newVM.CPUs = cl.CPUs
			newVM.MemoryMB = cl.MemoryMB
			newVM.DiskSizeMB = cl.DiskSizeMB
			newVM.Image = cl.Image
			newVM.Kernel = cl.Kernel
		}
		newVM.MacAddress = newVM.GenerateMacAddress()
		newVM.TapDevice = network.GenerateTapName(newVM.ID)
		newVM.SSHPublicKey = sshKey
		if vmName != cl.AdminVM {
			newVM.SSHPublicKey = sshkey.JoinKeys(sshKey, adminPubKey)
		}
		newVM.SocketPath = fmt.Sprintf("%s/%s.sock", paths.Sockets, vmName)
		cl.ConfigureNodeVM(newVM)

		if err := newVM.Save(paths.VMs); err != nil {
			cl.State = cluster.StateError
			cl.Save(paths.Clusters)
			s.sseBroker.Record(kindCluster, cl.Name, string(cluster.StateError), source, fmt.Sprintf("creating VM %s: %v", vmName, err))
			s.renderPage(w, r, "cluster_create.html", "clusters", map[string]interface{}{
				"Flash":     fmt.Sprintf("Failed to create VM '%s': %s", vmName, err.Error()),
				"FlashType": "error",
			})
			return
		}
		s.recordVMCreated(newVM, source)
	}

	go s.provisionClusterInBackground(name, source)

	http.Redirect(w, r, "/clusters", http.StatusSeeOther)
}

func (s *Server) provisionClusterInBackground(clusterName, source string) {
	paths := s.cfg.GetPaths()

	// Provisioning outcomes are logged here rather than picked up by the poller.
	release := s.sseBroker.Hold(kindCluster, clusterName)
	defer release()

	cl, err := cluster.Load(paths.Clusters, clusterName)
	if err != nil {
		log.Printf("cluster %s: failed to load config: %v", clusterName, err)
		s.sseBroker.Record(kindCluster, clusterName, string(cluster.StateError), source, "loading config: "+err.Error())
		return
	}

	fail := func(msg string) {
		cl.SetError(msg)
		if err := cl.Save(paths.Clusters); err != nil {
			log.Printf("cluster %s: failed to save error state: %v", clusterName, err)
		}
		s.sseBroker.Record(kindCluster, clusterName, string(cluster.StateError), source, msg)
	}

	sshKeys := cluster.SSHKeys(expandHomePath(cl.SSHKeyPath), paths.SSH)

	// Start all VMs sequentially
	log.Printf("cluster %s: starting VMs...", clusterName)
	var nodeInfos []cluster.NodeInfo
	var adminIP string
	for _, vmName := range cl.AllVMs() {
		existingVM, err := vm.Load(paths.VMs, vmName)
		if err != nil {
			log.Printf("cluster %s: failed to load VM %s: %v", clusterName, vmName, err)
			fail(fmt.Sprintf("failed to load VM %s: %v", vmName, err))
			return
		}

		hypervisor.UpdateVMState(existingVM)
		if existingVM.State == vm.StateRunning {
			if vmName == cl.AdminVM {
				adminIP = existingVM.IPAddress
			} else {
				nodeInfos = append(nodeInfos, cluster.NodeInfo{Name: vmName, IP: existingVM.IPAddress})
			}
			continue
		}

		if err := s.startVMTracked(existingVM, source); err != nil {
			log.Printf("cluster %s: failed to start VM %s: %v", clusterName, vmName, err)
			fail(fmt.Sprintf("failed to start VM %s: %v", vmName, err))
			return
		}
		log.Printf("cluster %s: started VM %s (%s)", clusterName, vmName, existingVM.IPAddress)
		if vmName == cl.AdminVM {
			adminIP = existingVM.IPAddress
		} else {
			nodeInfos = append(nodeInfos, cluster.NodeInfo{Name: vmName, IP: existingVM.IPAddress})
		}
	}

	// Provision Kubernetes (admin VM excluded)
	log.Printf("cluster %s: provisioning Kubernetes...", clusterName)
	if err := cluster.ProvisionCluster(cl, sshKeys, nodeInfos); err != nil {
		log.Printf("cluster %s: provisioning failed: %v", clusterName, err)
		fail(fmt.Sprintf("provisioning failed: %v", err))
		return
	}

	// Extract and merge kubeconfig
	log.Printf("cluster %s: extracting kubeconfig...", clusterName)
	cpClient, err := cluster.WaitForSSH(cl.ControlPlaneIP, sshKeys, 30*time.Second)
	if err != nil {
		log.Printf("cluster %s: failed to connect for kubeconfig: %v", clusterName, err)
		fail(fmt.Sprintf("failed to connect for kubeconfig: %v", err))
		return
	}
	defer cpClient.Close()

	var kubeconfigYAML string
	if cl.Distro == cluster.DistroOpenShift {
		kubeconfigYAML, err = cluster.ExtractMicroShiftKubeconfig(cpClient, cl.ControlPlaneIP)
	} else {
		kubeconfigYAML, err = cluster.ExtractKubeconfig(cpClient)
	}
	if err != nil {
		log.Printf("cluster %s: failed to extract kubeconfig: %v", clusterName, err)
		fail(fmt.Sprintf("failed to extract kubeconfig: %v", err))
		return
	}

	if err := cluster.MergeKubeconfig(clusterName, kubeconfigYAML); err != nil {
		log.Printf("cluster %s: failed to merge kubeconfig: %v", clusterName, err)
		fail(fmt.Sprintf("failed to merge kubeconfig: %v", err))
		return
	}

	// Copy kubeconfig to admin workstation
	if cl.AdminVM != "" && adminIP != "" {
		log.Printf("cluster %s: copying kubeconfig to admin workstation %s...", clusterName, cl.AdminVM)
		if err := cluster.CopyKubeconfigToVM(adminIP, sshKeys, kubeconfigYAML, cl.ControlPlaneIP); err != nil {
			log.Printf("cluster %s: warning: failed to copy kubeconfig to admin workstation: %v", clusterName, err)
		} else {
			log.Printf("cluster %s: kubeconfig copied to admin workstation", clusterName)
		}
		log.Printf("cluster %s: installing node SSH access on admin workstation %s...", clusterName, cl.AdminVM)
		if err := cluster.InstallAdminKey(adminIP, sshKeys, sshkey.ClusterKeyPath(paths.SSH, clusterName), clusterName, nodeInfos); err != nil {
			log.Printf("cluster %s: warning: failed to install node SSH access on admin workstation: %v", clusterName, err)
		} else {
			log.Printf("cluster %s: admin workstation can SSH to the cluster nodes", clusterName)
		}
	}

	cl.State = cluster.StateRunning
	cl.StatusMessage = ""
	cl.Save(paths.Clusters)
	s.sseBroker.Record(kindCluster, clusterName, string(cluster.StateRunning), source, fmt.Sprintf("%d nodes ready", len(nodeInfos)))
	log.Printf("cluster %s: provisioning complete, cluster is running", clusterName)
}

// recordClusterCreated logs a newly defined cluster in the activity stream.
func (s *Server) recordClusterCreated(cl *cluster.Cluster, source string) {
	distro := "kubeadm"
	if cl.Distro == cluster.DistroOpenShift {
		distro = "openshift"
	}
	s.sseBroker.Record(kindCluster, cl.Name, string(cl.State), source, fmt.Sprintf("%s · %d workers", distro, len(cl.WorkerVMs)))
}

func (s *Server) handleClusterDelete(w http.ResponseWriter, r *http.Request) {
	s.deleteCluster(w, r)
}

func (s *Server) handleClusterDeletePost(w http.ResponseWriter, r *http.Request) {
	s.deleteCluster(w, r)
}

func (s *Server) deleteCluster(w http.ResponseWriter, r *http.Request) {
	name := chi.URLParam(r, "name")
	if err := validate.ClusterName(name); err != nil {
		httpError(w, r, err.Error(), http.StatusBadRequest)
		return
	}
	paths := s.cfg.GetPaths()

	cl, err := cluster.Load(paths.Clusters, name)
	if err != nil {
		httpError(w, r, "Cluster not found", http.StatusNotFound)
		return
	}

	source := requestSource(r)
	release := s.sseBroker.Hold(kindCluster, name)
	defer release()

	netMgr := network.NewManager(s.cfg.BridgeName, s.cfg.Subnet, s.cfg.Gateway, s.cfg.HostInterface)
	imgMgr := image.NewManager(paths.Kernels, paths.Rootfs)

	// Delete all VMs in the cluster
	var stopFailures []string
	for _, vmName := range cl.AllVMs() {
		existingVM, err := vm.Load(paths.VMs, vmName)
		if err != nil {
			continue
		}

		hypervisor.UpdateVMState(existingVM)
		if existingVM.State == vm.StateRunning {
			ctx := context.Background()
			// Keep the VM record if the process survives, so it is not orphaned
			if err := hypervisor.Terminate(ctx, existingVM); err != nil {
				existingVM.State = vm.StateError
				if saveErr := existingVM.Save(paths.VMs); saveErr != nil {
					log.Printf("failed to save state for VM %s: %v", vmName, saveErr)
				}
				stopFailures = append(stopFailures, vmName)
				continue
			}
		}

		if existingVM.TapDevice != "" && netMgr.TapExists(existingVM.TapDevice) {
			netMgr.DeleteTap(existingVM.TapDevice)
		}
		imgMgr.DeleteVMRootfs(vmName, paths.VMs)
		os.Remove(existingVM.SocketPath)
		vm.Delete(paths.VMs, vmName)
		s.sseBroker.Record(kindVM, vmName, stateDeleted, source, "cluster "+name)
	}

	if len(stopFailures) > 0 {
		s.sseBroker.Note(kindCluster, name, "failed", source, fmt.Sprintf("delete: could not stop VMs %v", stopFailures))
		httpError(w, r, fmt.Sprintf("could not stop VMs %v; cluster not deleted", stopFailures), http.StatusInternalServerError)
		return
	}

	if err := sshkey.RemoveClusterKeyPair(paths.SSH, name); err != nil {
		log.Printf("cluster %s: failed to remove admin SSH key: %v", name, err)
	}
	cluster.Delete(paths.Clusters, name)
	s.sseBroker.Record(kindCluster, name, stateDeleted, source, "")

	if isHTMXRequest(r) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(""))
	} else {
		http.Redirect(w, r, "/clusters", http.StatusSeeOther)
	}
}

// JSON API handlers

func (s *Server) handleAPIClusterList(w http.ResponseWriter, r *http.Request) {
	paths := s.cfg.GetPaths()
	clusters, err := cluster.List(paths.Clusters)
	if err != nil {
		jsonError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	// cluster.Status, not the stored config: that holds the join token
	out := make([]cluster.Status, 0, len(clusters))
	for _, cl := range clusters {
		out = append(out, cl.Status(paths.VMs))
	}
	jsonResponse(w, out)
}

func (s *Server) handleAPIClusterCreate(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name             string `json:"name"`
		Type             string `json:"type"`
		Workers          int    `json:"workers"`
		CPUs             int    `json:"cpus"`
		MemoryMB         int    `json:"memory_mb"`
		DiskSizeMB       int    `json:"disk_size_mb"`
		K8sVersion       string `json:"k8s_version"`
		OpenShiftVersion string `json:"openshift_version"`
		SSHKey           string `json:"ssh_key"`
		SSHKeyPath       string `json:"ssh_key_path"`
		Kernel           string `json:"kernel"`
		Image            string `json:"image"`
		AdminWorkstation bool   `json:"admin_workstation"`
		CNI              string `json:"cni"`
		Nested           bool   `json:"nested"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonError(w, "Invalid request body", http.StatusBadRequest)
		return
	}

	if req.Name == "" {
		jsonError(w, "Name is required", http.StatusBadRequest)
		return
	}
	if err := validate.ClusterName(req.Name); err != nil {
		jsonError(w, err.Error(), http.StatusBadRequest)
		return
	}
	// Both keys are optional, as in the web form: ssh_key is added to the
	// nodes alongside the managed key, and the managed key provisions the
	// cluster unless ssh_key_path names another private key
	req.SSHKey = strings.TrimSpace(req.SSHKey)
	req.SSHKeyPath = strings.TrimSpace(req.SSHKeyPath)
	distro := cluster.NormalizeDistro(req.Type)
	isOpenShift := distro == cluster.DistroOpenShift

	if isOpenShift {
		if req.CPUs == 0 {
			req.CPUs = 4
		}
		if req.MemoryMB == 0 {
			req.MemoryMB = 8192
		}
		if req.DiskSizeMB == 0 {
			req.DiskSizeMB = 20480
		}
		req.Workers = 0
	} else {
		if req.CPUs == 0 {
			req.CPUs = 2
		}
		if req.MemoryMB == 0 {
			req.MemoryMB = 4096
		}
		if req.DiskSizeMB == 0 {
			req.DiskSizeMB = 10240
		}
	}

	if err := validate.CPUs(req.CPUs); err != nil {
		jsonError(w, err.Error(), http.StatusBadRequest)
		return
	}
	if err := validate.MemoryMB(req.MemoryMB); err != nil {
		jsonError(w, err.Error(), http.StatusBadRequest)
		return
	}
	if err := validate.DiskSizeMB(req.DiskSizeMB); err != nil {
		jsonError(w, err.Error(), http.StatusBadRequest)
		return
	}
	if req.CPUs < 2 {
		jsonError(w, "Clusters require at least 2 CPUs", http.StatusBadRequest)
		return
	}

	if isOpenShift {
		if req.OpenShiftVersion == "" {
			req.OpenShiftVersion = "4.20"
		}
		if err := validate.OpenShiftVersion(req.OpenShiftVersion); err != nil {
			jsonError(w, err.Error(), http.StatusBadRequest)
			return
		}
		if req.MemoryMB < 4096 {
			jsonError(w, "OpenShift requires at least 4096 MB memory", http.StatusBadRequest)
			return
		}
		if req.DiskSizeMB < 10240 {
			jsonError(w, "OpenShift requires at least 10240 MB disk", http.StatusBadRequest)
			return
		}
	} else {
		if req.K8sVersion != "" {
			if err := validate.K8sVersionOrMinor(req.K8sVersion); err != nil {
				jsonError(w, err.Error(), http.StatusBadRequest)
				return
			}
		}
		if req.MemoryMB < 2048 {
			jsonError(w, "Kubernetes requires at least 2048 MB memory", http.StatusBadRequest)
			return
		}
	}

	paths := s.cfg.GetPaths()
	s.cfg.EnsureDirectories()

	if cluster.Exists(paths.Clusters, req.Name) {
		jsonError(w, fmt.Sprintf("Cluster '%s' already exists", req.Name), http.StatusConflict)
		return
	}

	if req.SSHKeyPath == "" {
		if err := sshkey.EnsureKeyPair(paths.SSH); err != nil {
			jsonError(w, "Failed to ensure vmm SSH key: "+err.Error(), http.StatusInternalServerError)
			return
		}
		req.SSHKeyPath = sshkey.PrivateKeyPath(paths.SSH)
	}

	cniVal := cluster.NormalizeCNI(req.CNI)
	cl := cluster.NewCluster(req.Name, req.Workers, req.K8sVersion, distro, cniVal)
	cl.CPUs = req.CPUs
	cl.MemoryMB = req.MemoryMB
	cl.DiskSizeMB = req.DiskSizeMB
	cl.Kernel = req.Kernel
	cl.SSHKeyPath = req.SSHKeyPath

	imgMgr := image.NewManager(paths.Kernels, paths.Rootfs)
	if isOpenShift {
		cl.OpenShiftVer = req.OpenShiftVersion
		// MicroShift installs on the base Ubuntu rootfs (install-on-provision).
		cl.Image = ""
		if req.Kernel == "" {
			if imgMgr.KernelExists("security-kernel") {
				cl.Kernel = "security-kernel"
			} else if imgMgr.KernelExists("k8s-kernel") {
				cl.Kernel = "k8s-kernel"
			}
		}
	} else {
		if req.Kernel == "" {
			if imgMgr.KernelExists("k8s-kernel") {
				cl.Kernel = "k8s-kernel"
			}
		}
		if req.Image != "" && !imgMgr.ImageExists(req.Image) {
			jsonError(w, fmt.Sprintf("image '%s' not found", req.Image), http.StatusBadRequest)
			return
		}
		// The image and Kubernetes version must agree: pick one from the other.
		chosen, version, err := cluster.ChooseK8sImage(imgMgr, req.Image, req.K8sVersion)
		if err != nil {
			jsonError(w, err.Error(), http.StatusBadRequest)
			return
		}
		cl.Image = chosen
		cl.K8sVersion = version
	}

	if req.Nested {
		if err := lifecycle.CheckNestedCluster(imgMgr, isOpenShift, cl.Kernel); err != nil {
			jsonError(w, err.Error(), http.StatusBadRequest)
			return
		}
		cl.Nested = true
	}

	if req.Kernel != "" {
		if err := checkKernel(imgMgr, req.Kernel); err != nil {
			jsonError(w, err.Error(), http.StatusBadRequest)
			return
		}
	}

	if req.AdminWorkstation {
		cl.AdminVM = req.Name + "-admin"
	}
	if err := cl.CheckVMNames(paths.VMs); err != nil {
		jsonError(w, err.Error(), http.StatusConflict)
		return
	}

	var adminPubKey string
	if req.AdminWorkstation {
		secImage := imgMgr.FindSecurityRootfs()
		if secImage == "" {
			jsonError(w, "Admin workstation requires a security-* rootfs image (none found)", http.StatusBadRequest)
			return
		}
		key, err := sshkey.GenerateClusterKeyPair(paths.SSH, req.Name)
		if err != nil {
			jsonError(w, "Failed to create cluster admin SSH key: "+err.Error(), http.StatusInternalServerError)
			return
		}
		adminPubKey = key
	}

	if err := cl.Save(paths.Clusters); err != nil {
		jsonError(w, "Failed to save cluster: "+err.Error(), http.StatusInternalServerError)
		return
	}
	source := requestSource(r)
	s.recordClusterCreated(cl, source)

	for _, vmName := range cl.AllVMs() {
		newVM := vm.NewVM(vmName)
		if vmName == cl.AdminVM {
			secImage := imgMgr.FindSecurityRootfs()
			newVM.CPUs = 2
			newVM.MemoryMB = 4096
			newVM.DiskSizeMB = 20480
			newVM.Image = secImage
			newVM.Kernel = ""
		} else {
			newVM.CPUs = cl.CPUs
			newVM.MemoryMB = cl.MemoryMB
			newVM.DiskSizeMB = cl.DiskSizeMB
			newVM.Image = cl.Image
			newVM.Kernel = cl.Kernel
		}
		newVM.MacAddress = newVM.GenerateMacAddress()
		newVM.TapDevice = network.GenerateTapName(newVM.ID)
		newVM.SSHPublicKey = req.SSHKey
		if vmName != cl.AdminVM {
			newVM.SSHPublicKey = sshkey.JoinKeys(req.SSHKey, adminPubKey)
		}
		newVM.SocketPath = fmt.Sprintf("%s/%s.sock", paths.Sockets, vmName)
		cl.ConfigureNodeVM(newVM)

		if err := newVM.Save(paths.VMs); err != nil {
			cl.State = cluster.StateError
			cl.Save(paths.Clusters)
			s.sseBroker.Record(kindCluster, cl.Name, string(cluster.StateError), source, fmt.Sprintf("creating VM %s: %v", vmName, err))
			jsonError(w, fmt.Sprintf("Failed to create VM '%s': %s", vmName, err.Error()), http.StatusInternalServerError)
			return
		}
		s.recordVMCreated(newVM, source)
	}

	status := cl.Status(paths.VMs)
	go s.provisionClusterInBackground(req.Name, source)

	jsonCreated(w, status)
}

func (s *Server) handleAPIClusterDelete(w http.ResponseWriter, r *http.Request) {
	name := chi.URLParam(r, "name")
	if err := validate.ClusterName(name); err != nil {
		jsonError(w, err.Error(), http.StatusBadRequest)
		return
	}
	paths := s.cfg.GetPaths()

	cl, err := cluster.Load(paths.Clusters, name)
	if err != nil {
		jsonError(w, "Cluster not found", http.StatusNotFound)
		return
	}

	source := requestSource(r)
	release := s.sseBroker.Hold(kindCluster, name)
	defer release()

	netMgr := network.NewManager(s.cfg.BridgeName, s.cfg.Subnet, s.cfg.Gateway, s.cfg.HostInterface)
	imgMgr := image.NewManager(paths.Kernels, paths.Rootfs)

	var stopFailures []string
	for _, vmName := range cl.AllVMs() {
		existingVM, err := vm.Load(paths.VMs, vmName)
		if err != nil {
			continue
		}

		hypervisor.UpdateVMState(existingVM)
		if existingVM.State == vm.StateRunning {
			ctx := context.Background()
			// Keep the VM record if the process survives, so it is not orphaned
			if err := hypervisor.Terminate(ctx, existingVM); err != nil {
				existingVM.State = vm.StateError
				if saveErr := existingVM.Save(paths.VMs); saveErr != nil {
					log.Printf("failed to save state for VM %s: %v", vmName, saveErr)
				}
				stopFailures = append(stopFailures, vmName)
				continue
			}
		}

		if existingVM.TapDevice != "" && netMgr.TapExists(existingVM.TapDevice) {
			netMgr.DeleteTap(existingVM.TapDevice)
		}
		imgMgr.DeleteVMRootfs(vmName, paths.VMs)
		os.Remove(existingVM.SocketPath)
		vm.Delete(paths.VMs, vmName)
		s.sseBroker.Record(kindVM, vmName, stateDeleted, source, "cluster "+name)
	}

	if len(stopFailures) > 0 {
		s.sseBroker.Note(kindCluster, name, "failed", source, fmt.Sprintf("delete: could not stop VMs %v", stopFailures))
		jsonError(w, fmt.Sprintf("could not stop VMs %v; cluster not deleted", stopFailures), http.StatusInternalServerError)
		return
	}

	if err := sshkey.RemoveClusterKeyPair(paths.SSH, name); err != nil {
		log.Printf("cluster %s: failed to remove admin SSH key: %v", name, err)
	}
	cluster.Delete(paths.Clusters, name)
	s.sseBroker.Record(kindCluster, name, stateDeleted, source, "")
	jsonResponse(w, map[string]string{"status": "deleted"})
}
