//go:build linux

package main

import (
	"os"
	"syscall"
)

// fallocFlKeepSize is FALLOC_FL_KEEP_SIZE: reserve disk blocks without changing
// the file size, so the file can still be filled with append-only writes.
const fallocFlKeepSize = 0x01

// preallocate reserves size bytes of disk space for f (best effort). The file
// size stays unchanged thanks to FALLOC_FL_KEEP_SIZE. Filesystems that do not
// support fallocate return an error; callers ignore it and continue uploading.
func preallocate(f *os.File, size int64) error {
	if size <= 0 {
		return nil
	}
	return syscall.Fallocate(int(f.Fd()), fallocFlKeepSize, 0, size)
}
