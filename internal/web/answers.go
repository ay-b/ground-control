package web

import (
	"fmt"
	"time"

	"ground-control/internal/hub"
)

// maxSquares is how many squares one agent's group draws; the rest is said as "+n".
const maxSquares = 8

// answerGroup is one agent's squares under Right Hand's answer: a link to that agent's chat.
type answerGroup struct {
	Slug, Label string
	N           int      // how many times it answered
	Titles      []string // one per square drawn: "<label>, <HH:MM>"
	More        int      // answers beyond the squares drawn
}

func answerGroups(list []hub.Answer, zone *time.Location) []answerGroup {
	var out []answerGroup
	for _, a := range list {
		g := answerGroup{Slug: a.Agent, Label: a.Label, N: len(a.Times)}
		for i, ms := range a.Times {
			if i >= maxSquares {
				g.More = len(a.Times) - maxSquares
				break
			}
			g.Titles = append(g.Titles, a.Label+", "+time.UnixMilli(ms).In(zone).Format("15:04"))
		}
		out = append(out, g)
	}
	return out
}

// Words is the group's accessible name.
func (g answerGroup) Words() string {
	if g.N == 1 {
		return g.Label + " answered 1 time"
	}
	return fmt.Sprintf("%s answered %d times", g.Label, g.N)
}
