package vmstats

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
)

// guestCommand prints everything Guest needs in one round trip. df is last
// and separated, so a guest without it still reports memory.
const guestCommand = "cat /proc/meminfo /proc/loadavg; echo ---df---; df -kP / 2>/dev/null | tail -n 1"

// Guest is a VM's own view of its memory, load and root disk, as `free`,
// `uptime` and `df` inside it would show.
type Guest struct {
	Time time.Time `json:"time"`

	MemTotalBytes uint64 `json:"mem_total_bytes"`
	// MemUsedBytes is what `free` calls used: total minus available.
	MemUsedBytes uint64 `json:"mem_used_bytes"`
	// MemCacheBytes is the rest of what isn't free: page cache and other
	// memory the guest can reclaim when it needs to.
	MemCacheBytes     uint64 `json:"mem_cache_bytes"`
	MemFreeBytes      uint64 `json:"mem_free_bytes"`
	MemAvailableBytes uint64 `json:"mem_available_bytes"`

	Load1  float64 `json:"load1"`
	Load5  float64 `json:"load5"`
	Load15 float64 `json:"load15"`

	// Disk figures are zero when the guest has no df.
	DiskTotalBytes uint64 `json:"disk_total_bytes"`
	DiskUsedBytes  uint64 `json:"disk_used_bytes"`
}

// ParseGuest parses guestCommand's output.
func ParseGuest(out string) (Guest, error) {
	procPart, dfPart, _ := strings.Cut(out, "---df---")

	mem := parseKBFields(procPart)
	total, ok := mem["MemTotal"]
	if !ok || total == 0 {
		return Guest{}, errors.New("no MemTotal in guest /proc/meminfo")
	}
	avail, ok := mem["MemAvailable"]
	if !ok {
		// Kernels before 3.14 lack MemAvailable; estimate it as free does.
		avail = mem["MemFree"] + mem["Buffers"] + mem["Cached"] + mem["SReclaimable"]
	}
	avail = min(avail, total)
	free := min(mem["MemFree"], avail)
	g := Guest{
		MemTotalBytes:     total * 1024,
		MemUsedBytes:      (total - avail) * 1024,
		MemCacheBytes:     (avail - free) * 1024,
		MemFreeBytes:      free * 1024,
		MemAvailableBytes: avail * 1024,
	}

	// /proc/loadavg is the one line of the proc part without a colon:
	// "0.12 0.08 0.01 1/123 456".
	for _, line := range strings.Split(procPart, "\n") {
		if strings.Contains(line, ":") {
			continue
		}
		f := strings.Fields(line)
		if len(f) < 3 {
			continue
		}
		l1, err1 := strconv.ParseFloat(f[0], 64)
		l5, err5 := strconv.ParseFloat(f[1], 64)
		l15, err15 := strconv.ParseFloat(f[2], 64)
		if err1 == nil && err5 == nil && err15 == nil {
			g.Load1, g.Load5, g.Load15 = l1, l5, l15
			break
		}
	}

	// df -kP: "Filesystem 1024-blocks Used Available Capacity Mounted-on"
	if f := strings.Fields(strings.TrimSpace(dfPart)); len(f) >= 4 {
		blocks, err1 := strconv.ParseUint(f[1], 10, 64)
		used, err2 := strconv.ParseUint(f[2], 10, 64)
		if err1 == nil && err2 == nil {
			g.DiskTotalBytes = blocks * 1024
			g.DiskUsedBytes = used * 1024
		}
	}
	return g, nil
}

// DialGuest connects to a VM's SSH server as root.
func DialGuest(ip string, auth []ssh.AuthMethod) (*ssh.Client, error) {
	cfg := &ssh.ClientConfig{
		User: "root",
		Auth: auth,
		// VM host keys change whenever a VM is recreated on a reused IP, and
		// the guest network is a private bridge on this host.
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
		Timeout:         5 * time.Second,
	}
	return ssh.Dial("tcp", net.JoinHostPort(ip, "22"), cfg)
}

// ReadGuest runs guestCommand over an SSH connection. A guest that doesn't
// answer within the context's deadline has its connection closed, so the
// caller should dial again afterwards.
func ReadGuest(ctx context.Context, client *ssh.Client) (Guest, error) {
	session, err := client.NewSession()
	if err != nil {
		return Guest{}, fmt.Errorf("ssh session: %w", err)
	}
	defer func() { _ = session.Close() }()

	type result struct {
		out []byte
		err error
	}
	done := make(chan result, 1)
	go func() {
		out, err := session.Output(guestCommand)
		done <- result{out, err}
	}()
	select {
	case <-ctx.Done():
		_ = client.Close()
		return Guest{}, fmt.Errorf("guest did not answer: %w", ctx.Err())
	case res := <-done:
		if res.err != nil {
			return Guest{}, fmt.Errorf("reading guest stats: %w", res.err)
		}
		g, err := ParseGuest(string(res.out))
		if err != nil {
			return Guest{}, err
		}
		g.Time = time.Now()
		return g, nil
	}
}
