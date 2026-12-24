package auth

// Passkey sign-in. When an origin is set (GC_PASSKEY_ORIGIN) it is the only way in: no password, and every sign-in needs the
// device and its owner's fingerprint, face or PIN (user verification). A first passkey, or a lost one, takes a one-time link made
// on the host with `gc enroll`.

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/webauthn"

	"ground-control/internal/store"
)

const (
	enrolFor    = 15 * time.Minute
	ceremonyFor = 5 * time.Minute
	ceremonies  = 200
)

var (
	errNoPasskeys = errors.New("passkeys are not set up")
	errPasskey    = errors.New("the passkey was not accepted")
	errEnrol      = errors.New("this enrolment link is used or too old: make a new one with `gc enroll` on the host")
)

type ceremony struct {
	session webauthn.SessionData
	create  bool
	enrol   string // the digest of the enrolment token; "" when a signed-in owner adds a passkey
	expires time.Time
}

// owner is the one user.
type owner struct{ keys []webauthn.Credential }

func (owner) WebAuthnID() []byte                           { return []byte("ground-control-owner") }
func (owner) WebAuthnName() string                         { return "owner" }
func (owner) WebAuthnDisplayName() string                  { return "Ground Control" }
func (o owner) WebAuthnCredentials() []webauthn.Credential { return o.keys }

// UsePasskeys turns on passkey sign-in for the dashboard at origin, such as https://box.example.ts.net.
func (a *Auth) UsePasskeys(origin string) error {
	origin = strings.TrimRight(strings.TrimSpace(origin), "/")
	if origin == "" {
		return nil
	}
	u, err := url.Parse(origin)
	if err != nil || u.Scheme != "https" && u.Hostname() != "localhost" || u.Hostname() == "" || u.Path != "" {
		return errors.New("GC_PASSKEY_ORIGIN must be like https://host.example")
	}
	wa, err := webauthn.New(&webauthn.Config{
		RPID: u.Hostname(), RPDisplayName: "Ground Control", RPOrigins: []string{origin},
		AuthenticatorSelection: protocol.AuthenticatorSelection{
			RequireResidentKey: protocol.ResidentKeyRequired(), ResidentKey: protocol.ResidentKeyRequirementRequired,
			UserVerification: protocol.VerificationRequired,
		},
	})
	if err != nil {
		return err
	}
	a.wa, a.origin = wa, origin
	return nil
}

// Passkeys says whether passkeys are the way in.
func (a *Auth) Passkeys() bool { return a.wa != nil }

// Enrol makes the one-time link that registers a passkey. It replaces any earlier one. The token is in the fragment, which a
// browser does not send, so it reaches no log.
func (a *Auth) Enrol() (string, error) {
	if a.wa == nil {
		return "", errNoPasskeys
	}
	token := random()
	if _, err := a.Store.DB.Exec("DELETE FROM enrol"); err != nil {
		return "", err
	}
	if _, err := a.Store.DB.Exec("INSERT INTO enrol (token, expires) VALUES (?, ?)", digest(token),
		time.Now().Add(enrolFor).UnixMilli()); err != nil {
		return "", err
	}
	return a.origin + "/enroll#" + token, nil
}

func (a *Auth) enrolValid(sum string) bool {
	var n int
	err := a.Store.DB.QueryRow("SELECT count(*) FROM enrol WHERE token = ? AND expires > ?", sum, store.Now()).Scan(&n)
	return err == nil && n == 1
}

func (a *Auth) owner() (owner, error) {
	var o owner
	rows, err := a.Store.DB.Query("SELECT credential FROM passkeys")
	if err != nil {
		return o, err
	}
	defer rows.Close()
	for rows.Next() {
		var b []byte
		var c webauthn.Credential
		if err := rows.Scan(&b); err != nil {
			return o, err
		}
		if err := json.Unmarshal(b, &c); err != nil {
			return o, err
		}
		o.keys = append(o.keys, c)
	}
	return o, rows.Err()
}

// keep holds a ceremony's challenge on this side, under an id the browser gets as a cookie.
func (a *Auth) keep(c ceremony) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := time.Now()
	for id, old := range a.pending {
		if now.After(old.expires) {
			delete(a.pending, id)
		}
	}
	for id := range a.pending { // anyone may start a sign-in: when full, one of the others makes room
		if len(a.pending) < ceremonies {
			break
		}
		delete(a.pending, id)
	}
	if a.pending == nil {
		a.pending = map[string]ceremony{}
	}
	id := random()
	c.expires = now.Add(ceremonyFor)
	a.pending[id] = c
	return id, nil
}

// take gives a ceremony once.
func (a *Auth) take(id string, create bool) (ceremony, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	c, ok := a.pending[id]
	delete(a.pending, id)
	if !ok || c.create != create || time.Now().After(c.expires) {
		return c, errPasskey
	}
	return c, nil
}

