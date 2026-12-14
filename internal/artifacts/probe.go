package artifacts

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
)

// Probe puts a tiny object into the store, reads it back, compares it and removes it. It leaves no row and no object: the key is
// outside every agent's prefix, and it is removed also when the read fails.
func (s *Service) Probe(ctx context.Context) error {
	id, err := newID()
	if err != nil {
		return err
	}
	key := "haul-probe/" + id
	body := []byte("haul-out probe " + id)
	if err := s.ensureBucket(ctx); err != nil {
		return err
	}
	if err := s.Backend.Put(ctx, key, bytes.NewReader(body), int64(len(body)), "text/plain"); err != nil {
		return fmt.Errorf("the store did not take the probe: %w", err)
	}
	defer func() { _ = s.Backend.Remove(context.WithoutCancel(ctx), key) }()
	r, err := s.Backend.Get(ctx, key)
	if err != nil {
		return fmt.Errorf("the store did not give the probe back: %w", err)
	}
	defer r.Close()
	got, err := io.ReadAll(io.LimitReader(r, int64(len(body))+1))
	if err != nil {
		return err
	}
	if !bytes.Equal(got, body) {
		return errors.New("the store gave back another file than the probe")
	}
	return nil
}
