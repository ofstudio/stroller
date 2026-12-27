package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ofstudio/stroller/internal/testutil"
)

// TestLoad checks required settings, tool discovery, disk reserve and cookie policy.
func TestLoad(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	t.Setenv("INSECURE_COOKIE", "")
	if err := os.Unsetenv("INSECURE_COOKIE"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("RECORDINGS_DIR", dir)
	t.Setenv("MIN_FREE_GB", "1.5")
	t.Setenv("LOGIN", "user")
	t.Setenv("SITE_NAME", "  Дом  ")
	t.Setenv("PASSWORD_HASH", testutil.PasswordHash)
	for _, key := range []string{"RECORDINGS_DIR", "LOGIN", "PASSWORD_HASH"} {
		// Isolate each missing variable from the other settings.
		t.Run(key, func(t *testing.T) {
			t.Setenv(key, "")
			if _, err := Load(); err == nil || !strings.Contains(err.Error(), key) {
				t.Fatalf("missing %s: %v", key, err)
			}
		})
	}
	for _, value := range []string{"NaN", "Inf", "-1", "unknown", "17179869184"} {
		// Reject invalid limits before checking for media tools.
		t.Run(value, func(t *testing.T) {
			t.Setenv("MIN_FREE_GB", value)
			if _, err := Load(); err == nil {
				t.Fatal("invalid limit accepted")
			}
		})
	}
	for _, name := range []string{"streamlink", "ffmpeg", "ffprobe"} {
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), name) {
			t.Fatalf("missing %s: %v", name, err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0700); err != nil {
			t.Fatal(err)
		}
	}
	c, err := Load()
	if err != nil || c.SiteName != "Дом" || c.InsecureCookie || c.Dir != dir || c.MinFree != 1536<<20 || c.Account == nil || Version() != "dev" {
		t.Fatalf("config: %+v %v", c, err)
	}

	if err := os.Unsetenv("MIN_FREE_GB"); err != nil {
		t.Fatal(err)
	}
	if cfg, err := Load(); err != nil || cfg.MinFree != 0 {
		t.Fatalf("unset MIN_FREE_GB: %d, %v", cfg.MinFree, err)
	}
	for _, value := range []string{"", "0"} {
		t.Setenv("MIN_FREE_GB", value)
		if cfg, err := Load(); err != nil || cfg.MinFree != 0 {
			t.Fatalf("MIN_FREE_GB=%q: %d, %v", value, cfg.MinFree, err)
		}
	}
	for _, name := range []string{"", "   "} {
		t.Setenv("SITE_NAME", name)
		if cfg, err := Load(); err != nil || cfg.SiteName != "" {
			t.Fatalf("blank site name: %q, %v", cfg.SiteName, err)
		}
	}
	for _, value := range []string{"true", "false", "", "invalid"} {
		// Only an explicit true value should disable the Secure attribute.
		t.Run("cookie-"+value, func(t *testing.T) {
			t.Setenv("INSECURE_COOKIE", value)
			c, err := Load()
			if value == "" || value == "invalid" {
				if err == nil || !strings.Contains(err.Error(), "INSECURE_COOKIE") {
					t.Fatal(err)
				}
			} else if err != nil || c.InsecureCookie != (value == "true") {
				t.Fatal(c, err)
			}
		})
	}
	t.Setenv("PASSWORD_HASH", "invalid")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "PASSWORD_HASH") {
		t.Fatal(err)
	}
}
