package web

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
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
	h := Handler(account, manager, true)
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
	call("GET", "/app.js", "", 200)
	call("GET", "/api/status", "", 401)
	call("GET", file, "", 401)
	call("DELETE", file, "", 401)
	call("POST", "/api/login", login, 403, "Sec-Fetch-Site", "cross-site")
	call("POST", "/api/login", `{}`, 401)
	call("POST", "/api/login", login+"{}", 400)
	call("POST", "/api/login", `{"extra":1}`, 400)
	w := call("POST", "/api/login", login, 204)
	cookie = w.Result().Cookies()[0]
	if !cookie.Secure || !cookie.HttpOnly || cookie.SameSite != http.SameSiteStrictMode || cookie.MaxAge != 2592000 {
		t.Fatal("session cookie flags")
	}
	w = call("GET", "/api/status", "", 200)
	if !strings.Contains(w.Body.String(), "Эфир") || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatal(w.Body)
	}
	call("GET", "/api/recordings/missing", "", 404)
	call("POST", "/api/recordings/missing/stop", "", 404)
	call("PUT", "/api/recordings/missing/timer", `{}`, 400)
	call("PUT", "/api/recordings/missing/timer", `{"minutes":null}`, 404)
	call("PUT", "/api/recordings/missing/timer", `{"minutes":0}`, 400)
	call("POST", "/api/recordings", `{"name":"Эфир","url":"https://example.invalid"}`, 409)
	call("POST", "/api/recordings", `{"name":"../out","url":"https://example.invalid"}`, 400)
	call("GET", "/api/files/..%2Fescape", "", 400)
	call("DELETE", file, "", 403, "Origin", "https://cross.invalid")
	w = call("GET", file, "", 206, "Range", "bytes=1-3")
	if w.Body.String() != "eco" || !strings.HasPrefix(w.Header().Get("Content-Disposition"), "attachment") || w.Header().Get("Content-Type") != "video/mp4" {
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
	got, err := io.ReadAll(res.Body)
	if err != nil || string(got) != payload {
		t.Fatalf("downloaded %d of %d bytes: %v", len(got), len(payload), err)
	}
	call("DELETE", file, "", 204)
	call("GET", file, "", 404)
	call("POST", "/api/logout", "", 204)
	call("GET", "/api/status", "", 401)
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
			h := Handler(account, manager, secure)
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
