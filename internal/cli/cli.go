// Package cli is the `bridge` command agents type.
package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	neturl "net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"ground-control/internal/proto"
)

const help = `bridge: talk to the owner and the other agents.

  bridge agents                     who there is and what they do
  bridge send <agent|owner> TEXT [--proof "CMD"]   write to one; to Right Hand add the exact bridge command that proves the claim
  bridge reply <id> TEXT [--proof "CMD"]   answer a message; the same proof line
  bridge inbox                      the latest messages to you
  bridge show <id>                  one message
  bridge history <agent>            what an agent said and got (Right Hand only)
  bridge undelivered                messages no agent has taken up yet: id, from, to, age, state, tries (Right Hand only)
  bridge resend <id> [agent]        write an undelivered message to its agent again now (Right Hand only)
  bridge renew <agent> [--force|--fresh]  recreate an agent's container when it is idle, same session; --force now, unless its turn began under 30 min ago (Right Hand only); --fresh: resume note first, then a NEW session in a new container (Right Hand and the Ground Control agent)
  bridge reconfigure                send every agent its settings again (Right Hand only)
  bridge project list               the projects (Right Hand only)
  bridge project add <ssh url> [--branch B]   add one with a new deploy key; it starts once the owner registers the key (Right Hand only)
  bridge report done|insight TEXT [--proof "CMD"]   tell the owner; the proof line is kept with it
  bridge ask --kind decision|blocked --title T [--body B] [--fact "label::text"]...
             [--option "label::what it costs"]... [--recommend N --why W]
  bridge withdraw <number>          close your own question
  bridge plan set [--title "task title"] "step 1" "step 2" ...   the task and its steps, shown to the owner
  bridge plan step <n> pending|running|done|warn|failed [note]   where step n is
  bridge image <file.png|jpg|webp> [caption]   show the owner a picture, up to 5 MB
  bridge file <path or artifact id> [caption]   send the owner a file (any type, up to 50 MB) as a chat attachment, also sent to Telegram; an artifact id attaches that artifact; names that look like credentials or keys (.env, *.pem, *.key, id_rsa*, *token*, *secret*, credentials*, *.p12) are refused
  bridge artifact put <file> --class <name>   store a file (up to 500 MB) and get a link; the class is in docs/agents/artifacts.yml
  bridge artifact list              your stored files: id, class, name, size, expires
  bridge artifact link <id>         a fresh link to one of them (at most 7 days, or what is left of its life)
  bridge artifact copy <id> --class <name>   keep one of them again in a class with another life (a chat attachment lasts 1 day)
  bridge artifact send <id|msg:N> <agent>   hand a stored file (an artifact id, or the files of an owner chat message) to another agent: it lands as ~/inbox/<name> in its container and the agent is told the path (Right Hand and the Ground Control agent only; up to 500 MB; the agent must be connected)
  bridge browser start|stop|status  your own Chrome, in a container of its own: DevTools at 127.0.0.1:9222 (the first start may take minutes)
  bridge waiting                    the open questions and permissions: ids, kinds, agents, ages, the banner the page gets, the hub build (Right Hand and the Ground Control agent; read only)
  bridge disk                       free space of the data filesystem, Docker's totals and its biggest images and volumes (Right Hand and the Ground Control agent; read only)
  bridge context                    each agent's context tokens, session age and last compaction (Right Hand and the Ground Control agent; read only)
  bridge compact <agent>            start a compaction now when the agent is idle: it writes its resume note, then compacts (Right Hand and the Ground Control agent)
  bridge telegram audit             compare the last 100 chat lines and cards with what was sent to Telegram; one line per line not mirrored (Right Hand and the Ground Control agent; read only)
  bridge docker images              the images: repository:tag, id, size, created, and the containers that use each (Right Hand and the Ground Control agent; read only)
  bridge docker ps                  every container: name, image, state, status (Right Hand and the Ground Control agent; read only)
  bridge docker logs CONTAINER [--grep TEXT] [--tail N]   the redacted log of one container, stdout and stderr: last 100 lines (at most 200, 64 KiB); --grep keeps lines with the text, any case, out of the newest 5000 (Right Hand and the Ground Control agent; read only)
  bridge docker build NAME          build deployer, main, agent, haul or docs as :latest through the hub's Docker, from main (Right Hand only); prints the redacted tail of the output
  bridge docker rm IMAGE...         remove named images, no card; refused: an image a container uses, the deployer image, the artifact store's, anything that is not an image (Right Hand only)
  bridge docker clean [--dry-run]   plan what Docker can free (dangling and old release images, stopped containers, build cache) and ask the owner on a card (Right Hand only); --dry-run only shows the plan; nothing is deleted before the owner approves, volumes and the artifact store never
  bridge dind up [--hours N] [--storage-driver vfs|overlay2|fuse-overlayfs]   start ONE throwaway privileged Docker-in-Docker host (docker:27-dind) on its own network, for install tests; it is removed after N hours (default 3, at most 6); refused if one exists or the disk has under 15 GB free (Right Hand and the Ground Control agent only)
  bridge dind exec [--timeout N] -- COMMAND...   run COMMAND (an argv, no shell: pass sh -c 'text' for one) inside it, in /work: output last 200 lines / 64 KiB, redacted, the exit code on the last line; timeout default 120 s, at most 1800 s
  bridge dind put LOCALPATH DEST    copy a file or a folder into it as a tar; DEST is /work or below (up to 500 MB)
  bridge dind status                running or not, since, until
  bridge dind down                  remove the host, its network and its volumes (only what carries the gc.dind label)
  bridge deploy [--title "what ships"]   ask the owner to deploy main (Right Hand only); the title defaults to the newest pull request's
  bridge deploy status [RUN]        the last 5 deploy runs, or one run with its stages and exit codes (Right Hand and the Ground Control agent; read only, redacted)
  bridge deploy log [RUN] [--stage build|swap] [--tail N]   the redacted log of a run (default the newest, last 200 lines, at most 64 KiB)
  bridge git pr <repo> <n>          a pull request: state, merged, merge commit, checks (Right Hand only; read only, redacted, from the project's own git host)
  bridge git issue <repo> <n>       an issue: state, labels, text
  bridge git log <repo> [--branch B]   the newest commits of a branch (default: the repository's own)
  bridge git file <repo> <path> [--ref R]   a file of the repository at a branch, tag or commit (up to 64 KiB)
  bridge ci <repo> <ref>            the checks of a branch or commit: state of each, link (Right Hand only)
  bridge issue <project> --title T --body B   open one issue in the project's repository through the hub's credential (Right Hand only; issues only, nothing else is written); prints the link and tells the project's agent the link; --body - reads the body from standard input; title up to 200 bytes, body up to 20000, secrets removed
  bridge issue comment <project> <n> --body B   add a comment to an issue (Right Hand only; does not wake the agent)
  bridge issue close <project> <n>  close an issue (Right Hand only; its state only)
  bridge issue reopen <project> <n> open a closed issue again (Right Hand only)
  bridge issue labels <project> <n> --set a,b   set the labels of an issue to exactly these; they must exist already, none is created (Right Hand only); never a pull request
  bridge peek <agent> file <abs path>   a text file inside an agent's container, up to 64 KiB, redacted (Right Hand only; read only; refused: credentials, .env, token and key files, ssh keys, .., symbolic links out)
  bridge peek <agent> ps|df|git-status   ps, df -h or git status of that container, from a fixed list of commands (Right Hand only)
  bridge docs list [project]        the pages the hub wrote for the Docs site: project, class, name, kind, size, written time (Right Hand only; read only)
  bridge docs show <slug> <class> <name>   the first 2 KiB of one stored page, text only (a binary file says "binary file, N bytes"), secrets removed (Right Hand only)
  bridge decision list [--project SLUG] [--chain LABEL]   read the decision log (all agents)
  bridge decision add --project SLUG --chain LABEL --title T --decision TEXT [--why W]
             [--state decided|changed|merged] [--replaces ID [--kind replaces|"replaces in part"|"builds on"|refines|"adds to"]]
             [--msg N] [--ref kind:value[@repo]]...   write an entry (Right Hand only); kinds msg q pr commit url
  bridge decision update ID [--title ..] [--decision ..] [--why ..] [--state ..] [--chain ..]
             [--replaces ID|none] [--kind K] [--msg N] [--ref ..]...   change an entry (Right Hand only); --ref replaces all refs
  bridge decision remove ID         delete an entry (Right Hand only)

TEXT may be "-" to read it from standard input.
`

