package cli

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"strconv"
	"strings"

	"ground-control/internal/proto"
)

const decisionUsage = `bridge decision add --project SLUG --chain LABEL --title T --decision TEXT [--why W] [--state decided|changed|merged]
                    [--replaces ID [--kind K]] [--msg N] [--ref kind:value[@repo]]...
bridge decision update ID [--title ..] [--decision ..] [--why ..] [--state ..] [--chain ..] [--replaces ID|none] [--kind K] [--msg N] [--ref ..]...
bridge decision remove ID
bridge decision list [--project SLUG] [--chain LABEL]`

// parseRef reads kind:value[@repo]; the repository is for pr and commit only.
func parseRef(s string) (proto.DecisionRef, error) {
	kind, value, ok := strings.Cut(s, ":")
	if !ok || value == "" {
		return proto.DecisionRef{}, fmt.Errorf("a ref is kind:value[@repo], not %q", s)
	}
	ref := proto.DecisionRef{Kind: kind, Value: value}
	if kind == "pr" || kind == "commit" {
		if i := strings.LastIndex(value, "@"); i >= 0 {
			ref.Value, ref.Repo = value[:i], value[i+1:]
		}
	}
	return ref, nil
}

// parseDecision reads the arguments of `bridge decision`; the sub-command goes to r.Kind.
func parseDecision(r *proto.CLIRequest, args []string, stdin io.Reader) error {
	if len(args) == 0 {
		return errors.New(decisionUsage)
	}
	r.Kind, args = args[0], args[1:]
	if r.Kind != "add" && r.Kind != "update" && r.Kind != "remove" && r.Kind != "list" {
		return errors.New(decisionUsage)
	}
	if r.Kind == "update" || r.Kind == "remove" {
		if len(args) == 0 {
			return fmt.Errorf("name the entry: bridge decision %s ID", r.Kind)
		}
		id, err := strconv.ParseInt(strings.TrimLeft(args[0], "#"), 10, 64)
		if err != nil || id < 1 {
			return errors.New("the id is the number of the entry, from `bridge decision list`")
		}
		r.ID, args = id, args[1:]
		if r.Kind == "remove" {
			if len(args) > 0 {
				return fmt.Errorf("bridge decision remove takes the id only, not %q", args[0])
			}
			return nil
		}
	}
	fs := flag.NewFlagSet("decision", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var project, chain, title, decision, why, state, kind, replaces string
	var msg int64
	var refs list
	fs.StringVar(&project, "project", "", "")
	fs.StringVar(&chain, "chain", "", "")
	fs.StringVar(&title, "title", "", "")
	fs.StringVar(&decision, "decision", "", "")
	fs.StringVar(&why, "why", "", "")
	fs.StringVar(&state, "state", "", "")
	fs.StringVar(&kind, "kind", "", "")
	fs.StringVar(&replaces, "replaces", "", "")
	fs.Int64Var(&msg, "msg", 0, "")
	fs.Var(&refs, "ref", "")
	if err := fs.Parse(args); err != nil {
		return fmt.Errorf("%v\n%s", err, decisionUsage)
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected %q", fs.Arg(0))
	}
	given := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { given[f.Name] = true })
	a := &proto.DecisionArgs{Project: project}
	r.Decision = a
	if r.Kind == "list" {
		for name := range given {
			if name != "project" && name != "chain" {
				return errors.New("bridge decision list takes --project and --chain only")
			}
		}
		if given["chain"] {
			a.Chain = &chain
		}
		return nil
	}
	if r.Kind == "add" {
		for _, need := range []string{"project", "chain", "title", "decision"} {
			if !given[need] {
				return fmt.Errorf("--%s is needed\n%s", need, decisionUsage)
			}
		}
	} else if given["project"] {
		return errors.New("an entry's project is not changed")
	}
	set := func(name, v string, to **string) {
		if given[name] {
			*to = &v
		}
	}
	set("chain", chain, &a.Chain)
	set("title", title, &a.Title)
	set("decision", decision, &a.Decision)
	set("why", why, &a.Why)
	set("state", state, &a.State)
	set("kind", kind, &a.ReplaceKind)
	if given["decision"] && decision == "-" {
		data, err := io.ReadAll(io.LimitReader(stdin, 1<<20))
		if err != nil {
			return err
		}
		d := string(data)
		a.Decision = &d
	}
	if given["msg"] {
		a.Msg = &msg
	}
	if given["replaces"] {
		var id int64
		if replaces != "none" {
			var err error
			if id, err = strconv.ParseInt(strings.TrimLeft(replaces, "#"), 10, 64); err != nil || id < 1 {
				return errors.New("--replaces is an entry id, or none")
			}
		}
		a.Replaces = &id
	}
	if given["ref"] {
		out := []proto.DecisionRef{}
		for _, s := range refs {
			ref, err := parseRef(s)
			if err != nil {
				return err
			}
			out = append(out, ref)
		}
		a.Refs = &out
	}
	return nil
}
