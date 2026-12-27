// Package web serves the embedded client and its same-origin API.
package web

import (
	"embed"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"mime"
	"net/http"

	"github.com/ofstudio/stroller/internal/auth"
	"github.com/ofstudio/stroller/internal/recorder"
)

var (
	errNoSession      = errors.New("missing session")
	errExpiredSession = errors.New("expired or invalid session")
)

//go:embed static
var assets embed.FS

// api serves the single account and its recordings.
type api struct {
	account  *auth.Account     // Login and session state shared by all requests
	manager  *recorder.Manager // Active jobs and access to saved recordings
	secure   bool              // Require HTTPS for the session cookie
	siteName string            // Optional label for dashboard data and server errors
}

// timerRequest distinguishes an explicit null timer from a missing field.
type timerRequest struct {
	Minutes json.RawMessage `json:"minutes"` // Remaining minutes or null to remove the timer
}

// loginRequest contains the credentials supplied by the sign-in form.
type loginRequest struct {
	Login    string `json:"login"`    // Username of the configured account
	Password string `json:"password"` // Submitted password used only for verification
}

// downloadReader hides the file descriptor from sendfile on restricted mounts.
type downloadReader struct {
	io.ReadSeeker // Seekable content for full and partial downloads
}

// statusResponse adds the optional site label to the authenticated dashboard.
type statusResponse struct {
	recorder.Status        // Current recordings and disk usage
	SiteName        string `json:"siteName,omitempty"` // Display name omitted for unnamed sites
}

// Handler serves the embedded client and protects the recording API with session cookies.
func Handler(account *auth.Account, m *recorder.Manager, secure bool, siteName string, log *slog.Logger) http.Handler {
	a := api{account: account, manager: m, secure: secure, siteName: siteName}
	files, _ := fs.Sub(assets, "static")
	mux := http.NewServeMux()
	mux.Handle("/", http.FileServerFS(files))
	// Serve the manifest consistently on hosts without a webmanifest MIME mapping.
	mux.HandleFunc("GET /manifest.webmanifest", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/manifest+json")
		http.ServeFileFS(w, r, files, "manifest.webmanifest")
	})
	// Older Apple clients look for the precomposed icon at a separate path.
	mux.HandleFunc("GET /apple-touch-icon-precomposed.png", func(w http.ResponseWriter, r *http.Request) {
		http.ServeFileFS(w, r, files, "apple-touch-icon.png")
	})
	mux.HandleFunc("POST /api/login", a.login)
	private := http.NewServeMux()
	private.HandleFunc("POST /api/logout", a.logout)
	// Return a consistent snapshot of disk usage, jobs and files.
	private.HandleFunc("GET /api/status", func(w http.ResponseWriter, r *http.Request) {
		s, err := m.Status()
		a.reply(w, statusResponse{Status: s, SiteName: a.siteName}, err)
	})
	// Return private stream URLs only when the recording form requests them.
	private.HandleFunc("GET /api/recent", func(w http.ResponseWriter, r *http.Request) {
		a.reply(w, m.Recent(), nil)
	})
	// Reserve the name before reporting a successful start.
	private.HandleFunc("POST /api/recordings", func(w http.ResponseWriter, r *http.Request) {
		var req recorder.Request
		if !a.decode(w, r, &req) {
			return
		}
		recording, err := m.Start(req)
		a.reply(w, recording, err)
	})
	// Include the source URL and log only in the detail response.
	private.HandleFunc("GET /api/recordings/{id}", func(w http.ResponseWriter, r *http.Request) {
		rec, err := m.Detail(r.PathValue("id"))
		a.reply(w, rec, err)
	})
	// Request a stop without waiting for MP4 finalization.
	private.HandleFunc("POST /api/recordings/{id}/stop", func(w http.ResponseWriter, r *http.Request) {
		a.reply(w, nil, m.Stop(r.PathValue("id")))
	})
	// Only explicit null can remove an existing deadline.
	private.HandleFunc("PUT /api/recordings/{id}/timer", func(w http.ResponseWriter, r *http.Request) {
		var req timerRequest
		if !a.decode(w, r, &req) {
			return
		}
		var duration *int
		if json.Unmarshal(req.Minutes, &duration) != nil {
			a.reply(w, nil, fs.ErrInvalid)
			return
		}
		a.reply(w, nil, m.Timer(r.PathValue("id"), duration))
	})
	private.HandleFunc("GET /api/files/{name}", a.download)
	// Reject deletion while the file is still being written.
	private.HandleFunc("DELETE /api/files/{name}", func(w http.ResponseWriter, r *http.Request) {
		a.reply(w, nil, m.Delete(r.PathValue("name")))
	})
	// Refresh the session and cookie together on authenticated requests.
	mux.Handle("/api/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := r.Cookie("stroller")
		if err != nil {
			a.reply(w, nil, errNoSession)
			return
		}
		if !account.Refresh(c.Value) {
			a.reply(w, nil, errExpiredSession)
			return
		}
		a.cookie(w, c.Value, int(auth.Lifetime.Seconds()))
		private.ServeHTTP(w, r)
	}))
	handler := http.NewCrossOriginProtection().Handler(mux)
	// Keep private data out of shared caches and restrict scripts to this origin.
	return logRequest(log, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; base-uri 'none'; frame-ancestors 'none'; form-action 'self'; object-src 'none'")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		handler.ServeHTTP(w, r)
	}))
}

