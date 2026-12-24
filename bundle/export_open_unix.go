//go:build unix

package bundle

import (
	"os"
	"syscall"
)

// A FIFO substituted between lstat and open must not block export. The
// descriptor is validated as the same regular file before any read.
func openBundleFile(root *os.Root, name string) (*os.File, error) {
	return root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
}
