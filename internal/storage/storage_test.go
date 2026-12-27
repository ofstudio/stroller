package storage

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestStorage checks filename limits, exclusive creation and isolation from linked files.
func TestStorage(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if n, err := s.Free(); err != nil || n == 0 {
		t.Fatal(n, err)
	}
	for _, name := range []string{"", "..", "../x", "/x", "x/y", "x\\y", "a\n", "x.MP4", ".hidden", " x", strings.Repeat("э", 126)} {
		if _, err := s.Create(name); !errors.Is(err, fs.ErrInvalid) {
			t.Errorf("accepted %q: %v", name, err)
		}
		if _, err := s.Read(name); !errors.Is(err, fs.ErrInvalid) {
			t.Errorf("read %q: %v", name, err)
		}
	}
	const name = "Тест №1 🎬"
	f, err := s.Create(name)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.WriteString("video"); err != nil {
		t.Fatal(err)
	}
	f.Close()
	if _, err = s.Create(name); !errors.Is(err, fs.ErrExist) {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "other")
	if err = os.WriteFile(outside, []byte("secret"), 0600); err != nil {
		t.Fatal(err)
	}
	if err = os.Symlink(outside, filepath.Join(dir, "link.mp4")); err != nil {
		t.Fatal(err)
	}
	if err = os.Symlink(name+".mp4", filepath.Join(dir, "internal.mp4")); err != nil {
		t.Fatal(err)
	}
	if err = os.Link(outside, filepath.Join(dir, "hard.mp4")); err != nil {
		t.Fatal(err)
	}
	if err = os.Mkdir(filepath.Join(dir, "folder.mp4"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"link", "internal", "hard", "folder"} {
		if _, err = s.Read(bad); err == nil {
			t.Errorf("read %s", bad)
		}
	}
	// Treat every regular recording as completed in this store-only test.
	files, used, err := s.List(func(fs.FileInfo) bool { return false })
	if err != nil || used != 5 || len(files) != 1 || files[0].Name != name || files[0].Created.IsZero() {
		t.Fatal(files, used, err)
	}
	r, err := s.Read(name)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	info, _ := r.Stat()
	if err = s.Remove("link", info); err == nil {
		t.Fatal("removed symlink")
	}
	if err = s.Remove(name, info); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Read(name); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
}
