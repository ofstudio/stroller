package recorder

import (
	"bytes"
	"io"
	"log/slog"
	"os"
	"strings"
	"testing"
)

// TestSourceFailure checks that retries produce one safe diagnostic on completion.
func TestSourceFailure(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	installTool(t, dir, "streamlink", `for n in 1 2; do
echo "[cli][error] Unable to open URL: https://private.invalid/?key=private (NameResolutionError: Failed to resolve 'media.example' ([Errno -2] Name does not resolve))" >&2
done
exit 1`)
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	var events bytes.Buffer
	j := job{reason: "error", log: slog.New(slog.NewTextHandler(&events, nil))}
	err = (&sourceNetwork{}).record(t.Context(), source, io.Discard, &j.logs, j.log)
	if err == nil || !strings.Contains(j.logs.String(), "NameResolutionError") {
		t.Fatal("missing source failure or UI diagnostics")
	}
	j.logFinish(0, info, err, nil, nil)
	for _, want := range []string{"level=ERROR", "recording finished", "tool=streamlink", "cause=dns_resolution_failed", "host=media.example", "errno=-2", "exit_code=1"} {
		if strings.Count(events.String(), want) != 1 {
			t.Fatalf("expected one %q in %s", want, &events)
		}
	}
	for _, secret := range []string{"private", "NameResolutionError", "Unable to open URL"} {
		if strings.Contains(events.String(), secret) {
			t.Fatal("raw source diagnostics in server log")
		}
	}
	events.Reset()
	j.stopReason, j.reason = "manual", "manual"
	j.logFinish(0, info, nil, nil, nil)
	if strings.Contains(events.String(), "cause=") || !strings.Contains(events.String(), "level=INFO") {
		t.Fatal("reported a failure after manual stop")
	}
}

// TestSourceDetails checks classification and prevents stale or untrusted fields.
func TestSourceDetails(t *testing.T) {
	for message, want := range map[string]string{
		"Read timed out":                        "cause=timeout",
		"Connection refused":                    "cause=connection_failed",
		"No playable streams found on this URL": "cause=no_streams",
		"503 Server Error: Unavailable\n[cli][error] 403 Client Error: Forbidden\nerror: No playable streams found on this URL": "http_status=403 cause=http_error",
		"Tunnel connection failed: 403 Forbidden": "http_status=403 cause=http_error",
		"403 Client Error: Forbidden":             "http_status=403 cause=http_error",
		"503 Server Error: Unavailable":           "http_status=503 cause=http_error",
		"NameResolutionError host='secret@host'":  "cause=dns_resolution_failed",
		"unknown error with secret":               "",
	} {
		var got []string
		for _, field := range sourceDetails("[cli][error] NameResolutionError host='stale'\n[cli][error] " + message) {
			got = append(got, field.String())
		}
		if strings.Join(got, " ") != want {
			t.Errorf("%s: got %v, want %s", message, got, want)
		}
	}
}
