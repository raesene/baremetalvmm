package main

import (
	"fmt"
	"time"

	"github.com/raesene/baremetalvmm/internal/cluster"
	"github.com/raesene/baremetalvmm/internal/lifecycle"
	"github.com/raesene/baremetalvmm/internal/validate"
	"github.com/spf13/cobra"
)

func clusterStartCmd() *cobra.Command {
	var noWait bool
	var timeout time.Duration

	cmd := &cobra.Command{
		Use:               "start <name>",
		Short:             "Start a cluster's VMs (control plane first) and wait for its nodes",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeClusterNames,
		RunE: func(cmd *cobra.Command, args []string) error {
			name := args[0]
			if err := validate.ClusterName(name); err != nil {
				return err
			}
			paths := cfg.GetPaths()

			cl, err := cluster.Load(paths.Clusters, name)
			if err != nil {
				return fmt.Errorf("cluster '%s' not found", name)
			}
			started, err := lifecycle.StartCluster(cfg, cl, nil, cliOptions(""))
			if err != nil {
				return err
			}

			if noWait || len(started) == 0 {
				fmt.Printf("Cluster '%s' started\n", name)
				return nil
			}

			fmt.Println("Waiting for nodes to report Ready...")
			client, err := cluster.WaitForSSH(cl.ControlPlaneIP, lifecycle.ClusterSSHKeys(cfg, cl), 2*time.Minute)
			if err != nil {
				return fmt.Errorf("failed to connect to control plane: %w", err)
			}
			defer client.Close()
			if err := cluster.WaitForNodesAfterStart(cl, client, started, timeout); err != nil {
				return err
			}

			fmt.Printf("Cluster '%s' started, all nodes Ready\n", name)
			return nil
		},
	}

	cmd.Flags().BoolVar(&noWait, "no-wait", false, "Don't wait for the nodes to report Ready")
	cmd.Flags().DurationVar(&timeout, "timeout", 5*time.Minute, "How long to wait for the nodes to report Ready")
	return cmd
}

func clusterStopCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:               "stop <name>",
		Short:             "Stop a cluster's VMs (workers first, then the control plane)",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeClusterNames,
		RunE: func(cmd *cobra.Command, args []string) error {
			name := args[0]
			if err := validate.ClusterName(name); err != nil {
				return err
			}
			paths := cfg.GetPaths()

			cl, err := cluster.Load(paths.Clusters, name)
			if err != nil {
				return fmt.Errorf("cluster '%s' not found", name)
			}

			if err := lifecycle.StopCluster(cfg, cl, cliOptions("")); err != nil {
				return err
			}
			fmt.Printf("Cluster '%s' stopped\n", name)
			return nil
		},
	}
	return cmd
}
