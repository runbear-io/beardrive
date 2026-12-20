//go:build !linux

package store

import "os"

const fadviseThreshold = 256 << 10

func fadviseDontNeed(f *os.File, size int64) {}
