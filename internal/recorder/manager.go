// Package recorder coordinates concurrent recordings and the disk reserve.
package recorder

import (
	"context"
	"crypto/rand"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net/netip"
	"net/url"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"

	"github.com/ofstudio/stroller/internal/storage"
)

const recentLimit = 7

var (
	ErrSpace   = errors.New("insufficient free space")
	ErrActive  = errors.New("recording in progress")
	ErrStopped = errors.New("recorder stopped")
)

// Request describes a stream to record and its optional time limit.
type Request struct {
	Name    string `json:"name"`    // Destination name without the .mp4 extension
	URL     string `json:"url"`     // HTTP or HTTPS source passed to Streamlink
	Minutes *int   `json:"minutes"` // Initial duration in minutes, nil for unlimited recording
}

// Recording is a point-in-time view of an active recording.
type Recording struct {
	ID                string     `json:"id"`                          // Stable ID across all parts
	Name              string     `json:"name"`                        // Destination name without the .mp4 extension
	URL               string     `json:"url,omitempty"`               // Original source, omitted from the dashboard
	Started           time.Time  `json:"started"`                     // UTC time when the request was accepted
	Deadline          *time.Time `json:"deadline"`                    // Scheduled stop in UTC, nil if unlimited
	Size              int64      `json:"size"`                        // Bytes written to the recording file
	State             string     `json:"state"`                       // Current phase including reconnecting
	ReconnectDeadline *time.Time `json:"reconnectDeadline,omitempty"` // End of the current recovery window
	Log               string     `json:"log,omitempty"`               // Recent diagnostics for the detail view
}

// Event tells connected clients why a recording stopped.
type Event struct {
	ID     string `json:"id"`     // Recording ID used to deduplicate notifications
	Name   string `json:"name"`   // Recording name shown in the notification
	Reason string `json:"reason"` // Termination code translated by the client
}

// Status combines the current disk usage, recording lists and recent events.
type Status struct {
	Now       time.Time      `json:"now"`       // Server time in UTC for client timer calculations
	Free      uint64         `json:"free"`      // Bytes available to the server on the recording volume
	MinFree   uint64         `json:"minFree"`   // Free space reserved in bytes
	DiskError bool           `json:"diskError"` // Indicates that free space could not be measured
	Used      int64          `json:"used"`      // Total bytes in active and completed recordings
	Active    []Recording    `json:"active"`    // Running jobs ordered by start time, newest first
	Files     []storage.File `json:"files"`     // Recordings available for download or deletion
	Events    []Event        `json:"events"`    // Recent completions in chronological order
}

// job owns the file and cancellation state until all recording processes exit.
type job struct {
	Recording                     // Metadata shared with the client
	base       string             // Original name without a retry suffix
	part       int                // Current continuation number, zero for the original
	file       *os.File           // Open destination, nil while reconnecting
	info       fs.FileInfo        // Current part identity, nil while reconnecting
	cancel     context.CancelFunc // Stops the source and initiates MP4 finalization
	log        *slog.Logger       // Server events correlated by recording ID
	logs       logBuffer          // Bounded diagnostics from all media processes
	timer      *time.Timer        // Stop timer, nil when the recording is unlimited
	stopReason string             // First stop request, empty for natural completion
	reason     string             // Final result published to the user
}

// Manager coordinates active recordings and monitors available disk space.
// Safe for concurrent use.
type Manager struct {
	log       *slog.Logger    // Server events shared by the monitor and recording jobs
	diskState string          // Last reported disk condition under mu
	mu        sync.Mutex      // Protects job state, completion events and file transitions
	store     *storage.Store  // Recording directory owned by the application
	min       uint64          // Minimum available disk space in bytes
	jobs      map[string]*job // Active recordings by ID
	recent    []string        // Unique accepted URLs, newest first, protected by mu
	events    []Event         // Last 20 completion notifications
	done      chan struct{}   // Closed on shutdown to reject starts and stop monitoring
	wg        sync.WaitGroup  // Tracks the disk monitor and all running jobs

	revision uint64        // Protected by mu, changes on start, completion or deletion
	network  sourceNetwork // Outgoing destination policy for this manager

	list func(func(fs.FileInfo) bool) ([]storage.File, int64, error)             // Enumerates files outside mu
	free func() (uint64, error)                                                  // Reads free space in bytes from the recording volume
	run  func(context.Context, string, io.Writer, io.Writer, *slog.Logger) error // Writes MP4 data and diagnostics to separate destinations
}

