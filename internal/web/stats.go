package web

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"golang.org/x/crypto/ssh"

	"github.com/raesene/baremetalvmm/internal/hypervisor"
	"github.com/raesene/baremetalvmm/internal/validate"
	"github.com/raesene/baremetalvmm/internal/vm"
	"github.com/raesene/baremetalvmm/internal/vmstats"
)

const (
	// statsInterval is how often running VMs' processes are sampled. The
	// history keeps vmstats.DefaultHistory samples (15 minutes at this rate).
	statsInterval = 5 * time.Second
	// guestStatsMaxAge is how long a guest reading is reused, so several
	// open tabs on one VM page share an SSH round trip.
	guestStatsMaxAge = 4 * time.Second
	// guestIdle closes a guest SSH connection nobody has asked for in this
	// long, i.e. once no one has the VM's page open.
	guestIdle = time.Minute
	// guestTimeout bounds one guest reading, connection included.
	guestTimeout = 10 * time.Second
)

// HostUsage is the host-wide summary on the dashboard.
type HostUsage struct {
	vmstats.Host
	RunningVMs int `json:"running_vms"`
	// VCPUsBusy is the vCPU time all running VMs used, in host cores.
	VCPUsBusy float64 `json:"vcpus_busy"`
	// VMsRSSBytes is the host memory backing running VMs.
	VMsRSSBytes uint64 `json:"vms_rss_bytes"`
	// CommittedMB is the memory running VMs are configured with: what they
	// would use if every guest touched all of its RAM.
	CommittedMB int `json:"committed_mb"`
}

// StatsSnapshot is one sampling round: the `stats` SSE event and
// GET /api/v1/stats.
type StatsSnapshot struct {
	Time time.Time                `json:"time"`
	Host HostUsage                `json:"host"`
	VMs  map[string]vmstats.Usage `json:"vms"`
}

// statsHub samples running VMs, keeps their recent history and sends each
// round to /events subscribers.
type statsHub struct {
	rec *vmstats.Recorder

	mu     sync.Mutex
	latest StatsSnapshot
	subs   map[chan []byte]struct{}
}

func newStatsHub() *statsHub {
	return &statsHub{
		rec:    vmstats.NewRecorder(vmstats.DefaultHistory),
		latest: StatsSnapshot{VMs: map[string]vmstats.Usage{}},
		subs:   map[chan []byte]struct{}{},
	}
}

func (h *statsHub) subscribe() chan []byte {
	ch := make(chan []byte, 2)
	h.mu.Lock()
	h.subs[ch] = struct{}{}
	h.mu.Unlock()
	return ch
}

func (h *statsHub) unsubscribe(ch chan []byte) {
	h.mu.Lock()
	delete(h.subs, ch)
	h.mu.Unlock()
}

// snapshot returns the latest round.
func (h *statsHub) snapshot() StatsSnapshot {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.latest
}

// sample takes one round over vms, whose state must be current.
func (h *statsHub) sample(vms []*vm.VM, host vmstats.Host) StatsSnapshot {
	snap := StatsSnapshot{Time: time.Now(), Host: HostUsage{Host: host}, VMs: map[string]vmstats.Usage{}}
	running := map[string]bool{}
	for _, v := range vms {
		if v.State != vm.StateRunning || v.PID <= 0 {
			continue
		}
		running[v.Name] = true
		snap.Host.RunningVMs++
		snap.Host.CommittedMB += v.MemoryMB
		s, err := vmstats.Read(v.PID)
		if err != nil {
			continue
		}
		snap.Host.VMsRSSBytes += s.RSSBytes
		if u, ok := h.rec.Observe(v.Name, s, v.CPUs, v.MemoryMB); ok {
			snap.VMs[v.Name] = u
			snap.Host.VCPUsBusy += u.VCPUsBusy
		}
	}
	h.rec.Keep(running)

	data, err := json.Marshal(snap)
	h.mu.Lock()
	h.latest = snap
	if err == nil {
		for ch := range h.subs {
			select {
			case ch <- data:
			default: // a slow stream misses a round; the next replaces it
			}
		}
	}
	h.mu.Unlock()
	return snap
}

// runStats samples every statsInterval until the process exits.
func (s *Server) runStats() {
	ticker := time.NewTicker(statsInterval)
	defer ticker.Stop()
	for {
		s.sampleStats()
		s.guests.reap(time.Now())
		<-ticker.C
	}
}

func (s *Server) sampleStats() {
	vms, err := vm.List(s.cfg.GetPaths().VMs)
	if err != nil {
		log.Printf("stats: listing VMs: %v", err)
		return
	}
	for _, v := range vms {
		hypervisor.UpdateVMState(v)
	}
	host, err := vmstats.ReadHost()
	if err != nil {
		log.Printf("stats: %v", err)
	}
	s.stats.sample(vms, host)
}