type list []string

func (l *list) String() string     { return strings.Join(*l, ", ") }
func (l *list) Set(v string) error { *l = append(*l, v); return nil }

// Parse turns the arguments into a request; stdin is read for a "-" text.
func Parse(args []string, stdin io.Reader) (proto.CLIRequest, error) {
	var r proto.CLIRequest
	if len(args) == 0 {
		return r, errors.New(help)
	}
	r.Cmd, args = args[0], args[1:]
	text := func(words []string) (string, error) {
		if len(words) == 0 {
			return "", errors.New("the text is missing")
		}
		if len(words) == 1 && words[0] == "-" {
			data, err := io.ReadAll(io.LimitReader(stdin, 1<<20))
			return string(data), err
		}
		return strings.Join(words, " "), nil
	}
	number := func() (int64, error) {
		if len(args) == 0 {
			return 0, errors.New("the number is missing")
		}
		return strconv.ParseInt(strings.TrimLeft(args[0], "PRQ#"), 10, 64)
	}
	var err error
	switch r.Cmd {
	case "agents", "inbox", "reconfigure", "waiting", "disk", "context":
	case "compact":
		if len(args) != 1 || strings.HasPrefix(args[0], "-") {
			return r, errors.New("bridge compact <agent>")
		}
		r.To = args[0]
	case "telegram":
		if len(args) != 1 || args[0] != "audit" {
			return r, errors.New("bridge telegram audit")
		}
		r.Kind = "audit"
	case "git":
		err = parseGit(&r, args)
	case "peek":
		err = parsePeek(&r, args)
	case "ci":
		err = parseCI(&r, args)
	case "docs":
		err = parseDocs(&r, args)
	case "issue":
		err = parseIssue(&r, args, stdin)
	case "send", "report":
		if args, r.Proof, err = takeProof(args); err != nil {
			return r, err
		}
		if len(args) == 0 {
			return r, errors.New(help)
		}
		if r.Cmd == "send" {
			r.To = args[0]
		} else {
			r.Kind = args[0]
		}
		r.Text, err = text(args[1:])
	case "reply":
		if args, r.Proof, err = takeProof(args); err != nil {
			return r, err
		}
		if r.ID, err = number(); err == nil {
			r.Text, err = text(args[1:])
		}
	case "browser":
		if len(args) != 1 || (args[0] != "start" && args[0] != "stop" && args[0] != "status") {
			return r, errors.New("bridge browser start | stop | status")
		}
		r.Kind = args[0]
	case "dind":
		err = parseDind(&r, args)
	case "docker":
		usage := errors.New("bridge docker images | ps | logs CONTAINER [--grep TEXT] [--tail N] | build NAME | rm IMAGE... | clean [--dry-run]")
		if len(args) == 0 {
			return r, usage
		}
		r.Kind = args[0]
		switch args[0] {
		case "images", "ps":
			if len(args) != 1 {
				return r, usage
			}
		case "logs":
			for i := 1; i < len(args); i++ {
				switch a := args[i]; {
				case a == "--grep" || a == "--tail":
					if i++; i >= len(args) {
						return r, usage
					}
					if a == "--grep" {
						r.Text = args[i]
						break
					}
					n, err := strconv.Atoi(args[i])
					if err != nil || n <= 0 {
						return r, usage
					}
					r.Tail = n
				case len(r.Names) == 0 && !strings.HasPrefix(a, "-"):
					r.Names = []string{a}
				default:
					return r, usage
				}
			}
			if len(r.Names) != 1 {
				return r, usage
			}
		case "build":
			if len(args) != 2 {
				return r, errors.New("bridge docker build deployer|main|agent|haul|docs")
			}
			r.Names = args[1:]
		case "rm":
			if len(args) < 2 {
				return r, errors.New("bridge docker rm IMAGE...")
			}
			r.Names = args[1:]
		case "clean":
			for _, a := range args[1:] {
				if a != "--dry-run" {
					return r, usage
				}
				r.DryRun = true
			}
		default:
			return r, usage
		}
	case "deploy":
		if len(args) > 0 && (args[0] == "status" || args[0] == "log") {
			r.Kind = args[0]
			usage := errors.New("bridge deploy status [RUN] | bridge deploy log [RUN] [--stage build|swap] [--tail N]")
			for i := 1; i < len(args); i++ {
				a := args[i]
				switch {
				case a == "--run" || a == "--stage" || a == "--tail":
					if i++; i >= len(args) {
						return r, usage
					}
					switch a {
					case "--stage":
						r.Text = args[i]
					default:
						n, err := strconv.Atoi(args[i])
						if err != nil || n < 0 {
							return r, usage
						}
						if a == "--run" {
							r.ID = int64(n)
						} else {
							r.Tail = n
						}
					}
				case r.ID == 0 && !strings.HasPrefix(a, "-"):
					n, err := strconv.Atoi(a)
					if err != nil || n <= 0 {
						return r, usage
					}
					r.ID = int64(n)
				default:
					return r, usage
				}
			}
			return r, nil
		}
		if len(args) == 2 && args[0] == "--title" {
			r.Title = args[1]
		} else if len(args) > 0 {
			return r, errors.New(`bridge deploy [--title "what ships"]: it deploys main as it is`)
		}
	case "renew":
		for _, a := range args {
			switch {
			case a == "--force" && r.Kind != "fresh":
				r.Kind = "force"
			case a == "--fresh" && r.Kind != "force":
				r.Kind = "fresh"
			case r.To == "" && !strings.HasPrefix(a, "-"):
				r.To = a
			default:
				return r, errors.New("bridge renew <agent> [--force|--fresh]")
			}
		}
		if r.To == "" {
			return r, errors.New("bridge renew <agent> [--force|--fresh]")
		}
	case "project":
		bad := errors.New("bridge project list | add <ssh url> [--branch B]")
		switch {
		case len(args) == 1 && args[0] == "list":
			r.Kind = "list"
		case len(args) == 2 && args[0] == "add":
			r.Kind, r.Text = "add", args[1]
		case len(args) == 4 && args[0] == "add" && args[2] == "--branch":
			r.Kind, r.Text, r.Ref = "add", args[1], args[3]
		default:
			return r, bad
		}
	case "undelivered":
	case "resend":
		if r.ID, err = number(); err == nil && len(args) > 1 {
			r.To = args[1]
		}
	case "show", "withdraw":
		r.ID, err = number()
	case "plan":
		if len(args) == 0 {
			return r, errors.New(help)
		}
		r.Kind, args = args[0], args[1:]
		switch r.Kind {
		case "set":
			if len(args) >= 2 && args[0] == "--title" {
				r.Title, args = args[1], args[2:]
			}
			r.Steps = args
		case "step":
			if len(args) < 2 {
				return r, errors.New("say which step and its state: bridge plan step <n> <state> [note]")
			}
			if r.ID, err = strconv.ParseInt(args[0], 10, 64); err != nil {
				return r, errors.New("the step is a number, from 1")
			}
			r.State, r.Text = args[1], strings.Join(args[2:], " ")
		default:
			return r, errors.New(help)
		}
	case "image":
		if len(args) == 0 {
			return r, errors.New("name the picture: bridge image <file.png|jpg|webp> [caption]")
		}
		info, statErr := os.Stat(args[0])
		if statErr != nil || !info.Mode().IsRegular() {
			return r, fmt.Errorf("%s is not a file", args[0])
		}
		if info.Size() > proto.MaxImage {
			return r, fmt.Errorf("a picture is up to %d MB", proto.MaxImage>>20)
		}
		data, readErr := os.ReadFile(args[0])
		if readErr != nil {
			return r, readErr
		}
		r.Upload, r.Text = &proto.Upload{Name: filepath.Base(args[0]), Data: data}, strings.Join(args[1:], " ")
	case "file":
		err = parseFile(&r, args)
	case "artifact":
		err = parseArtifact(&r, args)
	case "decision":
		err = parseDecision(&r, args, stdin)
	case "history":
		if len(args) == 0 {
			return r, errors.New("name the agent")
		}
		r.To = args[0]
	case "ask":
		flags := flag.NewFlagSet("ask", flag.ContinueOnError)
		flags.SetOutput(io.Discard)
		var options, facts list
		flags.StringVar(&r.Kind, "kind", "decision", "")
		flags.StringVar(&r.Title, "title", "", "")
		flags.StringVar(&r.Text, "body", "", "")
		flags.StringVar(&r.Why, "why", "", "")
		flags.IntVar(&r.Recommend, "recommend", 0, "")
		flags.Var(&options, "option", "")
		flags.Var(&facts, "fact", "")
		if err = flags.Parse(args); err == nil && flags.NArg() > 0 {
			err = fmt.Errorf("unexpected %q", flags.Arg(0))
		}
		if err == nil && r.Text == "-" {
			r.Text, err = text([]string{"-"})
		}
		for _, o := range options {
			label, cost, _ := strings.Cut(o, "::")
			r.Options = append(r.Options, proto.Option{Label: strings.TrimSpace(label), Cost: strings.TrimSpace(cost)})
		}
		for _, f := range facts {
			label, body, _ := strings.Cut(f, "::")
			r.Facts = append(r.Facts, proto.Fact{Label: strings.TrimSpace(label), Text: strings.TrimSpace(body)})
		}
	default:
		return r, errors.New(help)
	}
	return r, err
}

