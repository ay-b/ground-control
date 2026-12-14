package haul

import (
	"context"
	"errors"
	"sync"
)

// ErrNotImplemented is what the real runner says until the SSH, copy and Docker work is written (slice B of the haul-out).
var ErrNotImplemented = errors.New("not implemented yet: slice B (the real SSH, copy and Docker work)")

// Unimplemented is the runner of the running hub. Every call says so; nothing is done on any host.
type Unimplemented struct{}

func (Unimplemented) HostKey(context.Context, Params) (HostKey, error) {
	return HostKey{}, ErrNotImplemented
}
func (Unimplemented) Do(context.Context, StepID, Input) error        { return ErrNotImplemented }
func (Unimplemented) Checks(context.Context, Input) ([]Check, error) { return nil, ErrNotImplemented }
func (Unimplemented) Abort(context.Context, Input, bool) error       { return nil }
func (Unimplemented) Backup() string                                 { return "" }

// Fake is a runner for tests: it does nothing on any host and records what it was asked.
type Fake struct {
	mu sync.Mutex

	Key      HostKey                  // what HostKey returns; the default is an ED25519 key
	KeyErr   error                    // HostKey fails with this
	Fail     map[StepID]error         // a step fails with this error, until it is removed from the map
	Gate     map[StepID]chan struct{} // a step waits until its channel is closed, or the context ends
	Reached  chan StepID              // gets each step as it starts, if set
	Results  []Check                  // what Checks returns; the default is five passed checks
	Leak     bool                     // every note and error carries the secret: for the test that it never gets out
	BackupAt string                   // what Backup returns

	calls   []StepID
	aborts  []bool
	secrets []string // what each call was given
	sudos   []string // the sudo password each call was given
}

// DefaultChecks are the five final checks of the approved design.
func DefaultChecks() []Check {
	return []Check{{Title: "HTTP 200 from the new web interface", OK: true}, {Title: "All agent tabs live", OK: true},
		{Title: "Message round trip works", OK: true}, {Title: "Artifact put and get works", OK: true}, {Title: "No error lines in the logs", OK: true}}
}

func (f *Fake) HostKey(_ context.Context, _ Params) (HostKey, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.KeyErr != nil {
		return HostKey{}, f.KeyErr
	}
	if f.Key.Fingerprint != "" {
		return f.Key, nil
	}
	return HostKey{Type: "ED25519 (256 bits)", Fingerprint: "SHA256:nThbg6kXUpJWGl7E1IGOCspRomTxdCARLviKw6E5SY8"}, nil
}

func (f *Fake) Do(ctx context.Context, id StepID, in Input) error {
	f.mu.Lock()
	f.calls = append(f.calls, id)
	f.secrets = append(f.secrets, in.Secret.Reveal())
	f.sudos = append(f.sudos, in.Sudo.Reveal())
	gate, fail, reached := f.Gate[id], f.Fail[id], f.Reached
	f.mu.Unlock()
	if reached != nil {
		select {
		case reached <- id:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	in.Say("working on " + string(id))
	if f.Leak {
		in.Say("signed in with " + in.Secret.Reveal())
	}
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if fail != nil {
		if f.Leak {
			return errors.New(fail.Error() + " (the secret was " + in.Secret.Reveal() + ")")
		}
		return fail
	}
	return ctx.Err()
}

func (f *Fake) Checks(ctx context.Context, _ Input) ([]Check, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Results != nil {
		return append([]Check(nil), f.Results...), ctx.Err()
	}
	return DefaultChecks(), ctx.Err()
}

func (f *Fake) Abort(_ context.Context, _ Input, cutover bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.aborts = append(f.aborts, cutover)
	return nil
}

func (f *Fake) Backup() string { return f.BackupAt }

// Calls lists the steps that were started, in order.
func (f *Fake) Calls() []StepID {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]StepID(nil), f.calls...)
}

// Aborts lists how each Abort was called: true when the old system was already stopped.
func (f *Fake) Aborts() []bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]bool(nil), f.aborts...)
}

// SetFail sets or, with nil, clears the failure of a step.
func (f *Fake) SetFail(id StepID, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Fail == nil {
		f.Fail = map[StepID]error{}
	}
	if err == nil {
		delete(f.Fail, id)
		return
	}
	f.Fail[id] = err
}

// SudosSeen is the sudo password each call was given.
func (f *Fake) SudosSeen() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.sudos...)
}

// SecretsSeen is every secret the calls were given.
func (f *Fake) SecretsSeen() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.secrets...)
}
