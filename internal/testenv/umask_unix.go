//go:build unix

package testenv

import "syscall"

// clearSharedWriteUmask keeps test directories private enough to hold secret
// files, which are refused under a group-writable parent.
func clearSharedWriteUmask() { syscall.Umask(0o022) }