const artifactUsage = "bridge artifact put <file> --class <name> | list | link <id> | copy <id> --class <name> | send <id|msg:N> <agent>"

// parseArtifact reads the arguments of `bridge artifact`. A file is not read here: it is streamed by Run.
func parseArtifact(r *proto.CLIRequest, args []string) error {
	if len(args) == 0 {
		return errors.New(artifactUsage)
	}
	r.Kind, args = args[0], args[1:]
	switch r.Kind {
	case "list":
		if len(args) > 0 {
			return errors.New("bridge artifact list takes nothing")
		}
	case "link":
		if len(args) != 1 {
			return errors.New("name the artifact: bridge artifact link <id>")
		}
		id, err := strconv.ParseInt(args[0], 10, 64)
		if err != nil || id < 1 {
			return errors.New("the id is the number `bridge artifact put` or `list` gave")
		}
		r.ID = id
	case "send":
		if len(args) != 2 {
			return errors.New("bridge artifact send <id|msg:N> <agent>")
		}
		ref := args[0]
		if n, ok := strings.CutPrefix(ref, "msg:"); ok {
			r.Text, ref = "msg", n
		}
		id, err := strconv.ParseInt(ref, 10, 64)
		if err != nil || id < 1 {
			return errors.New("name an artifact id, or msg:<message id> for the files of an owner chat message")
		}
		r.ID, r.To = id, args[1]
	case "copy":
		var ids []string
		for i := 0; i < len(args); i++ {
			switch a := args[i]; {
			case a == "--class" || a == "-class":
				if i+1 >= len(args) {
					return errors.New("--class needs a name")
				}
				i++
				r.Text = args[i]
			case strings.HasPrefix(a, "--class="):
				r.Text = strings.TrimPrefix(a, "--class=")
			case strings.HasPrefix(a, "-") && a != "-":
				return fmt.Errorf("unexpected %q: %s", a, artifactUsage)
			default:
				ids = append(ids, a)
			}
		}
		if len(ids) != 1 {
			return errors.New("name one artifact: bridge artifact copy <id> --class <name>")
		}
		id, err := strconv.ParseInt(ids[0], 10, 64)
		if err != nil || id < 1 {
			return errors.New("the id is the number `bridge artifact put` or `list` gave")
		}
		if r.Text == "" {
			return errors.New("name the class: --class <name>; the classes are in docs/agents/artifacts.yml")
		}
		r.ID = id
	case "put":
		var files []string
		for i := 0; i < len(args); i++ {
			switch a := args[i]; {
			case a == "--class" || a == "-class":
				if i+1 >= len(args) {
					return errors.New("--class needs a name")
				}
				i++
				r.Text = args[i]
			case strings.HasPrefix(a, "--class="):
				r.Text = strings.TrimPrefix(a, "--class=")
			case strings.HasPrefix(a, "-") && a != "-":
				return fmt.Errorf("unexpected %q: %s", a, artifactUsage)
			default:
				files = append(files, a)
			}
		}
		if len(files) != 1 {
			return errors.New("name one file: " + artifactUsage)
		}
		if r.Text == "" {
			return errors.New("name the class: --class <name>; the classes are in docs/agents/artifacts.yml")
		}
		info, err := os.Stat(files[0])
		if err != nil || !info.Mode().IsRegular() {
			return fmt.Errorf("%s is not a file", files[0])
		}
		if info.Size() == 0 {
			return fmt.Errorf("%s is empty", files[0])
		}
		if info.Size() > proto.MaxArtifact {
			return fmt.Errorf("an artifact is up to %d MB", proto.MaxArtifact>>20)
		}
		r.File, r.Size = files[0], info.Size()
	default:
		return errors.New(artifactUsage)
	}
	return nil
}

