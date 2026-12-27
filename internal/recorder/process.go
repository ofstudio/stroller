package recorder

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"syscall"
	"time"
)

var errMux = errors.New("failed to mux MP4")

// processGroup isolates the media tools and their descendants for one recording.
type processGroup struct {
	watcher *exec.Cmd      // Group leader waiting for the server to close the control pipe
	control io.WriteCloser // Only the server holds the write end
	logs    io.Writer      // Concurrent diagnostic output from the media tools
}

// newProcessGroup starts a watcher that survives a server crash.
// EOF on the private pipe terminates only this recording's process group.
func newProcessGroup(logs io.Writer) (*processGroup, error) {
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
	return &processGroup{watcher: watcher, control: control, logs: logs}, nil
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
func record(ctx context.Context, url string, dst, logs io.Writer) error {
	group, err := newProcessGroup(logs)
	if err != nil {
		return err
	}
	defer group.watcher.Wait()
	defer group.control.Close()

	stream := group.command(ctx, "streamlink", "--no-config", "--no-plugin-cache", "--no-plugin-sideloading",
		"--http-ignore-env", "--webbrowser", "no", "--stdout", "--retry-streams", "2", "--retry-max", "3",
		"--retry-open", "3", "--stream-segment-attempts", "5", "--stream-segment-threads", "3",
		"--stream-segment-timeout", "15", "--stream-timeout", "60", url, "best")
	input, err := stream.StdoutPipe()
	if err != nil {
		return err
	}
	if err = stream.Start(); err != nil {
		return err
	}

	done := make(chan struct{})
	defer close(done)
	// Bound shutdown even if a descendant holds Streamlink’s output pipe open.
	stop := context.AfterFunc(ctx, func() {
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			group.control.Close()
		}
	})
	defer stop()

	// Replay the probe bytes so no media is lost during codec detection.
	head := make([]byte, 256<<10)
	n, _ := io.ReadFull(input, head)
	if n == 0 {
		group.control.Close()
		_ = stream.Wait()
		return errors.New("empty stream")
	}
	err = group.mux(input, head[:n], dst)
	if err != nil {
		group.control.Close()
		_ = stream.Wait()
		return err
	}
	return stream.Wait()
}

// needsAACFilter detects AAC before muxing to convert ADTS headers for MP4.
func (g *processGroup) needsAACFilter(head []byte) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	probe := g.command(ctx, "ffprobe", "-v", "quiet", "-protocol_whitelist", "pipe",
		"-select_streams", "a:0", "-show_entries", "stream=codec_name", "-of", "csv=p=0", "pipe:0")
	probe.Stdin = bytes.NewReader(head)
	codec, _ := probe.Output()
	return bytes.Contains(codec, []byte("aac"))
}

// mux copies original tracks into independently readable MP4 fragments.
// Only the server writes the destination file, even when dst is an *os.File.
func (g *processGroup) mux(input io.ReadCloser, head []byte, dst io.Writer) error {
	args := []string{"-hide_banner", "-nostdin", "-loglevel", "warning", "-protocol_whitelist", "pipe",
		"-i", "pipe:0", "-map", "0:v:0?", "-map", "0:a:0?", "-c", "copy"}
	if g.needsAACFilter(head) {
		args = append(args, "-bsf:a", "aac_adtstoasc")
	}
	args = append(args, "-movflags", "+frag_keyframe+delay_moov+default_base_moof",
		"-frag_duration", "2000000", "-f", "mp4", "pipe:1")
	mux := g.command(context.Background(), "ffmpeg", args...)
	mux.Stdout = recordingWriter{dst}
	stdin, err := mux.StdinPipe()
	if err != nil {
		return err
	}
	if err = mux.Start(); err != nil {
		return err
	}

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
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return errMux
		}
		return err
	}
	return copyErr
}

// recordingWriter forces os/exec to pipe output through the server.
type recordingWriter struct {
	io.Writer // Recording destination owned by the manager
}
