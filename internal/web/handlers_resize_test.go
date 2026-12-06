package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/raesene/baremetalvmm/internal/config"
	"github.com/raesene/baremetalvmm/internal/vm"
)

// resizeServer returns a server over a fresh data dir holding one stopped VM.
func resizeServer(t *testing.T) (*Server, *config.Config) {
	t.Helper()
	cfg := config.DefaultConfig()
	cfg.DataDir = t.TempDir()
	paths := cfg.GetPaths()
	if err := os.MkdirAll(paths.VMs, 0o700); err != nil {
		t.Fatal(err)
	}
	v := vm.NewVM("r1")
	v.SocketPath = filepath.Join(cfg.DataDir, "r1.sock")
	v.State = vm.StateStopped
	if err := v.Save(paths.VMs); err != nil {
		t.Fatal(err)
	}
	return &Server{cfg: cfg, sseBroker: NewSSEBroker()}, cfg
}

// withName adds the {name} URL parameter chi would have set.
func withName(r *http.Request, name string) *http.Request {
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("name", name)
	return r.WithContext(context.WithValue(r.Context(), chi.RouteCtxKey, rctx))
}

func TestAPIVMUpdate(t *testing.T) {
	s, cfg := resizeServer(t)

	patch := func(name, body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPatch, "/api/v1/vms/"+name, strings.NewReader(body))
		s.handleAPIVMUpdate(rec, withName(req, name))
		return rec
	}

	rec := patch("r1", `{"cpus":4,"memory_mb":2048}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("PATCH: got %d %s", rec.Code, rec.Body)
	}
	var got vm.VM
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("response is not a VM: %v", err)
	}
	if got.CPUs != 4 || got.MemoryMB != 2048 {
		t.Errorf("response has %d vCPUs / %d MB, want 4 / 2048", got.CPUs, got.MemoryMB)
	}
	saved, err := vm.Load(cfg.GetPaths().VMs, "r1")
	if err != nil {
		t.Fatal(err)
	}
	if saved.CPUs != 4 || saved.MemoryMB != 2048 {
		t.Errorf("saved %d vCPUs / %d MB, want 4 / 2048", saved.CPUs, saved.MemoryMB)
	}

	recent := s.sseBroker.Recent()
	if len(recent) == 0 || recent[0].State != "resized" || !strings.Contains(recent[0].Detail, "vCPUs 1 → 4") {
		t.Errorf("activity = %+v, want a resized event", recent)
	}

	for _, tc := range []struct {
		name, body string
		code       int
	}{
		{"r1", `{"cpus":64}`, http.StatusBadRequest},
		{"r1", `{}`, http.StatusBadRequest},
		{"r1", `{"vcpus":2}`, http.StatusBadRequest}, // unknown field, not a silent no-op
		{"missing", `{"cpus":2}`, http.StatusNotFound},
	} {
		if rec := patch(tc.name, tc.body); rec.Code != tc.code {
			t.Errorf("%s %s: got %d, want %d (%s)", tc.name, tc.body, rec.Code, tc.code, rec.Body)
		}
	}
}

func TestVMResizeForm(t *testing.T) {
	s, cfg := resizeServer(t)
	form := url.Values{"cpus": {"2"}, "memory": {"1024"}, "disk": {""}}
	req := httptest.NewRequest(http.MethodPost, "/vms/r1/resources", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	s.handleVMResize(rec, withName(req, "r1"))

	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/vms/r1" {
		t.Fatalf("got %d Location %q, want 303 to /vms/r1", rec.Code, rec.Header().Get("Location"))
	}
	saved, err := vm.Load(cfg.GetPaths().VMs, "r1")
	if err != nil {
		t.Fatal(err)
	}
	if saved.CPUs != 2 || saved.MemoryMB != 1024 || saved.DiskSizeMB != 1024 {
		t.Errorf("saved %d/%d/%d, want 2 vCPUs, 1024 MB memory, disk unchanged", saved.CPUs, saved.MemoryMB, saved.DiskSizeMB)
	}
}

func TestFormResourcesRejectsNonNumbers(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader("cpus=four"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if _, err := formResources(req); err == nil {
		t.Error("cpus=four accepted")
	}
}

func TestVMDetailResizeForm(t *testing.T) {
	page := func(state vm.State, open bool) string {
		v := &vm.VM{Name: "r1", State: state, CPUs: 2, MemoryMB: 1024, DiskSizeMB: 2048}
		return render(t, "vm_detail.html", map[string]interface{}{"VM": v, "Backend": "firecracker", "ResizeOpen": open, "MaxUpload": int64(1 << 30)})
	}

	out := page(vm.StateStopped, false)
	for _, want := range []string{
		`action="/vms/r1/resources"`,
		`name="cpus" value="2"`,
		`name="memory" value="1024"`,
		`name="disk" value="2048" min="2048"`,
		`<details class="resize">`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("stopped VM page is missing %q", want)
		}
	}
	if !strings.Contains(page(vm.StateCreated, true), `<details class="resize" open>`) {
		t.Error("resize form not left open after a failed resize")
	}

	out = page(vm.StateRunning, false)
	if strings.Contains(out, `action="/vms/r1/resources"`) {
		t.Error("running VM page offers the resize form")
	}
	if !strings.Contains(out, "Stop the VM to change its vCPUs, memory or disk.") {
		t.Error("running VM page doesn't say how to resize")
	}
}
