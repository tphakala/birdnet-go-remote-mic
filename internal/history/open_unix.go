//go:build unix

package history

import "syscall"

// openFlags keep an open from following a link or waiting on a FIFO swapped in
// for the file.
const openFlags = syscall.O_NOFOLLOW | syscall.O_NONBLOCK
