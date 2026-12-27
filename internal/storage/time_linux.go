package storage

import (
	"io/fs"
	"runtime"
	"syscall"
	"time"
	"unsafe"
)

// statxResult mirrors the Linux statx layout through the birth timestamp.
type statxResult struct {
	Mask uint32    // Fields returned by the kernel
	_    [76]byte  // Unused fields before stx_btime
	Sec  int64     // Birth time in Unix seconds
	Nsec uint32    // Fractional birth time in nanoseconds
	_    [164]byte // Remaining bytes of the 256-byte kernel result
}

// created queries statx for the birth time on supported Linux targets.
// Falls back to modification time on older kernels and unsupported filesystems.
func (s *Store) created(name string, info fs.FileInfo) time.Time {
	var nr uintptr
	switch runtime.GOARCH {
	case "amd64":
		nr = 332
	case "arm64":
		nr = 291
	default:
		return info.ModTime()
	}
	const btime = 0x800
	const noFollow = 0x100
	var stat statxResult
	path, err := syscall.BytePtrFromString(name + ".mp4")
	if err != nil {
		return info.ModTime()
	}
	_, _, errno := syscall.Syscall6(nr, s.dir.Fd(), uintptr(unsafe.Pointer(path)), noFollow, btime, uintptr(unsafe.Pointer(&stat)), 0)
	runtime.KeepAlive(s.dir)
	if errno != 0 || stat.Mask&btime == 0 {
		return info.ModTime()
	}
	return time.Unix(stat.Sec, int64(stat.Nsec))
}
