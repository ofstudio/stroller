package web

import (
	"bytes"
	"encoding/json"
	"image/png"
	"io"
	"io/fs"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"syscall"
	"testing"

	"github.com/ofstudio/stroller/internal/auth"
	"github.com/ofstudio/stroller/internal/recorder"
	"github.com/ofstudio/stroller/internal/storage"
	"github.com/ofstudio/stroller/internal/testutil"
)

// TestAPI checks access control, JSON validation and authenticated file transfers.
func TestAPI(t *testing.T) {
	store, err := storage.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	f, err := store.Create("Эфир")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.WriteString("recording"); err != nil {
		t.Fatal(err)
	}
	f.Close()
	account, err := auth.New("user", testutil.PasswordHash)
	if err != nil {
		t.Fatal(err)
	}
	manager := recorder.New(store, 0, slog.Default())
	defer manager.Close()
	var events bytes.Buffer
	h := Handler(account, manager, true, "Дом", slog.New(slog.NewTextHandler(&events, nil)))
	var cookie *http.Cookie
	// Reuse the current session and check the response status for every request.
	call := func(method, path, body string, want int, headers ...string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		if cookie != nil {
			r.AddCookie(cookie)
		}
		for i := 0; i < len(headers); i += 2 {
			r.Header.Set(headers[i], headers[i+1])
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %s: got %d, want %d: %s", method, path, w.Code, want, w.Body)
		}
		return w
	}
	const file = "/api/files/Эфир"
	const login = `{"login":"user","password":"password"}`
	if !strings.Contains(call("GET", "/", "", 200).Body.String(), "Stroller") {
		t.Fatal("missing UI")
	}
	if call("HEAD", "/", "", 200).Body.Len() != 0 {
		t.Fatal("unexpected HEAD body")
	}
	call("GET", "/app.js", "", 200)
	for _, icon := range []string{"/apple-touch-icon.png", "/apple-touch-icon-precomposed.png", "/favicon.ico"} {
		get := call("GET", icon, "", 200)
		head := call("HEAD", icon, "", 200)
		if !strings.HasPrefix(get.Header().Get("Content-Type"), "image/") || get.Body.Len() == 0 || head.Body.Len() != 0 {
			t.Fatalf("invalid icon response for %s", icon)
		}
	}
	call("GET", "/api/status", "", 401)
	if events.Len() != 0 {
		t.Fatalf("unexpected startup noise: %s", &events)
	}
	call("HEAD", "/missing.ico?token=private-query", "", 404, "User-Agent", "private-agent", "X-Real-IP", "192.0.2.42")
	call("GET", "/api/recent", "", 401)
	call("HEAD", file, "", 401)
	call("GET", file, "", 401)
	call("DELETE", file, "", 401)
	call("POST", "/api/login", login, 403, "Sec-Fetch-Site", "cross-site")
	// Both credential errors must look alike and leave the browser signed out.
	unknown := call("POST", "/api/login?token=private-query", `{"login":"private-user","password":"private-password"}`, 401)
	wrong := call("POST", "/api/login", `{"login":"user","password":"private-password"}`, 401)
	if unknown.Body.String() != wrong.Body.String() || unknown.Header().Get("Set-Cookie") != "" || wrong.Header().Get("Set-Cookie") != "" {
		t.Fatal("inconsistent login rejection or unexpected cookie")
	}
	call("POST", "/api/login", login+"{}", 400)
	call("POST", "/api/login", `{"extra":1}`, 400)
	w := call("POST", "/api/login", login, 204)
	cookie = w.Result().Cookies()[0]
	if !cookie.Secure || !cookie.HttpOnly || cookie.SameSite != http.SameSiteStrictMode || cookie.MaxAge != 2592000 {
		t.Fatal("session cookie flags")
	}
	recent := call("GET", "/api/recent", "", 200)
	if strings.TrimSpace(recent.Body.String()) != "[]" || recent.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("expected empty private history")
	}
	before := events.Len()
	w = call("GET", "/api/status", "", 200)
	if events.Len() != before {
		t.Fatal("dashboard polling should only be logged at DEBUG")
	}
	if !strings.Contains(w.Body.String(), `"siteName":"Дом"`) || !strings.Contains(w.Body.String(), "Эфир") || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatal(w.Body)
	}
	call("GET", "/api/recordings/unknown", "", 404)
	call("POST", "/api/recordings/missing/stop", "", 404)
	call("PUT", "/api/recordings/missing/timer", `{}`, 400)
	call("PUT", "/api/recordings/missing/timer", `{"minutes":null}`, 404)
	call("PUT", "/api/recordings/missing/timer", `{"minutes":0}`, 400)
	call("POST", "/api/recordings", `{"name":"Эфир","url":"https://example.invalid"}`, 409)
	call("POST", "/api/recordings", `{"name":"../out","url":"https://example.invalid"}`, 400)
	call("GET", "/api/files/..%2Fescape", "", 400)
	call("DELETE", file, "", 403, "Origin", "https://cross.invalid")
	// Check the attachment name and binary media type for all download responses.
	checkAttachment := func(header http.Header, filename string) {
		t.Helper()
		disposition, params, err := mime.ParseMediaType(header.Get("Content-Disposition"))
		if err != nil || disposition != "attachment" || params["filename"] != filename {
			t.Fatalf("unexpected attachment for %q: %q", filename, header.Get("Content-Disposition"))
		}
		if header.Get("Content-Type") != "application/octet-stream" || header.Get("X-Content-Type-Options") != "nosniff" {
			t.Fatalf("unexpected download type %q or sniffing policy %q", header.Get("Content-Type"), header.Get("X-Content-Type-Options"))
		}
	}
	before = events.Len()
	head := call("HEAD", file, "", 200)
	checkAttachment(head.Header(), "Эфир.mp4")
	if head.Body.Len() != 0 || head.Header().Get("Content-Length") != "9" || head.Header().Get("Accept-Ranges") != "bytes" || events.Len() != before {
		t.Fatalf("unexpected file check: %v", head.Header())
	}
	call("HEAD", "/api/files/missing", "", 404)
	w = call("GET", file, "", 206, "Range", "bytes=1-3")
	checkAttachment(w.Header(), "Эфир.mp4")
	if w.Header().Get("Content-Range") != "bytes 1-3/9" || w.Body.String() != "eco" {
		t.Fatal(w.Header(), w.Body)
	}
	// Use a real socket. ResponseRecorder cannot exercise the sendfile path.
	large, err := store.Create("large")
	if err != nil {
		t.Fatal(err)
	}
	payload := strings.Repeat("recording", 100000)
	if _, err = large.WriteString(payload); err != nil {
		t.Fatal(err)
	}
	large.Close()
	server := httptest.NewServer(h)
	defer server.Close()
	req, err := http.NewRequest("GET", server.URL+"/api/files/large", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.AddCookie(cookie)
	res, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	checkAttachment(res.Header, "large.mp4")
	got, err := io.ReadAll(res.Body)
	if err != nil || string(got) != payload {
		t.Fatalf("downloaded %d of %d bytes: %v", len(got), len(payload), err)
	}
	call("DELETE", file, "", 204)
	call("GET", file, "", 404)
	old := cookie
	call("POST", "/api/logout", "", 204)
	cookie = old
	call("GET", "/api/status", "", 401)
	// Only the configured login reports a depleted password budget.
	for range 6 {
		call("POST", "/api/login", `{"login":"user","password":"private-password"}`, 401)
	}
	call("POST", "/api/login", login, 429)
	call("POST", "/api/login", `{"login":"private-user","password":"password"}`, 401)
	// Wait for logging of the full download before reading the shared buffer.
	server.Close()
	for _, want := range []string{"missing session", "expired or invalid session", "invalid credentials", "[auth] login failed", "[auth] logged in", "[auth] logged out", "[storage] recording deleted",
		"path=/api/recordings/unknown", "method=HEAD path=/missing.ico status=404", "level=WARN", "status=206 bytes=3", "status=200 bytes=900000", "file=Эфир.mp4"} {
		if !strings.Contains(events.String(), want) {
			t.Fatalf("missing %q in HTTP log", want)
		}
	}
	for _, secret := range []string{"remote=", "192.0.2.42", "user_agent=", "private-", "example.invalid", "cross.invalid", cookie.Value, testutil.PasswordHash} {
		if strings.Contains(events.String(), secret) {
			t.Fatal("sensitive request data leaked into HTTP log")
		}
	}
}

