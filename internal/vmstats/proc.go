// Package vmstats measures how busy running VMs are. CPU and host memory
// come from the hypervisor process in /proc, so they work for every VM
// without touching the guest; the guest's own memory view is read over SSH
// (guest.go). The CLI's `vmm stats` and vmm-web's resource graphs both use it.
package vmstats

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/raesene/baremetalvmm/internal/vm"
)

// clockTicks is USER_HZ, the unit of the CPU times in /proc/<pid>/stat. The
// kernel fixes it at 100 for userspace on every architecture vmm runs on.
const clockTicks = 100

// procRoot is where /proc is mounted; tests point it at fixtures.
var procRoot = "/proc"

// Sample is one reading of a VM's hypervisor process.
type Sample struct {
	Time time.Time
	PID  int
	// CPUTicks is the user+system time of the vCPU threads, in clock ticks.
	// Time a vCPU thread spends running the guest counts as user time.
	CPUTicks uint64
	// RSSBytes is the process's resident memory: the guest RAM the host has
	// had to back so far, plus the hypervisor's own small overhead. It never
	// shrinks when the guest frees memory, since nothing tells the host.
	RSSBytes uint64
}

// Read samples a hypervisor process.
func Read(pid int) (Sample, error) {
	return readSample(procRoot, pid, time.Now())
}

func readSample(root string, pid int, now time.Time) (Sample, error) {
	if pid <= 0 {
		return Sample{}, errors.New("no process")
	}
	dir := filepath.Join(root, strconv.Itoa(pid))
	rss, err := readRSS(filepath.Join(dir, "status"))
	if err != nil {
		return Sample{}, err
	}
	ticks, err := vcpuTicks(dir)
	if err != nil {
		return Sample{}, err
	}
	return Sample{Time: now, PID: pid, CPUTicks: ticks, RSSBytes: rss}, nil
}

// isVCPUThread reports whether a thread name is a vCPU: Firecracker names
// them "fc_vcpu 0", "fc_vcpu 1"..., Cloud Hypervisor "vcpu0", "vcpu1"...
func isVCPUThread(comm string) bool {
	return strings.HasPrefix(comm, "fc_vcpu") || strings.HasPrefix(comm, "vcpu")
}

// vcpuTicks adds up the CPU time of a process's vCPU threads. Only those
// count, so the API and device threads don't inflate the guest's load. If no
// thread has a vCPU name (an unknown hypervisor version), the whole process
// is counted instead.
func vcpuTicks(dir string) (uint64, error) {
	tasks, err := os.ReadDir(filepath.Join(dir, "task"))
	if err != nil {
		return 0, fmt.Errorf("reading threads: %w", err)
	}
	var total uint64
	found := false
	for _, t := range tasks {
		tdir := filepath.Join(dir, "task", t.Name())
		comm, err := os.ReadFile(filepath.Join(tdir, "comm"))
		if err != nil || !isVCPUThread(strings.TrimSpace(string(comm))) {
			continue
		}
		stat, err := os.ReadFile(filepath.Join(tdir, "stat"))
		if err != nil {
			continue // thread exited between listing and reading
		}
		ticks, err := statTicks(stat)
		if err != nil {
			return 0, err
		}
		total += ticks
		found = true
	}
	if found {
		return total, nil
	}
	stat, err := os.ReadFile(filepath.Join(dir, "stat"))
	if err != nil {
		return 0, fmt.Errorf("reading process stat: %w", err)
	}
	return statTicks(stat)
}

// statTicks returns utime+stime from a /proc stat line. The command name in
// parentheses can hold spaces and parentheses, so fields are counted from
// the last ')'.
func statTicks(stat []byte) (uint64, error) {
	end := bytes.LastIndexByte(stat, ')')
	if end < 0 {
		return 0, errors.New("malformed stat line")
	}
	// Fields after the name start at field 3 (state); utime and stime are
	// fields 14 and 15.
	fields := strings.Fields(string(stat[end+1:]))
	if len(fields) < 13 {
		return 0, errors.New("short stat line")
	}
	utime, err := strconv.ParseUint(fields[11], 10, 64)
	if err != nil {
		return 0, fmt.Errorf("bad utime: %w", err)
	}
	stime, err := strconv.ParseUint(fields[12], 10, 64)
	if err != nil {
		return 0, fmt.Errorf("bad stime: %w", err)
	}
	return utime + stime, nil
}