// cookie sets session attributes consistently for login, renewal and logout.
func (a api) cookie(w http.ResponseWriter, token string, age int) {
	http.SetCookie(w, &http.Cookie{Name: "stroller", Value: token, Path: "/api/", HttpOnly: true, Secure: a.secure, SameSite: http.SameSiteStrictMode, MaxAge: age})
}

// login creates a session cookie after checking the submitted credentials.
func (a api) login(w http.ResponseWriter, r *http.Request) {
	var req loginRequest
	if !a.decode(w, r, &req) {
		return
	}
	token, err := a.account.Login(req.Login, req.Password)
	if err == nil {
		a.cookie(w, token, int(auth.Lifetime.Seconds()))
	}
	a.reply(w, nil, err)
}

// logout revokes the current session and expires its cookie.
func (a api) logout(w http.ResponseWriter, r *http.Request) {
	c, _ := r.Cookie("stroller")
	a.account.Logout(c.Value)
	w.Header().Del("Set-Cookie")
	a.cookie(w, "", -1)
	a.reply(w, nil, nil)
}

// download serves an inactive MP4 attachment with HTTP range support.
func (a api) download(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	f, info, err := a.manager.Download(name)
	if err != nil {
		a.reply(w, nil, err)
		return
	}
	defer f.Close()
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": name + ".mp4"}))
	// Encourage Safari to download the attachment instead of offering a video preview.
	w.Header().Set("Content-Type", "application/octet-stream")
	// Avoid sendfile on restricted mounts where it can fail after headers are sent.
	http.ServeContent(w, r, info.Name(), info.ModTime(), downloadReader{f})
}

// decode reads one bounded JSON value and rejects unknown fields and trailing input.
func (a api) decode(w http.ResponseWriter, r *http.Request, v any) bool {
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<10))
	d.DisallowUnknownFields()
	if d.Decode(v) != nil || d.Decode(new(any)) != io.EOF {
		a.reply(w, nil, fs.ErrInvalid)
		return false
	}
	return true
}

// reply maps domain errors to client messages without exposing internal error details.
func (a api) reply(w http.ResponseWriter, data any, err error) {
	if result, ok := w.(*responseLog); ok {
		result.observe(data, err)
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	if err != nil {
		code, msg := 500, "Ошибка сервера"
		switch {
		case errors.Is(err, auth.ErrLimited):
			code, msg = 429, "Слишком много попыток. Повторите через минуту"
		case errors.Is(err, errNoSession), errors.Is(err, errExpiredSession):
			code, msg = 401, "Войдите в приложение"
		case errors.Is(err, auth.ErrLogin):
			code, msg = 401, "Неверный логин или пароль"
		case errors.Is(err, fs.ErrExist):
			code, msg = 409, "Это имя уже занято. Введите другое"
		case errors.Is(err, fs.ErrInvalid):
			code, msg = 400, "Проверьте введённые данные"
		case errors.Is(err, fs.ErrNotExist):
			code, msg = 404, "Запись не найдена"
		case errors.Is(err, recorder.ErrSpace):
			code, msg = 507, "Недостаточно места или диск недоступен"
		case errors.Is(err, recorder.ErrActive):
			code, msg = 409, "Запись ещё не завершена"
		default:
			// A failed first status request cannot supply the normal dashboard label.
			if a.siteName != "" {
				msg += " " + a.siteName
			}
		}
		data = map[string]string{"error": msg}
		w.WriteHeader(code)
	} else if data == nil {
		w.WriteHeader(204)
		return
	}
	_ = json.NewEncoder(w).Encode(data)
}
