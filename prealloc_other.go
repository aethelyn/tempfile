//go:build !linux

package main

import "os"

// preallocate is a no-op on platforms without fallocate; uploads still stream
// append-only, they just do not reserve blocks up front.
func preallocate(f *os.File, size int64) error { return nil }
