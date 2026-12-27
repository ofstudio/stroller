package recorder

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"time"
	"unicode/utf8"
)

const (
	reconnectWindow = 5 * time.Minute
	reconnectDelay  = 10 * time.Second
)

var errReconnect = errors.New("stream did not resume within five minutes")

// retryName preserves the numeric suffix even at the filesystem's byte limit.
func retryName(base string, number int) string {
	suffix := fmt.Sprintf("-retry-%03d", number)
	for len(base)+len(suffix)+len(".mp4") > 255 {
		_, size := utf8.DecodeLastRuneInString(base)
		base = base[:len(base)-size]
	}
	return base + suffix
}

// capture runs one source at a time. Only actual MP4 output earns a fresh retry window.
func (m *Manager) capture(ctx context.Context, j *job) error {
	var deadline time.Time
	var attempt int
	var last *sourceError
	for {
		if attempt > 0 && ctx.Err() != nil {
			return ctx.Err()
		}
		if attempt > 0 && !time.Now().Before(deadline) {
			if last != nil {
				return &sourceError{error: errReconnect, fields: last.fields}
			}
			return errReconnect
		}
		log := j.log.With("file", j.Name+".mp4", "attempt", attempt)
		var err error
		if attempt > 0 {
			log.Info("[recorder] reconnecting")
			fmt.Fprintf(&j.logs, "\n[recorder] Reconnecting, attempt %d\n", attempt)
			err = m.retry(ctx, j, deadline, log)
		} else {
			err = m.run(ctx, j.URL, j.file, &j.logs, log)
		}
		var failure *sourceError
		if err != nil && !errors.As(err, &failure) {
			return err
		}
		// An unavailable source is expected when a stop coincides with a retry.
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if j.file != nil {
			info, statErr := j.file.Stat()
			if statErr != nil {
				return fmt.Errorf("%w: %w", errWrite, statErr)
			}
			if info.Size() == 0 {
				return err
			}
			deadline = time.Now().Add(reconnectWindow)
			if err := m.beginReconnect(j, deadline); err != nil {
				return err
			}
			attempt = 0
			last = nil
			log.Warn("[recorder] stream interrupted", "size_bytes", info.Size(), "reconnect_deadline", deadline)
		}
		if failure != nil {
			last = failure
		}
		if attempt > 0 {
			// Wake at expiry even when the next retry would be later.
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(min(time.Until(deadline), reconnectDelay)):
			}
		}
		attempt++
	}
}

// retry bounds the wait for the first MP4 bytes, leaving a resumed stream under job control.
func (m *Manager) retry(ctx context.Context, j *job, deadline time.Time, log *slog.Logger) error {
	left := time.Until(deadline)
	if left <= 0 {
		return nil
	}
	attempt, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	// Interrupt blocked probes and media processes even when no Write occurs.
	timer := time.AfterFunc(left, func() { cancel(errReconnect) })
	defer timer.Stop()
	dst := &retryWriter{manager: m, job: j, deadline: deadline, timer: timer}
	err := m.run(attempt, j.URL, dst, &j.logs, log)
	if err == context.Canceled && context.Cause(attempt) == errReconnect {
		// Let capture report expiry with the last completed source diagnostics.
		return nil
	}
	return err
}

// beginReconnect publishes the closed part immediately and keeps the original timer running.
func (m *Manager) beginReconnect(j *job, deadline time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if j.stopReason != "" {
		return context.Canceled
	}
	err := j.file.Close()
	j.file, j.info = nil, nil
	m.revision++
	if err != nil {
		return fmt.Errorf("%w: %w", errWrite, err)
	}
	j.part++
	j.Name = retryName(j.base, j.part)
	j.State = "reconnecting"
	j.ReconnectDeadline = &deadline
	return nil
}

// retryWriter creates the next part only when FFmpeg actually produces data.
// Each attempt has one output pump, joined before capture inspects the result.
type retryWriter struct {
	manager  *Manager    // Serializes file creation with status and deletion
	job      *job        // Owner of the current part
	deadline time.Time   // Exclusive cutoff for the first nonempty write
	timer    *time.Timer // Cancel this attempt unless the first write stops the timer
}

// Write skips occupied names atomically and leaves failed connections without a file.
func (w *retryWriter) Write(p []byte) (int, error) {
	m, j := w.manager, w.job
	if j.file != nil {
		return j.file.Write(p)
	}
	if len(p) == 0 {
		return 0, nil
	}
	// Stop arbitrates with the timeout callback. Check the clock too in case it runs late.
	if !time.Now().Before(w.deadline) || !w.timer.Stop() {
		return len(p), nil
	}
	if err := w.create(); err != nil {
		return 0, err
	}
	if j.file == nil {
		// Discard late output after a stop during reconnection.
		return len(p), nil
	}
	n, err := j.file.Write(p)
	if n > 0 {
		m.mu.Lock()
		if j.stopReason == "" {
			j.State = "recording"
			j.ReconnectDeadline = nil
			j.log.Info("[recorder] recording resumed", "file", j.Name+".mp4")
		}
		m.mu.Unlock()
	}
	return n, err
}

// create reserves the next free filename unless cancellation won the race.
func (w *retryWriter) create() error {
	m, j := w.manager, w.job
	m.mu.Lock()
	defer m.mu.Unlock()
	if j.stopReason != "" {
		return nil
	}
	for {
		file, err := m.store.Create(j.Name)
		if errors.Is(err, fs.ErrExist) {
			j.part++
			j.Name = retryName(j.base, j.part)
			continue
		}
		if err != nil {
			return err
		}
		info, err := file.Stat()
		if err != nil {
			file.Close()
			return err
		}
		j.file, j.info = file, info
		m.revision++
		return nil
	}
}
