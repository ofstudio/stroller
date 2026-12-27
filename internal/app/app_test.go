package app

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/ofstudio/stroller/internal/testutil"
)

// TestStartupAndShutdown checks configuration failures and shutdown on cancellation.
func TestStartupAndShutdown(t *testing.T) {
	t.Setenv("RECORDINGS_DIR", "")
	if err := Run(t.Context()); err == nil {
		t.Fatal("started without required settings")
	}
	dir := t.TempDir()
	for _, bin := range []string{"streamlink", "ffmpeg", "ffprobe"} {
		if err := os.WriteFile(filepath.Join(dir, bin), nil, 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir)
	t.Setenv("INSECURE_COOKIE", "false")
	t.Setenv("LOGIN", "user")
	t.Setenv("PASSWORD_HASH", testutil.PasswordHash)
	t.Setenv("MIN_FREE_GB", "1")
	t.Setenv("RECORDINGS_DIR", filepath.Join(dir, "missing"))
	if err := Run(t.Context()); err == nil {
		t.Fatal("started with a missing mount")
	}
	t.Setenv("RECORDINGS_DIR", dir)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := serve(ctx, "127.0.0.1:0"); err != nil {
		t.Fatal(err)
	}
}
