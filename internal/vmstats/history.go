package vmstats

import "sync"

// DefaultHistory is 15 minutes of samples taken every 5 seconds.
const DefaultHistory = 180

// Recorder keeps recent usage per VM, computed from successive samples. It
// is safe for concurrent use.
type Recorder struct {
	mu   sync.Mutex
	size int
	vms  map[string]*series
}

type series struct {
	last   Sample
	points []Usage // oldest first, at most size
}

// NewRecorder returns a recorder keeping up to size points per VM.
func NewRecorder(size int) *Recorder {
	return &Recorder{size: size, vms: map[string]*series{}}
}

// Observe adds a sample of a VM's process and returns the usage since the
// previous one, if there was a comparable one. A new process (the VM
// restarted) starts a fresh baseline but keeps the history.
func (r *Recorder) Observe(name string, s Sample, vcpus, memoryMB int) (Usage, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	ser, ok := r.vms[name]
	if !ok {
		r.vms[name] = &series{last: s}
		return Usage{}, false
	}
	u, ok := Compute(ser.last, s, vcpus, memoryMB)
	ser.last = s
	if !ok {
		return Usage{}, false
	}
	ser.points = append(ser.points, u)
	if over := len(ser.points) - r.size; over > 0 {
		ser.points = append([]Usage(nil), ser.points[over:]...)
	}
	return u, true
}

// Keep drops every VM not in running, so a stopped or deleted VM's history
// goes and a VM started again begins a new graph.
func (r *Recorder) Keep(running map[string]bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for name := range r.vms {
		if !running[name] {
			delete(r.vms, name)
		}
	}
}

// History returns a VM's recent usage, oldest first.
func (r *Recorder) History(name string) []Usage {
	r.mu.Lock()
	defer r.mu.Unlock()
	ser, ok := r.vms[name]
	if !ok {
		return []Usage{}
	}
	return append([]Usage{}, ser.points...)
}

// Latest returns a VM's most recent usage.
func (r *Recorder) Latest(name string) (Usage, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	ser, ok := r.vms[name]
	if !ok || len(ser.points) == 0 {
		return Usage{}, false
	}
	return ser.points[len(ser.points)-1], true
}
