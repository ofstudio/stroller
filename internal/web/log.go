package web

import (
	"errors"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"time"

	"github.com/ofstudio/stroller/internal/auth"
	"github.com/ofstudio/stroller/internal/recorder"
)

// responseLog collects the outcome without buffering responses or recording request bodies.
type responseLog struct {
	http.ResponseWriter        // Original writer for streaming downloads
	status              int    // Final HTTP status, zero before the first write
	bytes               int64  // Response body bytes accepted by the writer
	err                 error  // Handler or response write failure
	recordingID         string // Server-assigned ID returned by a successful start
}

// Unwrap preserves access to the underlying writer for http.ResponseController.
func (w *responseLog) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// WriteHeader remembers the final response code, ignoring informational responses.
func (w *responseLog) WriteHeader(code int) {
	if w.status == 0 && code >= 200 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

// Write counts transferred bytes, including partial responses to range requests.
func (w *responseLog) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	n, err := w.ResponseWriter.Write(p)
	w.bytes += int64(n)
	if err != nil {
		w.err = err
	}
	return n, err
}

// observe associates the API outcome with the request without logging arbitrary payloads.
func (w *responseLog) observe(data any, err error) {
	w.err = err
	if rec, ok := data.(recorder.Recording); ok && err == nil {
		w.recordingID = rec.ID
	}
}

// outcome chooses the level and action for one completed request.
func (w *responseLog) outcome(r *http.Request) (slog.Level, string) {
	switch {
	case w.status >= 500 && w.status != http.StatusInsufficientStorage:
		return slog.LevelError, "[http] request failed"
	case w.status == http.StatusUnauthorized:
		if r.Pattern == "POST /api/login" {
			return slog.LevelWarn, "[auth] login failed"
		}
		if errors.Is(w.err, errNoSession) && r.Method == http.MethodGet && r.URL.Path == "/api/status" {
			// The client probes for an existing session before displaying the login screen.
			return slog.LevelDebug, "[auth] no session"
		}
		return slog.LevelWarn, "[auth] access denied"
	case w.status == http.StatusForbidden:
		return slog.LevelWarn, "[auth] request forbidden"
	case errors.Is(w.err, auth.ErrLimited):
		return slog.LevelWarn, "[auth] login rate limited"
	case w.status >= 400:
		return slog.LevelWarn, "[http] request rejected"
	case w.err != nil:
		return slog.LevelWarn, "[http] response interrupted"
	}
	switch r.Pattern {
	case "POST /api/login":
		return slog.LevelInfo, "[auth] logged in"
	case "POST /api/logout":
		return slog.LevelInfo, "[auth] logged out"
	case "DELETE /api/files/{name}":
		return slog.LevelInfo, "[storage] recording deleted"
	case "GET /api/files/{name}":
		if r.Method == http.MethodHead {
			return slog.LevelDebug, "[storage] file availability checked"
		}
		return slog.LevelInfo, "[storage] file request served"
	case "/", "GET /manifest.webmanifest", "GET /apple-touch-icon-precomposed.png", "GET /api/status", "GET /api/recent", "GET /api/recordings/{id}":
		return slog.LevelDebug, "[http] request handled"
	default:
		return slog.LevelInfo, "[http] request handled"
	}
}

// logRequest records one outcome per request, including cross-origin rejections.
// Keep the requested path even when the static file handler matches a missing resource.
func logRequest(log *slog.Logger, next http.Handler) http.Handler {
	// Measure the entire handler chain, including streamed file transfers.
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		result := &responseLog{ResponseWriter: w}
		next.ServeHTTP(result, r)
		if result.status == 0 {
			result.status = http.StatusOK
		}
		level, message := result.outcome(r)
		if !log.Enabled(r.Context(), level) {
			return
		}

		// Exclude the query and bound the size of untrusted paths in the log.
		path := r.URL.EscapedPath()
		if len(path) > 1024 {
			path = path[:1024] + "..."
		}
		attrs := []slog.Attr{
			slog.String("method", r.Method), slog.String("path", path),
			slog.Int("status", result.status),
			slog.Int64("bytes", result.bytes), slog.Duration("duration", time.Since(start)),
		}
		if result.err != nil {
			// Drop filesystem paths, which can include untrusted request components.
			var pathErr *fs.PathError
			if errors.As(result.err, &pathErr) {
				result.err = pathErr.Err
			}
			// Socket errors include both endpoints. Keep only the underlying failure.
			var opErr *net.OpError
			if errors.As(result.err, &opErr) {
				result.err = opErr.Err
			}
			attrs = append(attrs, slog.Any("error", result.err))
		} else if result.status < 400 {
			id := result.recordingID
			if id == "" {
				id = r.PathValue("id")
			}
			if id != "" {
				attrs = append(attrs, slog.String("recording_id", id))
			}
			if name := r.PathValue("name"); name != "" {
				attrs = append(attrs, slog.String("file", name+".mp4"))
			}
		}
		log.LogAttrs(r.Context(), level, message, attrs...)
	})
}