// New starts a disk monitor for the supplied store. The caller must call Close before closing the store.
func New(store *storage.Store, minFree uint64, log *slog.Logger) *Manager {
	m := &Manager{
		log:   log,
		store: store,
		min:   minFree,
		jobs:  make(map[string]*job),
		done:  make(chan struct{}),
		free:  store.Free,
		list:  store.List,
	}
	m.run = m.network.record
	// Establish the initial reserve before the first dashboard request.
	m.space()
	// Enforce the reserve even when no browser is polling the dashboard.
	m.wg.Go(func() {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-m.done:
				return
			case <-ticker.C:
				m.checkDisk()
			}
		}
	})
	return m
}

// Close stops accepting recordings and waits for all jobs to finish. Call it once.
func (m *Manager) Close() {
	m.mu.Lock()
	close(m.done)
	m.log.Info("[recorder] shutting down", "active", len(m.jobs))
	for _, j := range m.jobs {
		m.stop(j, "shutdown")
	}
	m.mu.Unlock()
	m.wg.Wait()
}

// validURL accepts HTTP and HTTPS sources without credentials or inline Streamlink options.
func (n sourceNetwork) validURL(raw string) bool {
	u, err := url.Parse(raw)
	if len(raw) > 8192 || err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil ||
		strings.IndexFunc(raw, unicode.IsSpace) >= 0 || strings.IndexFunc(raw, unicode.IsControl) >= 0 || strings.Contains(raw, "\\") {
		return false
	}
	// Reject obvious internal addresses early. The proxy also checks each resolved IP.
	if ip, err := netip.ParseAddr(u.Hostname()); err == nil {
		return publicIP(ip) || (n.allow.IsValid() && u.Host == n.allow.String())
	}
	return !strings.EqualFold(strings.TrimSuffix(u.Hostname(), "."), "localhost")
}

// validTime checks that the specified minutes fit a positive timer interval.
// A nil duration leaves the recording unlimited.
func validTime(minutes *int) bool {
	return minutes == nil || *minutes > 0 && int64(*minutes) <= int64((1<<63-1)/time.Minute)
}

// checkDisk checks the reserve only while there are active recordings.
func (m *Manager) checkDisk() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.jobs) > 0 {
		m.space()
	}
}

// space returns available bytes and stops all jobs if the reserve cannot be guaranteed.
// After initialization the caller must hold m.mu.
func (m *Manager) space() (uint64, error) {
	free, err := m.free()
	state := "available"
	if err != nil {
		state = "unknown"
	} else if free < m.min {
		state = "low"
	}
	// Polls and the one-second monitor share the same transition history.
	if state != m.diskState {
		switch state {
		case "unknown":
			m.log.Error("[storage] free space check failed", "error", err, "active", len(m.jobs))
		case "low":
			m.log.Warn("[storage] disk reserve breached", "free_bytes", free, "min_free_bytes", m.min, "active", len(m.jobs))
		case "available":
			msg := "[storage] disk space available"
			if m.diskState != "" {
				msg = "[storage] disk reserve restored"
			}
			m.log.Info(msg, "free_bytes", free, "min_free_bytes", m.min)
		}
		m.diskState = state
	}
	if state != "available" {
		for _, j := range m.jobs {
			m.stop(j, "disk")
		}
	}
	return free, err
}

// Recent returns an independent snapshot of the last accepted stream URLs.
func (m *Manager) Recent() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string{}, m.recent...)
}

// remember promotes a URL without changing signed query parameters. The caller holds m.mu.
func (m *Manager) remember(url string) {
	i := slices.Index(m.recent, url)
	if i < 0 {
		if len(m.recent) < recentLimit {
			m.recent = append(m.recent, "")
		}
		i = len(m.recent) - 1
	}
	copy(m.recent[1:], m.recent[:i])
	m.recent[0] = url
}

