# CLI Command Reference

Run vmm commands with `sudo`. The data directory (`/var/lib/vmm`) is root-only, so commands that read or change VMs, images, kernels or clusters fail with "permission denied" without it, including read-only ones like `vmm list`. The exceptions are `vmm version`, `vmm upgrade --check`, `vmm config show` and `vmm completion`. `vmm config init` needs sudo too, since it creates the data directories and writes `/etc/vmm/config.json`. The tables below leave `sudo` out for brevity.

## VM Lifecycle

| Command | Description |
|---------|-------------|
| `vmm create <name>` | Create a new VM configuration (VM is not running yet) |
| `vmm start <name>` | Start a VM - assigns IP address, sets up networking, boots VM |
| `vmm stop <name>` | Stop a running VM |
| `vmm delete <name>` | Delete a VM and its resources |
| `vmm list [--json]` | List all VMs; `--json` prints the VM records (`[]` when there are none) |
| `vmm stats [name] [--guest] [--json] [--interval DUR]` | CPU and memory use of running VMs, measured over `--interval` (default 1s). `--guest` adds the guest's own memory, load and disk over SSH |
| `vmm set <name> autostart on\|off` | Choose whether the VM starts at boot (via `vmm.service`; new VMs default to on) |
| `vmm set <name> restrict-local-networks on\|off` | Block the VM from the host, local networks and other VMs, keeping internet access (applies immediately if running) |
| `vmm set <name> cpus\|memory\|disk <N>` | Resize a stopped VM: vCPUs (1-32), memory in MB (128-65536) or disk in MB (256-1048576). Applies from the next start. The disk is grown in place and can't shrink |

**Resource use**: `vmm stats` shows how busy each running VM is:

```
$ sudo vmm stats --guest
NAME  CPU    VCPUS BUSY  HOST MEM          GUEST MEM        LOAD            DISK
web   52.0%  1.04/2      514 MB / 1024 MB  524 MB / 984 MB  0.95 0.40 0.15  124 MB / 990 MB
```

CPU is the VM's vCPU threads' time as a share of its vCPUs. HOST MEM is the host RAM backing the VM, which grows as the guest touches memory and doesn't shrink when the guest frees it; GUEST MEM is what `free` inside the guest calls used. The web UI shows the same figures, with 15-minute charts on each VM's page.

**Resizing**: Firecracker and Cloud Hypervisor fix a VM's vCPUs and memory at boot, so stop the VM, change it, and start it again:

```bash
sudo vmm stop myvm
sudo vmm set myvm cpus 4
sudo vmm set myvm memory 8192
sudo vmm set myvm disk 20480   # grows the rootfs and its filesystem
sudo vmm start myvm
```

Restoring a snapshot puts back the sizes the VM had when the snapshot was taken.

**Note**: VMs must be explicitly started after creation. IP addresses are assigned at start time, not at creation time.

## Create Options

```bash
vmm create <name> [flags]

Flags:
  --cpus int         Number of vCPUs (default 1)
  --memory int       Memory in MB (default 512)
  --disk int         Disk size in MB (default 1024)
  --ssh-key string   Path to SSH public key file for root access
  --dns string       Custom DNS servers (can be specified multiple times)
  --image string     Name of rootfs image to use (from 'vmm image import')
  --kernel string    Name of kernel to use (from 'vmm kernel import' or 'vmm kernel build')
  --mount string     Mount host directory in VM (format: /host/path:tag[:ro|rw], can be repeated)
  --no-autostart     Don't start this VM at boot
  --restrict-local-networks
                     Block the VM from the host, local/private networks and
                     other VMs; internet access still works (needs nftables)
  --backend string   Hypervisor: firecracker (default) or cloud-hypervisor
  --nested           Let the VM run its own VMs (uses cloud-hypervisor and the
                     nested-kernel kernel unless --kernel is given)
```

Nested VMs need Cloud Hypervisor, nested KVM on the host and the `nested-kernel` kernel. See [Nested Virtualization](nested-virtualization.md).

