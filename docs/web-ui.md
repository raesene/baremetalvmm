# Web UI

VMM includes an optional web-based dashboard (`vmm-web`) for managing and monitoring VMs from a browser. It's a separate binary that reuses the same internal libraries as the CLI, so all operations are consistent between both interfaces.

## Starting the Web UI

The web UI requires a password set via the `VMM_WEB_PASSWORD` environment variable. The password must be at least 8 characters and cannot be a common default (e.g., `changeme`, `password`, `admin`).

```bash
# Listen on localhost only (default)
VMM_WEB_PASSWORD=mysecretpassword sudo -E vmm-web

# Listen on all interfaces for remote access
VMM_WEB_PASSWORD=mysecretpassword sudo -E vmm-web --listen 0.0.0.0:8080
```

Then open `http://<host>:8080` in a browser and log in with the password you set.

To run it as a systemd service with a generated password, install with `--with-services` (see [Development → Systemd Services](development.md#systemd-services)).

### Update notices

`vmm-web` checks GitHub for a newer vmm release at startup and every 12 hours. When one is available, the sidebar shows "vX available" and the Configuration page shows the `sudo vmm upgrade` command and a link to the release notes. Set `VMM_NO_UPDATE_CHECK=1` in the service environment to turn the check off (for example on hosts without internet access).

## Features

- **Dashboard** - Overview of all VMs and clusters, with live host load (vCPU time used against host cores, host RAM backing VMs, and memory committed to running VMs)
- **Resource use** - CPU and memory meters for each running VM on the VMs page, and on a running VM's page a Resources panel with 15-minute charts and the guest's own memory, load average and disk use (see [Resource use](#resource-use))
- **VM Management** - Create, start, stop, and delete VMs from the browser, including nested VMs (the **Nested virtualization** checkbox; see [Nested Virtualization](nested-virtualization.md)) and internet-only VMs (the **Restrict local networks** checkbox; see [Restricting Local Network Access](networking.md#restricting-local-network-access))
- **Web Terminal** - Browser-based SSH terminal for running VMs (xterm.js + WebSocket)
- **File Browser** - Browse, upload to, and download from a running VM's filesystem
- **Port Forwards** - Add and remove forwards on a VM's page (live on running VMs), and see every forward on the host, with its status, on the Port forwards page
- **Cluster Management** - Create and delete Kubernetes clusters
- **Live Status** - VM status updates via Server-Sent Events (no page refresh needed)
- **JSON API** - REST API at `/api/v1/` for scripting and automation
- **Authentication** - Session-based login with rate-limited password attempts

## Resizing VMs

A stopped VM's **Configuration** panel has a **resize** link for changing its vCPUs, memory and disk (the same as `vmm set <name> cpus|memory|disk`). The new sizes apply when the VM next starts; disks grow but can't shrink.

## Resource use

vmm-web samples every running VM's hypervisor process every 5 seconds and keeps the last 15 minutes in memory (lost when vmm-web restarts, like the activity log). New samples reach open pages over the existing `/events` stream.

- **CPU** is the time the VM's vCPU threads ran, as a share of its vCPUs: 100% means every vCPU was busy. It matches `top` on the host for the hypervisor process.
- **Host memory** is the hypervisor process's resident memory: the guest RAM the host has had to back. It only grows. Once the guest touches memory, even for page cache, the host keeps it backed after the guest frees it, so a VM that has been busy shows most of its memory here.
- **Guest memory** (VM page only) is read inside the guest over SSH with the vmm-managed key, every 10 seconds while the page is open: used (as `free` shows it), cache and free, plus the load average and root disk use. vmm-web drops the SSH connection a minute after the page closes. If the guest can't be reached over SSH, the panel says so and the host figures still work.

The same figures are in the CLI: `sudo vmm stats [name] [--guest] [--json]`.

## Web Terminal

Running VMs have a **Terminal** button on their detail page that opens a full-screen browser terminal. The terminal connects via WebSocket to an SSH session on the VM, giving you interactive shell access without needing a local SSH client.

- Uses the host's SSH private key (auto-detected from `~/.ssh/`, same as `vmm ssh`)
- Supports terminal resize, scrollback, and clickable links
- Requires the VM to be in "running" state (the managed SSH key is always available)

## File Browser

The detail page of a running VM has a **Files** panel that browses the guest filesystem over SFTP as root, starting in root's home directory.

- Click a folder (or a breadcrumb, or `../`) to move around, or type an absolute path into the path box
- **download** saves a file to your machine. Only regular files can be downloaded, not devices, sockets, or FIFOs
- **Upload** (or dropping files onto the panel) puts files into the directory being shown, with a progress bar per file. Uploading a file that already exists replaces it and keeps its permissions
- Uploads are written to a temporary file and renamed into place, so a failed or cancelled upload never leaves a truncated file
- Uploads are capped at 4 GB per file by default; change it with `vmm-web --max-upload-mb N`
- Folders can't be uploaded or downloaded yet; use `vmm cp -r` from the host
- Uploads and downloads appear in the dashboard activity log

The guest needs an SFTP server (`sftp-server`), which the stock Ubuntu rootfs images include.

## JSON API

The web UI exposes a JSON API for scripting. Authenticate by logging in via the browser to get a session token, then use it as a Bearer token:

```bash
# List VMs
curl -H "Authorization: Bearer <session-token>" http://localhost:8080/api/v1/vms

# Create a VM
curl -X POST -H "Authorization: Bearer <session-token>" \
  -H "Content-Type: application/json" \
  -d '{"name":"myvm","cpus":2,"memory_mb":1024}' \
  http://localhost:8080/api/v1/vms

# Start a VM
curl -X POST -H "Authorization: Bearer <session-token>" \
  http://localhost:8080/api/v1/vms/myvm/start

# Upload and download a file
curl -H "Authorization: Bearer <session-token>" -T ./app.tar.gz \
  "http://localhost:8080/api/v1/vms/myvm/files/content?path=/tmp/app.tar.gz"
curl -H "Authorization: Bearer <session-token>" -o syslog \
  "http://localhost:8080/api/v1/vms/myvm/files/content?path=/var/log/syslog"

# Health check (no auth required)
curl http://localhost:8080/api/v1/health
```

## API Endpoints

| Method | Path | Description |
|--------|------|-------------|
| GET | `/api/v1/health` | Health check (no auth) |
| GET | `/api/v1/vms` | List all VMs |
| POST | `/api/v1/vms` | Create a VM. Optional `"nested": true` or `"backend": "cloud-hypervisor"` ([nested VMs](nested-virtualization.md)), and `"restrict_local_networks": true` ([internet only](networking.md#restricting-local-network-access)) |
| GET | `/api/v1/vms/{name}` | Get VM details |
| GET | `/api/v1/stats` | Latest resource sample: `{time, host, vms: {name: usage}}`; usage has `cpu_percent`, `vcpus_busy`, `vcpus`, `rss_bytes`, `memory_mb`, `mem_percent` |
| GET | `/api/v1/vms/{name}/stats` | A VM's last 15 minutes of usage, oldest first (`history`), sampled every `interval_seconds` |
| GET | `/api/v1/vms/{name}/guest-stats` | The guest's own memory, load average and root disk use, read over SSH. 409 if the VM isn't running, 502 if SSH fails |
| PATCH | `/api/v1/vms/{name}` | Resize a stopped VM: any of `{"cpus":4,"memory_mb":8192,"disk_size_mb":20480}`; returns the VM. 409 if it's running or the disk would shrink |
| POST | `/api/v1/vms/{name}/start` | Start a VM; returns the VM with its new state |
| POST | `/api/v1/vms/{name}/stop` | Stop a VM; returns the VM with its new state |
| DELETE | `/api/v1/vms/{name}` | Delete a VM |
| GET | `/api/v1/port-forwards` | List every port forward with its status |
| GET | `/api/v1/vms/{name}/port-forwards` | List a VM's port forwards |
| POST | `/api/v1/vms/{name}/port-forwards` | Add a forward: `{"host_port":8080,"guest_port":80,"protocol":"tcp"}` (live if the VM is running) |
| DELETE | `/api/v1/vms/{name}/port-forwards?host_port=H&guest_port=G[&protocol=P]` | Remove a forward |
| GET | `/api/v1/vms/{name}/files?path=DIR` | List a guest directory (defaults to root's home) |
| GET | `/api/v1/vms/{name}/files/content?path=FILE` | Download a guest file |
| PUT | `/api/v1/vms/{name}/files/content?path=FILE` | Upload the request body to a guest file |
| GET | `/api/v1/clusters` | List clusters, as the objects `vmm cluster list --json` prints ([commands](commands.md#json-output)) |
| POST | `/api/v1/clusters` | Create a cluster; returns it in the same shape, state `creating`, while it provisions in the background |
| DELETE | `/api/v1/clusters/{name}` | Delete a cluster |

## SSH Key Behavior

When creating VMs or clusters via the API, VMM uses its auto-generated Ed25519 key pair (`/var/lib/vmm/ssh/vmm_ed25519`) for SSH access and cluster provisioning. No SSH key needs to be provided in API requests. If a user-provided SSH key is included, it is added alongside the managed key.

## Security

- **Default bind address** is `127.0.0.1:8080` (localhost only). You must explicitly pass `--listen 0.0.0.0:8080` to allow remote access.
- **Password requirements** - Minimum 8 characters, rejects known defaults (`changeme`, `password`, etc.). The server refuses to start with a weak password.
- **Login rate limiting** - 5 attempts per minute per connecting IP address. Forwarded-for headers are ignored because clients can forge them, so behind a reverse proxy all logins share one limit.
- **Session cookies** are `HttpOnly` and `SameSite=Strict`.
- **CSRF protection** - Separate CSRF token per session (not the session token itself). Bearer API auth is validated before CSRF is skipped.
- **Security headers** - CSP (`script-src 'self'` + CDN only), X-Frame-Options DENY, X-Content-Type-Options nosniff.
- **WebSocket origin verification** - Terminal WebSocket connections verify the request origin.
- **Input validation** - All names, resource values, DNS addresses, and Kubernetes versions are validated at entry points. Image downloads resolve URLs server-side from release tags.
- **Server timeouts** - ReadHeader (10s), Read (30s), Idle (120s) with graceful shutdown on SIGINT/SIGTERM. File uploads and downloads lift the Read timeout for their own request so large transfers aren't cut off.
- **File downloads** are always served as `application/octet-stream` attachments, so content from a VM never renders as a page on the console's origin. Anyone who can log in already has root in every VM through the terminal, so the file browser doesn't widen access.
- The web server runs as root (required for Firecracker operations). For production use, consider putting it behind a reverse proxy with TLS (e.g., nginx, Caddy).
