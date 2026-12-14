package cli

import (
	"errors"
	"io"
	"strconv"
	"strings"

	"ground-control/internal/proto"
)

const (
	gitUsage = "bridge git pr <repo> <n> | issue <repo> <n> | log <repo> [--branch B] | file <repo> <path> [--ref R]"
	ciUsage  = "bridge ci <repo> <ref>"
)

// takeProof removes `--proof "<command>"` from the words of send, reply and report and returns the rest. The proof line is the
// exact bridge command that proves what the message claims.
func takeProof(args []string) (rest []string, proof string, err error) {
	for i := 0; i < len(args); i++ {
		if args[i] != "--proof" {
			rest = append(rest, args[i])
			continue
		}
		if i+1 >= len(args) || strings.TrimSpace(args[i+1]) == "" {
			return nil, "", errors.New(`--proof needs the exact bridge command that proves it: --proof "bridge git pr <repo> <n>"`)
		}
		i++
		proof = strings.TrimSpace(args[i])
	}
	return rest, proof, nil
}

// parseGit reads `bridge git pr|issue|log|file`.
func parseGit(r *proto.CLIRequest, args []string) error {
	usage := errors.New(gitUsage)
	if len(args) < 2 {
		return usage
	}
	r.Kind, r.To, args = args[0], args[1], args[2:]
	switch r.Kind {
	case "pr", "issue":
		if len(args) != 1 {
			return usage
		}
		n, err := strconv.ParseInt(strings.TrimLeft(args[0], "PR#"), 10, 64)
		if err != nil || n <= 0 {
			return usage
		}
		r.ID = n
	case "log", "file":
		flag := "--branch"
		if r.Kind == "file" {
			flag = "--ref"
			if len(args) == 0 || strings.HasPrefix(args[0], "-") {
				return usage
			}
			r.Text, args = args[0], args[1:]
		}
		for i := 0; i < len(args); i++ {
			if args[i] != flag || i+1 >= len(args) || r.Ref != "" {
				return usage
			}
			i++
			r.Ref = args[i]
		}
	default:
		return usage
	}
	return nil
}

const issueUsage = `bridge issue <project> --title "T" --body "B"   (--body - reads the body from standard input)`

// parseIssue reads `bridge issue <project> --title T --body B`. The title goes in Title, the body in Text.
func parseIssue(r *proto.CLIRequest, args []string, stdin io.Reader) error {
	usage := errors.New(issueUsage)
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		return usage
	}
	switch args[0] {
	case "comment", "close", "reopen", "labels":
		return parseIssueChange(r, args, stdin)
	}
	r.To, args = args[0], args[1:]
	var gotTitle, gotBody bool
	for i := 0; i < len(args); i += 2 {
		if i+1 >= len(args) {
			return usage
		}
		switch args[i] {
		case "--title":
			if gotTitle {
				return usage
			}
			gotTitle, r.Title = true, args[i+1]
		case "--body":
			if gotBody {
				return usage
			}
			gotBody, r.Text = true, args[i+1]
		default:
			return usage
		}
	}
	if !gotTitle || !gotBody || strings.TrimSpace(r.Title) == "" || strings.TrimSpace(r.Text) == "" {
		return usage
	}
	if r.Text == "-" {
		data, err := io.ReadAll(io.LimitReader(stdin, 1<<20))
		if err != nil {
			return err
		}
		r.Text = string(data)
		if strings.TrimSpace(r.Text) == "" {
			return usage
		}
	}
	return nil
}

const issueChangeUsage = `bridge issue comment <project> <n> --body "B" | close <project> <n> | reopen <project> <n> | labels <project> <n> --set a,b`

// parseIssueChange reads `bridge issue comment|close|reopen|labels <project> <n> ...`: Kind is the word, ID the number, Text the
// comment (--body, or - for standard input) and Names the labels (--set).
func parseIssueChange(r *proto.CLIRequest, args []string, stdin io.Reader) error {
	usage := errors.New(issueChangeUsage)
	if len(args) < 3 || strings.HasPrefix(args[1], "-") {
		return usage
	}
	r.Kind, r.To, args = args[0], args[1], args[2:]
	n, err := strconv.ParseInt(strings.TrimLeft(args[0], "#"), 10, 64)
	if err != nil || n <= 0 {
		return usage
	}
	r.ID, args = n, args[1:]
	switch r.Kind {
	case "close", "reopen":
		if len(args) != 0 {
			return usage
		}
	case "comment":
		if len(args) != 2 || args[0] != "--body" || strings.TrimSpace(args[1]) == "" {
			return usage
		}
		r.Text = args[1]
		if r.Text == "-" {
			data, err := io.ReadAll(io.LimitReader(stdin, 1<<20))
			if err != nil {
				return err
			}
			if r.Text = string(data); strings.TrimSpace(r.Text) == "" {
				return usage
			}
		}
	case "labels":
		if len(args) != 2 || args[0] != "--set" {
			return usage
		}
		for _, name := range strings.Split(args[1], ",") {
			if name = strings.TrimSpace(name); name != "" {
				r.Names = append(r.Names, name)
			}
		}
		if len(r.Names) == 0 {
			return usage
		}
	}
	return nil
}

const peekUsage = "bridge peek <agent> file <absolute path> | ps | df | git-status"

// parsePeek reads `bridge peek <agent> file <path> | ps | df | git-status`.
func parsePeek(r *proto.CLIRequest, args []string) error {
	usage := errors.New(peekUsage)
	if len(args) < 2 {
		return usage
	}
	r.To, r.Kind, args = args[0], args[1], args[2:]
	switch r.Kind {
	case "file":
		if len(args) != 1 {
			return usage
		}
		r.Text = args[0]
	case "ps", "df", "git-status":
		if len(args) != 0 {
			return usage
		}
	default:
		return usage
	}
	return nil
}

const docsUsage = "bridge docs list [project] | show <slug> <class> <name>"

// parseDocs reads `bridge docs list [project]` and `bridge docs show <slug> <class> <name>`: To is the project, Ref the class, Text the name.
func parseDocs(r *proto.CLIRequest, args []string) error {
	usage := errors.New(docsUsage)
	if len(args) == 0 {
		return usage
	}
	r.Kind, args = args[0], args[1:]
	switch r.Kind {
	case "list":
		if len(args) > 1 || (len(args) == 1 && strings.HasPrefix(args[0], "-")) {
			return usage
		}
		if len(args) == 1 {
			r.To = args[0]
		}
	case "show":
		if len(args) != 3 {
			return usage
		}
		r.To, r.Ref, r.Text = args[0], args[1], args[2]
	default:
		return usage
	}
	return nil
}

// parseCI reads `bridge ci <repo> <ref>`.
func parseCI(r *proto.CLIRequest, args []string) error {
	if len(args) != 2 {
		return errors.New(ciUsage)
	}
	r.To, r.Ref = args[0], args[1]
	return nil
}
