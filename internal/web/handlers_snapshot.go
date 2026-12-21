package web

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/raesene/baremetalvmm/internal/hypervisor"
	"github.com/raesene/baremetalvmm/internal/lifecycle"
	"github.com/raesene/baremetalvmm/internal/snapshot"
	"github.com/raesene/baremetalvmm/internal/validate"
	"github.com/raesene/baremetalvmm/internal/vm"
)

// handleSnapshotCreate takes a full snapshot of a running VM. The VM is paused
// briefly and then resumed, so it keeps running afterwards.
func (s *Server) handleSnapshotCreate(w http.ResponseWriter, r *http.Request) {
	name := chi.URLParam(r, "name")
	if err := validate.VMName(name); err != nil {
		httpError(w, r, err.Error(), http.StatusBadRequest)
		return
	}
	snapName := r.FormValue("snapshot_name")
	if err := validate.SnapshotName(snapName); err != nil {
		httpError(w, r, err.Error(), http.StatusBadRequest)
		return
	}
	paths := s.cfg.GetPaths()

	v, err := vm.Load(paths.VMs, name)
	if err != nil {
		httpError(w, r, "VM not found", http.StatusNotFound)
		return
	}

	hv, err := hypervisor.SnapshotterFor(v)
	if err != nil {
		httpError(w, r, err.Error(), http.StatusConflict)
		return
	}
	hv.UpdateVMState(v)
	if v.State != vm.StateRunning {
		httpError(w, r, "VM must be running to take a snapshot", http.StatusConflict)
		return
	}

	snapMgr := snapshot.NewManager(paths.Snapshots)
	if snapMgr.Exists(name, snapName) {
		httpError(w, r, fmt.Sprintf("snapshot %q already exists", snapName), http.StatusConflict)
		return
	}

	if _, err := snapMgr.Create(context.Background(), hv, v, snapName, true); err != nil {
		s.sseBroker.Note(kindVM, name, "failed", requestSource(r), "snapshot "+snapName+": "+err.Error())
		httpError(w, r, err.Error(), http.StatusInternalServerError)
		return
	}
	s.sseBroker.Note(kindVM, name, "snapshot", requestSource(r), "created "+snapName)

	http.Redirect(w, r, "/vms/"+name, http.StatusSeeOther)
}

// handleSnapshotRestore rolls a VM back to one of its snapshots in place. If the
// VM is running it is stopped first, then restored and resumed from the snapshot.
func (s *Server) handleSnapshotRestore(w http.ResponseWriter, r *http.Request) {
	name := chi.URLParam(r, "name")
	if err := validate.VMName(name); err != nil {
		httpError(w, r, err.Error(), http.StatusBadRequest)
		return
	}
	snapName := chi.URLParam(r, "snapshot")
	if err := validate.SnapshotName(snapName); err != nil {
		httpError(w, r, err.Error(), http.StatusBadRequest)
		return
	}
	paths := s.cfg.GetPaths()

	v, err := vm.Load(paths.VMs, name)
	if err != nil {
		httpError(w, r, "VM not found", http.StatusNotFound)
		return
	}

	source := requestSource(r)
	release := s.sseBroker.Hold(kindVM, name)
	defer release()

	err = lifecycle.RestoreSnapshot(s.cfg, v, snapName, true, logOptions("vm "+name))
	switch {
	case errors.Is(err, lifecycle.ErrNotFound):
		httpError(w, r, err.Error(), http.StatusNotFound)
		return
	case errors.Is(err, lifecycle.ErrInvalid):
		// The VM's backend can't restore this snapshot
		httpError(w, r, err.Error(), http.StatusConflict)
		return
	case err != nil:
		s.sseBroker.Record(kindVM, name, string(v.State), source, "restore "+snapName+": "+err.Error())
		httpError(w, r, err.Error(), http.StatusInternalServerError)
		return
	}
	s.sseBroker.Note(kindVM, name, "restored", source, "from "+snapName)
	s.sseBroker.Record(kindVM, name, string(v.State), source, "")

	http.Redirect(w, r, "/vms/"+name, http.StatusSeeOther)
}

// handleSnapshotDelete removes a single snapshot.
func (s *Server) handleSnapshotDelete(w http.ResponseWriter, r *http.Request) {
	name := chi.URLParam(r, "name")
	if err := validate.VMName(name); err != nil {
		httpError(w, r, err.Error(), http.StatusBadRequest)
		return
	}
	snapName := chi.URLParam(r, "snapshot")
	if err := validate.SnapshotName(snapName); err != nil {
		httpError(w, r, err.Error(), http.StatusBadRequest)
		return
	}
	paths := s.cfg.GetPaths()

	snapMgr := snapshot.NewManager(paths.Snapshots)
	if err := snapMgr.Delete(name, snapName); err != nil {
		httpError(w, r, err.Error(), http.StatusInternalServerError)
		return
	}
	s.sseBroker.Note(kindVM, name, "snapshot", requestSource(r), "deleted "+snapName)

	http.Redirect(w, r, "/vms/"+name, http.StatusSeeOther)
}

// JSON API handlers

func (s *Server) handleAPISnapshotList(w http.ResponseWriter, r *http.Request) {
	name := chi.URLParam(r, "name")
	if err := validate.VMName(name); err != nil {
		jsonError(w, err.Error(), http.StatusBadRequest)
		return
	}
	paths := s.cfg.GetPaths()
	snapMgr := snapshot.NewManager(paths.Snapshots)
	snaps, err := snapMgr.List(name)
	if err != nil {
		jsonError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	jsonResponse(w, snaps)
}

func (s *Server) handleAPISnapshotCreate(w http.ResponseWriter, r *http.Request) {
	s.handleSnapshotCreate(w, r)
}

func (s *Server) handleAPISnapshotRestore(w http.ResponseWriter, r *http.Request) {
	s.handleSnapshotRestore(w, r)
}

func (s *Server) handleAPISnapshotDelete(w http.ResponseWriter, r *http.Request) {
	name := chi.URLParam(r, "name")
	if err := validate.VMName(name); err != nil {
		jsonError(w, err.Error(), http.StatusBadRequest)
		return
	}
	snapName := chi.URLParam(r, "snapshot")
	if err := validate.SnapshotName(snapName); err != nil {
		jsonError(w, err.Error(), http.StatusBadRequest)
		return
	}
	paths := s.cfg.GetPaths()
	snapMgr := snapshot.NewManager(paths.Snapshots)
	if err := snapMgr.Delete(name, snapName); err != nil {
		jsonError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.sseBroker.Note(kindVM, name, "snapshot", sourceAPI, "deleted "+snapName)
	jsonResponse(w, map[string]string{"status": "deleted"})
}
