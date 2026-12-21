package main

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"text/tabwriter"

	"github.com/raesene/baremetalvmm/internal/cluster"
	"github.com/raesene/baremetalvmm/internal/config"
	"github.com/raesene/baremetalvmm/internal/lifecycle"
	"github.com/raesene/baremetalvmm/internal/validate"
	"github.com/raesene/baremetalvmm/internal/vm"
	"github.com/spf13/cobra"
)

func clusterCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "cluster",
		Short: "Manage Kubernetes clusters",
	}
	cmd.AddCommand(
		clusterCreateCmd(),
		clusterDeleteCmd(),
		clusterStartCmd(),
		clusterStopCmd(),
		clusterListCmd(),
		clusterShowCmd(),
		clusterKubeconfigCmd(),
	)
	return cmd
}

func clusterCreateCmd() *cobra.Command {
	var workers int
	var cpus int
	var memory int
	var disk int
	var k8sVersion string
	var sshKeyPath string
	var imageName string
	var kernelName string
	var adminWorkstation bool
	var nested bool
	var distro string
	var openshiftVersion string
	var cni string
	var jsonOutput bool

	cmd := &cobra.Command{
		Use:   "create <name>",
		Short: "Create a Kubernetes or OpenShift cluster from microVMs",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := args[0]
			if err := validate.ClusterName(name); err != nil {
				return err
			}

			// With --json, stdout carries only the finished cluster (the
			// same object as 'cluster list --json'); progress goes to stderr
			var jsonOut *os.File
			if jsonOutput {
				var restore func()
				jsonOut, restore = reserveStdoutForJSON()
				defer restore()
			}

			// Normalize distro selection (accept friendly aliases).
			switch strings.ToLower(distro) {
			case "", "kubeadm", "kubernetes", "k8s":
				distro = cluster.DistroKubeadm
			case "openshift", "microshift", "ocp", "okd":
				distro = cluster.DistroOpenShift
			default:
				return fmt.Errorf("invalid --type %q: must be 'kubeadm' or 'openshift'", distro)
			}
			isOpenShift := distro == cluster.DistroOpenShift

			paths := cfg.GetPaths()

			// Resolve SSH key path
			defaults := cfg.GetVMDefaults()
			if !cmd.Flags().Changed("ssh-key") && defaults.SSHKeyPath != "" {
				sshKeyPath = defaults.SSHKeyPath
			}

			// --ssh-key names a public key, which is added to the nodes
			// alongside the managed key. Its private half, if it sits next
			// to it, provisions the cluster; otherwise the managed key does.
			var sshPrivateKeyPath, sshPubKeyPath string
			if sshKeyPath != "" {
				sshKeyPath = config.ExpandHome(sshKeyPath)
				if strings.HasSuffix(sshKeyPath, ".pub") {
					sshPubKeyPath = sshKeyPath
					sshPrivateKeyPath = strings.TrimSuffix(sshKeyPath, ".pub")
				} else {
					sshPubKeyPath = sshKeyPath + ".pub"
					sshPrivateKeyPath = sshKeyPath
				}
				if _, err := os.Stat(sshPubKeyPath); err != nil {
					return fmt.Errorf("SSH public key not found at %s: %w", sshPubKeyPath, err)
				}
				if _, err := os.Stat(sshPrivateKeyPath); err != nil {
					sshPrivateKeyPath = ""
				}
			}
			var sshPubKey string
			if sshPubKeyPath != "" {
				keyData, err := os.ReadFile(sshPubKeyPath)
				if err != nil {
					return fmt.Errorf("failed to read SSH public key from %s: %w", sshPubKeyPath, err)
				}
				sshPubKey = string(keyData)
			}

			// The flags show the kubeadm sizes as their defaults
			size := lifecycle.ClusterDefaults(distro)
			if cmd.Flags().Changed("cpus") {
				size.CPUs = cpus
			}
			if cmd.Flags().Changed("memory") {
				size.MemoryMB = memory
			}
			if cmd.Flags().Changed("disk") {
				size.DiskSizeMB = disk
			}

			cl, vms, err := lifecycle.CreateCluster(cfg, lifecycle.ClusterSpec{
				Name:             name,
				Distro:           distro,
				CNI:              cni,
				Workers:          workers,
				Resources:        size,
				K8sVersion:       k8sVersion,
				OpenShiftVersion: openshiftVersion,
				Image:            imageName,
				Kernel:           kernelName,
				SSHPublicKey:     sshPubKey,
				SSHKeyPath:       sshPrivateKeyPath,
				Nested:           nested,
				AdminWorkstation: adminWorkstation,
			}, cliOptions(""))
			if err != nil {
				return err
			}

			if isOpenShift {
				fmt.Printf("Creating OpenShift cluster '%s' (MicroShift %s, single-node)\n", name, cl.OpenShiftVer)
			} else {
				version := cl.K8sVersion
				if version == "" {
					version = "(from image)"
				}
				fmt.Printf("Creating cluster '%s' with Kubernetes %s (%d control-plane + %d workers)\n",
					name, version, 1, len(cl.WorkerVMs))
			}
			for _, v := range vms {
				fmt.Printf("  Created VM '%s'\n", v.Name)
			}

			if err := lifecycle.ProvisionCluster(cfg, cl, nil, cliOptions("")); errors.Is(err, lifecycle.ErrNotFound) {
				return err // deleted meanwhile, with its VMs
			} else if err != nil {
				return fmt.Errorf("cluster '%s' not ready: %w\nVMs are left running for debugging. Use 'vmm cluster delete %s -f' to clean up", name, err, name)
			}

			fmt.Printf("\nCluster '%s' is ready!\n", name)
			if isOpenShift {
				fmt.Printf("  OpenShift (MicroShift): %s\n", cl.OpenShiftVer)
			} else {
				fmt.Printf("  Kubernetes: %s\n", cl.K8sVersion)
				fmt.Printf("  CNI: %s\n", cl.CNI)
			}
			fmt.Printf("  Control plane: %s\n", cl.ControlPlaneIP)
			fmt.Printf("  Nodes: %d\n", len(cl.ClusterVMs()))
			if cl.Nested {
				fmt.Println("  Node backend: cloud-hypervisor (nested; nodes have /dev/kvm)")
			}
			fmt.Printf("  Context: vmm-%s\n", name)
			if cl.AdminVM != "" {
				if admin, err := vm.Load(paths.VMs, cl.AdminVM); err == nil {
					fmt.Printf("  Admin workstation: %s (%s), with kubeconfig and SSH to the nodes\n", cl.AdminVM, admin.IPAddress)
				}
			}
			fmt.Printf("\nUse: kubectl --context vmm-%s get nodes\n", name)

			if jsonOut != nil {
				return writeJSON(jsonOut, cl.Status(paths.VMs))
			}
			return nil
		},
	}

	cmd.Flags().StringVar(&distro, "type", "kubeadm", "Cluster type: 'kubeadm' (Kubernetes) or 'openshift' (MicroShift)")
	cmd.Flags().StringVar(&distro, "distro", "kubeadm", "Alias for --type")
	cmd.Flags().MarkHidden("distro")
	cmd.Flags().IntVar(&workers, "workers", 0, "Number of worker nodes (kubeadm only)")
	cmd.Flags().IntVar(&cpus, "cpus", 2, "CPUs per node")
	cmd.Flags().IntVar(&memory, "memory", 4096, "Memory per node in MB")
	cmd.Flags().IntVar(&disk, "disk", 10240, "Disk per node in MB")
	cmd.Flags().StringVar(&k8sVersion, "k8s-version", "", "Kubernetes version (kubeadm only): exact (1.36.5), or MAJOR.MINOR for its newest patch (default: newest "+cluster.DefaultK8sMinor+" patch, or the version of --image)")
	cmd.Flags().StringVar(&openshiftVersion, "openshift-version", lifecycle.DefaultOpenShiftVersion, "OpenShift/MicroShift major.minor version (openshift only)")
	cmd.Flags().StringVar(&sshKeyPath, "ssh-key", "", "Path to SSH public key to add to the nodes (its private key, if present, is used for provisioning)")
	cmd.Flags().StringVar(&imageName, "image", "", "Name of rootfs image to use")
	cmd.Flags().StringVar(&kernelName, "kernel", "", "Name of kernel to use")
	cmd.Flags().StringVar(&cni, "cni", "cilium", "CNI plugin: 'cilium' (default) or 'calico'")
	cmd.Flags().BoolVar(&nested, "nested", false, "Run the nodes nested under cloud-hypervisor so they can run VMs (e.g. Kata Containers); kubeadm only")
	cmd.Flags().BoolVar(&adminWorkstation, "admin-workstation", false, "Create an admin workstation VM with security tools and cluster kubeconfig")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Print the ready cluster as JSON on stdout (as 'cluster list --json'), with progress on stderr")
	cmd.RegisterFlagCompletionFunc("kernel", func(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
		return completeKernelNames(cmd, nil, toComplete)
	})
	cmd.RegisterFlagCompletionFunc("image", func(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
		return completeImageNames(cmd, nil, toComplete)
	})

	return cmd
}

