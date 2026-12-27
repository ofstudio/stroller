// Package auth manages a single account and its in-memory sessions.
package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"regexp"
	"sync"
	"time"

	"golang.org/x/crypto/bcrypt"
)

// Lifetime is the maximum idle time of a session.
const Lifetime = 30 * 24 * time.Hour

var (
	ErrLimited = errors.New("too many attempts")
	ErrLogin   = errors.New("invalid credentials")

	// Cost alone does not validate the encoded salt and checksum.
	hashFormat = regexp.MustCompile(`^\$2[aby]\$[0-9]{2}\$[./A-Za-z0-9]{21}[.Oeu][./A-Za-z0-9]{30}[.CGKOSWaeimquy26]$`)
)

// Account authenticates a single user and tracks independent device sessions.
// Safe for concurrent use.
type Account struct {
	loginHash [sha256.Size]byte    // Fixed-size digest of the configured login
	hash      []byte               // bcrypt hash supplied by the administrator
	mu        sync.Mutex           // Protects sessions and login throttling
	sessions  map[string]time.Time // Sliding expiration time by session token
	failures  int                  // Failed attempts in the current one-minute window
	reset     time.Time            // Start of the next login attempt window
	signingIn bool                 // Whether a password check is in progress
}

// New validates an externally generated bcrypt hash and creates an account with no sessions.
func New(login, hash string) (*Account, error) {
	encoded := []byte(hash)
	if _, err := bcrypt.Cost(encoded); err != nil || !hashFormat.Match(encoded) {
		return nil, errors.New("invalid PASSWORD_HASH")
	}
	return &Account{loginHash: sha256.Sum256([]byte(login)), hash: encoded, sessions: make(map[string]time.Time)}, nil
}

// Login starts a session or returns ErrLogin for invalid credentials.
// Only the configured login can consume password attempts or receive ErrLimited.
func (a *Account) Login(login, password string) (string, error) {
	// Reject unknown logins before reserving the single bcrypt slot.
	digest := sha256.Sum256([]byte(login))
	if subtle.ConstantTimeCompare(digest[:], a.loginHash[:]) != 1 {
		return "", ErrLogin
	}

	a.mu.Lock()
	now := time.Now()
	if !now.Before(a.reset) {
		a.reset = now.Add(time.Minute)
		a.failures = 0
	}
	if a.signingIn || a.failures >= 6 {
		a.mu.Unlock()
		return "", ErrLimited
	}
	a.signingIn = true
	a.mu.Unlock()

	// Check outside the lock so other devices can still refresh their sessions.
	// Reject longer inputs explicitly to avoid matching a truncated bcrypt password.
	valid := len(password) > 0 && len(password) <= 72 && bcrypt.CompareHashAndPassword(a.hash, []byte(password)) == nil

	a.mu.Lock()
	defer a.mu.Unlock()
	a.signingIn = false
	if !valid {
		a.failures++
		return "", ErrLogin
	}
	a.failures = 0
	for id, expiry := range a.sessions {
		if !now.Before(expiry) {
			delete(a.sessions, id)
		}
	}
	token := rand.Text()
	a.sessions[token] = now.Add(Lifetime)
	return token, nil
}

// Refresh extends a live session and returns false for an unknown or expired token.
func (a *Account) Refresh(token string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := time.Now()
	if !now.Before(a.sessions[token]) {
		delete(a.sessions, token)
		return false
	}
	a.sessions[token] = now.Add(Lifetime)
	return true
}

// Logout revokes the session on one device.
func (a *Account) Logout(token string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.sessions, token)
}
