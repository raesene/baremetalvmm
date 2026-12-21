package main

import (
	"fmt"

	"github.com/raesene/baremetalvmm/internal/hypervisor"
	"github.com/raesene/baremetalvmm/internal/lifecycle"
	"github.com/raesene/baremetalvmm/internal/validate"
	"github.com/raesene/baremetalvmm/internal/vm"
	"github.com/spf13/cobra"
)

func stopCmd() *cobra.Command {
	return &cobra.Command{
		Use:               "stop <name>",
		Short:             "Stop a microVM",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeVMNames,
		RunE: func(cmd *cobra.Command, args []string) error {
			name := args[0]
			if err := validate.VMName(name); err != nil {
				return err
			}
			paths := cfg.GetPaths()

			existingVM, err := vm.Load(paths.VMs, name)
			if err != nil {
				return fmt.Errorf("VM '%s' not found", name)
			}

			// Update state
			hypervisor.UpdateVMState(existingVM)

			if existingVM.State != vm.StateRunning {
				return fmt.Errorf("VM '%s' is not running (state: %s)", name, existingVM.State)
			}

			if err := lifecycle.Stop(cfg, existingVM, cliOptions("")); err != nil {
				return err
			}

			fmt.Printf("VM '%s' stopped\n", name)
			return nil
		},
	}
}

// cliOptions prints an operation's progress and warnings, each line starting
// with indent.
func cliOptions(indent string) lifecycle.Options {
	return lifecycle.Options{
		Progress: func(msg string) { fmt.Println(indent + msg) },
		Warn:     func(msg string) { fmt.Printf("%sWarning: %s\n", indent, msg) },
	}
}