// GET /api/v1/stats: the latest round for every running VM and the host.
func (s *Server) handleAPIStats(w http.ResponseWriter, r *http.Request) {
	jsonResponse(w, s.stats.snapshot())
}

// GET /api/v1/vms/{name}/stats: a VM's last 15 minutes.
func (s *Server) handleAPIVMStats(w http.ResponseWriter, r *http.Request) {
	name := chi.URLParam(r, "name")
	if err := validate.VMName(name); err != nil {
		jsonError(w, err.Error(), http.StatusBadRequest)
		return
	}
	if _, err := vm.Load(s.cfg.GetPaths().VMs, name); err != nil {
		jsonError(w, "VM not found", http.StatusNotFound)
		return
	}
	jsonResponse(w, map[string]interface{}{
		"name":             name,
		"interval_seconds": int(statsInterval / time.Second),
		"history":          s.stats.rec.History(name),
	})
}

// GET /api/v1/vms/{name}/guest-stats: the guest's own memory, load and
// disk, read over SSH.
func (s *Server) handleAPIVMGuestStats(w http.ResponseWriter, r *http.Request) {
	name := chi.URLParam(r, "name")
	if err := validate.VMName(name); err != nil {
		jsonError(w, err.Error(), http.StatusBadRequest)
		return
	}
	v, err := vm.Load(s.cfg.GetPaths().VMs, name)
	if err != nil {
		jsonError(w, "VM not found", http.StatusNotFound)
		return
	}
	hypervisor.UpdateVMState(v)
	if v.State != vm.StateRunning || v.IPAddress == "" {
		jsonError(w, "VM is not running", http.StatusConflict)
		return
	}
	g, err := s.guests.get(r.Context(), v)
	if err != nil {
		jsonError(w, err.Error(), http.StatusBadGateway)
		return
	}
	jsonResponse(w, g)
}

// guestPool keeps one SSH connection per VM whose guest stats are being
// watched, so the VM page's poll doesn't handshake every time.
type guestPool struct {
	auth func() ([]ssh.AuthMethod, error)

	mu    sync.Mutex
	conns map[string]*guestConn
}

type guestConn struct {
	mu       sync.Mutex
	ip       string
	client   *ssh.Client
	used     time.Time
	last     vmstats.Guest
	lastTime time.Time
}

func newGuestPool(auth func() ([]ssh.AuthMethod, error)) *guestPool {
	return &guestPool{auth: auth, conns: map[string]*guestConn{}}
}

func (p *guestPool) conn(name string) *guestConn {
	p.mu.Lock()
	defer p.mu.Unlock()
	c, ok := p.conns[name]
	if !ok {
		c = &guestConn{}
		p.conns[name] = c
	}
	return c
}

// get returns a fresh enough reading of v's guest, dialing if needed. A
// stale connection (the VM restarted) is redialed once.
func (p *guestPool) get(ctx context.Context, v *vm.VM) (vmstats.Guest, error) {
	c := p.conn(v.Name)
	c.mu.Lock()
	defer c.mu.Unlock()
	// reap may have dropped c between conn and Lock; put it back so its
	// connection is still closed when idle.
	p.mu.Lock()
	if _, ok := p.conns[v.Name]; !ok {
		p.conns[v.Name] = c
	}
	p.mu.Unlock()
	now := time.Now()
	c.used = now
	if c.ip == v.IPAddress && now.Sub(c.lastTime) < guestStatsMaxAge {
		return c.last, nil
	}
	if c.client != nil && c.ip != v.IPAddress {
		_ = c.client.Close()
		c.client = nil
	}

	ctx, cancel := context.WithTimeout(ctx, guestTimeout)
	defer cancel()
	for attempt := range 2 {
		if c.client == nil {
			auth, err := p.auth()
			if err != nil {
				return vmstats.Guest{}, err
			}
			client, err := vmstats.DialGuest(v.IPAddress, auth)
			if err != nil {
				return vmstats.Guest{}, errors.New("can't reach the guest over SSH: " + err.Error())
			}
			c.client, c.ip = client, v.IPAddress
		}
		g, err := vmstats.ReadGuest(ctx, c.client)
		if err == nil {
			c.last, c.lastTime = g, time.Now()
			return g, nil
		}
		_ = c.client.Close()
		c.client = nil
		if ctx.Err() != nil || attempt == 1 {
			return vmstats.Guest{}, err
		}
	}
	return vmstats.Guest{}, errors.New("unreachable")
}

// reap closes connections nobody has used for guestIdle.
func (p *guestPool) reap(now time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for name, c := range p.conns {
		if !c.mu.TryLock() {
			continue // in use
		}
		if now.Sub(c.used) >= guestIdle {
			if c.client != nil {
				_ = c.client.Close()
			}
			delete(p.conns, name)
		}
		c.mu.Unlock()
	}
}
