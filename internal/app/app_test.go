package app

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ofstudio/stroller/internal/testutil"
)

// TestStartupAndShutdown checks configuration failures and shutdown on cancellation.
func TestStartupAndShutdown(t *testing.T) {
	t.Setenv("RECORDINGS_DIR", "")
	if err := Run(t.Context(), slog.Default()); err == nil {
		t.Fatal("started without required settings")
	}
	dir := t.TempDir()
	for _, bin := range []string{"streamlink", "ffmpeg", "ffprobe"} {
		if err := os.WriteFile(filepath.Join(dir, bin), nil, 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir)
	t.Setenv("INSECURE_COOKIE", "true")
	t.Setenv("LOGIN", "private-login")
	t.Setenv("PASSWORD_HASH", testutil.PasswordHash)
	t.Setenv("MIN_FREE_GB", "1")
	t.Setenv("RECORDINGS_DIR", filepath.Join(dir, "missing"))
	if err := Run(t.Context(), slog.Default()); err == nil {
		t.Fatal("started with a missing mount")
	}
	t.Setenv("RECORDINGS_DIR", dir)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	var events bytes.Buffer
	if err := serve(ctx, "127.0.0.1:0", slog.New(slog.NewTextHandler(&events, nil))); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"min_free_bytes=1073741824", "level=WARN", "[auth] session cookies allowed over HTTP", "[http] server listening", "[app] shutting down", "[http] server stopped"} {
		if !strings.Contains(events.String(), want) {
			t.Fatalf("missing %q in startup and shutdown log", want)
		}
	}
	if strings.Contains(events.String(), testutil.PasswordHash) || strings.Contains(events.String(), "private-login") {
		t.Fatal("account configuration leaked into server log")
	}
}
