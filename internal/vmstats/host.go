package vmstats

import (
	"fmt"
	"path/filepath"
	"runtime"
)

// Host is this machine's capacity, the scale VM usage is shown against.
type Host struct {
	Cores             int    `json:"cores"`
	MemTotalBytes     uint64 `json:"mem_total_bytes"`
	MemAvailableBytes uint64 `json:"mem_available_bytes"`
}

// ReadHost reads the host's CPU count and memory.
func ReadHost() (Host, error) {
	fields, err := readKBFields(filepath.Join(procRoot, "meminfo"))
	if err != nil {
		return Host{}, fmt.Errorf("reading host memory: %w", err)
	}
	return Host{
		Cores:             runtime.NumCPU(),
		MemTotalBytes:     fields["MemTotal"] * 1024,
		MemAvailableBytes: fields["MemAvailable"] * 1024,
	}, nil
}
