package web

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/raesene/baremetalvmm/internal/cluster"
	"github.com/raesene/baremetalvmm/internal/config"
	"github.com/raesene/baremetalvmm/internal/image"
	"github.com/raesene/baremetalvmm/internal/lifecycle"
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
	s.renderClusterCreateForm(w, r, "")
}

// renderClusterCreateForm renders the create form, with an error to show if a
// submitted one was refused.
func (s *Server) renderClusterCreateForm(w http.ResponseWriter, r *http.Request, problem string) {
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
		keyPath := config.ExpandHome(defaults.SSHKeyPath)
		if data, err := os.ReadFile(keyPath); err == nil {
			sshKey = string(data)
		}
		sshKeyPath = strings.TrimSuffix(defaults.SSHKeyPath, ".pub")
	}

	s.renderPage(w, r, "cluster_create.html", "clusters", map[string]interface{}{
		"Flash":            problem,
		"FlashType":        "error",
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
		s.renderClusterCreateForm(w, r, "Cluster name is required")
		return
	}
	distro := cluster.NormalizeDistro(r.FormValue("type"))
	defaults := lifecycle.ClusterDefaults(distro)
	spec := lifecycle.ClusterSpec{
		Name:    name,
		Distro:  distro,
		CNI:     r.FormValue("cni"),
		Workers: formInt(r, "workers", 0),
		Resources: lifecycle.Resources{
			CPUs:       formInt(r, "cpus", defaults.CPUs),
			MemoryMB:   formInt(r, "memory", defaults.MemoryMB),
			DiskSizeMB: formInt(r, "disk", defaults.DiskSizeMB),
		},
		OpenShiftVersion: strings.TrimSpace(r.FormValue("openshift_version")),
		Kernel:           r.FormValue("kernel"),
		SSHPublicKey:     strings.TrimSpace(r.FormValue("ssh_key")),
		SSHKeyPath:       strings.TrimSpace(r.FormValue("ssh_key_path")),
		Nested:           r.FormValue("nested") == "on",
		AdminWorkstation: r.FormValue("admin_workstation") == "on",
	}
	// The form always sends an image, but it only applies to Kubernetes:
	// MicroShift is installed on the default rootfs.
	if distro != cluster.DistroOpenShift {
		spec.Image = r.FormValue("image")
		if image.K8sImageVersion(spec.Image) == "" {
			s.renderClusterCreateForm(w, r, "A Kubernetes rootfs image must be selected")
			return
		}
	}

	if _, err := s.createCluster(spec, requestSource(r)); err != nil {
		s.renderClusterCreateForm(w, r, err.Error())
		return
	}
	http.Redirect(w, r, "/clusters", http.StatusSeeOther)
}

// createCluster records a cluster and its VMs, and starts provisioning it in
// the background. It returns the cluster's status as created.
func (s *Server) createCluster(spec lifecycle.ClusterSpec, source string) (cluster.Status, error) {
	cl, vms, err := lifecycle.CreateCluster(s.cfg, spec, logOptions("cluster "+spec.Name))
	if cl != nil {
		s.recordClusterCreated(cl, source)
		for _, v := range vms {
			s.recordVMCreated(v, source)
		}
	}
	if err != nil {
		if cl != nil {
			s.sseBroker.Record(kindCluster, cl.Name, string(cl.State), source, err.Error())
		}
		return cluster.Status{}, err
	}
	status := cl.Status(s.cfg.GetPaths().VMs)
	go s.provisionCluster(cl, source)
	return status, nil
}

func (s *Server) provisionCluster(cl *cluster.Cluster, source string) {
	// Provisioning outcomes are logged here rather than picked up by the poller.
	release := s.sseBroker.Hold(kindCluster, cl.Name)
	defer release()

	start := func(v *vm.VM) error { return s.startVMTracked(v, source) }
	if err := lifecycle.ProvisionCluster(s.cfg, cl, start, logOptions("cluster "+cl.Name)); err != nil {
		log.Printf("cluster %s: %v", cl.Name, err)
		if errors.Is(err, lifecycle.ErrNotFound) {
			return // deleted meanwhile, which has been recorded
		}
		s.sseBroker.Record(kindCluster, cl.Name, string(cl.State), source, err.Error())
		return
	}
	s.sseBroker.Record(kindCluster, cl.Name, string(cl.State), source, fmt.Sprintf("%d nodes ready", len(cl.ClusterVMs())))
	log.Printf("cluster %s: provisioning complete, cluster is running", cl.Name)
}

// recordClusterCreated logs a newly defined cluster in the activity stream.
func (s *Server) recordClusterCreated(cl *cluster.Cluster, source string) {
	distro := "kubeadm"
	if cl.Distro == cluster.DistroOpenShift {
		distro = "openshift"
	}
	s.sseBroker.Record(kindCluster, cl.Name, string(cluster.StateCreating), source, fmt.Sprintf("%s · %d workers", distro, len(cl.WorkerVMs)))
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

	opts := logOptions("cluster " + name)
	opts.Force = true
	deleted, err := lifecycle.DeleteCluster(s.cfg, cl, opts)
	for _, vmName := range deleted {
		s.sseBroker.Record(kindVM, vmName, stateDeleted, source, "cluster "+name)
	}
	if err != nil {
		s.sseBroker.Note(kindCluster, name, "failed", source, "delete: "+err.Error())
		httpError(w, r, err.Error(), errorCode(err))
		return
	}
	s.sseBroker.Record(kindCluster, name, stateDeleted, source, "")
	respondDeleted(w, r, "/clusters")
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
	// Both keys are optional, as in the web form: ssh_key is added to the
	// nodes alongside the managed key, and the managed key provisions the
	// cluster unless ssh_key_path names another private key
	distro := cluster.NormalizeDistro(req.Type)
	spec := lifecycle.ClusterSpec{
		Name:    req.Name,
		Distro:  distro,
		CNI:     req.CNI,
		Workers: req.Workers,
		Resources: lifecycle.Resources{CPUs: req.CPUs, MemoryMB: req.MemoryMB, DiskSizeMB: req.DiskSizeMB}.
			OrDefaults(lifecycle.ClusterDefaults(distro)),
		K8sVersion:       req.K8sVersion,
		OpenShiftVersion: req.OpenShiftVersion,
		Kernel:           req.Kernel,
		SSHPublicKey:     strings.TrimSpace(req.SSHKey),
		SSHKeyPath:       strings.TrimSpace(req.SSHKeyPath),
		Nested:           req.Nested,
		AdminWorkstation: req.AdminWorkstation,
	}
	if distro != cluster.DistroOpenShift {
		spec.Image = req.Image // MicroShift is installed on the default rootfs
	}
	status, err := s.createCluster(spec, requestSource(r))
	if err != nil {
		jsonError(w, err.Error(), errorCode(err))
		return
	}
	jsonCreated(w, status)
}

func (s *Server) handleAPIClusterDelete(w http.ResponseWriter, r *http.Request) {
	s.deleteCluster(w, r)
}
