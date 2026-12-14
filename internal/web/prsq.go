package web

import (
	"strconv"
	"strings"

	"ground-control/internal/hub"
)

// The square that stands for the state of a pull request. The colour and shape carry the state; the words are in the title.
const (
	sqOpen    = "open" // blue
	sqRunning = "run"  // hollow green ring, pulsing: CI runs
	sqGreen   = "grn"  // solid green: CI is green
	sqOld     = "old"  // orange: behind the branch it goes into
	sqBad     = "bad"  // red: a conflict, changes asked for, a failed check, or it needs the owner
	sqMerged  = "mrg"  // grey: merged or closed
	sqPaused  = "pau"  // hatched orange: the work on it is paused
)

// sqMark is one square: its class and the state in words, for the hover title and the accessible name.
type sqMark struct{ Cls, Title string }

// Sq maps a pull request to its square. Red states come first, then outdated, then the checks.
func (p prLine) Sq() sqMark {
	switch {
	case p.State == "merged":
		return sqMark{sqMerged, "Merged"}
	case p.State != "" && p.State != "open":
		return sqMark{sqMerged, "Closed"}
	case p.Paused:
		return sqMark{sqPaused, "Paused: the agent's work on it stopped"}
	}
	switch p.Status {
	case hub.PRAttention:
		return sqMark{sqBad, "Needs you: " + p.Why}
	case hub.PRFailed, hub.PRConflict, hub.PRChanges:
		return sqMark{sqBad, p.Why}
	}
	switch {
	case p.Behind:
		return sqMark{sqOld, "Outdated: behind its base branch"}
	case p.Status == hub.PRRunning:
		return sqMark{sqRunning, "CI running"}
	case p.Status == hub.PRGreen || p.Checks == "success":
		return sqMark{sqGreen, "CI green"}
	}
	return sqMark{sqOpen, "Open"}
}

// prLast is the line under the list: the pull request the agent works on, the one its work is paused on, or else the last one
// that changed.
type prLast struct {
	Kind string // Active, Paused or Last
	Cls  string // act, pau or "": the colour of the word
	L    prLine
}

// mentions says whether a text names pull request n as #n, and not as a longer number that starts the same.
func mentions(text string, n int) bool {
	tag := "#" + strconv.Itoa(n)
	for at := 0; ; {
		i := strings.Index(text[at:], tag)
		if i < 0 {
			return false
		}
		end := at + i + len(tag)
		if end >= len(text) || text[end] < '0' || text[end] > '9' {
			return true
		}
		at = end
	}
}

// workedPR is the open pull request an agent works on, or 0 when nothing says so for certain. In order of certainty: the
// pull request its checkout reported (Agent.PR), the one whose branch is its work branch, the one its plan names as #N
// (the running step first, then the later steps, then the title of the task). A pull request that is not open does not count.
func workedPR(v hub.View) int {
	open := map[int]bool{}
	for _, p := range v.PRs {
		if p.State == "open" {
			open[p.Number] = true
		}
	}
	if v.PR > 0 && open[v.PR] {
		return v.PR
	}
	if v.WorkBranch != "" {
		for _, p := range v.PRs {
			if p.State == "open" && p.Branch == v.WorkBranch {
				return p.Number
			}
		}
	}
	if v.Plan == nil {
		return 0
	}
	steps := hub.OneRunning(v.Plan.Steps)
	var texts []string
	for _, s := range steps {
		if s.State == hub.StepRunning {
			texts = append(texts, s.Text+" "+s.Note)
		}
	}
	for i := len(steps) - 1; i >= 0; i-- {
		texts = append(texts, steps[i].Text+" "+steps[i].Note)
	}
	texts = append(texts, v.Plan.Task)
	for _, t := range texts {
		var found []int
		for _, p := range v.PRs {
			if open[p.Number] && mentions(t, p.Number) {
				found = append(found, p.Number)
			}
		}
		if len(found) == 1 {
			return found[0]
		}
	}
	return 0
}

// workStopped says whether an agent that is not at work stopped on a limit or a failure: its account's usage limit is reached, the
// last turn failed, or it does not take its messages.
func workStopped(v hub.View) bool {
	return v.Limited || v.Hung || v.LastTask != nil && v.LastTask.Failed
}

// stripAgent is one agent's open pull requests that do not need the owner, as squares, in the strip.
type stripAgent struct {
	Label string
	Open  []prLine
}

// prStrip is the strip at the top: the pull requests that need the owner, and under them every agent's other open ones. It is
// drawn only while one needs the owner.
type prStrip struct {
	Needs  []prNeed
	Others []stripAgent
}

func newPRStrip(attn []prNeed, rows []agentRow) prStrip {
	st := prStrip{Needs: attn}
	if len(attn) == 0 {
		return st
	}
	for _, r := range rows {
		var rest []prLine
		for _, p := range r.open {
			if p.Status != hub.PRAttention {
				rest = append(rest, p)
			}
		}
		if len(rest) > 0 {
			st.Others = append(st.Others, stripAgent{r.Label, rest})
		}
	}
	return st
}

// layoutPRs picks what the column shows of the open pull requests: the first maxOpenPRs as lines, the rest as squares, and the line
// under them. The statuses may change after newAgentRow (finishPRs), so it runs again then.
func (r *agentRow) layoutPRs() {
	r.PRs, r.PRRest, r.PRLast = nil, nil, nil
	r.PRs = r.open[:min(len(r.open), maxOpenPRs)]
	if len(r.open) > maxOpenPRs {
		r.PRRest = r.open[maxOpenPRs:]
	}
	if r.workPR > 0 && (r.State == "working" || r.paused) {
		for _, p := range r.open {
			if p.Number != r.workPR {
				continue
			}
			l := &prLast{Kind: "Active", Cls: "act", L: p}
			if r.State != "working" {
				l.Kind, l.Cls, l.L.Paused = "Paused", "pau", true
			}
			r.PRLast = l
			return
		}
	}
	if r.lastAny != nil {
		r.PRLast = &prLast{Kind: "Last", L: *r.lastAny}
	}
}
