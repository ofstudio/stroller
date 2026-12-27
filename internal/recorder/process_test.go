package recorder

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// installTool provides a shell stub for a single media executable.
func installTool(t *testing.T, dir, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\nset -e\n"+body+"\n"), 0700); err != nil {
		t.Fatal(err)
	}
}

// TestRecord verifies probe replay, AAC conversion and failure reporting without network access.
func TestRecord(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	t.Setenv("PASSWORD_HASH", "private")
	installTool(t, dir, "streamlink", `test -z "$PASSWORD_HASH"
 echo connected >&2
 printf 'sample media'`)
	installTool(t, dir, "ffprobe", `cat >/dev/null; echo aac`)
	installTool(t, dir, "ffmpeg", `case "$*" in *aac_adtstoasc*) cat ;; *) exit 1 ;; esac`)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	var out, events bytes.Buffer
	log := slog.New(slog.NewTextHandler(&events, nil))
	var logs logBuffer
	if err := (&sourceNetwork{}).record(ctx, source, &out, &logs, log); err != nil || out.String() != "sample media" || logs.String() != "connected" {
		t.Fatal(err, out.String(), logs.String())
	}
	for _, want := range []string{"[streamlink] source started", "[ffmpeg] muxer started", "aac_filter=true", "first MP4 data written"} {
		if strings.Count(events.String(), want) != 1 {
			t.Fatalf("expected one %q in %s", want, &events)
		}
	}
	if strings.Contains(events.String(), source) || strings.Contains(events.String(), "connected") {
		t.Fatal("source URL or process diagnostics leaked into server log")
	}
	installTool(t, dir, "ffmpeg", "exit 1")
	if err := (&sourceNetwork{}).record(ctx, source, io.Discard, io.Discard, slog.Default()); !errors.Is(err, errMux) {
		t.Fatal(err)
	}
	// A SIGKILL unrelated to group shutdown must still report a muxer failure.
	installTool(t, dir, "ffmpeg", "kill -KILL $$")
	if err := (&sourceNetwork{}).record(ctx, source, io.Discard, io.Discard, slog.Default()); !errors.Is(err, errMux) {
		t.Fatal(err)
	}
	installTool(t, dir, "streamlink", "exit 1")
	if err := (&sourceNetwork{}).record(ctx, source, io.Discard, io.Discard, slog.Default()); err == nil || errors.Is(err, errMux) {
		t.Fatal(err)
	}
}

// TestWatcherEOF verifies that closing the server's control pipe kills the whole group.
func TestWatcherEOF(t *testing.T) {
	group, err := newProcessGroup(io.Discard, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	defer group.watcher.Wait()
	defer group.control.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	cmd := group.command(ctx, "/bin/sh", "-c", "sleep 30 & echo ready; wait")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	ready := make([]byte, 6)
	if _, err = io.ReadFull(stdout, ready); err != nil || strings.TrimSpace(string(ready)) != "ready" {
		t.Fatal(err)
	}
	group.control.Close()
	// A surviving grandchild would hold stdout open after its parent exits.
	if _, err = io.Copy(io.Discard, stdout); err != nil {
		t.Fatal(err)
	}
	if err = cmd.Wait(); err == nil || ctx.Err() != nil {
		t.Fatalf("group did not stop on EOF: %v", err)
	}
}

// TestSourceShutdown checks graceful SIGINT cleanup and the five-second fallback.
func TestSourceShutdown(t *testing.T) {
	for _, mode := range []string{"graceful", "forced", "forced-mux"} {
		// Exercise group shutdown both before and after the muxer starts.
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
			trap := "trap 'echo cleaned >&2; exit 130' INT"
			if mode != "graceful" {
				trap = "trap '' INT"
			}
			start := "echo ready >&2"
			if mode == "forced-mux" {
				// Fill the probe buffer and keep the pipe open until the group is killed.
				start = "dd if=/dev/zero bs=1024 count=256 2>/dev/null"
				installTool(t, dir, "ffprobe", "cat >/dev/null")
				installTool(t, dir, "ffmpeg", "echo ready >&2; exec cat")
			}
			installTool(t, dir, "streamlink", trap+"\n"+start+"\nwhile :; do sleep 0.1; done")
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var logs logBuffer
			var events bytes.Buffer
			done := make(chan error, 1)
			// Wait for the trap to be installed before cancelling the process.
			go func() {
				done <- (&sourceNetwork{}).record(ctx, source, io.Discard, &logs, slog.New(slog.NewTextHandler(&events, nil)))
			}()
			deadline := time.Now().Add(4 * time.Second)
			for !strings.Contains(logs.String(), "ready") {
				if time.Now().After(deadline) {
					t.Fatal("source did not start")
				}
				time.Sleep(10 * time.Millisecond)
			}
			cancel()
			select {
			case err := <-done:
				if err != context.Canceled {
					t.Fatal(err)
				}
			case <-time.After(8 * time.Second):
				t.Fatal("source not stopped")
			}
			if strings.Contains(logs.String(), "cleaned") != (mode == "graceful") || strings.Contains(events.String(), "forcing") != (mode != "graceful") {
				t.Fatal(logs.String(), events.String())
			}
		})
	}
}

// TestStalledProbe simulates the watchdog interrupting a source after only three bytes.
func TestStalledProbe(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	installTool(t, dir, "streamlink", `trap 'exit 130' INT
printf abc
echo ready >&2
while :; do sleep 0.1; done`)
	installTool(t, dir, "ffprobe", "exit 1")
	installTool(t, dir, "ffmpeg", "exit 1")
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	var logs logBuffer
	var events bytes.Buffer
	done := make(chan error, 1)
	// Trigger the watchdog cause after the source has written its partial probe.
	go func() {
		done <- (&sourceNetwork{}).record(ctx, source, io.Discard, &logs, slog.New(slog.NewTextHandler(&events, nil)))
	}()
	deadline := time.Now().Add(4 * time.Second)
	for !strings.Contains(logs.String(), "ready") {
		if time.Now().After(deadline) {
			t.Fatal("source did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel(errStalled)
	select {
	case err := <-done:
		var failure *sourceError
		if !errors.Is(err, errStalled) || !errors.As(err, &failure) || strings.Contains(events.String(), "[ffmpeg]") {
			t.Fatal(err, events.String())
		}
	case <-time.After(8 * time.Second):
		t.Fatal("stalled probe did not stop")
	}
}
