package vmstats

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

// fakeProc writes a /proc/<pid> tree with the given threads, each a name and
// utime/stime pair.
func fakeProc(t *testing.T, pid int, rssKB int, threads map[string][2]int) string {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, strconv.Itoa(pid))
	write := func(path, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(dir, "status"), "Name:\tfirecracker\nVmPeak:\t 999 kB\nVmRSS:\t "+strconv.Itoa(rssKB)+" kB\nThreads:\t5\n")
	var allU, allS int
	tid := pid
	for name, ts := range threads {
		allU += ts[0]
		allS += ts[1]
		tdir := filepath.Join(dir, "task", strconv.Itoa(tid))
		write(filepath.Join(tdir, "comm"), name+"\n")
		write(filepath.Join(tdir, "stat"), statLine(tid, name, ts[0], ts[1]))
		tid++
	}
	write(filepath.Join(dir, "stat"), statLine(pid, "firecracker", allU, allS))
	return root
}

func statLine(pid int, comm string, utime, stime int) string {
	// pid (comm) state ppid pgrp session tty tpgid flags minflt cminflt majflt cmajflt utime stime ...
	return strconv.Itoa(pid) + " (" + comm + ") S 1 1 1 0 -1 4194560 100 0 0 0 " +
		strconv.Itoa(utime) + " " + strconv.Itoa(stime) + " 0 0 20 0 5 0 123 456 789\n"
}

func TestReadSampleCountsOnlyVCPUThreads(t *testing.T) {
	root := fakeProc(t, 4242, 524288, map[string][2]int{
		"firecracker": {500, 500}, // main thread: API and devices
		"fc_api":      {10, 10},
		"fc_vcpu 0":   {300, 20},
		"fc_vcpu 1":   {100, 30},
	})
	s, err := readSample(root, 4242, time.Unix(100, 0))
	if err != nil {
		t.Fatal(err)
	}
	if s.CPUTicks != 450 {
		t.Errorf("CPUTicks = %d, want 450 (vCPU threads only)", s.CPUTicks)
	}
	if s.RSSBytes != 524288*1024 {
		t.Errorf("RSSBytes = %d, want %d", s.RSSBytes, 524288*1024)
	}
}

func TestReadSampleCloudHypervisorAndFallback(t *testing.T) {
	root := fakeProc(t, 77, 1024, map[string][2]int{"cloud-hyperviso": {5, 5}, "vcpu0": {40, 2}, "vcpu1": {8, 0}})
	if s, err := readSample(root, 77, time.Now()); err != nil || s.CPUTicks != 50 {
		t.Errorf("cloud-hypervisor: got %d, %v; want 50", s.CPUTicks, err)
	}
	// No vCPU-named threads: count the whole process rather than report 0.
	root = fakeProc(t, 78, 1024, map[string][2]int{"main": {30, 3}, "worker": {7, 0}})
	if s, err := readSample(root, 78, time.Now()); err != nil || s.CPUTicks != 40 {
		t.Errorf("fallback: got %d, %v; want 40", s.CPUTicks, err)
	}
	if _, err := readSample(root, 99, time.Now()); err == nil {
		t.Error("missing process: no error")
	}
}

func TestStatTicksNameWithParens(t *testing.T) {
	got, err := statTicks([]byte(statLine(1, "a) (b c", 7, 3)))
	if err != nil || got != 10 {
		t.Errorf("got %d, %v; want 10", got, err)
	}
}

