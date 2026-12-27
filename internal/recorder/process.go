package recorder

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"sync/atomic"
	"syscall"
	"time"
)

var (
	errStalled = errors.New("no MP4 output for 90 seconds")
	errMux     = errors.New("failed to mux MP4")
	errWrite   = errors.New("failed to write recording")
)

// processGroup isolates the media tools and their descendants for one recording.
type processGroup struct {
	watcher *exec.Cmd      // Group leader waiting for the server to close the control pipe
	control io.WriteCloser // Only the server holds the write end
	log     *slog.Logger   // Structured events carrying the recording ID
	logs    io.Writer      // Concurrent diagnostic output from the media tools
}

// newProcessGroup starts a watcher that survives a server crash.
// EOF on the private pipe terminates only this recording's process group.
func newProcessGroup(logs io.Writer, log *slog.Logger) (*processGroup, error) {
	// The shell receives no stream URL, credentials or application settings.
	watcher := exec.Command("/bin/sh", "-c", "read -r signal; kill -KILL 0")
	watcher.Env = []string{"PATH=" + os.Getenv("PATH")}
	watcher.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	control, err := watcher.StdinPipe()
	if err != nil {
		return nil, err
	}
	if err = watcher.Start(); err != nil {
		control.Close()
		return nil, err
	}
	return &processGroup{watcher: watcher, control: control, logs: logs, log: log}, nil
}

// command attaches a media tool to the watcher without passing application secrets.
func (g *processGroup) command(ctx context.Context, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "PYTHONDONTWRITEBYTECODE=1", "HOME=/nonexistent"}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pgid: g.watcher.Process.Pid}
	cmd.Stderr = g.logs
	return cmd
}

// record streams the best available quality into a fragmented MP4.
// Cancellation stops the source first so FFmpeg can flush the last fragment.
func (n *sourceNetwork) record(ctx context.Context, url string, dst, logs io.Writer, log *slog.Logger) error {
	proxy, closeProxy, err := n.proxy()
	if err != nil {
		return fmt.Errorf("start source proxy: %w", err)
	}
	defer closeProxy()
	group, err := newProcessGroup(logs, log)
	if err != nil {
		return fmt.Errorf("start watcher: %w", err)
	}
	defer group.watcher.Wait()
	defer group.control.Close()

	// Bound attempts even when Streamlink hangs instead of reporting a read timeout.
	sourceCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	stream := group.command(sourceCtx, "streamlink", "--http-proxy", proxy, "--no-config", "--no-plugin-cache", "--no-plugin-sideloading",
		"--http-ignore-env", "--webbrowser", "no", "--stdout", "--retry-streams", "2", "--retry-max", "3",
		"--retry-open", "3", "--stream-segment-attempts", "5", "--stream-segment-threads", "3",
		"--stream-segment-timeout", "15", "--stream-timeout", "60", url, "best")
	// Let Streamlink remove its FIFOs and stop any helper processes before forcing shutdown.
	stream.Cancel = func() error { return stream.Process.Signal(os.Interrupt) }
	// Keep source diagnostics separate from FFmpeg output for the final event.
	var diagnostics logBuffer
	stream.Stderr = io.MultiWriter(logs, &diagnostics)
	input, err := stream.StdoutPipe()
	if err != nil {
		return fmt.Errorf("open streamlink pipe: %w", err)
	}
	if err = stream.Start(); err != nil {
		if errors.Is(err, context.Canceled) {
			return context.Canceled
		}
		return fmt.Errorf("start streamlink: %w", err)
	}
	log.InfoContext(ctx, "[streamlink] source started", "pid", stream.Process.Pid, "quality", "best")

	// Include initial probing in the inactivity limit and reset on each MP4 write.
	watch := time.AfterFunc(outputTimeout, func() { cancel(errStalled) })
	defer watch.Stop()
	var forced atomic.Bool
	done := make(chan struct{})
	defer close(done)
	// Bound shutdown even if a descendant holds Streamlink’s output pipe open.
	stop := context.AfterFunc(sourceCtx, func() {
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			forced.Store(true)
			log.WarnContext(ctx, "[recorder] forcing process group shutdown", "pgid", group.watcher.Process.Pid)
			group.control.Close()
		}
	})
	defer stop()

	// Replay the probe bytes so no media is lost during codec detection.
	head := make([]byte, 256<<10)
	count, probeErr := io.ReadFull(input, head)
	// A timeout can close stdout mid-probe. Do not feed truncated data to FFmpeg.
	if probeErr != nil && (context.Cause(sourceCtx) == errStalled || context.Cause(sourceCtx) == errReconnect) {
		_ = stream.Wait()
		return sourceCancellation(sourceCtx, &diagnostics)
	}
	if count > 0 {
		if err := group.mux(input, head[:count], dst, watch); err != nil {
			// Snapshot before cancelling the source. Its cleanup may trigger a later group kill.
			var exit *exec.ExitError
			if sourceCtx.Err() != nil && forced.Load() && errors.Is(err, errMux) &&
				errors.As(err, &exit) && exit.Sys().(syscall.WaitStatus).Signal() == syscall.SIGKILL {
				err = sourceCancellation(sourceCtx, &diagnostics)
			}
			cancel(nil)
			_ = stream.Wait()
			return err
		}
	}
	// Wait for cleanup even when the source closed stdout before exiting.
	err = stream.Wait()
	if sourceCtx.Err() != nil && interrupted(err, forced.Load()) {
		return sourceCancellation(sourceCtx, &diagnostics)
	}
	if count == 0 {
		if err != nil {
			return sourceFailure(fmt.Errorf("streamlink returned no data: %w", err), &diagnostics)
		}
		return sourceFailure(errors.New("streamlink returned no data"), &diagnostics)
	}
	if err != nil {
		return sourceFailure(fmt.Errorf("streamlink: %w", err), &diagnostics)
	}
	return nil
}

