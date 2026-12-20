package main

import "golang.org/x/sys/unix"

// fionread is the ioctl that reports the bytes queued in a pipe:
// FIONREAD, which Linux also names TIOCINQ.
const fionread = unix.TIOCINQ
