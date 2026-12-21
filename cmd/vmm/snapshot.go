package main

import (
	"context"
	"fmt"
	"os"
	"text/tabwriter"

	"github.com/raesene/baremetalvmm/internal/hypervisor"
	"github.com/raesene/baremetalvmm/internal/lifecycle"
	"github.com/raesene/baremetalvmm/internal/snapshot"
	"github.com/raesene/baremetalvmm/internal/validate"
	"github.com/raesene/baremetalvmm/internal/vm"
	"github.com/spf13/cobra"
)

func snapshotCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "snapshot",
		Short:   "Manage point-in-time VM snapshots",
		Long:    "Create, list, restore, and delete full snapshots (memory + disk) of microVMs.",
		Aliases: []string{"snap"},
	}

	cmd.AddCommand(
		snapshotCreateCmd(),
		snapshotListCmd(),
		snapshotRestoreCmd(),
		snapshotShowCmd(),
		snapshotDeleteCmd(),
	)

	return cmd
}

func snapshotCreateCmd() *cobra.Command {
	var stop bool

	cmd := &cobra.Command{
		Use:               "create <vm> <snapshot-name>",
		Short:             "Create a snapshot of a running VM",
		Args:              cobra.ExactArgs(2),
		ValidArgsFunction: completeVMNames,
		RunE: func(cmd *cobra.Command, args []string) error {
			vmName, snapName := args[0], args[1]
			if err := validate.VMName(vmName); err != nil {
				return err
			}
			if err := validate.SnapshotName(snapName); err != nil {
				return err
			}
			paths := cfg.GetPaths()

			v, err := vm.Load(paths.VMs, vmName)
			if err != nil {
				return fmt.Errorf("VM '%s' not found", vmName)
			}

			hv, err := hypervisor.SnapshotterFor(v)
			if err != nil {
				return err
			}
			hv.UpdateVMState(v)
			if v.State != vm.StateRunning {
				return fmt.Errorf("VM '%s' is not running (state: %s); snapshots capture a live VM's memory. Use 'vmm image snapshot' for a rootfs-only image", vmName, v.State)
			}

			snapMgr := snapshot.NewManager(paths.Snapshots)
			if snapMgr.Exists(vmName, snapName) {
				return fmt.Errorf("snapshot '%s' already exists for VM '%s'", snapName, vmName)
			}

			fmt.Printf("Creating snapshot '%s' of VM '%s' (this pauses the VM briefly)...\n", snapName, vmName)
			ctx := context.Background()
			meta, err := snapMgr.Create(ctx, hv, v, snapName, !stop)
			if err != nil {
				return fmt.Errorf("failed to create snapshot: %w", err)
			}

			if stop {
				// The VM was left paused by Create; fully stop it now.
				if err := lifecycle.Stop(cfg, v, cliOptions("")); err != nil {
					return fmt.Errorf("snapshot created, but %w", err)
				}
			}

			fmt.Printf("Snapshot '%s' created (%.1f MB)\n", snapName, float64(meta.SizeBytes)/(1024*1024))
			return nil
		},
	}

	cmd.Flags().BoolVar(&stop, "stop", false, "Stop the VM after taking the snapshot instead of resuming it")

	return cmd
}

func snapshotListCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:               "list [vm]",
		Short:             "List snapshots for a VM (or all VMs)",
		Aliases:           []string{"ls"},
		Args:              cobra.MaximumNArgs(1),
		ValidArgsFunction: completeVMNames,
		RunE: func(cmd *cobra.Command, args []string) error {
			paths := cfg.GetPaths()
			vmName := ""
			if len(args) == 1 {
				vmName = args[0]
				if err := validate.VMName(vmName); err != nil {
					return err
				}
			}

			snapMgr := snapshot.NewManager(paths.Snapshots)
			snaps, err := snapMgr.List(vmName)
			if err != nil {
				return fmt.Errorf("failed to list snapshots: %w", err)
			}
			if len(snaps) == 0 {
				fmt.Println("No snapshots found. Create one with: vmm snapshot create <vm> <name>")
				return nil
			}

			w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
			fmt.Fprintln(w, "VM\tSNAPSHOT\tCREATED\tSIZE\tMEMORY")
			for _, s := range snaps {
				fmt.Fprintf(w, "%s\t%s\t%s\t%.1f MB\t%d MB\n",
					s.VMName, s.Name, s.CreatedAt.Format("2006-01-02 15:04:05"),
					float64(s.SizeBytes)/(1024*1024), s.MemoryMB)
			}
			w.Flush()
			return nil
		},
	}
	return cmd
}