const outputTimeout = 90 * time.Second

// sourceCancellation distinguishes a stalled attempt from an explicit job stop.
func sourceCancellation(ctx context.Context, logs *logBuffer) error {
	if context.Cause(ctx) == errStalled {
		return sourceFailure(errStalled, logs)
	}
	return ctx.Err()
}

// interrupted recognizes the normal source exit codes after a requested stop.
func interrupted(err error, forced bool) bool {
	if err == nil || errors.Is(err, context.Canceled) {
		return true
	}
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		return false
	}
	status := exit.Sys().(syscall.WaitStatus)
	return exit.ExitCode() == 130 || status.Signal() == syscall.SIGINT || (forced && status.Signal() == syscall.SIGKILL)
}

// needsAACFilter detects AAC before muxing to convert ADTS headers for MP4.
func (g *processGroup) needsAACFilter(head []byte) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	probe := g.command(ctx, "ffprobe", "-v", "quiet", "-protocol_whitelist", "pipe",
		"-select_streams", "a:0", "-show_entries", "stream=codec_name", "-of", "csv=p=0", "pipe:0")
	probe.Stdin = bytes.NewReader(head)
	codec, err := probe.Output()
	if err != nil {
		g.log.Warn("[ffprobe] audio detection failed", "error", err, "sample_bytes", len(head))
	}
	return bytes.Contains(codec, []byte("aac"))
}

// mux copies original tracks into independently readable MP4 fragments.
// Only the server writes the destination file, even when dst is an *os.File.
func (g *processGroup) mux(input io.ReadCloser, head []byte, dst io.Writer, watch *time.Timer) error {
	args := []string{"-hide_banner", "-nostdin", "-loglevel", "warning", "-protocol_whitelist", "pipe",
		"-i", "pipe:0", "-map", "0:v:0?", "-map", "0:a:0?", "-c", "copy"}
	aac := g.needsAACFilter(head)
	if aac {
		args = append(args, "-bsf:a", "aac_adtstoasc")
	}
	args = append(args, "-movflags", "+frag_keyframe+delay_moov+default_base_moof",
		"-frag_duration", "2000000", "-f", "mp4", "pipe:1")
	mux := g.command(context.Background(), "ffmpeg", args...)
	output := &recordingWriter{Writer: dst, log: g.log, watch: watch}
	mux.Stdout = output
	stdin, err := mux.StdinPipe()
	if err != nil {
		return fmt.Errorf("open ffmpeg pipe: %w", err)
	}
	if err = mux.Start(); err != nil {
		return fmt.Errorf("start ffmpeg: %w", err)
	}
	g.log.Info("[ffmpeg] muxer started", "pid", mux.Process.Pid, "aac_filter", aac, "sample_bytes", len(head))

	copied := make(chan error, 1)
	// Keep the input pump interruptible if FFmpeg rejects a still-live stream.
	go func() {
		_, err := io.Copy(stdin, io.MultiReader(bytes.NewReader(head), input))
		stdin.Close()
		copied <- err
	}()
	err = mux.Wait()
	input.Close()
	copyErr := <-copied
	// Wait joins the stdout pump. Its write error can also make FFmpeg exit nonzero.
	if output.err != nil {
		return fmt.Errorf("%w: %w", errWrite, output.err)
	}
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return fmt.Errorf("%w: %w", errMux, exit)
		}
		return fmt.Errorf("write ffmpeg output: %w", err)
	}
	if copyErr != nil {
		return fmt.Errorf("copy stream to ffmpeg: %w", copyErr)
	}
	return nil
}

// recordingWriter forces os/exec to pipe output through the server.
type recordingWriter struct {
	io.Writer              // Recording destination owned by the manager
	log       *slog.Logger // Server events for this recording
	err       error        // First destination failure, read only after Wait
	watch     *time.Timer  // Maximum interval without MP4 output
	started   bool         // Whether FFmpeg has written any MP4 data
}

// Write reports the first successful write once, independently of dashboard polling.
func (w *recordingWriter) Write(p []byte) (int, error) {
	n, err := w.Writer.Write(p)
	if n < len(p) && err == nil {
		err = io.ErrShortWrite
	}
	if w.err == nil {
		w.err = err
	}
	if n > 0 {
		w.watch.Reset(outputTimeout)
	}
	if !w.started && n > 0 {
		w.started = true
		w.log.Info("[recorder] first MP4 data written")
	}
	return n, err
}
