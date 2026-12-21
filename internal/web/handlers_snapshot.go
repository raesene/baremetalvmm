package web

import (
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"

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

	if _, err := lifecycle.CreateSnapshot(s.cfg, v, snapName, false, logOptions("vm "+name)); err != nil {
		code := errorCode(err)
		if errors.Is(err, lifecycle.ErrInvalid) {
			code = http.StatusConflict // the VM's backend can't snapshot
		}
		if code == http.StatusInternalServerError {
			s.sseBroker.Note(kindVM, name, "failed", requestSource(r), "snapshot "+snapName+": "+err.Error())
		}
		httpError(w, r, err.Error(), code)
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

	opts := logOptions("vm " + name)
	opts.Force = true
	if err := lifecycle.RestoreSnapshot(s.cfg, v, snapName, true, opts); err != nil {
		code := errorCode(err)
		if errors.Is(err, lifecycle.ErrInvalid) {
			code = http.StatusConflict // the VM's backend can't restore this snapshot
		}
		if code == http.StatusInternalServerError {
			s.sseBroker.Record(kindVM, name, string(v.State), source, "restore "+snapName+": "+err.Error())
		}
		httpError(w, r, err.Error(), code)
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
	if err := lifecycle.DeleteSnapshot(s.cfg, name, snapName, logOptions("vm "+name)); err != nil {
		httpError(w, r, err.Error(), errorCode(err))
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
	if err := lifecycle.DeleteSnapshot(s.cfg, name, snapName, logOptions("vm "+name)); err != nil {
		jsonError(w, err.Error(), errorCode(err))
		return
	}
	s.sseBroker.Note(kindVM, name, "snapshot", sourceAPI, "deleted "+snapName)
	jsonResponse(w, map[string]string{"status": "deleted"})
}
