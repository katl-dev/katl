package generation

import "golang.org/x/sys/unix"

// exchangeDirs atomically swaps two existing directories. Tests replace it to
// interrupt a switch.
var exchangeDirs = func(a, b string) error {
	return unix.Renameat2(unix.AT_FDCWD, a, unix.AT_FDCWD, b, unix.RENAME_EXCHANGE)
}