// BeginRegister starts adding a passkey: for a signed-in owner, or with the token of an enrolment link.
func (a *Auth) BeginRegister(signedIn bool, enrol string) (any, string, error) {
	if a.wa == nil {
		return nil, "", errNoPasskeys
	}
	sum := ""
	if enrol != "" || !signedIn { // a link works in a signed-in browser too
		if sum = digest(enrol); !a.enrolValid(sum) {
			return nil, "", errEnrol
		}
	}
	o, err := a.owner()
	if err != nil {
		return nil, "", err
	}
	if sum == "" && len(o.keys) == 0 { // a session left from the password sign-in cannot take the first passkey
		return nil, "", errEnrol
	}
	options, session, err := a.wa.BeginRegistration(o, webauthn.WithExclusions(webauthn.Credentials(o.keys).CredentialDescriptors()))
	if err != nil {
		return nil, "", err
	}
	id, err := a.keep(ceremony{session: *session, create: true, enrol: sum})
	return options, id, err
}

// FinishRegister stores the new passkey and signs its browser in. The request body is the browser's credential.
func (a *Auth) FinishRegister(id, name string, signedIn bool, r *http.Request) (string, error) {
	if a.wa == nil {
		return "", errNoPasskeys
	}
	c, err := a.take(id, true)
	if err != nil {
		return "", err
	}
	if c.enrol == "" && !signedIn {
		return "", errPasskey
	}
	o, err := a.owner()
	if err != nil {
		return "", err
	}
	cred, err := a.wa.FinishRegistration(o, c.session, r)
	if err != nil || !cred.Flags.UserVerified {
		return "", errPasskey
	}
	b, err := json.Marshal(cred)
	if err != nil {
		return "", err
	}
	if name = strings.TrimSpace(name); len(name) > 60 {
		name = name[:60]
	}
	tx, err := a.Store.DB.Begin()
	if err != nil {
		return "", err
	}
	defer tx.Rollback() //nolint:errcheck // a committed transaction refuses it
	if c.enrol != "" {  // the link is spent here, in the same step that stores the passkey
		res, err := tx.Exec("DELETE FROM enrol WHERE token = ? AND expires > ?", c.enrol, store.Now())
		if err != nil {
			return "", err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return "", errEnrol
		}
	}
	// With the first passkey the password sign-in is over, and so are its sessions.
	if _, err := tx.Exec("DELETE FROM sessions WHERE NOT EXISTS (SELECT 1 FROM passkeys)"); err != nil {
		return "", err
	}
	if _, err := tx.Exec("INSERT INTO passkeys (id, name, credential, created) VALUES (?, ?, ?, ?)",
		cred.ID, name, b, store.Now()); err != nil {
		return "", errors.New("that passkey is registered already")
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	return a.session()
}

// BeginLogin starts a sign-in with any passkey of this site.
func (a *Auth) BeginLogin() (any, string, error) {
	if a.wa == nil {
		return nil, "", errNoPasskeys
	}
	options, session, err := a.wa.BeginDiscoverableLogin(webauthn.WithUserVerification(protocol.VerificationRequired))
	if err != nil {
		return nil, "", err
	}
	id, err := a.keep(ceremony{session: *session})
	return options, id, err
}

// FinishLogin checks the signed challenge and returns a session token.
func (a *Auth) FinishLogin(id string, r *http.Request) (string, error) {
	if a.wa == nil {
		return "", errNoPasskeys
	}
	c, err := a.take(id, false)
	if err != nil {
		return "", err
	}
	o, err := a.owner()
	if err != nil {
		return "", err
	}
	_, cred, err := a.wa.FinishPasskeyLogin(func(_, _ []byte) (webauthn.User, error) { return o, nil }, c.session, r)
	if err != nil || !cred.Flags.UserVerified || cred.Authenticator.CloneWarning {
		return "", errPasskey
	}
	b, err := json.Marshal(cred)
	if err != nil {
		return "", err
	}
	res, err := a.Store.DB.Exec("UPDATE passkeys SET credential = ? WHERE id = ?", b, cred.ID)
	if err != nil {
		return "", err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return "", errPasskey
	}
	return a.session()
}

// Passkey is one registered passkey, as Settings lists it.
type Passkey struct {
	ID, Name string
	Created  int64
}

// List gives the registered passkeys.
func (a *Auth) List() ([]Passkey, error) {
	rows, err := a.Store.DB.Query("SELECT id, name, created FROM passkeys ORDER BY created")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var all []Passkey
	for rows.Next() {
		var p Passkey
		var id []byte
		if err := rows.Scan(&id, &p.Name, &p.Created); err != nil {
			return nil, err
		}
		p.ID = hex.EncodeToString(id)
		all = append(all, p)
	}
	return all, rows.Err()
}

// Remove forgets a passkey, such as that of a lost phone, and signs every browser out.
func (a *Auth) Remove(id string) error {
	raw, err := hex.DecodeString(id)
	if err != nil {
		return errors.New("no such passkey")
	}
	res, err := a.Store.DB.Exec("DELETE FROM passkeys WHERE id = ?", raw)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return errors.New("no such passkey")
	}
	_, err = a.Store.DB.Exec("DELETE FROM sessions")
	return err
}
