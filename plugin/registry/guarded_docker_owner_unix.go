//go:build linux || darwin

package registry

import (
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

const guardedDockerPrivateSupported = true

func guardedDockerOwner(info os.FileInfo, singleLink bool) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && st != nil && int64(st.Uid) == int64(os.Geteuid()) && (!singleLink || st.Nlink == 1)
}

// Nonblocking no-follow open is necessary even after Lstat: a replaced FIFO
// must not stall the owner before an actual guarded effect.
func guardedDockerOpenConfig(root *os.Root) (*os.File, error) {
	// os.Root.OpenFile resolves in-root symlinks itself before the final open.
	// Open the held root directory and use its descriptor directly so the
	// kernel applies O_NOFOLLOW to the exact config.json directory entry.
	dir, err := root.Open(".")
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	fd, err := unix.Openat(int(dir.Fd()), "config.json", unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), "config.json"), nil
}