func TestCompute(t *testing.T) {
	t0 := time.Unix(1000, 0)
	prev := Sample{Time: t0, PID: 5, CPUTicks: 1000, RSSBytes: 0}
	// 300 ticks over 5s is 0.6 vCPUs busy; of 4 vCPUs that's 15%.
	cur := Sample{Time: t0.Add(5 * time.Second), PID: 5, CPUTicks: 1300, RSSBytes: 512 << 20}
	u, ok := Compute(prev, cur, 4, 2048)
	if !ok {
		t.Fatal("not comparable")
	}
	if u.VCPUsBusy != 0.6 || u.CPUPercent != 15 || u.MemPercent != 25 || u.VCPUs != 4 || u.MemoryMB != 2048 {
		t.Errorf("got %+v", u)
	}

	// Jitter over 100% is capped.
	cur.CPUTicks = prev.CPUTicks + 2100
	if u, _ := Compute(prev, cur, 4, 2048); u.CPUPercent != 100 {
		t.Errorf("CPUPercent = %v, want capped at 100", u.CPUPercent)
	}

	for name, c := range map[string]Sample{
		"restarted":       {Time: cur.Time, PID: 6, CPUTicks: 1},
		"same time":       {Time: t0, PID: 5, CPUTicks: 2000},
		"counter fell":    {Time: cur.Time, PID: 5, CPUTicks: 10},
		"clock went back": {Time: t0.Add(-time.Second), PID: 5, CPUTicks: 2000},
	} {
		if _, ok := Compute(prev, c, 4, 2048); ok {
			t.Errorf("%s: compared", name)
		}
	}
}

func TestRecorder(t *testing.T) {
	r := NewRecorder(3)
	t0 := time.Unix(0, 0)
	at := func(i int, pid int, ticks uint64) Sample {
		return Sample{Time: t0.Add(time.Duration(i) * 5 * time.Second), PID: pid, CPUTicks: ticks}
	}
	if _, ok := r.Observe("a", at(0, 1, 0), 1, 512); ok {
		t.Error("first sample produced usage")
	}
	for i := 1; i <= 5; i++ {
		if _, ok := r.Observe("a", at(i, 1, uint64(i*250)), 1, 512); !ok {
			t.Fatalf("sample %d not recorded", i)
		}
	}
	h := r.History("a")
	if len(h) != 3 || !h[2].Time.Equal(at(5, 1, 0).Time) {
		t.Fatalf("history = %+v, want the last 3", h)
	}
	if h[0].CPUPercent != 50 {
		t.Errorf("CPUPercent = %v, want 50", h[0].CPUPercent)
	}

	// A restart rebaselines without inventing a point.
	if _, ok := r.Observe("a", at(6, 2, 10), 1, 512); ok {
		t.Error("restart produced usage")
	}
	if len(r.History("a")) != 3 {
		t.Error("restart dropped history")
	}

	r.Keep(map[string]bool{"b": true})
	if _, ok := r.Latest("a"); ok || len(r.History("a")) != 0 {
		t.Error("stopped VM kept")
	}
}

func TestParseGuest(t *testing.T) {
	out := `MemTotal:        2014460 kB
MemFree:         1500000 kB
MemAvailable:    1800000 kB
Buffers:           20000 kB
Cached:           250000 kB
HugePages_Total:       0
0.52 0.31 0.10 2/131 1234
---df---
/dev/root          5144756   130212   4733160   3% /
`
	g, err := ParseGuest(out)
	if err != nil {
		t.Fatal(err)
	}
	want := Guest{
		MemTotalBytes:     2014460 * 1024,
		MemUsedBytes:      (2014460 - 1800000) * 1024,
		MemCacheBytes:     300000 * 1024,
		MemFreeBytes:      1500000 * 1024,
		MemAvailableBytes: 1800000 * 1024,
		Load1:             0.52, Load5: 0.31, Load15: 0.10,
		DiskTotalBytes: 5144756 * 1024,
		DiskUsedBytes:  130212 * 1024,
	}
	if g != want {
		t.Errorf("got  %+v\nwant %+v", g, want)
	}
	if g.MemUsedBytes+g.MemCacheBytes+g.MemFreeBytes != g.MemTotalBytes {
		t.Error("used + cache + free != total")
	}

	// No df: memory still parses.
	g, err = ParseGuest("MemTotal: 1000 kB\nMemFree: 400 kB\nMemAvailable: 600 kB\n0.00 0.00 0.00 1/1 1\n---df---\n")
	if err != nil || g.DiskTotalBytes != 0 || g.MemUsedBytes != 400*1024 {
		t.Errorf("no df: %+v, %v", g, err)
	}

	if _, err := ParseGuest("sh: cat: not found"); err == nil {
		t.Error("garbage parsed")
	}
}