// Start reserves the destination and starts recording asynchronously.
// Returns ErrSpace when the disk reserve is unavailable and fs.ErrExist for a name conflict.
func (m *Manager) Start(req Request) (Recording, error) {
	if !m.network.validURL(req.URL) || !storage.ValidName(req.Name) || !validTime(req.Minutes) {
		return Recording{}, fs.ErrInvalid
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	select {
	case <-m.done:
		return Recording{}, ErrStopped
	default:
	}
	if free, err := m.space(); err != nil || free < m.min {
		return Recording{}, ErrSpace
	}
	file, err := m.store.Create(req.Name)
	if err != nil {
		return Recording{}, err
	}
	info, err := file.Stat()
	if err != nil {
		file.Close()
		return Recording{}, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	j := &job{
		Recording: Recording{
			ID: rand.Text(), Name: req.Name, URL: req.URL,
			Started: time.Now().UTC(), State: "starting",
		},
		base: req.Name, file: file, info: info, cancel: cancel,
	}
	j.log = m.log.With("recording_id", j.ID)
	m.jobs[j.ID] = j
	m.remember(req.URL)
	m.revision++
	m.schedule(j, req.Minutes)
	j.log.Info("[recorder] recording accepted", "file", j.Name+".mp4", "deadline", j.Deadline, "active", len(m.jobs))
	// Keep the job visible until the media tools release the destination.
	m.wg.Go(func() {
		err := m.capture(ctx, j)
		m.finish(j, err)
	})
	return j.Recording, nil
}

// finish closes the destination, removes empty files and publishes the completion event.
func (m *Manager) finish(j *job, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	j.cancel()
	if j.timer != nil {
		j.timer.Stop()
	}
	var info fs.FileInfo
	var statErr, closeErr error
	if j.file != nil {
		info, statErr = j.file.Stat()
		closeErr = j.file.Close()
	}
	if info != nil && info.Size() == 0 {
		if removeErr := m.store.Remove(j.Name, j.info); removeErr != nil {
			j.log.Error("[storage] failed to remove empty file", "error", removeErr)
		} else {
			j.log.Info("[storage] removed empty file")
		}
	}
	// Ignore expected cancellation of the media processes, preserving independent finalization failures.
	if j.stopReason != "" && (err == context.Canceled || errors.Is(err, errReconnect)) {
		err = nil
	}
	switch {
	case statErr != nil || closeErr != nil || errors.Is(err, errWrite) || errors.Is(err, syscall.ENOSPC):
		j.reason = "disk"
	case errors.Is(err, errReconnect):
		j.reason = "reconnect_failed"
	case errors.Is(err, errMux):
		j.reason = "codec"
	case err != nil:
		j.reason = "error"
	case j.stopReason != "":
		j.reason = j.stopReason
	case info == nil || info.Size() == 0:
		j.reason = "error"
	default:
		j.reason = "ended"
	}
	m.revision++
	delete(m.jobs, j.ID)
	j.logFinish(len(m.jobs), info, err, statErr, closeErr)
	m.events = append(m.events, Event{j.ID, j.base, j.reason})
	if len(m.events) > 20 {
		m.events = m.events[1:]
	}
}

// logFinish reports the final size and any failures in a single event.
// A requested stop normally terminates Streamlink with a signal.
func (j *job) logFinish(active int, info fs.FileInfo, err, statErr, closeErr error) {
	level := slog.LevelInfo
	fields := []slog.Attr{
		slog.String("reason", j.reason),
		slog.Duration("duration", time.Since(j.Started)),
		slog.Int("active", active),
	}
	if j.stopReason != "" {
		fields = append(fields, slog.String("stop_reason", j.stopReason))
	}
	if info != nil {
		fields = append(fields, slog.Int64("size_bytes", info.Size()))
	}
	if err != nil || j.reason == "error" || j.reason == "codec" {
		level = slog.LevelError
		if err != nil {
			fields = append(fields, slog.Any("error", err))
			var failure *sourceError
			if errors.As(err, &failure) {
				fields = append(fields, failure.fields...)
			}
		}
	}
	if statErr != nil {
		level = slog.LevelError
		fields = append(fields, slog.Any("stat_error", statErr))
	}
	if closeErr != nil {
		level = slog.LevelError
		fields = append(fields, slog.Any("close_error", closeErr))
	}
	j.log.LogAttrs(context.Background(), level, "[recorder] recording finished", fields...)
}

// stop preserves the first stop reason and requests cancellation. The caller must hold m.mu.
func (m *Manager) stop(j *job, reason string) {
	if j.stopReason != "" {
		return
	}
	j.log.Info("[recorder] stop requested", "reason", reason)
	j.stopReason = reason
	j.State = "stopping"
	j.ReconnectDeadline = nil
	if j.timer != nil {
		j.timer.Stop()
	}
	j.cancel()
}

// Stop requests graceful termination of the recording.
// Returns fs.ErrNotExist if the recording is no longer active.
func (m *Manager) Stop(id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	j := m.jobs[id]
	if j == nil {
		return fs.ErrNotExist
	}
	m.stop(j, "manual")
	return nil
}

// schedule replaces the stop timer or clears it for a nil duration. The caller must hold m.mu.
func (m *Manager) schedule(j *job, minutes *int) {
	if j.timer != nil {
		j.timer.Stop()
		j.timer = nil
	}
	j.Deadline = nil
	if minutes == nil {
		return
	}
	d := time.Duration(*minutes) * time.Minute
	deadline := time.Now().UTC().Add(d)
	j.Deadline = &deadline
	// Only the latest deadline may stop the job.
	j.timer = time.AfterFunc(d, func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		// A fired callback may still be waiting for the lock after a timer edit.
		if m.jobs[j.ID] == j && j.Deadline == &deadline {
			m.stop(j, "timer")
		}
	})
}

// Timer sets the remaining minutes from now or removes the limit when minutes is nil.
func (m *Manager) Timer(id string, minutes *int) error {
	if !validTime(minutes) {
		return fs.ErrInvalid
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	j := m.jobs[id]
	if j == nil {
		return fs.ErrNotExist
	}
	if j.stopReason != "" {
		return ErrActive
	}
	previous := j.Deadline
	m.schedule(j, minutes)
	if minutes == nil {
		j.log.Info("[recorder] timer cleared", "previous_deadline", previous)
	} else {
		j.log.Info("[recorder] timer updated", "previous_deadline", previous, "deadline", j.Deadline, "minutes", *minutes)
	}
	return nil
}

// snapshot reads the current file size and reports recording once the first bytes arrive.
func (j *job) snapshot() Recording {
	r := j.Recording
	if j.file == nil {
		return r
	}
	if stat, err := j.file.Stat(); err == nil {
		r.Size = stat.Size()
	}
	if r.State == "starting" && r.Size > 0 {
		r.State = "recording"
	}
	return r
}

// Detail returns the source and recent log for an active recording.
func (m *Manager) Detail(id string) (Recording, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	j := m.jobs[id]
	if j == nil {
		return Recording{}, fs.ErrNotExist
	}
	r := j.snapshot()
	r.Log = j.logs.String()
	return r, nil
}

// active checks file identity so aliases cannot bypass active recording protection.
func (m *Manager) active(info fs.FileInfo) bool {
	for _, j := range m.jobs {
		if j.info != nil && os.SameFile(info, j.info) {
			return true
		}
	}
	return false
}

// Status reports disk usage and separates active recordings from completed files.
func (m *Manager) Status() (Status, error) {
	for {
		m.mu.Lock()
		revision := m.revision
		active := make([]fs.FileInfo, 0, len(m.jobs))
		for _, j := range m.jobs {
			if j.info != nil {
				active = append(active, j.info)
			}
		}
		m.mu.Unlock()

		// Directory scans and sorting must not delay timers, Stop or disk checks.
		files, used, err := m.list(func(info fs.FileInfo) bool {
			for _, id := range active {
				if os.SameFile(info, id) {
					return true
				}
			}
			return false
		})
		if err != nil {
			return Status{}, err
		}

		m.mu.Lock()
		if revision != m.revision {
			// A file changed ownership while scanning. Retry with the new set.
			m.mu.Unlock()
			continue
		}
		free, diskErr := m.space()
		s := Status{
			Now: time.Now().UTC(), MinFree: m.min, Free: free, DiskError: diskErr != nil,
			Active: []Recording{}, Events: append([]Event{}, m.events...), Files: files, Used: used,
		}
		for _, j := range m.jobs {
			r := j.snapshot()
			r.URL = ""
			s.Active = append(s.Active, r)
		}
		m.mu.Unlock()
		// Match the newest-first order of the file list.
		sort.Slice(s.Active, func(i, j int) bool { return s.Active[i].Started.After(s.Active[j].Started) })
		return s, nil
	}
}

// open opens an inactive recording while m.mu serializes file operations with job transitions.
func (m *Manager) open(name string) (*os.File, fs.FileInfo, error) {
	f, err := m.store.Read(name)
	if err != nil {
		return nil, nil, err
	}
	info, err := f.Stat()
	if err == nil && m.active(info) {
		err = ErrActive
	}
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	return f, info, nil
}

// Download opens a completed recording for reading. The caller must close the file.
func (m *Manager) Download(name string) (*os.File, fs.FileInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.open(name)
}

// Delete removes a completed recording after verifying its identity.
func (m *Manager) Delete(name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	f, info, err := m.open(name)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := m.store.Remove(name, info); err != nil {
		return err
	}
	m.revision++
	return nil
}
