package recorder

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ofstudio/stroller/internal/storage"
)

const source = "https://example.invalid/stream.m3u8"

// newManager creates an isolated store with a controllable recording process.
func newManager(t *testing.T) *Manager {
	t.Helper()
	store, err := storage.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	m := New(store, 100)
	t.Cleanup(m.Close)
	// Keep the destination open until the test requests a stop.
	m.run = func(ctx context.Context, url string, file, logs io.Writer) error {
		_, _ = io.WriteString(logs, "fetching "+url)
		_, _ = io.WriteString(file, "data")
		<-ctx.Done()
		return nil
	}
	return m
}

// TestLifecycle checks name conflicts, file protection and changes to a running timer.
func TestLifecycle(t *testing.T) {
	// Advance the server clock without waiting for real minutes.
	synctest.Test(t, func(t *testing.T) {
		m := newManager(t)
		mins := 2
		r, err := m.Start(Request{"Запись", source, &mins})
		if err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		detail, err := m.Detail(r.ID)
		if err != nil || detail.State != "recording" || detail.Size != 4 || detail.Log != "fetching [URL]" {
			t.Fatal(detail, err)
		}
		if _, err = m.Start(Request{r.Name, source, nil}); !errors.Is(err, fs.ErrExist) {
			t.Fatal(err)
		}
		if err = m.Delete(r.Name); err != ErrActive {
			t.Fatal(err)
		}
		if _, _, err = m.Download(r.Name); err != ErrActive {
			t.Fatal(err)
		}
		s, err := m.Status()
		if err != nil || len(s.Active) != 1 || len(s.Files) != 0 || s.Used != 4 || s.Active[0].URL != "" {
			t.Fatal(s, err)
		}
		time.Sleep(time.Minute)
		if err = m.Timer(r.ID, &mins); err != nil {
			t.Fatal(err)
		}
		time.Sleep(90 * time.Second)
		d, err := m.Detail(r.ID)
		if err != nil || time.Until(*d.Deadline) != 30*time.Second {
			t.Fatal(d, err)
		}
		if err = m.Timer(r.ID, nil); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Minute)
		if d, err = m.Detail(r.ID); err != nil || d.Deadline != nil {
			t.Fatal(d, err)
		}
		if err = m.Timer(r.ID, &mins); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Minute)
		synctest.Wait()
		s, err = m.Status()
		if err != nil || len(s.Files) != 1 || len(s.Active) != 0 || len(s.Events) != 1 || s.Events[0].Reason != "timer" {
			t.Fatal(s, err)
		}
		f, info, err := m.Download(r.Name)
		if err != nil || info.Size() != 4 {
			t.Fatal(info, err)
		}
		f.Close()
		if err = m.Delete(r.Name); err != nil {
			t.Fatal(err)
		}
		if err = m.Stop(r.ID); err != fs.ErrNotExist {
			t.Fatal(err)
		}
	})
}

// TestDiskReserve checks that an insufficient or unknown reserve stops all jobs and blocks new ones.
func TestDiskReserve(t *testing.T) {
	// Drive the monitor through several disk conditions on a simulated clock.
	synctest.Test(t, func(t *testing.T) {
		m := newManager(t)
		var free atomic.Uint64
		free.Store(100)
		// Expose reserve changes to the monitor without touching the actual disk.
		m.free = func() (uint64, error) { return free.Load(), nil }
		for _, name := range []string{"a", "b"} {
			if _, err := m.Start(Request{name, source, nil}); err != nil {
				t.Fatal(err)
			}
		}
		synctest.Wait()
		free.Store(99)
		time.Sleep(time.Second)
		synctest.Wait()
		s, err := m.Status()
		if err != nil || len(s.Active) != 0 || len(s.Files) != 2 || len(s.Events) != 2 || s.Events[0].Reason != "disk" {
			t.Fatal(s, err)
		}
		req := Request{"c", source, nil}
		if _, err = m.Start(req); err != ErrSpace {
			t.Fatal(err)
		}
		free.Store(100)
		if _, err = m.Start(req); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		m.mu.Lock()
		// Simulate a mount that no longer reports free space.
		m.free = func() (uint64, error) { return 0, fs.ErrPermission }
		m.mu.Unlock()
		time.Sleep(time.Second)
		synctest.Wait()
		s, err = m.Status()
		if err != nil || !s.DiskError || len(s.Active) > 0 {
			t.Fatal(s, err)
		}
		if _, err = m.Start(req); err != ErrSpace {
			t.Fatal(err)
		}
	})
}

// TestConcurrentStartAndStop races requests for one filename and checks that only one can start.
func TestConcurrentStartAndStop(t *testing.T) {
	m := newManager(t)
	winners := make(chan string, 10)
	var wg sync.WaitGroup
	for range 10 {
		// Compete for the same recording name.
		wg.Go(func() {
			r, err := m.Start(Request{"one", source, nil})
			if err == nil {
				winners <- r.ID
			} else if !errors.Is(err, fs.ErrExist) {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if len(winners) != 1 {
		t.Fatalf("%d recordings", len(winners))
	}
	id := <-winners
	for range 10 {
		// Exercise reads while several clients request a stop.
		wg.Go(func() { _, _ = m.Status(); _ = m.Stop(id); _, _ = m.Detail(id) })
	}
	wg.Wait()
}

// TestInvalidRequestsAndFailedStart checks validation and cleanup when the source produces no data.
func TestInvalidRequestsAndFailedStart(t *testing.T) {
	// Wait for the failed start to finish before checking the directory.
	synctest.Test(t, func(t *testing.T) {
		m := newManager(t)
		for _, url := range []string{"", "https:///x", "http://user:pass@host/", "http://x/ --output", "file:///tmp/x", "--help", "hls://file:///tmp/a"} {
			if _, err := m.Start(Request{"a", url, nil}); err != fs.ErrInvalid {
				t.Errorf("%s: %v", url, err)
			}
		}
		zero := 0
		if _, err := m.Start(Request{"a", source, &zero}); err != fs.ErrInvalid {
			t.Fatal(err)
		}
		// Simulate a source failure before any bytes arrive.
		m.run = func(context.Context, string, io.Writer, io.Writer) error { return io.ErrUnexpectedEOF }
		if _, err := m.Start(Request{"a", source, nil}); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		s, err := m.Status()
		if err != nil || len(s.Files) != 0 || len(s.Events) != 1 || s.Events[0].Reason != "error" {
			t.Fatal(s, err)
		}
		if _, err = m.store.Read("a"); !errors.Is(err, fs.ErrNotExist) {
			t.Fatal(err)
		}
	})
}

// TestLogLimits checks independent byte and line limits on diagnostics.
func TestLogLimits(t *testing.T) {
	var buf logBuffer
	buf.Write([]byte(strings.Repeat("x", 70000)))
	if len(buf.String()) != 64<<10 {
		t.Fatal("unbounded buffer")
	}
	buf.Write([]byte(strings.Repeat("line\n", 250)))
	if strings.Count(buf.String(), "line") != 200 {
		t.Fatal("incorrect line limit")
	}
}