// TestServerErrorLabel checks the first failed dashboard response before the client knows the site.
func TestServerErrorLabel(t *testing.T) {
	for name, want := range map[string]string{"": "Ошибка сервера", "Дом": "Ошибка сервера Дом"} {
		a := api{siteName: name}
		w := httptest.NewRecorder()
		a.reply(w, statusResponse{SiteName: name}, fs.ErrPermission)
		var data map[string]string
		if w.Code != 500 || json.Unmarshal(w.Body.Bytes(), &data) != nil || data["error"] != want {
			t.Fatalf("unexpected server error for %q: %d %s", name, w.Code, w.Body)
		}
		w = httptest.NewRecorder()
		a.reply(w, nil, errNoSession)
		if w.Code != 401 || json.Unmarshal(w.Body.Bytes(), &data) != nil || data["error"] != "Войдите в приложение" {
			t.Fatalf("unexpected session error: %d %s", w.Code, w.Body)
		}
	}
}

// TestRequestLog checks that even DEBUG events use safe fields and each request has one outcome.
func TestRequestLog(t *testing.T) {
	var events bytes.Buffer
	log := slog.New(slog.NewTextHandler(&events, &slog.HandlerOptions{Level: slog.LevelDebug}))
	mux := http.NewServeMux()
	a := api{}
	// The detail response contains data that must never appear in the server log.
	mux.HandleFunc("GET /api/recordings/{id}", func(w http.ResponseWriter, r *http.Request) {
		a.reply(w, recorder.Recording{ID: "abc", URL: "https://private.invalid", Log: "private diagnostic"}, nil)
	})
	// A filesystem failure should retain the cause without echoing its path.
	mux.HandleFunc("GET /api/files/{name}", func(w http.ResponseWriter, r *http.Request) {
		a.reply(w, nil, &fs.PathError{Op: "open", Path: "/private/" + r.PathValue("name"), Err: fs.ErrPermission})
	})
	h := logRequest(log, mux)
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/api/recordings/abc?private", nil))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/api/files/sample", nil))
	if strings.Count(events.String(), "\n") != 2 || strings.Contains(events.String(), "private") {
		t.Fatal("duplicate, missing or unsafe request log")
	}
	for _, want := range []string{"level=DEBUG", "recording_id=abc", "level=ERROR", "status=500", fs.ErrPermission.Error()} {
		if !strings.Contains(events.String(), want) {
			t.Fatalf("missing %q in %s", want, &events)
		}
	}
}