func clusterDeleteCmd() *cobra.Command {
	var force bool

	cmd := &cobra.Command{
		Use:               "delete <name>",
		Short:             "Delete a Kubernetes cluster and all its VMs",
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

			opts := cliOptions("  ")
			opts.Force = force
			_, err = lifecycle.DeleteCluster(cfg, cl, opts)
			if errors.Is(err, lifecycle.ErrVMRunning) {
				return fmt.Errorf("%w. Use --force to delete", err)
			}
			if err != nil {
				return err
			}

			fmt.Printf("Cluster '%s' deleted\n", name)
			return nil
		},
	}

	cmd.Flags().BoolVarP(&force, "force", "f", false, "Force delete running cluster")

	return cmd
}

func clusterListCmd() *cobra.Command {
	var jsonOutput bool

	cmd := &cobra.Command{
		Use:     "list",
		Aliases: []string{"ls"},
		Short:   "List Kubernetes clusters",
		RunE: func(cmd *cobra.Command, args []string) error {
			paths := cfg.GetPaths()

			clusters, err := cluster.List(paths.Clusters)
			if err != nil {
				return fmt.Errorf("failed to list clusters: %w", err)
			}
			statuses := clusterStatuses(clusters, paths.VMs)

			if jsonOutput {
				return writeJSON(os.Stdout, statuses)
			}

			if len(statuses) == 0 {
				fmt.Println("No clusters found")
				return nil
			}

			w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
			fmt.Fprintln(w, "NAME\tSTATE\tTYPE\tCNI\tVERSION\tNODES\tCONTROL PLANE IP\tCONTEXT")
			for _, st := range statuses {
				version := st.K8sVersion
				if st.Type == cluster.DistroOpenShift {
					version = st.OpenShiftVersion
				}
				fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%d\t%s\t%s\n",
					st.Name, st.State, st.Type, st.CNI, version, len(st.Nodes), st.ControlPlaneIP, st.Context)
			}
			w.Flush()
			return nil
		},
	}
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Output the clusters as JSON ([] when there are none)")
	return cmd
}

func clusterKubeconfigCmd() *cobra.Command {
	return &cobra.Command{
		Use:               "kubeconfig <name>",
		Short:             "Print or re-merge cluster kubeconfig",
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

			if cl.ControlPlaneIP == "" {
				return fmt.Errorf("cluster '%s' has no control plane IP (not yet started?)", name)
			}

			kubeconfigYAML, err := cluster.FetchKubeconfig(cl, lifecycle.ClusterSSHKeys(cfg, cl))
			if err != nil {
				return err
			}

			if err := lifecycle.MergeKubeconfig(cfg, name, kubeconfigYAML, cliOptions("")); err != nil {
				return fmt.Errorf("failed to merge kubeconfig: %w", err)
			}

			fmt.Printf("Kubeconfig merged for cluster '%s' (context: vmm-%s)\n", name, name)
			return nil
		},
	}
}