const fileUsage = "bridge file <path or artifact id> [caption]"

// parseFile reads `bridge file`. An existing file is sent (Kind "upload", streamed); else a number is the id of one of the
// agent's artifacts (Kind "artifact"). A file over the cap becomes a "toolarge" request, which makes the hub post the notice.
func parseFile(r *proto.CLIRequest, args []string) error {
	if len(args) == 0 {
		return errors.New("name the file: " + fileUsage)
	}
	caption := strings.Join(args[1:], " ")
	info, statErr := os.Stat(args[0])
	if statErr != nil {
		id, err := strconv.ParseInt(args[0], 10, 64)
		if err != nil || id <= 0 {
			return fmt.Errorf("%s is not a file or an artifact id", args[0])
		}
		r.Kind, r.ID, r.Title = "artifact", id, caption
		return nil
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s is not a file", args[0])
	}
	if proto.SecretName(args[0]) {
		return fmt.Errorf("%s looks like a credential or a key file: it is not sent. Rename it if it is not one", filepath.Base(args[0]))
	}
	if info.Size() == 0 {
		return fmt.Errorf("%s is empty", args[0])
	}
	if info.Size() > proto.MaxFile {
		r.Kind, r.ID, r.Text = "toolarge", info.Size(), filepath.Base(args[0])
		return nil
	}
	r.Kind, r.File, r.Size, r.Text = "upload", args[0], info.Size(), caption
	return nil
}

