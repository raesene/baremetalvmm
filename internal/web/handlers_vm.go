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

	"github.com/raesene/baremetalvmm/internal/config"
	"github.com/raesene/baremetalvmm/internal/hypervisor"
	"github.com/raesene/baremetalvmm/internal/image"
	"github.com/raesene/baremetalvmm/internal/lifecycle"
	"github.com/raesene/baremetalvmm/internal/snapshot"
	"github.com/raesene/baremetalvmm/internal/validate"
	"github.com/raesene/baremetalvmm/internal/vm"
)

func (s *Server) handleVMList(w http.ResponseWriter, r *http.Request) {
	paths := s.cfg.GetPaths()
	vms, err := vm.List(paths.VMs)
	if err != nil {
		s.renderPage(w, r, "vms.html", "vms", map[string]interface{}{
			"Flash":     "Failed to list VMs: " + err.Error(),
			"FlashType": "error",
		})
		return
	}

	for _, v := range vms {
		hypervisor.UpdateVMState(v)
	}

	s.renderPage(w, r, "vms.html", "vms", map[string]interface{}{
		"VMs": vms,
	})
}

func (s *Server) handleVMCreateForm(w http.ResponseWriter, r *http.Request) {
	s.renderVMCreateForm(w, r, "")
}

// renderVMCreateForm renders the create form, with an error to show if a
// submitted one was refused.
func (s *Server) renderVMCreateForm(w http.ResponseWriter, r *http.Request, problem string) {
	paths := s.cfg.GetPaths()
	imgMgr := image.NewManager(paths.Kernels, paths.Rootfs)

	kernels, _ := imgMgr.ListKernelsWithInfo()
	images, _ := imgMgr.ListRootfsWithInfo()
	defaults := s.cfg.GetVMDefaults()

	sshKey := ""
	if defaults.SSHKeyPath != "" {
		keyPath := config.ExpandHome(defaults.SSHKeyPath)
		if data, err := os.ReadFile(keyPath); err == nil {
			sshKey = string(data)
		}
	}

	cpus := defaults.CPUs
	if cpus == 0 {
		cpus = 1
	}
	memoryMB := defaults.MemoryMB
	if memoryMB == 0 {
		memoryMB = 512
	}
	diskMB := defaults.DiskSizeMB
	if diskMB == 0 {
		diskMB = 1024
	}

	s.renderPage(w, r, "vm_create.html", "vms", map[string]interface{}{
		"Flash":     problem,
		"FlashType": "error",
		"Kernels":   kernels,
		"Images":    images,
		"Defaults": map[string]interface{}{
			"CPUs":       cpus,
			"MemoryMB":   memoryMB,
			"DiskSizeMB": diskMB,
			"SSHKey":     sshKey,
			"Kernel":     defaults.Kernel,
			"Image":      defaults.Image,
		},
	})
}

func (s *Server) handleVMCreate(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimSpace(r.FormValue("name"))
	if name == "" {
		s.renderVMCreateForm(w, r, "VM name is required")
		return
	}

	var dnsServers []string
	for _, d := range strings.Split(r.FormValue("dns"), ",") {
		if d = strings.TrimSpace(d); d != "" {
			dnsServers = append(dnsServers, d)
		}
	}

	var portForwards []vm.PortForward
	hostPorts := r.Form["host_port"] // parsed by FormValue
	guestPorts := r.Form["guest_port"]
	protocols := r.Form["protocol"]
	for i := range hostPorts {
		if hostPorts[i] == "" || guestPorts[i] == "" {
			continue
		}
		hp := formIntFromString(hostPorts[i], 0)
		gp := formIntFromString(guestPorts[i], 0)
		if hp <= 0 || hp > 65535 || gp <= 0 || gp > 65535 {
			continue
		}
		proto := "tcp"
		if i < len(protocols) && protocols[i] == "udp" {
			proto = "udp"
		}
		portForwards = append(portForwards, vm.PortForward{
			HostPort:  hp,
			GuestPort: gp,
			Protocol:  proto,
		})
	}

	newVM, err := lifecycle.CreateVM(s.cfg, lifecycle.VMSpec{
		Name: name,
		Resources: lifecycle.Resources{
			CPUs:       formInt(r, "cpus", 1),
			MemoryMB:   formInt(r, "memory", 512),
			DiskSizeMB: formInt(r, "disk", 1024),
		},
		Image:                 r.FormValue("image"),
		Kernel:                r.FormValue("kernel"),
		Nested:                r.FormValue("nested") != "",
		RestrictLocalNetworks: r.FormValue("restrict_local_networks") != "",
		DNSServers:            dnsServers,
		SSHPublicKey:          strings.TrimSpace(r.FormValue("ssh_key")),
		PortForwards:          portForwards,
	})
	if err != nil {
		s.renderVMCreateForm(w, r, err.Error())
		return
	}
	s.recordVMCreated(newVM, requestSource(r))

	http.Redirect(w, r, "/vms", http.StatusSeeOther)
}

