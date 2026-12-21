package main

import (
	"errors"
	"fmt"

	"github.com/raesene/baremetalvmm/internal/lifecycle"
	"github.com/raesene/baremetalvmm/internal/validate"
	"github.com/raesene/baremetalvmm/internal/vm"
	"github.com/spf13/cobra"
)

func deleteCmd() *cobra.Command {
	var force bool

	cmd := &cobra.Command{
		Use:               "delete <name>",
		Short:             "Delete a microVM",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeVMNames,
		RunE: func(cmd *cobra.Command, args []string) error {
			name := args[0]
			if err := validate.VMName(name); err != nil {
				return err
			}
			paths := cfg.GetPaths()

			// Load VM to check state
			existingVM, err := vm.Load(paths.VMs, name)
			if err != nil {
				return fmt.Errorf("VM '%s' not found", name)
			}

			opts := cliOptions("")
			opts.Force = force
			err = lifecycle.Delete(cfg, existingVM, opts)
			if errors.Is(err, lifecycle.ErrVMRunning) {
				return fmt.Errorf("%w. Use --force to delete anyway", err)
			}
			if err != nil {
				return err
			}

			fmt.Printf("Deleted VM '%s'\n", name)
			return nil
		},
	}

	cmd.Flags().BoolVarP(&force, "force", "f", false, "Force delete even if running")

	return cmd
}
