package web

import (
	"strconv"
	"strings"
)

// The kinds of call a tab can have for the owner, in the fixed order its squares are drawn in.
var callKinds = []string{"decision", "blocked", "permission", "pr"}

// callSeverity is the kinds from the most severe to the least. The Chat link's corner mark takes the colour of the first one waiting.
var callSeverity = []string{"blocked", "permission", "decision", "pr"}

// topCall is the most severe kind of call waiting anywhere, for the Chat link in the nav: "" when nothing waits. Open permission
// requests include the deploy cards (agent "gc deploy"), which Hub.Needs lists as permissions.
func topCall(needs []need, prs []prNeed) string {
	kinds, _ := callsFor("", needs, prs)
	for _, want := range callSeverity {
		for _, k := range kinds {
			if k == want {
				return k
			}
		}
	}
	return ""
}

// callWords says a kind and its count in words.
func callWords(kind string, n int) string {
	one := n == 1
	count := strconv.Itoa(n) + " "
	switch kind {
	case "decision":
		if one {
			return count + "decision"
		}
		return count + "decisions"
	case "blocked":
		return count + "blocked"
	case "permission":
		if one {
			return count + "permission or deploy card"
		}
		return count + "permission or deploy cards"
	default:
		if one {
			return count + "PR needs you"
		}
		return count + "PRs need you"
	}
}

// callsFor counts what a tab has for the owner, by kind: the open questions and permission requests of its agent, and the pull
// requests of its agent that need the owner (one that is there because of a question is already counted as that question). The tab
// of Right Hand, slug "", has the union of every agent's: one square for each kind that exists anywhere, counted over all of them.
// It returns the kinds in their fixed order, and the words for the tooltip and the aria-label.
func callsFor(slug string, needs []need, prs []prNeed) (kinds []string, tip string) {
	count := map[string]int{}
	for _, n := range needs {
		if slug == "" || n.Chip == slug {
			count[n.Kind]++
		}
	}
	for _, p := range prs {
		if p.Why != "Question" && (slug == "" || p.Slug == slug) {
			count["pr"]++
		}
	}
	var words []string
	for _, k := range callKinds {
		if count[k] > 0 {
			kinds = append(kinds, k)
			words = append(words, callWords(k, count[k]))
		}
	}
	if len(kinds) > 0 {
		tip = "Needs your attention: " + strings.Join(words, ", ")
	}
	return kinds, tip
}
