package recorder

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ofstudio/stroller/internal/storage"
)

// TestReconnectParts exercises repeated outages, immediate file access and collision handling.
func TestReconnectParts(t *testing.T) {
	// Drive two distinct recovery windows without real sleeps.
	synctest.Test(t, func(t *testing.T) {
		m, _ := newManager(t)
		existing, err := m.store.Create("show-retry-001")
		if err != nil {
			t.Fatal(err)
		}
		existing.Close()
		start := time.Now()
		first := true
		// The original ends normally. A brief recovery near expiry then fails mid-stream.
		m.run = func(ctx context.Context, _ string, dst, _ io.Writer, _ *slog.Logger) error {
			elapsed := time.Since(start)
			if first {
				first = false
				_, err := io.WriteString(dst, "video")
				return err
			}
			if elapsed == 290*time.Second || elapsed == 581*time.Second {
				if elapsed == 290*time.Second {
					time.Sleep(time.Second)
				}
				if _, err := io.WriteString(dst, "more"); err != nil {
					return err
				}
				if elapsed == 581*time.Second {
					<-ctx.Done()
					return ctx.Err()
				}
			}
			return &sourceError{error: io.ErrUnexpectedEOF}
		}
		r, err := m.Start(Request{"show", source, nil})
		if err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		d, err := m.Detail(r.ID)
		if err != nil || d.State != "reconnecting" || d.Size != 0 || d.ReconnectDeadline == nil || time.Until(*d.ReconnectDeadline) != 5*time.Minute {
			t.Fatal(d, err)
		}
		f, info, err := m.Download("show")
		if err != nil || info.Size() != 5 {
			t.Fatal(err)
		}
		f.Close()
		// A later user launch must stay ahead of the reconnecting source.
		m.mu.Lock()
		m.remember(source + "?new")
		m.mu.Unlock()
		if err := m.Delete("show"); err != nil {
			t.Fatal(err)
		}
		time.Sleep(295 * time.Second)
		synctest.Wait()
		d, err = m.Detail(r.ID)
		if err != nil || d.Name != "show-retry-003" || d.ReconnectDeadline == nil || time.Until(*d.ReconnectDeadline) != 296*time.Second {
			t.Fatal(d, err)
		}
		time.Sleep(290 * time.Second)
		synctest.Wait()
		d, err = m.Detail(r.ID)
		if err != nil || d.State != "recording" || d.Name != "show-retry-003" || d.Size != 4 || d.ReconnectDeadline != nil || !d.Started.Equal(start) {
			t.Fatal(d, err)
		}
		s, err := m.Status()
		if err != nil || len(s.Files) != 2 || len(s.Events) != 0 || s.Used != 8 {
			t.Fatal(s, err)
		}
		if recent := m.Recent(); len(recent) != 2 || recent[0] != source+"?new" {
			t.Fatal(recent)
		}
		if err := m.Delete(d.Name); !errors.Is(err, ErrActive) {
			t.Fatal(err)
		}
	})
}

// TestReconnectLimits checks cancellation in the retry delay and excludes attempts at the deadline.
func TestReconnectLimits(t *testing.T) {
	for _, reason := range []string{"manual", "timer", "disk", "reconnect_failed"} {
		// Keep the source offline after a single nonempty part.
		t.Run(reason, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m, _ := newManager(t)
				var attempts atomic.Int32
				// Only the first call writes media.
				m.run = func(ctx context.Context, _ string, dst, _ io.Writer, _ *slog.Logger) error {
					if attempts.Add(1) == 1 {
						_, _ = io.WriteString(dst, "video")
					}
					return &sourceError{error: io.ErrUnexpectedEOF}
				}
				req := Request{Name: "show", URL: source}
				minutes := 1
				if reason == "timer" {
					req.Minutes = &minutes
				}
				r, err := m.Start(req)
				if err != nil {
					t.Fatal(err)
				}
				synctest.Wait()
				if attempts.Load() != 2 {
					t.Fatal(attempts.Load())
				}
				switch reason {
				case "manual":
					if err := m.Stop(r.ID); err != nil {
						t.Fatal(err)
					}
				case "timer":
					time.Sleep(time.Minute)
				case "disk":
					m.mu.Lock()
					m.min = ^uint64(0)
					m.mu.Unlock()
					m.checkDisk()
				case "reconnect_failed":
					time.Sleep(5 * time.Minute)
				}
				synctest.Wait()
				s, err := m.Status()
				if err != nil || len(s.Active) != 0 || len(s.Files) != 1 || len(s.Events) != 1 || s.Events[0].Reason != reason {
					t.Fatal(s, err)
				}
				if reason == "reconnect_failed" && attempts.Load() != 31 {
					t.Fatal(attempts.Load())
				}
			})
		})
	}
}