func snapshotRestoreCmd() *cobra.Command {
	var force bool
	var noStart bool

	cmd := &cobra.Command{
		Use:               "restore <vm> <snapshot-name>",
		Short:             "Restore a VM in place to one of its snapshots",
		Args:              cobra.ExactArgs(2),
		ValidArgsFunction: completeVMNames,
		RunE: func(cmd *cobra.Command, args []string) error {
			vmName, snapName := args[0], args[1]
			if err := validate.VMName(vmName); err != nil {
				return err
			}
			if err := validate.SnapshotName(snapName); err != nil {
				return err
			}
			paths := cfg.GetPaths()

			v, err := vm.Load(paths.VMs, vmName)
			if err != nil {
				return fmt.Errorf("VM '%s' not found", vmName)
			}

			hypervisor.UpdateVMState(v)
			if v.State == vm.StateRunning && !force {
				return fmt.Errorf("VM '%s' is running; stop it first or use --force to stop and restore", vmName)
			}
			if err := lifecycle.RestoreSnapshot(cfg, v, snapName, !noStart, cliOptions("")); err != nil {
				return err
			}

			if noStart {
				fmt.Printf("VM '%s' disks restored from snapshot '%s' (VM left stopped)\n", vmName, snapName)
				return nil
			}

			fmt.Printf("VM '%s' restored from snapshot '%s' and resumed\n", vmName, snapName)
			fmt.Printf("  IP Address: %s\n", v.IPAddress)
			fmt.Printf("  PID: %d\n", v.PID)
			printPortForwards(v)
			return nil
		},
	}

	cmd.Flags().BoolVarP(&force, "force", "f", false, "Stop the VM first if it is running")
	cmd.Flags().BoolVar(&noStart, "no-start", false, "Restore disks only; do not start the VM from the snapshot")

	return cmd
}

func snapshotShowCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:               "show <vm> <snapshot-name>",
		Short:             "Show details of a snapshot",
		Args:              cobra.ExactArgs(2),
		ValidArgsFunction: completeVMNames,
		RunE: func(cmd *cobra.Command, args []string) error {
			vmName, snapName := args[0], args[1]
			if err := validate.VMName(vmName); err != nil {
				return err
			}
			if err := validate.SnapshotName(snapName); err != nil {
				return err
			}
			paths := cfg.GetPaths()

			snapMgr := snapshot.NewManager(paths.Snapshots)
			s, err := snapMgr.Get(vmName, snapName)
			if err != nil {
				return err
			}

			w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
			fmt.Fprintf(w, "Name:\t%s\n", s.Name)
			fmt.Fprintf(w, "VM:\t%s (%s)\n", s.VMName, s.VMID)
			fmt.Fprintf(w, "Created:\t%s\n", s.CreatedAt.Format("2006-01-02 15:04:05"))
			fmt.Fprintf(w, "Backend:\t%s %s\n", s.BackendName(), s.BackendVersion)
			fmt.Fprintf(w, "CPUs:\t%d\n", s.CPUs)
			fmt.Fprintf(w, "Memory:\t%d MB\n", s.MemoryMB)
			fmt.Fprintf(w, "IP Address:\t%s\n", s.IPAddress)
			fmt.Fprintf(w, "Size:\t%.1f MB\n", float64(s.SizeBytes)/(1024*1024))
			if len(s.Mounts) > 0 {
				fmt.Fprintf(w, "Mounts:\t%d\n", len(s.Mounts))
			}
			w.Flush()
			return nil
		},
	}
	return cmd
}

func snapshotDeleteCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:               "delete <vm> <snapshot-name>",
		Short:             "Delete a snapshot",
		Aliases:           []string{"rm"},
		Args:              cobra.ExactArgs(2),
		ValidArgsFunction: completeVMNames,
		RunE: func(cmd *cobra.Command, args []string) error {
			vmName, snapName := args[0], args[1]
			if err := validate.VMName(vmName); err != nil {
				return err
			}
			if err := validate.SnapshotName(snapName); err != nil {
				return err
			}
			paths := cfg.GetPaths()

			snapMgr := snapshot.NewManager(paths.Snapshots)
			if err := snapMgr.Delete(vmName, snapName); err != nil {
				return err
			}
			fmt.Printf("Deleted snapshot '%s' for VM '%s'\n", snapName, vmName)
			return nil
		},
	}
	return cmd
}
