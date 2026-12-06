package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"text/tabwriter"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/raesene/baremetalvmm/internal/hypervisor"
	"github.com/raesene/baremetalvmm/internal/sshkey"
	"github.com/raesene/baremetalvmm/internal/validate"
	"github.com/raesene/baremetalvmm/internal/vm"
	"github.com/raesene/baremetalvmm/internal/vmstats"
	"github.com/spf13/cobra"
)

// vmStatsJSON is one VM in `vmm stats --json`.
type vmStatsJSON struct {
	Name       string         `json:"name"`
	State      vm.State       `json:"state"`
	Usage      *vmstats.Usage `json:"usage,omitempty"`
	Guest      *vmstats.Guest `json:"guest,omitempty"`
	GuestError string         `json:"guest_error,omitempty"`
}

type statsJSON struct {
	Host vmstats.Host  `json:"host"`
	VMs  []vmStatsJSON `json:"vms"`
}

func statsCmd() *cobra.Command {
	var jsonOutput, guest bool
	var interval time.Duration

	cmd := &cobra.Command{
		Use:   "stats [name]",
		Short: "Show CPU and memory use of running microVMs",
		Long: `Show how busy running microVMs are.

CPU is how much of each VM's vCPUs it used over the sampling interval, read
from the hypervisor's vCPU threads. HOST MEM is the host RAM backing the VM:
it grows as the guest touches memory and doesn't shrink when the guest frees
it, so a VM that has been busy shows most of its memory here.

--guest adds the guest's own view over SSH (memory used as free shows it,
load average and root disk use). It uses the vmm-managed key, so it needs
root.`,
		Example: `  vmm stats
  vmm stats myvm --guest
  vmm stats --json`,
		Args:              cobra.MaximumNArgs(1),
		ValidArgsFunction: completeVMNames,
		RunE: func(cmd *cobra.Command, args []string) error {
			if interval < 100*time.Millisecond || interval > time.Minute {
				return errors.New("--interval must be between 100ms and 1m")
			}
			paths := cfg.GetPaths()

			var vms []*vm.VM
			if len(args) == 1 {
				if err := validate.VMName(args[0]); err != nil {
					return err
				}
				v, err := vm.Load(paths.VMs, args[0])
				if err != nil {
					return fmt.Errorf("VM '%s' not found", args[0])
				}
				hypervisor.UpdateVMState(v)
				if v.State != vm.StateRunning {
					return fmt.Errorf("VM '%s' is %s", v.Name, v.State)
				}
				vms = []*vm.VM{v}
			} else {
				all, err := vm.List(paths.VMs)
				if err != nil {
					return fmt.Errorf("failed to list VMs: %w", err)
				}
				for _, v := range all {
					hypervisor.UpdateVMState(v)
					if v.State == vm.StateRunning {
						vms = append(vms, v)
					}
				}
			}

			host, err := vmstats.ReadHost()
			if err != nil {
				return err
			}

			// The guest view runs alongside the CPU sampling interval.
			var guests map[string]guestResult
			var wg sync.WaitGroup
			if guest {
				wg.Add(1)
				go func() {
					defer wg.Done()
					guests = readGuests(vms, sshkey.PrivateKeyPath(paths.SSH))
				}()
			}
			usage := vmstats.Measure(vms, interval)
			wg.Wait()

			out := statsJSON{Host: host, VMs: []vmStatsJSON{}}
			for _, v := range vms {
				row := vmStatsJSON{Name: v.Name, State: v.State}
				if u, ok := usage[v.Name]; ok {
					row.Usage = &u
				}
				if g, ok := guests[v.Name]; ok {
					if g.err != nil {
						row.GuestError = g.err.Error()
					} else {
						row.Guest = &g.guest
					}
				}
				out.VMs = append(out.VMs, row)
			}

			if jsonOutput {
				return writeJSON(os.Stdout, out)
			}
			if len(out.VMs) == 0 {
				fmt.Println("No running VMs.")
				return nil
			}
			printStats(out, guest)
			return nil
		},
	}

	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Output as JSON")
	cmd.Flags().BoolVar(&guest, "guest", false, "Also read memory, load and disk use from inside each guest over SSH")
	cmd.Flags().DurationVar(&interval, "interval", time.Second, "How long to measure CPU use over")
	return cmd
}

func printStats(out statsJSON, guest bool) {
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	header := "NAME\tCPU\tVCPUS BUSY\tHOST MEM"
	if guest {
		header += "\tGUEST MEM\tLOAD\tDISK"
	}
	fmt.Fprintln(w, header)
	for _, r := range out.VMs {
		line := r.Name + "\t-\t-\t-"
		if u := r.Usage; u != nil {
			line = fmt.Sprintf("%s\t%.1f%%\t%.2f/%d\t%s / %d MB", r.Name, u.CPUPercent, u.VCPUsBusy, u.VCPUs, mb(u.RSSBytes), u.MemoryMB)
		}
		if guest {
			switch g := r.Guest; {
			case g != nil:
				disk := "-"
				if g.DiskTotalBytes > 0 {
					disk = fmt.Sprintf("%s / %s", mb(g.DiskUsedBytes), mb(g.DiskTotalBytes))
				}
				line += fmt.Sprintf("\t%s / %s\t%.2f %.2f %.2f\t%s", mb(g.MemUsedBytes), mb(g.MemTotalBytes), g.Load1, g.Load5, g.Load15, disk)
			default:
				line += "\t(unavailable)\t-\t-"
			}
		}
		fmt.Fprintln(w, line)
	}
	w.Flush()
	fmt.Printf("\nHost: %d cores, %s of %s memory free\n", out.Host.Cores, mb(out.Host.MemAvailableBytes), mb(out.Host.MemTotalBytes))
	for _, r := range out.VMs {
		if r.GuestError != "" {
			fmt.Fprintf(os.Stderr, "%s: guest view unavailable: %s\n", r.Name, r.GuestError)
		}
	}
}

// mb formats bytes as whole MB, the unit vmm uses for VM sizes.
func mb(b uint64) string {
	return fmt.Sprintf("%d MB", b>>20)
}

type guestResult struct {
	guest vmstats.Guest
	err   error
}

// readGuests reads every VM's guest view in parallel with the managed key.
func readGuests(vms []*vm.VM, keyPath string) map[string]guestResult {
	out := map[string]guestResult{}
	data, err := os.ReadFile(keyPath)
	var signer ssh.Signer
	if err == nil {
		signer, err = ssh.ParsePrivateKey(data)
	}
	if err != nil {
		for _, v := range vms {
			out[v.Name] = guestResult{err: fmt.Errorf("can't read the vmm SSH key (run with sudo): %w", err)}
		}
		return out
	}
	auth := []ssh.AuthMethod{ssh.PublicKeys(signer)}

	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, v := range vms {
		wg.Add(1)
		go func(v *vm.VM) {
			defer wg.Done()
			res := readGuest(v, auth)
			mu.Lock()
			out[v.Name] = res
			mu.Unlock()
		}(v)
	}
	wg.Wait()
	return out
}

func readGuest(v *vm.VM, auth []ssh.AuthMethod) guestResult {
	if v.IPAddress == "" {
		return guestResult{err: errors.New("VM has no IP address")}
	}
	client, err := vmstats.DialGuest(v.IPAddress, auth)
	if err != nil {
		return guestResult{err: err}
	}
	defer func() { _ = client.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	g, err := vmstats.ReadGuest(ctx, client)
	return guestResult{guest: g, err: err}
}
