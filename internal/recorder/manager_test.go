package recorder

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ofstudio/stroller/internal/storage"
)

const source = "https://example.invalid/stream.m3u8"

// newManager creates an isolated store and captures server events for inspection after synctest.Wait.
func newManager(t *testing.T) (*Manager, *bytes.Buffer) {
	t.Helper()
	store, err := storage.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	var events bytes.Buffer
	m := New(store, 100, slog.New(slog.NewTextHandler(&events, nil)))
	t.Cleanup(m.Close)
	// Keep the destination open until the test requests a stop.
	m.run = func(ctx context.Context, url string, file, logs io.Writer, log *slog.Logger) error {
		_, _ = io.WriteString(logs, "fetching "+url)
		_, _ = io.WriteString(file, "data")
		<-ctx.Done()
		return ctx.Err()
	}
	return m, &events
}

// TestLifecycle checks name conflicts, file protection and changes to a running timer.
func TestLifecycle(t *testing.T) {
	// Advance the server clock without waiting for real minutes.
	synctest.Test(t, func(t *testing.T) {
		m, events := newManager(t)
		mins := 2
		r, err := m.Start(Request{"Запись", source + "?token=private", &mins})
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
		// All job events share an ID even when cancellation ends the source with an error.
		for line := range strings.Lines(events.String()) {
			if strings.Contains(line, "[recorder]") && !strings.Contains(line, "recording_id="+r.ID) {
				t.Fatal(line)
			}
		}
		for _, want := range []string{"timer updated", "previous_deadline=", "timer cleared", "reason=timer", "size_bytes=4"} {
			if !strings.Contains(events.String(), want) {
				t.Fatalf("missing %q in %s", want, events)
			}
		}
		if strings.Contains(events.String(), "level=ERROR") || strings.Contains(events.String(), source) || strings.Contains(events.String(), "private") {
			t.Fatal("unexpected failure or source details in server log")
		}
	})
}

// TestZeroReserve checks that zero disables the threshold but preserves disk error handling.
func TestZeroReserve(t *testing.T) {
	m, _ := newManager(t)
	m.mu.Lock()
	m.min = 0
	// Report no free bytes without filling the test volume.
	m.free = func() (uint64, error) { return 0, nil }
	m.mu.Unlock()
	if _, err := m.Start(Request{"test", source, nil}); err != nil {
		t.Fatal(err)
	}
	s, err := m.Status()
	if err != nil || s.DiskError || s.MinFree != 0 || len(s.Active) != 1 || s.Active[0].State == "stopping" {
		t.Fatal(s, err)
	}
	m.mu.Lock()
	// Simulate a volume that can no longer be queried.
	m.free = func() (uint64, error) { return 0, fs.ErrPermission }
	m.mu.Unlock()
	if _, err := m.Start(Request{"another", source, nil}); err != ErrSpace {
		t.Fatal(err)
	}
}

// TestDiskReserve checks that an insufficient or unknown reserve stops all jobs and blocks new ones.
func TestDiskReserve(t *testing.T) {
	// Drive the monitor through several disk conditions on a simulated clock.
	synctest.Test(t, func(t *testing.T) {
		m, events := newManager(t)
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
		// The monitor, dashboard and rejected start must share one alert per transition.
		for _, want := range []string{"disk reserve breached", "disk reserve restored", "free space check failed"} {
			if strings.Count(events.String(), want) != 1 {
				t.Fatalf("expected one %q in %s", want, events)
			}
		}
	})
}

