package recorder

import (
	"errors"
	"log/slog"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
)

// sourceError carries safe Streamlink diagnostics to the recording's final event.
type sourceError struct {
	error              // Wrapped process failure without stderr
	fields []slog.Attr // Validated details from the final source attempt
}

// Unwrap preserves the original process error for callers.
func (e *sourceError) Unwrap() error { return e.error }

// sourceFailure extracts diagnostics after Wait has drained the source's stderr.
func sourceFailure(err error, logs *logBuffer) error {
	fields := []slog.Attr{slog.String("tool", "streamlink")}
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.Exited() {
		fields = append(fields, slog.Int("exit_code", exit.ExitCode()))
	}
	return &sourceError{err, append(fields, sourceDetails(logs.String())...)}
}

var (
	sourceHost   = regexp.MustCompile(`(?:Failed to resolve |host=)['"]([a-zA-Z0-9.-]{1,253})['"]`)
	sourceErrno  = regexp.MustCompile(`\[Errno (-?[0-9]{1,6})\]`)
	sourceStatus = regexp.MustCompile(`\b([45][0-9]{2}) (?:Client|Server) Error\b`)
	tunnelStatus = regexp.MustCompile(`Tunnel connection failed: ([45][0-9]{2})\b`)
)

// sourceDetails classifies the last attempt without copying arbitrary messages into slog.
func sourceDetails(output string) []slog.Attr {
	// Streamlink may retry several times before reporting a different failure.
	if i := strings.LastIndex(output, "[cli][error]"); i >= 0 {
		output = output[i:]
	}
	status := sourceStatus.FindStringSubmatch(output)
	if status == nil {
		status = tunnelStatus.FindStringSubmatch(output)
	}
	var cause string
	var fields []slog.Attr
	switch {
	case strings.Contains(output, "NameResolutionError"), strings.Contains(output, "Failed to resolve"):
		cause = "dns_resolution_failed"
	case strings.Contains(output, "timed out"), strings.Contains(output, "TimeoutError"), strings.Contains(output, "ReadTimeout"):
		cause = "timeout"
	case strings.Contains(output, "Connection refused"), strings.Contains(output, "NewConnectionError"), strings.Contains(output, "ConnectionError"):
		cause = "connection_failed"
	case status != nil:
		// Streamlink appends a generic no-streams summary after the last HTTP failure.
		code, _ := strconv.Atoi(status[1])
		cause = "http_error"
		fields = append(fields, slog.Int("http_status", code))
	case strings.Contains(output, "No playable streams found"), strings.Contains(output, "No streams found"):
		cause = "no_streams"
	default:
		return nil
	}
	fields = append(fields, slog.String("cause", cause))
	if match := sourceHost.FindStringSubmatch(output); match != nil {
		fields = append(fields, slog.String("host", match[1]))
	}
	if match := sourceErrno.FindStringSubmatch(output); match != nil {
		n, _ := strconv.Atoi(match[1])
		fields = append(fields, slog.Int("errno", n))
	}
	return fields
}
