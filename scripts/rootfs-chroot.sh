#!/bin/sh
#
# rootfs-chroot.sh - Run a command inside a root filesystem directory, as root,
# without changing the host's mounts
#
# Usage: rootfs-chroot.sh <rootfs-dir> <command> [args...]
#
# Used by the build-*rootfs.sh scripts, and embedded in vmm for 'vmm image
# import' (scripts/embed.go), so it may also run as 'sh -c' with no file.
#
# Never bind-mount the host's /dev into a rootfs instead. systemd makes /dev a
# shared mount, so whatever is then mounted or unmounted below the copy also
# happens on the host: two overlapping imports used to unmount its /dev/pts.
# Here the mounts are in a private mount namespace, and the command gets its
# own small /dev without the host's disks. The kernel removes the mounts and
# kills anything the command left running once it ends, even if it is killed.
#
# This is not a sandbox: the command is still root on the host's kernel.
#
# Requires: root, unshare (util-linux), mount, mknod, chroot

set -eu

if [ $# -lt 2 ]; then
    echo "Usage: rootfs-chroot.sh <rootfs-dir> <command> [args...]" >&2
    exit 2
fi

# shellcheck disable=SC2016 # expanded by the inner shell
inside='
set -eu
root=$1
shift

for dir in dev proc sys; do
    # mount would follow a symlink out of the rootfs
    if [ -L "$root/$dir" ] || [ ! -d "$root/$dir" ]; then
        echo "/$dir in the image is not a directory" >&2
        exit 1
    fi
done

mount -t tmpfs -o mode=755,nosuid,noexec tmpfs "$root/dev"
mknod -m 666 "$root/dev/null" c 1 3
mknod -m 666 "$root/dev/zero" c 1 5
mknod -m 666 "$root/dev/full" c 1 7
mknod -m 666 "$root/dev/random" c 1 8
mknod -m 666 "$root/dev/urandom" c 1 9
mknod -m 666 "$root/dev/tty" c 5 0
# mknod -m is not subject to the umask, mkdir is
mkdir -m 755 "$root/dev/pts"
mkdir -m 1777 "$root/dev/shm"
mount -t devpts -o newinstance,nosuid,noexec,ptmxmode=0666,mode=620,gid=5 devpts "$root/dev/pts"
ln -s pts/ptmx "$root/dev/ptmx"
ln -s /proc/self/fd "$root/dev/fd"
ln -s /proc/self/fd/0 "$root/dev/stdin"
ln -s /proc/self/fd/1 "$root/dev/stdout"
ln -s /proc/self/fd/2 "$root/dev/stderr"
mount -t proc -o nosuid,nodev,noexec proc "$root/proc"
mount -t sysfs -o ro,nosuid,nodev,noexec sysfs "$root/sys"

chroot "$root" "$@"
exit 0 # so that the shell stays PID 1 rather than exec chroot
'

exec unshare --mount --propagation private --pid --fork --kill-child \
    sh -c "$inside" rootfs-chroot "$@"
