//go:build integration

package recorder

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/ofstudio/stroller/internal/storage"
)

// TestHLS verifies the audio and video tracks after a restart and manual stop.
func TestHLS(t *testing.T) {
	dir := t.TempDir()
	cmd := exec.Command("ffmpeg", "-v", "error", "-f", "lavfi", "-i", "testsrc2=s=480x270:r=25",
		"-f", "lavfi", "-i", "anullsrc=r=48000:cl=stereo", "-t", "16", "-c:v", "libx264", "-preset", "ultrafast",
		"-g", "50", "-c:a", "aac", "-f", "hls", "-hls_time", "2", "-hls_list_size", "0", "video.m3u8")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("generate HLS: %v: %s", err, out)
	}
	playlist, err := os.ReadFile(filepath.Join(dir, "video.m3u8"))
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	// Serve the generated playlist and its segments from the same origin.
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		data, err := os.ReadFile(filepath.Join(dir, filepath.Base(r.URL.Path)))
		if err != nil {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(data)
	})
	// Simulate a live playlist with a pending next segment.
	mux.HandleFunc("/live.m3u8", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		// Leave the playlist open so the recorder waits for more segments.
		fmt.Fprint(w, strings.ReplaceAll(string(playlist), "#EXT-X-ENDLIST", ""))
	})
	// End the first broadcast, go offline briefly, then resume as a live feed.
	var requests atomic.Int32
	mux.HandleFunc("/restart.m3u8", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		switch requests.Add(1) {
		case 1:
			_, _ = w.Write(playlist)
		case 2:
			http.Error(w, "offline", http.StatusServiceUnavailable)
		default:
			fmt.Fprint(w, strings.ReplaceAll(string(playlist), "#EXT-X-ENDLIST", ""))
		}
	})
	// A nested playlist must pass through the same address policy as the master.
	blocked := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("nested playlist reached a forbidden port")
	}))
	defer blocked.Close()
	// Advertise a variant on a different, unapproved loopback port.
	mux.HandleFunc("/master.m3u8", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=200000\n%s/private.m3u8\n", blocked.URL)
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	store, err := storage.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	m := New(store, 0, slog.Default())
	defer m.Close()
	// Only the fixture's assigned port is reachable on loopback.
	m.network.allow = netip.MustParseAddrPort(server.Listener.Addr().String())
	// scenario pairs a test playlist with its expected termination reason.
	type scenario struct {
		name   string // Playlist stem and destination name
		reason string // Expected completion event
	}
	for _, tc := range []scenario{{"restart", "manual"}, {"live", "manual"}} {
		// Wait for the file to close before inspecting the final tracks.
		t.Run(tc.name, func(t *testing.T) {
			r, err := m.Start(Request{Name: tc.name, URL: server.URL + "/" + tc.name + ".m3u8"})
			if err != nil {
				t.Fatal(err)
			}
			defer m.Stop(r.ID)
			timeout := time.Now().Add(50 * time.Second)
			var log string
			for {
				d, err := m.Detail(r.ID)
				if err != nil {
					break
				}
				log = d.Log
				if time.Now().After(timeout) {
					t.Fatal("timeout", log)
				}
				if (tc.name == "live" || d.Name == "restart-retry-001") && d.Size > 0 && d.State != "stopping" {
					if err := m.Stop(r.ID); err != nil {
						t.Fatal(err)
					}
				}
				time.Sleep(100 * time.Millisecond)
			}
			s, err := m.Status()
			if err != nil || len(s.Events) == 0 || s.Events[len(s.Events)-1].Reason != tc.reason {
				t.Fatalf("%v %+v %s", err, s, log)
			}
			names := []string{tc.name}
			if tc.name == "restart" {
				names = append(names, "restart-retry-001")
			}
			for _, name := range names {
				f, _, err := m.Download(name)
				if err != nil {
					t.Fatal(err)
				}
				defer f.Close()
				probe := exec.Command("ffprobe", "-v", "error", "-show_entries", "stream=codec_name", "-of", "csv=p=0", f.Name())
				out, err := probe.CombinedOutput()
				if err != nil || !strings.Contains(string(out), "aac") || !strings.Contains(string(out), "h264") {
					t.Fatalf("invalid MP4: %v: %s", err, out)
				}
			}
		})
	}

	// Verify actual FFmpeg pipe failure precedence without filling the disk.
	t.Run("full disk", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		err := m.network.record(ctx, server.URL+"/video.m3u8", fullDisk{}, io.Discard, slog.Default())
		if !errors.Is(err, syscall.ENOSPC) || !errors.Is(err, errWrite) || errors.Is(err, errMux) {
			t.Fatal(err)
		}
	})
	// The real Streamlink client must route variant requests through the proxy.
	t.Run("nested playlist", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
		defer cancel()
		var logs logBuffer
		err := m.network.record(ctx, server.URL+"/master.m3u8", io.Discard, &logs, slog.Default())
		if err == nil || ctx.Err() != nil || !strings.Contains(logs.String(), "403") {
			t.Fatal(err, logs.String())
		}
	})
}

// fullDisk simulates a destination with no remaining space.
type fullDisk struct{}

// Write fails every output fragment like an exhausted filesystem.
func (fullDisk) Write([]byte) (int, error) { return 0, syscall.ENOSPC }
