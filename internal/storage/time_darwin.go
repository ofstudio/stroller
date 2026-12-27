package storage

import (
	"io/fs"
	"syscall"
	"time"
)

// created returns the filesystem birth time, falling back to the last modification.
func (*Store) created(_ string, info fs.FileInfo) time.Time {
	t := info.Sys().(*syscall.Stat_t).Birthtimespec
	if t.Sec <= 0 {
		return info.ModTime()
	}
	return time.Unix(t.Sec, t.Nsec)
}