// TestRetryName preserves complete characters and expands beyond three digits.
func TestRetryName(t *testing.T) {
	name := retryName(strings.Repeat("я", 125), 1000)
	if !storage.ValidName(name) || !strings.HasSuffix(name, "-retry-1000") {
		t.Fatal(name)
	}
}

// TestStalledOutput verifies successful writes extend the inactivity limit.
func TestStalledOutput(t *testing.T) {
	// Simulate a live writer followed by a silent source.
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancelCause(t.Context())
		defer cancel(nil)
		// Use the same cancellation cause as the media process watchdog.
		watch := time.AfterFunc(outputTimeout, func() { cancel(errStalled) })
		defer watch.Stop()
		dst := recordingWriter{Writer: io.Discard, log: slog.Default(), watch: watch}
		time.Sleep(outputTimeout - time.Second)
		if _, err := dst.Write([]byte("video")); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Second)
		if ctx.Err() != nil {
			t.Fatal("watchdog fired during active output")
		}
		time.Sleep(outputTimeout)
		synctest.Wait()
		var failure *sourceError
		err := sourceCancellation(ctx, &logBuffer{})
		if !errors.As(err, &failure) || !errors.Is(err, errStalled) {
			t.Fatal(err)
		}
	})
}

// TestRetryDeadline checks a blocked retry, a late flush, and a timely first write.
func TestRetryDeadline(t *testing.T) {
	for _, resume := range []bool{false, true} {
		// Advance across the cutoff without waiting for wall-clock time.
		synctest.Test(t, func(t *testing.T) {
			m, _ := newManager(t)
			first := true
			start := time.Now()
			// A cancelled process may flush buffered output before returning.
			m.run = func(ctx context.Context, _ string, dst, _ io.Writer, _ *slog.Logger) error {
				if first {
					first = false
					_, err := io.WriteString(dst, "original")
					return err
				}
				if resume {
					time.Sleep(reconnectWindow - time.Millisecond)
					_, _ = io.WriteString(dst, "resumed")
				}
				<-ctx.Done()
				if !resume {
					if time.Since(start) != reconnectWindow || context.Cause(ctx) != errReconnect {
						t.Errorf("unexpected cancellation at %v: %v", time.Since(start), context.Cause(ctx))
					}
					_, _ = io.WriteString(dst, "late")
				}
				return ctx.Err()
			}
			r, err := m.Start(Request{"show", source, nil})
			if err != nil {
				t.Fatal(err)
			}
			time.Sleep(reconnectWindow + time.Second)
			synctest.Wait()
			s, err := m.Status()
			if err != nil || len(s.Files) != 1 || s.Files[0].Name != "show" {
				t.Fatal(s, err)
			}
			if resume {
				d, err := m.Detail(r.ID)
				if err != nil || d.State != "recording" || d.Size != 7 || d.ReconnectDeadline != nil {
					t.Fatal(d, err)
				}
			} else if len(s.Active) != 0 || len(s.Events) != 1 || s.Events[0].Reason != "reconnect_failed" {
				t.Fatal(s)
			}
		})
	}
}

// TestReconnectDiagnostics reports only the last safe details after the recovery window.
func TestReconnectDiagnostics(t *testing.T) {
	// Simulate different failures followed by an unresponsive source.
	synctest.Test(t, func(t *testing.T) {
		m, events := newManager(t)
		calls := 0
		// The last attempt has no diagnostics of its own.
		m.run = func(ctx context.Context, _ string, dst, _ io.Writer, _ *slog.Logger) error {
			calls++
			var logs logBuffer
			switch calls {
			case 1:
				_, _ = io.WriteString(dst, "part")
				return nil
			case 2:
				_, _ = io.WriteString(&logs, "503 Server Error: Unavailable")
			case 3, 4:
				_, _ = io.WriteString(&logs, "403 Client Error: Forbidden host='media.example' https://private.invalid")
			default:
				<-ctx.Done()
				return ctx.Err()
			}
			return sourceFailure(io.ErrUnexpectedEOF, &logs)
		}
		if _, err := m.Start(Request{"show", source, nil}); err != nil {
			t.Fatal(err)
		}
		time.Sleep(reconnectWindow)
		synctest.Wait()
		lines := events.String()
		if strings.Contains(lines, "http_status=503") || strings.Contains(lines, "private.invalid") {
			t.Fatal(lines)
		}
		_, finish, ok := strings.Cut(lines, "[recorder] recording finished")
		for _, field := range []string{"reason=reconnect_failed", "cause=http_error", "host=media.example", "http_status=403", "tool=streamlink"} {
			if !ok || strings.Count(lines, field) != 1 || !strings.Contains(finish, field) {
				t.Fatal(lines)
			}
		}
	})
}
