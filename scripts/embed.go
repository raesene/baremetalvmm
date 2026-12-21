// Package scripts embeds the shell scripts that vmm itself runs.
package scripts

import _ "embed"

// RootfsChroot is rootfs-chroot.sh, to run with sh -c.
//
//go:embed rootfs-chroot.sh
var RootfsChroot string