// TestSessionCookies checks the configured transport policy throughout a session.
func TestSessionCookies(t *testing.T) {
	for _, secure := range []bool{false, true} {
		// Use the opposite proxy scheme to detect accidental reliance on forwarded headers.
		t.Run(map[bool]string{true: "secure", false: "insecure"}[secure], func(t *testing.T) {
			account, err := auth.New("user", testutil.PasswordHash)
			if err != nil {
				t.Fatal(err)
			}
			store, err := storage.Open(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			manager := recorder.New(store, 0, slog.Default())
			defer manager.Close()
			h := Handler(account, manager, secure, "", slog.Default())
			var cookie *http.Cookie
			// Carry the issued token through login, renewal and logout.
			check := func(method, path, body string, want, age int) {
				t.Helper()
				r := httptest.NewRequest(method, path, strings.NewReader(body))
				r.Header.Set("X-Forwarded-Proto", map[bool]string{true: "http", false: "https"}[secure])
				if cookie != nil {
					r.AddCookie(cookie)
				}
				w := httptest.NewRecorder()
				h.ServeHTTP(w, r)
				if path == "/api/status" && strings.Contains(w.Body.String(), "siteName") {
					t.Fatal("empty site name should be omitted")
				}
				cookies := w.Result().Cookies()
				if w.Code != want || len(cookies) != 1 {
					t.Fatalf("%s: status %d, cookies %d", path, w.Code, len(cookies))
				}
				cookie = cookies[0]
				if cookie.Secure != secure || cookie.MaxAge != age || !cookie.HttpOnly || cookie.SameSite != http.SameSiteStrictMode || cookie.Path != "/api/" {
					t.Fatalf("%s: unexpected cookie attributes", path)
				}
			}
			check("POST", "/api/login", `{"login":"user","password":"password"}`, 204, 2592000)
			check("GET", "/api/status", "", 200, 2592000)
			check("POST", "/api/logout", "", 204, -1)
		})
	}
}

// TestInterruptedDownloadLog preserves the socket failure without exposing either endpoint.
func TestInterruptedDownloadLog(t *testing.T) {
	var events bytes.Buffer
	log := slog.New(slog.NewTextHandler(&events, nil))
	// Simulate a client closing the connection after the download has started.
	h := logRequest(log, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.(*responseLog).err = &net.OpError{
			Op: "write", Net: "tcp", Err: syscall.EPIPE,
			Source: &net.TCPAddr{Port: 8080}, Addr: &net.TCPAddr{Port: 62722},
		}
	}))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/api/files/test", nil))
	line := events.String()
	if !strings.Contains(line, "broken pipe") || strings.Contains(line, ":8080") || strings.Contains(line, ":62722") {
		t.Fatal(line)
	}
}

