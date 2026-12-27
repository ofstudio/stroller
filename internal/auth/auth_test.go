package auth

import (
	"strings"
	"testing"
	"time"

	"github.com/ofstudio/stroller/internal/testutil"
)

// TestAccount checks bcrypt credentials, session isolation, expiry and rate limiting.
func TestAccount(t *testing.T) {
	hash := testutil.PasswordHash
	for _, bad := range []string{"", "plaintext", hash + "!", hash[:59], strings.Replace(hash, "$05$", "$32$", 1), hash[:30] + "!" + hash[31:]} {
		if _, err := New("user", bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	a, err := New("user", hash)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = a.Login("user", "bad"); err != ErrLogin {
		t.Fatal(err)
	}
	if _, err = a.Login("other", "password"); err != ErrLogin {
		t.Fatal(err)
	}
	first, err := a.Login("user", "password")
	if err != nil {
		t.Fatal(err)
	}
	second, err := a.Login("user", "password")
	if err != nil || first == second || first == "" {
		t.Fatal("sessions should be independent")
	}
	a.sessions[first] = time.Now().Add(time.Minute)
	if !a.Refresh(first) || time.Until(a.sessions[first]) < Lifetime-time.Second {
		t.Fatal("session not extended")
	}
	a.Logout(second)
	if a.Refresh(second) || !a.Refresh(first) {
		t.Fatal("logout affected another device")
	}
	a.sessions[first] = time.Now().Add(-1)
	if a.Refresh(first) || a.Refresh("") {
		t.Fatal("accepted invalid token")
	}
	a.failures = 6
	if _, err = a.Login("user", "password"); err != ErrLimited {
		t.Fatal(err)
	}
}

// TestLoginThrottle checks that only the configured login uses the password budget.
func TestLoginThrottle(t *testing.T) {
	a, err := New("user", testutil.PasswordHash)
	if err != nil {
		t.Fatal(err)
	}
	for _, login := range []string{"", "User", "user ", " user", "other", "use", "users"} {
		if token, err := a.Login(login, "password"); err != ErrLogin || token != "" {
			t.Fatalf("unexpected result for unknown login: %v", err)
		}
	}
	if a.failures != 0 || !a.reset.IsZero() || a.signingIn {
		t.Fatal("unknown logins changed the throttle")
	}
	if _, err := a.Login("user", "password"); err != nil {
		t.Fatal(err)
	}

	// Simulate an in-flight password check without depending on bcrypt timing.
	a.signingIn = true
	if _, err := a.Login("other", "password"); err != ErrLogin || !a.signingIn {
		t.Fatal("unknown login interfered with a password check")
	}
	if _, err := a.Login("user", "password"); err != ErrLimited {
		t.Fatal("concurrent password check allowed")
	}
	a.signingIn = false

	for i := 1; i <= 6; i++ {
		if _, err := a.Login("user", "bad"); err != ErrLogin {
			t.Fatal(err)
		}
		if _, err := a.Login("other", "password"); err != ErrLogin || a.failures != i {
			t.Fatal("unknown login changed the failure count or exposed the limit")
		}
	}
	if _, err := a.Login("user", "password"); err != ErrLimited {
		t.Fatal("expected throttling after six failures")
	}
	a.reset = time.Now().Add(-time.Second)
	if _, err := a.Login("user", "password"); err != nil {
		t.Fatal(err)
	}
}

// TestPasswordLength protects the 72-byte bcrypt boundary against silent truncation.
func TestPasswordLength(t *testing.T) {
	// Generated with htpasswd from 72 ASCII zeros.
	const hash = `$2y$05$FDEsvxJaZ5IBFd6joMU36O41jJTMtWZ10dPPT7.i/vwn/xeD9I2kG`
	a, err := New("user", hash)
	if err != nil {
		t.Fatal(err)
	}
	password := strings.Repeat("0", 72)
	if _, err = a.Login("user", password); err != nil {
		t.Fatal(err)
	}
	if _, err = a.Login("user", password+"x"); err != ErrLogin {
		t.Fatal("accepted a truncated password")
	}
}