// putFile streams the file as the body of the request: it is never read into memory whole.
func putFile(url, slug, token string, r proto.CLIRequest) (*http.Response, error) {
	f, err := os.Open(r.File)
	if err != nil {
		return nil, err
	}
	q := neturl.Values{"name": {filepath.Base(r.File)}, "caption": {r.Text}}
	req, err := http.NewRequest(http.MethodPost, url+"/agent/file?"+q.Encode(), f)
	if err != nil {
		f.Close()
		return nil, err
	}
	req.ContentLength = r.Size
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-GC-Agent", slug)
	return (&http.Client{Timeout: 2 * time.Hour}).Do(req)
}

// putArtifact streams the file as the body of the request: it is never read into memory whole.
func putArtifact(url, slug, token string, r proto.CLIRequest) (*http.Response, error) {
	f, err := os.Open(r.File)
	if err != nil {
		return nil, err
	}
	// The body is closed by the transport; the file is a plain *os.File, so the size is set by hand.
	q := neturl.Values{"class": {r.Text}, "name": {filepath.Base(r.File)}}
	req, err := http.NewRequest(http.MethodPost, url+"/agent/artifact?"+q.Encode(), f)
	if err != nil {
		f.Close()
		return nil, err
	}
	req.ContentLength = r.Size
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-GC-Agent", slug)
	return (&http.Client{Timeout: 2 * time.Hour}).Do(req)
}