// TestManifest checks public installation metadata and icon dimensions.
func TestManifest(t *testing.T) {
	h := Handler(nil, nil, true, "", slog.Default())
	// Fetch public resources through the same HTTP stack as installed clients.
	get := func(path string) *httptest.ResponseRecorder {
		t.Helper()
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		if w.Code != 200 {
			t.Fatalf("%s: %d", path, w.Code)
		}
		return w
	}
	// Installation must work before authentication, including all advertised PNG sizes.
	manifest := get("/manifest.webmanifest")
	if manifest.Header().Get("Content-Type") != "application/manifest+json" {
		t.Fatal(manifest.Header())
	}
	var app map[string]json.RawMessage
	if err := json.Unmarshal(manifest.Body.Bytes(), &app); err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]string{"name": "Stroller", "start_url": "/", "scope": "/", "display": "standalone", "theme_color": "#1565FA"} {
		if string(app[key]) != `"`+want+`"` {
			t.Fatalf("manifest %s = %s", key, app[key])
		}
	}
	var icons []map[string]string
	if err := json.Unmarshal(app["icons"], &icons); err != nil {
		t.Fatal(err)
	}
	sizes := map[string]int{"192x192": 192, "512x512": 512, "512x512maskable": 512}
	for _, icon := range icons {
		key := icon["sizes"] + icon["purpose"]
		want := sizes[key]
		image := get(icon["src"])
		config, err := png.DecodeConfig(image.Body)
		if err != nil || config.Width != want || config.Height != want || icon["type"] != "image/png" || image.Header().Get("Content-Type") != icon["type"] {
			t.Fatalf("invalid icon %v: %v", icon, err)
		}
		delete(sizes, key)
	}
	if len(sizes) != 0 {
		t.Fatal("missing icons", sizes)
	}
}