// TestConcurrentStartAndStop races requests for one filename and checks that only one can start.
func TestConcurrentStartAndStop(t *testing.T) {
	m, _ := newManager(t)
	winners := make(chan string, 10)
	var wg sync.WaitGroup
	for range 10 {
		// Compete for the same recording name.
		wg.Go(func() {
			_ = m.Recent()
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
	if !slices.Equal(m.Recent(), []string{source}) {
		t.Fatal(m.Recent())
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
		m, events := newManager(t)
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
		m.run = func(context.Context, string, io.Writer, io.Writer, *slog.Logger) error { return io.ErrUnexpectedEOF }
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
		if strings.Count(events.String(), "level=ERROR") != 1 || !strings.Contains(events.String(), io.ErrUnexpectedEOF.Error()) {
			t.Fatal(events)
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

// TestStatusDuringStop verifies a blocked scan neither delays Stop nor publishes a stale file list.
func TestStatusDuringStop(t *testing.T) {
	m, _ := newManager(t)
	r, err := m.Start(Request{"slow", source, nil})
	if err != nil {
		t.Fatal(err)
	}
	scanning, resume := make(chan struct{}), make(chan struct{})
	var once sync.Once
	// Hold the first listing until the job has actually left the active set.
	m.list = func(active func(fs.FileInfo) bool) ([]storage.File, int64, error) {
		files, used, err := m.store.List(active)
		// Retries should see the final file without blocking.
		once.Do(func() { close(scanning); <-resume })
		return files, used, err
	}
	result := make(chan Status, 1)
	// Request the dashboard concurrently with a manual stop.
	go func() {
		status, err := m.Status()
		if err != nil {
			t.Error(err)
		}
		result <- status
	}()
	<-scanning
	stopped := make(chan struct{})
	// Wait for finalization as well as acceptance of the stop request.
	go func() {
		defer close(stopped)
		if err := m.Stop(r.ID); err != nil {
			t.Error(err)
			return
		}
		for {
			if _, err := m.Detail(r.ID); err != nil {
				return
			}
			time.Sleep(time.Millisecond)
		}
	}()
	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Error("directory scan blocked stop")
	}
	close(resume)
	if s := <-result; len(s.Active) != 0 || len(s.Files) != 1 || len(s.Events) != 1 {
		t.Fatal(s)
	}
}

// TestFinalizationFailure preserves an independent failure after a requested stop.
func TestFinalizationFailure(t *testing.T) {
	for reason, failure := range map[string]error{"codec": errMux, "disk": syscall.ENOSPC, "error": io.ErrUnexpectedEOF} {
		// Drive the timer and manual cancel paths deterministically.
		synctest.Test(t, func(t *testing.T) {
			m, events := newManager(t)
			// Fail only after cancellation, simulating a failed final fragment.
			m.run = func(ctx context.Context, _ string, file, _ io.Writer, _ *slog.Logger) error {
				io.WriteString(file, "partial")
				<-ctx.Done()
				return failure
			}
			minutes := 1
			r, err := m.Start(Request{"partial", source, &minutes})
			if err != nil {
				t.Fatal(err)
			}
			stop := "manual"
			if reason == "disk" {
				stop = "timer"
				time.Sleep(time.Minute)
			} else if err := m.Stop(r.ID); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
			s, err := m.Status()
			if err != nil || len(s.Files) != 1 || len(s.Events) != 1 || s.Events[0].Reason != reason {
				t.Fatal(s, err)
			}
			for _, want := range []string{"level=ERROR", "stop_reason=" + stop, failure.Error()} {
				if !strings.Contains(events.String(), want) {
					t.Fatal(events)
				}
			}
		})
	}
}

// TestRecent checks acceptance order, deduplication and eviction even when the source fails.
func TestRecent(t *testing.T) {
	// Wait for each failed recording to release the same filename.
	synctest.Test(t, func(t *testing.T) {
		m, _ := newManager(t)
		// Simulate failure before any media arrives.
		m.run = func(context.Context, string, io.Writer, io.Writer, *slog.Logger) error { return io.ErrUnexpectedEOF }
		if len(m.Recent()) != 0 {
			t.Fatal("unexpected initial history")
		}
		for _, key := range []string{"a", "b", "c", "d", "e", "f", "g", "h", "b", "B"} {
			if _, err := m.Start(Request{"show", source + "?" + key, nil}); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
		}
		if _, err := m.Start(Request{"", source, nil}); err == nil {
			t.Fatal("accepted invalid request")
		}
		want := []string{source + "?B", source + "?b", source + "?h", source + "?g", source + "?f", source + "?e", source + "?d"}
		got := m.Recent()
		if !slices.Equal(got, want) {
			t.Fatal(got)
		}
		got[0] = "changed"
		if !slices.Equal(m.Recent(), want) {
			t.Fatal("shared history storage")
		}
	})
}