func (s *Server) handleVMDetail(w http.ResponseWriter, r *http.Request) {
	name := chi.URLParam(r, "name")
	if err := validate.VMName(name); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	paths := s.cfg.GetPaths()

	v, err := vm.Load(paths.VMs, name)
	if err != nil {
		http.Error(w, "VM not found", http.StatusNotFound)
		return
	}

	hypervisor.UpdateVMState(v)
	s.renderVMDetail(w, r, v, nil)
}

// renderVMDetail renders a VM's page. v must have its current state; data
// may carry a Flash message.
func (s *Server) renderVMDetail(w http.ResponseWriter, r *http.Request, v *vm.VM, data map[string]interface{}) {
	paths := s.cfg.GetPaths()
	snapMgr := snapshot.NewManager(paths.Snapshots)
	snaps, err := snapMgr.List(v.Name)
	if err != nil {
		log.Printf("failed to list snapshots for VM %s: %v", v.Name, err)
	}

	if data == nil {
		data = map[string]interface{}{}
	}
	data["VM"] = v
	data["Backend"] = hypervisor.Name(v)
	_, snapErr := hypervisor.SnapshotterFor(v)
	data["CanSnapshot"] = snapErr == nil
	data["Snapshots"] = snaps
	data["MaxUpload"] = s.maxUploadBytes
	s.addForwardRows(data, []*vm.VM{v})
	s.renderPage(w, r, "vm_detail.html", "vms", data)
}

func (s *Server) startVM(existingVM *vm.VM) error {
	return lifecycle.Start(s.cfg, existingVM, logOptions("vm "+existingVM.Name))
}

func (s *Server) handleVMStart(w http.ResponseWriter, r *http.Request) {
	name := chi.URLParam(r, "name")
	if err := validate.VMName(name); err != nil {
		httpError(w, r, err.Error(), http.StatusBadRequest)
		return
	}
	paths := s.cfg.GetPaths()

	existingVM, err := vm.Load(paths.VMs, name)
	if err != nil {
		httpError(w, r, "VM not found", http.StatusNotFound)
		return
	}

	hypervisor.UpdateVMState(existingVM)

	if existingVM.State == vm.StateRunning {
		httpError(w, r, "VM is already running", http.StatusConflict)
		return
	}

	if err := s.startVMTracked(existingVM, requestSource(r)); err != nil {
		httpError(w, r, err.Error(), errorCode(err))
		return
	}

	s.respondVMAction(w, r, existingVM)
}

func (s *Server) handleVMStop(w http.ResponseWriter, r *http.Request) {
	name := chi.URLParam(r, "name")
	if err := validate.VMName(name); err != nil {
		httpError(w, r, err.Error(), http.StatusBadRequest)
		return
	}
	paths := s.cfg.GetPaths()

	existingVM, err := vm.Load(paths.VMs, name)
	if err != nil {
		httpError(w, r, "VM not found", http.StatusNotFound)
		return
	}

	hypervisor.UpdateVMState(existingVM)

	if existingVM.State != vm.StateRunning {
		httpError(w, r, "VM is not running", http.StatusConflict)
		return
	}

	source := requestSource(r)
	release := s.sseBroker.Hold(kindVM, name)
	defer release()

	s.sseBroker.Record(kindVM, name, string(vm.StateStopping), source, "")
	if err := lifecycle.Stop(s.cfg, existingVM, logOptions("vm "+name)); err != nil {
		s.sseBroker.Record(kindVM, name, string(existingVM.State), source, "stop: "+err.Error())
		httpError(w, r, err.Error(), errorCode(err))
		return
	}
	s.sseBroker.Record(kindVM, name, string(vm.StateStopped), source, "")

	s.respondVMAction(w, r, existingVM)
}

func (s *Server) handleVMDelete(w http.ResponseWriter, r *http.Request) {
	s.deleteVM(w, r)
}

