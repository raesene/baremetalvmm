package main

import (
	"errors"
	"fmt"

	"github.com/raesene/baremetalvmm/internal/hypervisor"
	"github.com/raesene/baremetalvmm/internal/lifecycle"
	"github.com/raesene/baremetalvmm/internal/vm"
	"github.com/spf13/cobra"
)

func autostartCmd() *cobra.Command {
	return &cobra.Command{
		Use:    "autostart",
		Short:  "Start all VMs marked for auto-start (used by systemd)",
		Hidden: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			paths := cfg.GetPaths()

			vms, err := vm.List(paths.VMs)
			if err != nil {
				return fmt.Errorf("failed to list VMs: %w", err)
			}

			started := 0
			for _, v := range vms {
				// Skip VMs not marked for autostart
				if !v.AutoStart {
					continue
				}

				// Update actual state
				hypervisor.UpdateVMState(v)
				if v.State == vm.StateRunning {
					fmt.Printf("VM '%s' is already running\n", v.Name)
					continue
				}

				fmt.Printf("Auto-starting VM '%s'...\n", v.Name)

				err := lifecycle.Start(cfg, v, lifecycle.Options{
					BestEffort: true,
					Warn:       func(msg string) { fmt.Printf("  Warning: %s\n", msg) },
				})
				if errors.Is(err, lifecycle.ErrVMRunning) {
					continue // started by someone else just now
				}
				if err != nil {
					fmt.Printf("  Error: %v\n", err)
					continue
				}

				fmt.Printf("  Started (IP: %s, PID: %d)\n", v.IPAddress, v.PID)
				started++
			}

			fmt.Printf("Auto-started %d VMs\n", started)
			return nil
		},
	}
}

func autostopCmd() *cobra.Command {
	return &cobra.Command{
		Use:    "autostop",
		Short:  "Stop all running VMs (used by systemd)",
		Hidden: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			paths := cfg.GetPaths()

			vms, err := vm.List(paths.VMs)
			if err != nil {
				return fmt.Errorf("failed to list VMs: %w", err)
			}

			var running []*vm.VM
			for _, v := range vms {
				hypervisor.UpdateVMState(v)
				if v.State == vm.StateRunning {
					running = append(running, v)
				}
			}

			stopped := 0
			for _, err := range lifecycle.StopAll(cfg, running, cliOptions("")) {
				if err != nil {
					fmt.Printf("Warning: %v\n", err)
					continue
				}
				stopped++
			}

			fmt.Printf("Stopped %d VMs\n", stopped)
			return nil
		},
	}
}
