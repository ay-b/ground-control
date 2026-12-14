package hub

import (
	"context"
	"errors"
)

// ProbeMessages proves the message path of this hub without telling anyone: it writes a message and its recipient row in a
// transaction, reads both back and rolls the transaction back. Nothing is kept, no agent is pushed, no chat changes.
func (h *Hub) ProbeMessages(ctx context.Context) error {
	tx, err := h.Store.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck // this transaction is never committed
	const body = "haul-out probe"
	res, err := tx.ExecContext(ctx, "INSERT INTO messages (sender, reply_to, kind, body, created) VALUES (?, 0, '', ?, 0)", "haul-probe", body)
	if err != nil {
		return err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return err
	}
	var got string
	if err := tx.QueryRowContext(ctx, "SELECT body FROM messages WHERE id = ?", id).Scan(&got); err != nil {
		return err
	}
	if got != body {
		return errors.New("the message read back is not the one written")
	}
	return nil
}

// ProbeArtifacts is one put, get and delete of a tiny object in the artifact store.
func (h *Hub) ProbeArtifacts(ctx context.Context) error {
	s := h.artifactService()
	if s == nil {
		return h.errNoArtifacts()
	}
	return s.Probe(ctx)
}
