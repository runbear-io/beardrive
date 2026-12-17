//go:build linux

package store

import (
	"os"

	"golang.org/x/sys/unix"
)

const fadviseThreshold = 256 << 10

func fadviseDontNeed(f *os.File, size int64) {
	if f == nil || size < fadviseThreshold {
		return
	}
	_ = unix.Fadvise(int(f.Fd()), 0, size, unix.FADV_DONTNEED)
}
