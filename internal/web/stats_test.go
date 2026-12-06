package web

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/raesene/baremetalvmm/internal/vm"
	"github.com/raesene/baremetalvmm/internal/vmstats"
)

// The hub samples real /proc entries; the test process stands in for a
// hypervisor (it has no vCPU threads, so its whole CPU time counts).
func TestStatsHubSample(t *testing.T) {
	h := newStatsHub()
	ch := h.subscribe()
	defer h.unsubscribe(ch)

	running := &vm.VM{Name: "busy", State: vm.StateRunning, PID: os.Getpid(), CPUs: 2, MemoryMB: 4096}
	stopped := &vm.VM{Name: "idle", State: vm.StateStopped, CPUs: 8, MemoryMB: 8192}
	vms := []*vm.VM{running, stopped}
	host := vmstats.Host{Cores: 16, MemTotalBytes: 64 << 30}

	first := h.sample(vms, host)
	if len(first.VMs) != 0 {
		t.Errorf("first round has usage %v; it needs two samples", first.VMs)
	}
	<-ch // every round is published

	// Burn a little CPU so there is something to see.
	for end := time.Now().Add(50 * time.Millisecond); time.Now().Before(end); {
	}
	snap := h.sample(vms, host)
	u, ok := snap.VMs["busy"]
	if !ok {
		t.Fatalf("no usage for the running VM: %+v", snap)
	}
	if _, ok := snap.VMs["idle"]; ok {
		t.Error("usage reported for a stopped VM")
	}
	if u.VCPUs != 2 || u.MemoryMB != 4096 || u.RSSBytes == 0 {
		t.Errorf("usage = %+v", u)
	}
	if snap.Host.RunningVMs != 1 || snap.Host.CommittedMB != 4096 || snap.Host.Cores != 16 || snap.Host.VMsRSSBytes == 0 {
		t.Errorf("host = %+v", snap.Host)
	}

	var got StatsSnapshot
	if err := json.Unmarshal(<-ch, &got); err != nil {
		t.Fatalf("published round is not a StatsSnapshot: %v", err)
	}
	if _, ok := got.VMs["busy"]; !ok {
		t.Errorf("published round = %+v", got)
	}
	if len(h.rec.History("busy")) != 1 {
		t.Errorf("history = %v, want one point", h.rec.History("busy"))
	}

	// Stopping the VM drops its history.
	running.State = vm.StateStopped
	h.sample(vms, host)
	if len(h.rec.History("busy")) != 0 {
		t.Error("stopped VM kept its history")
	}
}

func TestAPIStatsEndpoints(t *testing.T) {
	s, _ := resizeServer(t)
	s.stats = newStatsHub()
	v := &vm.VM{Name: "r1", State: vm.StateRunning, PID: os.Getpid(), CPUs: 1, MemoryMB: 512}
	s.stats.sample([]*vm.VM{v}, vmstats.Host{Cores: 4})
	s.stats.sample([]*vm.VM{v}, vmstats.Host{Cores: 4})

	rec := httptest.NewRecorder()
	s.handleAPIStats(rec, httptest.NewRequest(http.MethodGet, "/api/v1/stats", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"r1"`) || !strings.Contains(rec.Body.String(), `"cores":4`) {
		t.Errorf("GET /api/v1/stats: %d %s", rec.Code, rec.Body)
	}

	rec = httptest.NewRecorder()
	s.handleAPIVMStats(rec, withName(httptest.NewRequest(http.MethodGet, "/api/v1/vms/r1/stats", nil), "r1"))
	var hist struct {
		Name     string          `json:"name"`
		Interval int             `json:"interval_seconds"`
		History  []vmstats.Usage `json:"history"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &hist); err != nil || hist.Name != "r1" || hist.Interval != 5 || len(hist.History) != 1 {
		t.Errorf("GET /api/v1/vms/r1/stats: %d %s", rec.Code, rec.Body)
	}

	rec = httptest.NewRecorder()
	s.handleAPIVMStats(rec, withName(httptest.NewRequest(http.MethodGet, "/api/v1/vms/nope/stats", nil), "nope"))
	if rec.Code != http.StatusNotFound {
		t.Errorf("missing VM: got %d", rec.Code)
	}

	// The stored r1 is stopped (no process), so there's no guest to ask.
	s.guests = newGuestPool(nil)
	rec = httptest.NewRecorder()
	s.handleAPIVMGuestStats(rec, withName(httptest.NewRequest(http.MethodGet, "/api/v1/vms/r1/guest-stats", nil), "r1"))
	if rec.Code != http.StatusConflict {
		t.Errorf("guest stats of a stopped VM: got %d %s", rec.Code, rec.Body)
	}
}

func TestGuestPoolReap(t *testing.T) {
	p := newGuestPool(nil)
	now := time.Now()
	p.conn("old").used = now.Add(-2 * guestIdle)
	p.conn("fresh").used = now
	p.reap(now)
	if _, ok := p.conns["old"]; ok {
		t.Error("idle connection kept")
	}
	if _, ok := p.conns["fresh"]; !ok {
		t.Error("connection in use dropped")
	}
}

func TestResourceMarkup(t *testing.T) {
	running := &vm.VM{Name: "r1", State: vm.StateRunning, CPUs: 2, MemoryMB: 1024, DiskSizeMB: 2048}
	out := render(t, "vm_detail.html", map[string]interface{}{"VM": running, "Backend": "firecracker", "MaxUpload": int64(1 << 30)})
	for _, want := range []string{`id="resources" data-resources="r1"`, `data-memory-mb="1024"`, `data-spark="cpu"`, `data-spark="mem"`, `data-guest`} {
		if !strings.Contains(out, want) {
			t.Errorf("running VM page is missing %q", want)
		}
	}
	stopped := &vm.VM{Name: "r1", State: vm.StateStopped, CPUs: 2, MemoryMB: 1024}
	if out := render(t, "vm_detail.html", map[string]interface{}{"VM": stopped, "Backend": "firecracker", "MaxUpload": int64(1 << 30)}); strings.Contains(out, `id="resources"`) {
		t.Error("stopped VM page has a resources panel")
	}

	out = render(t, "vms.html", map[string]interface{}{"VMs": []*vm.VM{running}})
	if !strings.Contains(out, `data-usage`) || !strings.Contains(out, `data-meter="cpu"`) {
		t.Error("VM list has no usage meters")
	}

	out = render(t, "dashboard.html", map[string]interface{}{"Stats": DashboardStats{}, "VMs": []*vm.VM{running}})
	if !strings.Contains(out, `id="host-usage"`) || !strings.Contains(out, `data-host-meter="busy"`) {
		t.Error("dashboard has no host load panel")
	}
}
