// Package config loads the server settings from the environment.
package config

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"

	"github.com/ofstudio/stroller/internal/auth"
)

var version = "dev"

// Version returns the build version or "dev" for an unversioned build.
func Version() string { return version }

// Config contains the validated settings for a single server instance.
type Config struct {
	SiteName       string        // Optional name displayed in the dashboard status bar
	Dir            string        // Directory for recorded video files
	MinFree        uint64        // Disk reserve in bytes, zero disables the limit
	Account        *auth.Account // User account and active sessions
	InsecureCookie bool          // Allow session cookies over HTTP
}

// Load validates required settings and checks that all media tools are available.
// Configuration errors identify the setting without revealing its value.
func Load() (Config, error) {
	for _, name := range []string{"RECORDINGS_DIR", "LOGIN", "PASSWORD_HASH"} {
		if strings.TrimSpace(os.Getenv(name)) == "" {
			return Config{}, fmt.Errorf("%s is required", name)
		}
	}
	gb, err := strconv.ParseFloat(cmp.Or(os.Getenv("MIN_FREE_GB"), "0"), 64)
	if err != nil || !(gb >= 0 && gb < 1<<34) {
		return Config{}, errors.New("invalid MIN_FREE_GB")
	}
	var insecure bool
	if value, ok := os.LookupEnv("INSECURE_COOKIE"); ok {
		insecure, err = strconv.ParseBool(value)
		if err != nil {
			return Config{}, errors.New("invalid INSECURE_COOKIE")
		}
	}
	account, err := auth.New(os.Getenv("LOGIN"), os.Getenv("PASSWORD_HASH"))
	if err != nil {
		return Config{}, err
	}
	for _, bin := range []string{"streamlink", "ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(bin); err != nil {
			return Config{}, err
		}
	}
	return Config{
		SiteName:       strings.TrimSpace(os.Getenv("SITE_NAME")),
		Dir:            os.Getenv("RECORDINGS_DIR"),
		MinFree:        uint64(gb * (1 << 30)),
		Account:        account,
		InsecureCookie: insecure,
	}, nil
}
