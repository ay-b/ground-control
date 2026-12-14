package web

import (
	"ground-control/internal/proto"
	"strconv"
	"strings"
	"time"

	"ground-control/internal/hub"
	"ground-control/internal/repo"
)

// The D.Log tab: the decision log, one tab per project, its chains as cards. All projects are drawn into one part; the page picks the
// tab and the filter, so a change to the log redraws without losing either.

type dRef struct {
	Text, Title, URL string // URL is empty for a ref that is not a link
}

type dRel struct {
	Word, Where, Dir string
	ID               int64
}

type dEntry struct {
	ID                                      int64
	Title, Decision, Why, Note, State, Pill string
	Date                                    string
	Muted                                   bool
	Refs                                    []dRef
	Rels                                    []dRel
}

type dChain struct {
	Name    string
	Entries []dEntry
}

type dProject struct {
	Slug, Label, Repo      string
	Tab                    string // Label cut for the tab
	On                     bool
	RH                     bool // Right Hand's tab: drawn in gold with a crown
	Count, Changed, Merged int
	Chains                 []dChain
}

type dLog struct {
	Projects []dProject
}

var reverseWord = map[string]string{"": "replaced by", "replaces": "replaced by", "replaces in part": "replaced in part by", "builds on": "built on by",
	"refines": "refined by", "adds to": "added to by"}

func pillOf(state string) string {
	switch state {
	case "merged":
		return "done"
	case "changed":
		return "waiting"
	case "deployed":
		return "on-line"
	}
	return "idle"
}

// refLink builds a ref's link from the repository it names, on the git host of that repository.
func refLink(kind, value, name string, repos map[string]repo.Repo) dRef {
	switch kind {
	case "msg":
		return dRef{Text: "msg #" + value, Title: "message #" + value}
	case "q":
		return dRef{Text: "Q#" + value, Title: "question #" + value}
	case "url":
		if strings.HasPrefix(value, "https://") || strings.HasPrefix(value, "http://") {
			return dRef{Text: value, Title: value, URL: value}
		}
		return dRef{Text: value}
	}
	rp, ok := repos[strings.ToLower(name)]
	if kind == "pr" {
		out := dRef{Text: "PR #" + value, Title: name + " pull request #" + value}
		if n, err := strconv.Atoi(value); err == nil && ok {
			out.URL = rp.PRURL(n)
		}
		return out
	}
	out := dRef{Text: value, Title: name + " commit " + value}
	if len(value) > 7 {
		out.Text = value[:7]
	}
	if ok {
		out.URL = rp.Web + "/" + rp.Path + "/commit/" + value
	}
	return out
}

// dlogData reads the log and arranges it for the page.
func (s *Server) dlogData(views []hub.View, zone *time.Location) (dLog, error) {
	list, err := s.Hub.ListDecisions("", "")
	if err != nil {
		return dLog{}, err
	}
	repos := map[string]repo.Repo{}
	var out dLog
	index := map[string]int{}
	for _, v := range views {
		p := dProject{Slug: v.Slug, Label: v.Label(), Tab: tabLabel(v.Label()), RH: v.Slug == proto.RightHand}
		if r, err := repo.Parse(v.Repo); err == nil && v.Repo != "" {
			repos[strings.ToLower(r.Name())] = r
			repos[strings.ToLower(v.Slug)] = r
			p.Repo = r.Name()
		}
		index[v.Slug] = len(out.Projects)
		out.Projects = append(out.Projects, p)
	}
	byID := map[int64]hub.DecisionView{}
	for _, d := range list {
		byID[d.ID] = d
		if _, ok := index[d.Project]; !ok {
			index[d.Project] = len(out.Projects)
			out.Projects = append(out.Projects, dProject{Slug: d.Project, Label: d.Project})
		}
	}
	// Where an entry stands to another one: in another tab, later in its chain, or earlier.
	rel := func(from hub.DecisionView, word string, to int64) (dRel, bool) {
		t, ok := byID[to]
		if !ok {
			return dRel{}, false
		}
		r := dRel{Word: word, ID: to, Dir: "↑"}
		switch {
		case t.Project != from.Project:
			r.Dir = "↗"
			r.Where = " (" + out.Projects[index[t.Project]].Label + ")"
		case t.Chain == from.Chain && t.Seq > from.Seq:
			r.Dir = "↓"
		}
		return r, true
	}
	chainAt := map[string]int{}
	for _, d := range list {
		p := &out.Projects[index[d.Project]]
		key := d.Project + "\x00" + d.Chain
		ci, ok := chainAt[key]
		if !ok {
			ci = len(p.Chains)
			chainAt[key] = ci
			p.Chains = append(p.Chains, dChain{Name: d.Chain})
		}
		e := dEntry{ID: d.ID, Title: d.Title, Decision: d.Decision.Decision, Why: d.Why, Note: d.Note, State: d.Shown, Pill: pillOf(d.Shown),
			Date: time.UnixMilli(d.Date).In(zone).Format("2 Jan 2006")}
		for _, r := range d.Refs {
			e.Refs = append(e.Refs, refLink(r.Kind, r.Value, r.Repo, repos))
		}
		if d.Replaces != 0 {
			word := d.ReplaceKind
			if word == "" {
				word = "replaces"
			}
			if r, ok := rel(d, word, d.Replaces); ok {
				e.Rels = append(e.Rels, r)
			}
		}
		for _, by := range d.ReplacedBy {
			b := byID[by]
			if b.ReplaceKind == "" || b.ReplaceKind == "replaces" {
				e.Muted = true
			}
			if r, ok := rel(d, reverseWord[b.ReplaceKind], by); ok {
				e.Rels = append(e.Rels, r)
			}
		}
		p.Chains[ci].Entries = append(p.Chains[ci].Entries, e)
		p.Count++
		switch d.Shown {
		case "changed":
			p.Changed++
		case "merged":
			p.Merged++
		}
	}
	return out, nil
}