// readRSS returns VmRSS from /proc/<pid>/status in bytes.
func readRSS(path string) (uint64, error) {
	kb, err := readKBField(path, "VmRSS")
	if err != nil {
		return 0, err
	}
	return kb * 1024, nil
}

// readKBField reads one "Name:   1234 kB" line from a /proc file.
func readKBField(path, name string) (uint64, error) {
	fields, err := readKBFields(path)
	if err != nil {
		return 0, err
	}
	v, ok := fields[name]
	if !ok {
		return 0, fmt.Errorf("%s not found in %s", name, path)
	}
	return v, nil
}

// readKBFields parses a /proc file of "Name:   1234 kB" lines (status,
// meminfo) into kB values. Lines without a number are skipped.
func readKBFields(path string) (map[string]uint64, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return parseKBFields(string(data)), nil
}

func parseKBFields(text string) map[string]uint64 {
	out := map[string]uint64{}
	sc := bufio.NewScanner(strings.NewReader(text))
	for sc.Scan() {
		name, rest, ok := strings.Cut(sc.Text(), ":")
		if !ok {
			continue
		}
		f := strings.Fields(rest)
		if len(f) == 0 {
			continue
		}
		if v, err := strconv.ParseUint(f[0], 10, 64); err == nil {
			out[strings.TrimSpace(name)] = v
		}
	}
	return out
}

// Usage is a VM's resource use over one sampling interval.
type Usage struct {
	Time time.Time `json:"time"`
	// CPUPercent is how busy the VM's vCPUs were, 0-100: 100 means every
	// vCPU was busy the whole interval.
	CPUPercent float64 `json:"cpu_percent"`
	// VCPUsBusy is the same in vCPUs: 1.5 means one and a half vCPUs' worth.
	VCPUsBusy float64 `json:"vcpus_busy"`
	VCPUs     int     `json:"vcpus"`
	// RSSBytes is the host memory backing the VM (see Sample.RSSBytes).
	RSSBytes uint64 `json:"rss_bytes"`
	MemoryMB int    `json:"memory_mb"`
	// MemPercent is RSSBytes as a share of the VM's configured memory, 0-100.
	MemPercent float64 `json:"mem_percent"`
}

// Compute turns two samples of the same process into usage. It reports
// false when they can't be compared: a different process (the VM
// restarted), no time between them, or a counter that went backwards.
func Compute(prev, cur Sample, vcpus, memoryMB int) (Usage, bool) {
	elapsed := cur.Time.Sub(prev.Time).Seconds()
	if prev.PID != cur.PID || elapsed <= 0 || cur.CPUTicks < prev.CPUTicks {
		return Usage{}, false
	}
	busy := float64(cur.CPUTicks-prev.CPUTicks) / clockTicks / elapsed
	u := Usage{
		Time:      cur.Time,
		VCPUsBusy: round(busy, 2),
		VCPUs:     vcpus,
		RSSBytes:  cur.RSSBytes,
		MemoryMB:  memoryMB,
	}
	if vcpus > 0 {
		// Sampling jitter can put a fully busy VM a hair over 100%.
		u.CPUPercent = round(math.Min(100, busy/float64(vcpus)*100), 1)
	}
	if memoryMB > 0 {
		u.MemPercent = round(math.Min(100, float64(cur.RSSBytes)/float64(memoryMB<<20)*100), 1)
	}
	return u, true
}

func round(v float64, places int) float64 {
	p := math.Pow(10, float64(places))
	return math.Round(v*p) / p
}

// Measure samples every running VM in vms twice, interval apart, and
// returns their usage by name. VMs must have their state refreshed
// (hypervisor.UpdateVMState) so PID is the live process. VMs that stop
// during the interval are left out.
func Measure(vms []*vm.VM, interval time.Duration) map[string]Usage {
	first := map[string]Sample{}
	for _, v := range vms {
		if v.State != vm.StateRunning {
			continue
		}
		if s, err := Read(v.PID); err == nil {
			first[v.Name] = s
		}
	}
	out := map[string]Usage{}
	if len(first) == 0 {
		return out
	}
	time.Sleep(interval)
	for _, v := range vms {
		prev, ok := first[v.Name]
		if !ok {
			continue
		}
		cur, err := Read(v.PID)
		if err != nil {
			continue
		}
		if u, ok := Compute(prev, cur, v.CPUs, v.MemoryMB); ok {
			out[v.Name] = u
		}
	}
	return out
}
