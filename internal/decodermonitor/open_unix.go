//go:build linux || darwin

package decodermonitor

import "syscall"

// openNonblock keeps open from waiting for a writer when a private path is a
// FIFO; readPrivate then rejects anything that is not a regular file.
const openNonblock = syscall.O_NONBLOCK