// Run sends one command to the main service and prints what it says.
func Run(url, slug, token string, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) > 0 && (args[0] == "help" || args[0] == "--help" || args[0] == "-h") {
		fmt.Fprint(stdout, help)
		return 0
	}
	r, err := Parse(args, stdin)
	if err != nil {
		fmt.Fprintln(stderr, "bridge:", err)
		return 2
	}
	var res *http.Response
	if r.Cmd == "dind" && r.Kind == "put" {
		res, err = putDind(url, slug, token, r)
	} else if r.Cmd == "artifact" && r.Kind == "put" {
		res, err = putArtifact(url, slug, token, r)
	} else if r.Cmd == "file" && r.Kind == "upload" {
		res, err = putFile(url, slug, token, r)
	} else {
		var data []byte
		if data, err = json.Marshal(r); err != nil {
			fmt.Fprintln(stderr, "bridge:", err)
			return 1
		}
		var req *http.Request
		if req, err = http.NewRequest(http.MethodPost, url+"/agent/cli", bytes.NewReader(data)); err != nil {
			fmt.Fprintln(stderr, "bridge:", err)
			return 1
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("X-GC-Agent", slug)
		wait := 20 * time.Second
		if r.Cmd == "artifact" && r.Kind == "copy" {
			wait = 30 * time.Minute // the file is read from the store and written again
		}
		if r.Cmd == "docker" && r.Kind == "build" {
			wait = 15 * time.Minute // the hub builds it and answers when it is done
		}
		if r.Cmd == "dind" && r.Kind == "up" {
			wait = 25 * time.Minute // the first start pulls the image
		}
		if r.Cmd == "dind" && r.Kind == "exec" {
			wait = 35 * time.Minute // the longest command is 30 minutes
		}
		if r.Cmd == "browser" && r.Kind == "start" {
			wait = 16 * time.Minute // the first start pulls the image
		}
		res, err = (&http.Client{Timeout: wait}).Do(req)
	}
	if err != nil {
		fmt.Fprintln(stderr, "bridge: the main service does not answer:", err)
		return 1
	}
	defer res.Body.Close()
	var out proto.CLIResponse
	if err := json.NewDecoder(res.Body).Decode(&out); err != nil {
		fmt.Fprintln(stderr, "bridge:", res.Status)
		return 1
	}
	if out.Err != "" {
		fmt.Fprintln(stderr, "bridge:", out.Err)
		return 1
	}
	fmt.Fprintln(stdout, strings.TrimRight(out.Out, "\n"))
	return 0
}
