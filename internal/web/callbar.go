package web

import (
	"slices"
	"sort"
)

// callbarView is the one banner for everything that waits for the owner's answer: the oldest item is the one the link goes to.
type callbarView struct {
	Count, Blocked       int
	Sev                  string // blocked when any item is blocked, else decision: the colour of the banner
	Key, Chip, Who, Kind string
	Title                string
	Ms                   int64
	NextWho, NextTitle   string // the item after the oldest; empty when there is none
	NextMs               int64
}

// newCallbar picks the oldest waiting item. needs holds open items only, an answered one is not in it. Equal ages go to the
// blocked item, then to the order given. Nil when nothing waits.
func newCallbar(needs []need) *callbarView {
	if len(needs) == 0 {
		return nil
	}
	by := slices.Clone(needs)
	sort.SliceStable(by, func(a, b int) bool {
		if by[a].Ms != by[b].Ms {
			return by[a].Ms < by[b].Ms
		}
		return by[a].Kind == "blocked" && by[b].Kind != "blocked"
	})
	v := &callbarView{Count: len(by), Sev: "decision"}
	for _, n := range by {
		if n.Kind == "blocked" {
			v.Blocked++
			v.Sev = "blocked"
		}
	}
	o := by[0]
	v.Key, v.Chip, v.Who, v.Kind, v.Title, v.Ms = o.Key, o.Chip, o.Who, o.Kind, clip(o.Title, 140), o.Ms
	if len(by) > 1 {
		v.NextWho, v.NextTitle, v.NextMs = by[1].Who, clip(by[1].Title, 32), by[1].Ms
	}
	return v
}
