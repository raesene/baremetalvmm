package web

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/raesene/baremetalvmm/internal/hypervisor"
	"github.com/raesene/baremetalvmm/internal/lifecycle"
	"github.com/raesene/baremetalvmm/internal/validate"
	"github.com/raesene/baremetalvmm/internal/vm"
)

// resizeVM applies new resources to the named VM, records the change and
// returns the updated VM with an HTTP status for any error.
func (s *Server) resizeVM(r *http.Request, name string, want lifecycle.Resources) (*vm.VM, int, error) {
	v, err := vm.Load(s.cfg.GetPaths().VMs, name)
	if err != nil {
		return nil, http.StatusNotFound, errors.New("VM not found")
	}
	release := s.sseBroker.Hold(kindVM, name)
	defer release()

	changed, err := lifecycle.Resize(s.cfg, v, want)
	switch {
	case errors.Is(err, lifecycle.ErrInvalidResources):
		return v, http.StatusBadRequest, err
	case errors.Is(err, lifecycle.ErrVMRunning), errors.Is(err, lifecycle.ErrDiskShrink):
		return v, http.StatusConflict, err
	case err != nil:
		s.sseBroker.Note(kindVM, name, "failed", requestSource(r), "resize: "+err.Error())
		return v, http.StatusInternalServerError, err
	}
	if len(changed) > 0 {
		s.sseBroker.Note(kindVM, name, "resized", requestSource(r), strings.Join(changed, ", "))
	}
	return v, http.StatusOK, nil
}

// formResources reads the VM page's resize form. A blank field is left as
// it is.
func formResources(r *http.Request) (lifecycle.Resources, error) {
	var want lifecycle.Resources
	for _, f := range []struct {
		field, label string
		dst          *int
	}{
		{"cpus", "vCPUs", &want.CPUs},
		{"memory", "memory", &want.MemoryMB},
		{"disk", "disk", &want.DiskSizeMB},
	} {
		v := strings.TrimSpace(r.FormValue(f.field))
		if v == "" {
			continue
		}
		n, err := strconv.Atoi(v)
		if err != nil {
			return want, fmt.Errorf("invalid %s value %q: give a whole number", f.label, v)
		}
		*f.dst = n
	}
	return want, nil
}

// handleVMResize is the VM page's resize form.
func (s *Server) handleVMResize(w http.ResponseWriter, r *http.Request) {
	name := chi.URLParam(r, "name")
	if err := validate.VMName(name); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	want, err := formResources(r)
	if err == nil {
		var code int
		_, code, err = s.resizeVM(r, name, want)
		if code == http.StatusNotFound {
			http.Error(w, err.Error(), code)
			return
		}
	}
	if err != nil {
		v, lerr := vm.Load(s.cfg.GetPaths().VMs, name)
		if lerr != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		hypervisor.UpdateVMState(v)
		s.renderVMDetail(w, r, v, map[string]interface{}{
			"Flash": err.Error(), "FlashType": "error", "ResizeOpen": true,
		})
		return
	}
	http.Redirect(w, r, "/vms/"+name, http.StatusSeeOther)
}

// handleAPIVMUpdate is PATCH /api/v1/vms/{name}: change a stopped VM's
// cpus, memory_mb and disk_size_mb. Omitted or zero fields are left alone.
func (s *Server) handleAPIVMUpdate(w http.ResponseWriter, r *http.Request) {
	name := chi.URLParam(r, "name")
	if err := validate.VMName(name); err != nil {
		jsonError(w, err.Error(), http.StatusBadRequest)
		return
	}
	var req struct {
		CPUs       int `json:"cpus"`
		MemoryMB   int `json:"memory_mb"`
		DiskSizeMB int `json:"disk_size_mb"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		jsonError(w, "invalid JSON body: "+err.Error(), http.StatusBadRequest)
		return
	}
	v, code, err := s.resizeVM(r, name, lifecycle.Resources{CPUs: req.CPUs, MemoryMB: req.MemoryMB, DiskSizeMB: req.DiskSizeMB})
	if err != nil {
		jsonError(w, err.Error(), code)
		return
	}
	jsonResponse(w, v)
}