func (s *Server) handleVMDeletePost(w http.ResponseWriter, r *http.Request) {
	s.deleteVM(w, r)
}

func (s *Server) deleteVM(w http.ResponseWriter, r *http.Request) {
	name := chi.URLParam(r, "name")
	if err := validate.VMName(name); err != nil {
		httpError(w, r, err.Error(), http.StatusBadRequest)
		return
	}
	paths := s.cfg.GetPaths()

	existingVM, err := vm.Load(paths.VMs, name)
	if err != nil {
		httpError(w, r, "VM not found", http.StatusNotFound)
		return
	}

	source := requestSource(r)
	release := s.sseBroker.Hold(kindVM, name)
	defer release()

	opts := logOptions("vm " + name)
	opts.Force = true
	if err := lifecycle.Delete(s.cfg, existingVM, opts); err != nil {
		s.sseBroker.Note(kindVM, name, "failed", source, "delete: "+err.Error())
		httpError(w, r, err.Error(), errorCode(err))
		return
	}
	s.sseBroker.Record(kindVM, name, stateDeleted, source, "")
	respondDeleted(w, r, "/vms")
}

// respondDeleted answers a successful delete: JSON for the API, an empty row
// for an HTMX button, and otherwise a redirect to the list.
func respondDeleted(w http.ResponseWriter, r *http.Request, list string) {
	switch {
	case isAPIRequest(r):
		jsonResponse(w, map[string]string{"status": "deleted"})
	case isHTMXRequest(r):
		w.WriteHeader(http.StatusOK)
	default:
		http.Redirect(w, r, list, http.StatusSeeOther)
	}
}

// recordVMCreated logs a newly defined VM in the activity stream.
func (s *Server) recordVMCreated(v *vm.VM, source string) {
	s.sseBroker.Record(kindVM, v.Name, string(v.State), source, fmt.Sprintf("%d vCPU · %d MB", v.CPUs, v.MemoryMB))
}

// startVMTracked starts a VM and logs the transition as a console action.
func (s *Server) startVMTracked(v *vm.VM, source string) error {
	release := s.sseBroker.Hold(kindVM, v.Name)
	defer release()
	s.sseBroker.Record(kindVM, v.Name, string(vm.StateStarting), source, "")
	if err := s.startVM(v); err != nil {
		s.sseBroker.Note(kindVM, v.Name, "failed", source, "start: "+err.Error())
		return err
	}
	s.sseBroker.Record(kindVM, v.Name, string(v.State), source, v.IPAddress)
	return nil
}

// respondVMAction answers a start or stop in the form it was asked for: the
// VM as JSON for the API, its list row for an HTMX button on the VMs page,
// and otherwise a redirect back to the VM's page (the only plain form that
// posts here), which then shows the new state and actions.
func (s *Server) respondVMAction(w http.ResponseWriter, r *http.Request, v *vm.VM) {
	switch {
	case isAPIRequest(r):
		jsonResponse(w, v)
	case isHTMXRequest(r):
		s.renderVMRow(w, v)
	default:
		http.Redirect(w, r, "/vms/"+v.Name, http.StatusSeeOther)
	}
}

func (s *Server) renderVMRow(w http.ResponseWriter, v *vm.VM) {
	if t, ok := s.templates["vm_row.html"]; ok {
		t.ExecuteTemplate(w, "vm_row.html", v)
	}
}

// JSON API handlers

func (s *Server) handleAPIVMList(w http.ResponseWriter, r *http.Request) {
	paths := s.cfg.GetPaths()
	vms, err := vm.List(paths.VMs)
	if err != nil {
		jsonError(w, err.Error(), http.StatusInternalServerError)
		return
	}

	for _, v := range vms {
		hypervisor.UpdateVMState(v)
	}

	jsonResponse(w, vms)
}

func (s *Server) handleAPIVMDetail(w http.ResponseWriter, r *http.Request) {
	name := chi.URLParam(r, "name")
	if err := validate.VMName(name); err != nil {
		jsonError(w, err.Error(), http.StatusBadRequest)
		return
	}
	paths := s.cfg.GetPaths()

	v, err := vm.Load(paths.VMs, name)
	if err != nil {
		jsonError(w, "VM not found", http.StatusNotFound)
		return
	}

	hypervisor.UpdateVMState(v)

	jsonResponse(w, v)
}

