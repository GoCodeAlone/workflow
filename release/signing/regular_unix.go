//go:build unix

package signing

import "syscall"

// Do not block on a FIFO substituted between Lstat and the descriptor open.
const regularReadFlags = syscall.O_RDONLY | syscall.O_NOFOLLOW | syscall.O_NONBLOCK