For running untrusted code, `--restrict-local-networks` gives the VM internet access only. See [Restricting Local Network Access](networking.md#restricting-local-network-access).

Example with all options:
```bash
sudo vmm create myvm --cpus 2 --memory 2048 --disk 10000 \
  --ssh-key ~/.ssh/id_ed25519.pub \
  --dns 9.9.9.9 --dns 1.1.1.1 \
  --image ubuntu-base \
  --kernel my-kernel \
  --mount /home/user/code:code:ro
```

## Access

| Command | Description |
|---------|-------------|
| `vmm ssh <name>` | SSH into a VM as root |
| `vmm ssh <name> -u <user>` | SSH as specific user |
| `vmm cp <src> <name>:<path>` | Copy a file from the host into a running VM |
| `vmm cp <name>:<path> <dest>` | Copy a file from a running VM to the host |
| `vmm cp -r <src> <dest>` | Copy a directory recursively (either direction) |
| `vmm console <name>` | View serial console output (tail + follow) |
| `vmm console <name> --full` | View complete console log |

VMM auto-generates an Ed25519 SSH key at `/var/lib/vmm/ssh/vmm_ed25519` that is always injected into VMs, so SSH access works without `--ssh-key`. If you provide `--ssh-key`, that key is added alongside the managed key. You can use `sudo vmm ssh <name>` if you prefer consistency with other commands - VMM automatically detects the original user and uses their SSH keys.

### Copying Files

`vmm cp` copies files between the host and a running VM over SCP, using the same key selection as `vmm ssh`. Exactly one side must be a VM path written as `<name>:<path>`; a relative guest path is relative to the user's home directory, and `<name>:` on its own means the home directory.

```bash
sudo vmm cp ./app.tar.gz myvm:/tmp/
sudo vmm cp myvm:/var/log/syslog ./syslog
sudo vmm cp -r ./src myvm:/root/src
```

To copy a host path that contains a colon, prefix it with `./` or use an absolute path. VM-to-VM copies aren't supported; copy via the host. The `-u` flag only works for guest users that have an authorized key, and vmm only injects its key for root. Files copied to the host under `sudo` are owned by root.

### Serial Console

Every VM automatically captures serial console output (kernel boot messages, panics, systemd output) to `/var/lib/vmm/logs/<name>-console.log`.

```bash
# Tail last 50 lines and follow new output (default)
sudo vmm console myvm

# Show complete console log
sudo vmm console myvm --full

# Tail last 100 lines without following
sudo vmm console myvm -n 100 --follow=false
```

Console logs are especially useful for:
- Capturing kernel panic output and crash dumps
- Debugging early boot failures (before SSH is available)
- Security testing and vulnerability research (kernel exploit output)

## Networking

| Command | Description |
|---------|-------------|
| `vmm port-forward add <name> <host>:<guest>[/udp]` | Forward a host port to a VM; live immediately if it's running |
| `vmm port-forward list [name]` | List forwards for one VM, or every VM, with their status |
| `vmm port-forward remove <name> <host>:<guest>[/udp]` | Remove a forward; live immediately if it's running |
| `vmm port-forward apply <name>` | Re-install a running VM's forwards (fixes `missing`/`outdated`) |

Example:
```bash
# Expose a service you just started on a running VM
sudo vmm port-forward add myvm 8080:80
sudo vmm port-forward add myvm 5353:53/udp   # or --udp

# See every forward on the host
sudo vmm port-forward list

# Remove a port forward
sudo vmm port-forward remove myvm 8080:80
```

See [Networking → Port Forwarding](networking.md#port-forwarding) for how forwards behave.

## Mounts

| Command | Description |
|---------|-------------|
| `vmm mount list <name>` | List mounts configured for a VM |
| `vmm mount sync <name> <tag>` | Sync mount image from host directory (VM must be stopped) |

Each mount is a copy of the host directory, taken into an ext4 image when the VM starts, and appears in the guest at `/mnt/<tag>`. Avoid host paths on tmpfs (such as `/tmp` on Fedora): they are emptied at reboot, so the mount is skipped when the VM starts at boot. `vmm create` warns about this.

## Images

| Command | Description |
|---------|-------------|
| `vmm image list` | List locally available images with descriptions |
| `vmm image list --remote` | Show rootfs images available on GitHub releases |
| `vmm image pull` | Download default kernel and rootfs if not present |
| `vmm image pull <name>` | Download a specific rootfs image from GitHub releases |
| `vmm image import <docker-image> --name <name>` | Import a Docker image as rootfs |
| `vmm image snapshot <vm> --name <name>` | Snapshot a stopped VM's rootfs as a reusable base image |
| `vmm image delete <name>` | Delete an imported image |

## Kernels

| Command | Description |
|---------|-------------|
| `vmm kernel list` | List locally available kernels |
| `vmm kernel list --remote` | Show kernels available on GitHub releases |
| `vmm kernel pull <name>` | Download a specific kernel from GitHub releases |
| `vmm kernel import <path> --name <name>` | Import a custom kernel binary |
| `vmm kernel build --version <ver> --name <name> [--profile P]` | Build a kernel from source. Profiles: `default`, `k8s`, `nested`, `security`, `security-kasan` |
| `vmm kernel delete <name>` | Delete a custom kernel |

## Clusters

| Command | Description |
|---------|-------------|
| `vmm cluster create <name>` | Create a Kubernetes cluster (use `--admin-workstation` to add a security tooling VM, `--nested` for nodes that can run VMs, e.g. for Kata Containers) |
| `vmm cluster delete <name>` | Delete a cluster and all its VMs |
| `vmm cluster start <name> [--no-wait] [--timeout 5m]` | Start a cluster's VMs, control plane first, and wait for every node to report Ready |
| `vmm cluster stop <name>` | Stop a cluster's VMs, workers first, then the control plane |
| `vmm cluster list [--json]` | List all clusters |
| `vmm cluster show <name> [--json]` | Show a cluster's nodes, their VMs, states and IPs, and its kubectl context |
| `vmm cluster kubeconfig <name>` | Re-extract and merge kubeconfig |

See [Kubernetes Clusters](kubernetes.md) for full cluster create options.

### JSON output

For scripts, `vmm list --json`, `vmm cluster list --json` and `vmm cluster show <name> --json` print JSON instead of a table, and `vmm cluster create --json` prints the ready cluster on stdout with its progress on stderr (nothing on stdout, and a non-zero exit, if it fails). The table output stays the default. Clusters, from all three cluster commands, are this object (never the kubeadm join token):

```json
{
  "name": "lab",
  "state": "running",
  "type": "kubeadm",
  "cni": "cilium",
  "k8s_version": "1.37.1",
  "nested": false,
  "control_plane_ip": "172.16.0.2",
  "context": "vmm-lab",
  "nodes": [
    {"role": "control-plane", "name": "lab-control-plane", "ip": "172.16.0.2", "state": "running"},
    {"role": "worker", "name": "lab-worker-1", "ip": "172.16.0.3", "state": "running"}
  ],
  "admin_workstation": {"name": "lab-admin", "ip": "172.16.0.4", "state": "running"},
  "created_at": "2026-11-23T12:00:00Z"
}
```

`role` is `control-plane` or `worker`. `state` is the same as the table's: `creating`, `running`, `error`, or `degraded` for a running cluster with a VM that isn't running. A node's `state` is its VM's (`running`, `stopped`, ...), or `missing` if the VM record is gone, and `ip` is empty until the VM has one. OpenShift clusters have `openshift_version` instead of `k8s_version`, and `admin_workstation` is left out without `--admin-workstation`.

## Upgrading

```bash
vmm upgrade --check                 # Compare the installed version with the latest release
sudo vmm upgrade                    # Upgrade to the latest release (asks for confirmation)
sudo vmm upgrade -y                 # ...without asking
sudo vmm upgrade --version 0.14.0   # Install a specific release (--force to downgrade or reinstall)
sudo vmm upgrade --rollback         # Restore the binaries saved by the last upgrade
sudo vmm upgrade --update-units     # Also overwrite installed systemd units that differ from the release's
sudo vmm upgrade --with-cloud-hypervisor   # Also install Cloud Hypervisor, for nested VMs
```

Running VMs are not stopped. `vmm-web.service` is restarted if it is running. Firecracker is upgraded when the release requires a newer version; running VMs keep their current Firecracker until they are restarted. Cloud Hypervisor is upgraded the same way if it is installed, and verified against the SHA256 the release pins.

## Configuration

| Command | Description |
|---------|-------------|
| `vmm config show` | Show current configuration |
| `vmm config init` | Initialize directories and config |
