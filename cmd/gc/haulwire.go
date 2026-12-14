package main

import (
	"time"

	"ground-control/internal/hub"
)

// hubIdle gives the haul-out the idle rules of the renew: the same ones that decide when an agent may be recreated.
type hubIdle struct{ h *hub.Hub }

func (i hubIdle) Slugs() []string {
	agents, err := i.h.Agents()
	if err != nil {
		return nil
	}
	out := make([]string, 0, len(agents))
	for _, a := range agents {
		out = append(out, a.Slug)
	}
	return out
}

func (i hubIdle) RenewCheckAfter(slug string, now time.Time, quiet time.Duration) (bool, string) {
	return i.h.RenewCheckAfter(slug, now, quiet)
}

// Ask sends an agent one message by the normal message path.
func (i hubIdle) Ask(slug, text string) error {
	_, err := i.h.Post("haul notice", []string{slug}, 0, "", text)
	return err
}
