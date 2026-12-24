// Package auth is the one account of the dashboard.
package auth

import (
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/go-webauthn/webauthn/webauthn"

	"ground-control/internal/store"
)

const (
	// MinLength is the shortest username and password.
	MinLength = 12
	// SessionFor is how long a session lasts without being used: every use in its second half renews it, so a session that is used
	// never ends by itself. Sessions are rows of the database, so a restart of the main service does not end them.
	SessionFor = 24 * time.Hour
	rounds     = 600_000
	tries      = 5
	forget     = 15 * time.Minute
)

// Auth guards the account.
type Auth struct {
	Store *store.Store

	mu     sync.Mutex
	setup  string // the one-time setup token while there is no account
	failed map[string][]time.Time

	wa      *webauthn.WebAuthn // set: passkeys are the only way in
	origin  string
	pending map[string]ceremony
}

// New makes the guard.
func New(s *store.Store) *Auth { return &Auth{Store: s, failed: map[string][]time.Time{}} }

func random() string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

// HasAccount reports whether setup is done.
func (a *Auth) HasAccount() (bool, error) {
	if a.wa != nil { // passkeys need no account, and /setup stays shut
		return true, nil
	}
	var n int
	err := a.Store.DB.QueryRow("SELECT count(*) FROM account").Scan(&n)
	return n > 0, err
}

// SetupToken is the token the setup page asks for; "" once there is an account.
func (a *Auth) SetupToken() (string, error) {
	has, err := a.HasAccount()
	if err != nil || has {
		return "", err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.setup == "" {
		a.setup = random()[:32]
	}
	return a.setup, nil
}

func hash(password string, salt []byte) ([]byte, error) {
	return pbkdf2.Key(sha256.New, password, salt, rounds, 32)
}

// Setup creates the account and signs it in.
func (a *Auth) Setup(client, token, username, password string) (string, error) {
	want, err := a.SetupToken()
	if err != nil {
		return "", err
	}
	if want == "" {
		return "", errors.New("the account is already set up")
	}
	if !a.allowed(client) {
		return "", errLimited
	}
	if subtle.ConstantTimeCompare([]byte(want), []byte(strings.TrimSpace(token))) != 1 {
		a.note(client)
		return "", errors.New("that is not the setup token from the log")
	}
	if len([]rune(username)) < MinLength || len([]rune(password)) < MinLength {
		return "", errors.New("username and password need 12 characters or more")
	}
	if len(password) > 1000 || len(username) > 200 {
		return "", errors.New("too long")
	}
	salt := []byte(random())
	key, err := hash(password, salt)
	if err != nil {
		return "", err
	}
	if _, err := a.Store.DB.Exec("INSERT INTO account (id, username, salt, hash) VALUES (1, ?, ?, ?)",
		username, salt, key); err != nil {
		return "", errors.New("the account is already set up")
	}
	return a.session()
}

var (
	errLimited = errors.New("too many wrong attempts: wait 15 minutes")
	errWrong   = errors.New("wrong username or password")
)

func (a *Auth) allowed(client string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	recent := a.failed[client][:0]
	for _, t := range a.failed[client] {
		if time.Since(t) < forget {
			recent = append(recent, t)
		}
	}
	a.failed[client] = recent
	return len(recent) < tries
}

func (a *Auth) note(client string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.failed[client] = append(a.failed[client], time.Now())
}

func (a *Auth) forgive(client string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if n := len(a.failed[client]); n > 0 {
		a.failed[client] = a.failed[client][:n-1]
	}
}

// SignIn returns a session token.
func (a *Auth) SignIn(client, username, password string) (string, error) {
	if a.wa != nil {
		return "", errors.New("sign in with a passkey")
	}
	if !a.allowed(client) {
		return "", errLimited
	}
	var want string
	var salt, key []byte
	err := a.Store.DB.QueryRow("SELECT username, salt, hash FROM account").Scan(&want, &salt, &key)
	if errors.Is(err, sql.ErrNoRows) {
		return "", errWrong
	}
	if err != nil {
		return "", err
	}
	a.note(client) // before the slow hash: parallel guesses all count. A good sign-in takes its note back.
	got, err := hash(password, salt)
	if err != nil {
		return "", err
	}
	// Both are compared, so the answer takes as long for a wrong name.
	if subtle.ConstantTimeCompare([]byte(want), []byte(username))&subtle.ConstantTimeCompare(key, got) != 1 {
		return "", errWrong
	}
	a.forgive(client)
	return a.session()
}

func digest(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func (a *Auth) session() (string, error) {
	token := random()
	if _, err := a.Store.DB.Exec("DELETE FROM sessions WHERE expires < ?", store.Now()); err != nil {
		return "", err
	}
	_, err := a.Store.DB.Exec("INSERT INTO sessions (token, expires) VALUES (?, ?)",
		digest(token), time.Now().Add(SessionFor).UnixMilli())
	return token, err
}

// Valid reports whether a session token is signed in.
func (a *Auth) Valid(token string) bool {
	if token == "" {
		return false
	}
	var n int
	err := a.Store.DB.QueryRow("SELECT count(*) FROM sessions WHERE token = ? AND expires > ?",
		digest(token), store.Now()).Scan(&n)
	return err == nil && n == 1
}

// Touch renews a valid session in its second half, and says whether it did: the cookie must then be given again, for its own life
// is as long as the session's.
func (a *Auth) Touch(token string) bool {
	if token == "" {
		return false
	}
	now := time.Now()
	res, err := a.Store.DB.Exec("UPDATE sessions SET expires = ? WHERE token = ? AND expires > ? AND expires < ?",
		now.Add(SessionFor).UnixMilli(), digest(token), now.UnixMilli(), now.Add(SessionFor/2).UnixMilli())
	if err != nil {
		return false
	}
	n, _ := res.RowsAffected()
	return n == 1
}

// SignOut ends a session.
func (a *Auth) SignOut(token string) error {
	_, err := a.Store.DB.Exec("DELETE FROM sessions WHERE token = ?", digest(token))
	return err
}
