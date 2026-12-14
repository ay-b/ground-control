package haul

import (
	"context"
	"errors"
	"sync"
)

// StepFunc is the work of one step. Slices of the haul-out register theirs with Register, each from its own file.
type StepFunc func(ctx context.Context, in Input) error

var (
	regMu sync.RWMutex
	reg   = map[StepID]StepFunc{}
)

// Register sets the function of a step. Call it from an init function or at start-up; the last call for a step wins.
func Register(id StepID, fn StepFunc) {
	regMu.Lock()
	defer regMu.Unlock()
	reg[id] = fn
}

// Registered returns the function of a step.
func Registered(id StepID) (StepFunc, bool) {
	regMu.RLock()
	defer regMu.RUnlock()
	fn, ok := reg[id]
	return fn, ok
}

// Registry is a Runner that runs the registered steps and hands everything else to Rest (the stub of the slices still to come).
type Registry struct {
	Rest Runner         // the runner for what is not registered; Unimplemented when nil
	Key  HostKeyScanner // reads the host key; Rest is asked when nil
}

// HostKeyScanner reads the key a server shows.
type HostKeyScanner func(ctx context.Context, p Params) (HostKey, error)

func (r Registry) rest() Runner {
	if r.Rest == nil {
		return Unimplemented{}
	}
	return r.Rest
}

func (r Registry) HostKey(ctx context.Context, p Params) (HostKey, error) {
	if r.Key != nil {
		return r.Key(ctx, p)
	}
	return r.rest().HostKey(ctx, p)
}

func (r Registry) Do(ctx context.Context, id StepID, in Input) error {
	if fn, ok := Registered(id); ok {
		return fn(ctx, in)
	}
	if r.Rest == nil {
		return ErrSliceB2
	}
	return r.Rest.Do(ctx, id, in)
}

// ErrSliceB2 is what a step says that no slice has registered yet.
var ErrSliceB2 = errors.New("not implemented yet: slice B2")

func (r Registry) Checks(ctx context.Context, in Input) ([]Check, error) {
	return r.rest().Checks(ctx, in)
}
func (r Registry) Abort(ctx context.Context, in Input, cutover bool) error {
	return r.rest().Abort(ctx, in, cutover)
}
func (r Registry) Backup() string { return r.rest().Backup() }