func (s *Server) handleAPIVMCreate(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name         string           `json:"name"`
		CPUs         int              `json:"cpus"`
		MemoryMB     int              `json:"memory_mb"`
		DiskSizeMB   int              `json:"disk_size_mb"`
		SSHKey       string           `json:"ssh_key"`
		Kernel       string           `json:"kernel"`
		Image        string           `json:"image"`
		DNSServers   []string         `json:"dns_servers"`
		PortForwards []vm.PortForward `json:"port_forwards"`
		Backend      string           `json:"backend"`
		Nested       bool             `json:"nested"`

		RestrictLocalNetworks bool `json:"restrict_local_networks"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonError(w, "Invalid request body", http.StatusBadRequest)
		return
	}

	if req.Name == "" {
		jsonError(w, "Name is required", http.StatusBadRequest)
		return
	}
	newVM, err := lifecycle.CreateVM(s.cfg, lifecycle.VMSpec{
		Name: req.Name,
		Resources: lifecycle.Resources{CPUs: req.CPUs, MemoryMB: req.MemoryMB, DiskSizeMB: req.DiskSizeMB}.
			OrDefaults(lifecycle.Resources{CPUs: 1, MemoryMB: 512, DiskSizeMB: 1024}),
		Image:                 req.Image,
		Kernel:                req.Kernel,
		Backend:               req.Backend,
		Nested:                req.Nested,
		RestrictLocalNetworks: req.RestrictLocalNetworks,
		DNSServers:            req.DNSServers,
		SSHPublicKey:          req.SSHKey,
		PortForwards:          req.PortForwards,
	})
	if err != nil {
		jsonError(w, err.Error(), errorCode(err))
		return
	}
	s.recordVMCreated(newVM, requestSource(r))

	jsonCreated(w, newVM)
}

func (s *Server) handleAPIVMStart(w http.ResponseWriter, r *http.Request) {
	s.handleVMStart(w, r)
}

func (s *Server) handleAPIVMStop(w http.ResponseWriter, r *http.Request) {
	s.handleVMStop(w, r)
}

func (s *Server) handleAPIVMDelete(w http.ResponseWriter, r *http.Request) {
	s.deleteVM(w, r)
}

func (s *Server) handleAPIHealth(w http.ResponseWriter, r *http.Request) {
	jsonResponse(w, map[string]string{"status": "ok"})
}

// helpers

// logOptions sends an operation's progress and warnings to the log.
func logOptions(prefix string) lifecycle.Options {
	logMsg := func(msg string) { log.Printf("%s: %s", prefix, msg) }
	return lifecycle.Options{Progress: logMsg, Warn: logMsg}
}

// errorCode is the HTTP status for an operation's error.
func errorCode(err error) int {
	for _, kind := range []struct {
		err  error
		code int
	}{
		{lifecycle.ErrInvalid, http.StatusBadRequest},
		{lifecycle.ErrInvalidResources, http.StatusBadRequest},
		{lifecycle.ErrNotFound, http.StatusNotFound},
		{lifecycle.ErrExists, http.StatusConflict},
		{lifecycle.ErrBusy, http.StatusConflict},
		{lifecycle.ErrVMRunning, http.StatusConflict},
		{lifecycle.ErrNotRunning, http.StatusConflict},
		{lifecycle.ErrDiskShrink, http.StatusConflict},
	} {
		if errors.Is(err, kind.err) {
			return kind.code
		}
	}
	return http.StatusInternalServerError
}

func formInt(r *http.Request, name string, defaultVal int) int {
	s := r.FormValue(name)
	if s == "" {
		return defaultVal
	}
	return formIntFromString(s, defaultVal)
}

func formIntFromString(s string, defaultVal int) int {
	var v int
	fmt.Sscanf(s, "%d", &v)
	if v <= 0 {
		return defaultVal
	}
	return v
}

func httpError(w http.ResponseWriter, r *http.Request, msg string, code int) {
	if isAPIRequest(r) || isHTMXRequest(r) {
		if isAPIRequest(r) {
			jsonError(w, msg, code)
		} else {
			http.Error(w, msg, code)
		}
	} else {
		http.Error(w, msg, code)
	}
}

func jsonError(w http.ResponseWriter, msg string, code int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

// jsonCreated answers 201 with data. Headers must be set before WriteHeader.
func jsonCreated(w http.ResponseWriter, data interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	jsonResponse(w, data)
}

func jsonResponse(w http.ResponseWriter, data interface{}) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(data)
}
