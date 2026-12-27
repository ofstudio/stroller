// Package storage owns all access to the recordings directory.
package storage

import (
	"crypto/rand"
	"errors"
	"io/fs"
	"os"
	"sort"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"
)

// Store confines recording operations to a single directory.
type Store struct {
	root *os.Root // Filesystem boundary for recording paths
	dir  *os.File // Open directory for mount and file metadata queries
}

// File describes a recording available for download.
type File struct {
	Name    string    `json:"name"`    // Filename without the .mp4 extension
	Size    int64     `json:"size"`    // File size in bytes
	Created time.Time `json:"created"` // UTC birth time or modification time when unavailable
}

// Open checks write access and pins the recording directory until Close.
func Open(path string) (*Store, error) {
	root, err := os.OpenRoot(path)
	if err != nil {
		return nil, err
	}
	d, err := root.Open(".")
	if err != nil {
		root.Close()
		return nil, err
	}
	s := &Store{root, d}
	// Check write access on the actual mount, including read-only mounts.
	name := ".stroller-" + rand.Text()
	f, err := root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err == nil {
		f.Close()
		err = root.Remove(name)
	}
	if err != nil {
		s.Close()
		return nil, err
	}
	return s, nil
}

// Close releases both directory handles after all recordings have stopped.
func (s *Store) Close() { s.dir.Close(); s.root.Close() }

// Free returns the number of bytes available to this process on the recording volume.
func (s *Store) Free() (uint64, error) {
	var stat syscall.Statfs_t
	if err := syscall.Fstatfs(int(s.dir.Fd()), &stat); err != nil {
		return 0, err
	}
	return uint64(stat.Bavail) * uint64(stat.Bsize), nil
}

// ValidName checks a single filename component and reserves space for the .mp4 suffix.
func ValidName(name string) bool {
	return name != "" && len(name) <= 251 && utf8.ValidString(name) && name == strings.TrimSpace(name) &&
		!strings.HasPrefix(name, ".") && !strings.ContainsAny(name, "/\\") &&
		!strings.HasSuffix(strings.ToLower(name), ".mp4") && strings.IndexFunc(name, unicode.IsControl) < 0
}

// Create opens a new MP4 for writing and returns fs.ErrExist if its name is taken.
func (s *Store) Create(name string) (*os.File, error) {
	if !ValidName(name) {
		return nil, fs.ErrInvalid
	}
	return s.root.OpenFile(name+".mp4", os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
}

// Read opens a regular recording file without following symlinks or accepting hard links.
func (s *Store) Read(name string) (*os.File, error) {
	if !ValidName(name) {
		return nil, fs.ErrInvalid
	}
	// Root can resolve an internal symlink even with O_NOFOLLOW.
	entry, err := s.root.Lstat(name + ".mp4")
	if err != nil {
		return nil, err
	}
	if !entry.Mode().IsRegular() {
		return nil, fs.ErrNotExist
	}
	f, err := s.root.OpenFile(name+".mp4", os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil || !os.SameFile(entry, info) || !info.Mode().IsRegular() || info.Sys().(*syscall.Stat_t).Nlink != 1 {
		f.Close()
		return nil, fs.ErrNotExist
	}
	return f, nil
}

// Remove deletes a recording only if it still refers to the expected file.
func (s *Store) Remove(name string, expected fs.FileInfo) error {
	if !ValidName(name) {
		return fs.ErrInvalid
	}
	info, err := s.root.Lstat(name + ".mp4")
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || !os.SameFile(info, expected) {
		return fs.ErrNotExist
	}
	return s.root.Remove(name + ".mp4")
}

// List returns completed files newest first and total bytes including active recordings.
func (s *Store) List(active func(fs.FileInfo) bool) ([]File, int64, error) {
	entries, err := fs.ReadDir(s.root.FS(), ".")
	if err != nil {
		return nil, 0, err
	}
	files := make([]File, 0, len(entries))
	var used int64
	for _, entry := range entries {
		name, ok := strings.CutSuffix(entry.Name(), ".mp4")
		if !ok || !ValidName(name) || !entry.Type().IsRegular() {
			continue
		}
		info, err := entry.Info()
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, 0, err
		}
		if !info.Mode().IsRegular() || info.Sys().(*syscall.Stat_t).Nlink != 1 {
			continue
		}
		used += info.Size()
		if active(info) {
			continue
		}
		files = append(files, File{name, info.Size(), s.created(name, info).UTC()})
	}
	// Retain the directory listing order for equal timestamps.
	sort.SliceStable(files, func(i, j int) bool { return files[i].Created.After(files[j].Created) })
	return files, used, nil
}
