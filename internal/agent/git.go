package agent

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"ground-control/internal/proto"
	"ground-control/internal/repo"
)

func (a *Agent) git(ctx context.Context, dir string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "HOME="+a.o.Home, "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.CombinedOutput()
	text := strings.TrimSpace(string(out))
	if err != nil {
		return text, fmt.Errorf("git %s: %s", args[0], clip(text, 600))
	}
	return text, nil
}

// writeKeys puts the deploy keys where git finds them: SSH keys for SSH, a token for the repository's HTTP(S) server.
func (a *Agent) writeKeys(ctx context.Context, repoURL string, keys []string) error {
	a.credMu.Lock()
	defer a.credMu.Unlock()
	dir := a.state("keys")
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	ssh := "ssh -o IdentitiesOnly=yes -o BatchMode=yes -o StrictHostKeyChecking=accept-new"
	var tokens []string
	for i, key := range keys {
		if !proto.IsSSHKey(key) {
			tokens = append(tokens, strings.TrimSpace(key))
			continue
		}
		path := filepath.Join(dir, "key"+strconv.Itoa(i))
		// SSH refuses a key without the newline at its end, or with Windows line ends.
		key = strings.TrimSpace(strings.ReplaceAll(key, "\r\n", "\n")) + "\n"
		if err := os.WriteFile(path, []byte(key), 0o600); err != nil {
			return err
		}
		ssh += " -i '" + path + "'"
	}
	if _, err := a.git(ctx, a.o.Home, "config", "--global", "core.sshCommand", ssh); err != nil {
		return err
	}
	outcome, err := a.useToken(ctx, dir, repoURL, tokens)
	a.logKeys(len(keys), outcome, err)
	if err != nil {
		return err
	}
	// The token the owner gave for this domain in Settings is the newest word: it is tried first.
	if t, _ := a.hostToken(repoURL); t != "" {
		tokens = append(tokens, t)
	}
	return a.keepAPIToken(ctx, dir, repoURL, tokens)
}

// hostToken is the token the owner saved for the git domain of a repository, and the kind of host it is. The kind comes from the
// domain when the owner did not say.
func (a *Agent) hostToken(repoURL string) (token, kind string) {
	base := repo.HostBase(repoURL)
	kind = repo.DetectKind(base)
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.config == nil {
		return "", kind
	}
	for _, h := range a.config.Hosts {
		if strings.EqualFold(h.Base, base) {
			return h.Token, h.Kind
		}
	}
	return "", kind
}

// keepAPIToken sets aside the token the git host's API accepts for this repository, the newest first. A deploy token
// opens git only, so it may well be another one than git uses.
func (a *Agent) keepAPIToken(ctx context.Context, dir, repoURL string, tokens []string) error {
	_, kind := a.hostToken(repoURL)
	_, api, ok := repo.APIFor(repoURL, kind)
	if !ok {
		return nil
	}
	client := &http.Client{Timeout: 10 * time.Second}
	for i := len(tokens) - 1; i >= 0; i-- {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, api, nil)
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "token "+tokens[i])
		if kind == repo.GitHub {
			req.Header.Set("Authorization", "Bearer "+tokens[i])
			req.Header.Set("Accept", "application/vnd.github+json")
			req.Header.Set("User-Agent", "ground-control")
		}
		res, err := client.Do(req)
		if err != nil {
			log.Printf("git API: %v", err)
			continue
		}
		res.Body.Close()
		log.Printf("git API: token %d of %d: %s", i+1, len(tokens), res.Status)
		if res.StatusCode == http.StatusOK {
			return os.WriteFile(filepath.Join(dir, "api-token"), []byte(tokens[i]+"\n"), 0o600)
		}
	}
	return nil
}

// forgeAccess is what Claude gets when there is an API token: variables for its shell, and a word about them. The host is the one
// of the repository's own address: Gitea gets GITEA_URL and GITEA_TOKEN, GitHub gets GH_TOKEN and GITHUB_TOKEN, which gh reads.
func (a *Agent) forgeAccess(repoURL string) (env []string, prompt string) {
	_, kind := a.hostToken(repoURL)
	base, api, ok := repo.APIFor(repoURL, kind)
	data, err := os.ReadFile(a.state("keys/api-token"))
	if !ok || err != nil {
		return nil, ""
	}
	token := strings.TrimSpace(string(data))
	if kind == repo.GitHub {
		return []string{"GH_TOKEN=" + token, "GITHUB_TOKEN=" + token},
			"\n\nThe owner gave you an API token for this repository's git host: it is in $GITHUB_TOKEN. Use it to open pull requests: POST " +
				api + "/pulls with the headers \"Authorization: Bearer $GITHUB_TOKEN\" and \"Accept: application/vnd.github+json\". Never print the token."
	}
	return []string{"GITEA_URL=" + base, "GITEA_TOKEN=" + token},
		"\n\nThe owner gave you an API token for this repository's git host: it is in $GITEA_TOKEN. Use it to open pull requests: POST " +
			api + "/pulls with the header \"Authorization: token $GITEA_TOKEN\". Never print the token."
}

// useToken makes git answer the repository's server, and no other, with a token. Of several, the newest that opens the
// repository is used.
func (a *Agent) useToken(ctx context.Context, dir, repoURL string, tokens []string) (string, error) {
	// The settings live in a file of their own, gone with the keys: git skips an include that is not there.
	settings := filepath.Join(dir, "gitconfig")
	if _, err := a.git(ctx, a.o.Home, "config", "--global", "--replace-all", "include.path", settings,
		"^"+regexp.QuoteMeta(settings)+"$"); err != nil {
		return "", err
	}
	u, err := url.Parse(repoURL)
	if len(tokens) == 0 || err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return "no HTTP token", nil
	}
	answer := filepath.Join(dir, "token")
	// Printed when git asks, and never rewritten by git: its own store forgets a token the server refused once.
	helper := "!f() { if test \"$1\" = get; then cat '" + answer + "'; fi; }; f"
	if _, err := a.git(ctx, a.o.Home, "config", "--file", settings, "credential."+u.Scheme+"://"+u.Host+".helper", helper); err != nil {
		return "", err
	}
	// Every token is kept, one file each. Git is answered with the newest that opens the repository: a newer token is
	// the owner's latest word, and an old one that still reads must not shadow it. When none opens it, the newest is
	// still the one in place, never an old one.
	for i, token := range tokens {
		if err := os.WriteFile(filepath.Join(dir, "token"+strconv.Itoa(i)), []byte(token+"\n"), 0o600); err != nil {
			return "", err
		}
	}
	use := func(i int) error {
		// Gitea takes any name with a token.
		return os.WriteFile(answer, []byte("username=deploy-token\npassword="+tokens[i]+"\n"), 0o600)
	}
	newest := len(tokens) - 1
	for i := newest; i >= 0; i-- {
		if err := use(i); err != nil {
			return "", err
		}
		if i == 0 && len(tokens) == 1 {
			return "the only token", nil
		}
		probe := a.probe
		if probe == nil {
			probe = func(ctx context.Context, repoURL string) error {
				_, err := a.git(ctx, a.o.Home, "ls-remote", repoURL, "HEAD")
				return err
			}
		}
		if probe(ctx, repoURL) == nil {
			return fmt.Sprintf("token %d of %d opens the repository", i+1, len(tokens)), nil
		}
	}
	return "none opens the repository; the newest is in place", use(newest)
}

// prepare applies the settings to the home folder and returns where Claude works.
func (a *Agent) prepare(ctx context.Context, cfg *proto.Config) (string, error) {
	for key, value := range map[string]string{"user.name": cfg.GitName, "user.email": cfg.GitEmail} {
		if value == "" {
			continue
		}
		if _, err := a.git(ctx, a.o.Home, "config", "--global", key, value); err != nil {
			return "", err
		}
	}
	if cfg.Repo == "" {
		dir := filepath.Join(a.o.Home, "work")
		return dir, os.MkdirAll(dir, 0o755)
	}
	if err := a.writeKeys(ctx, cfg.Repo, cfg.Keys); err != nil {
		return "", err
	}
	dir := filepath.Join(a.o.Home, "repo")
	_, err := os.Stat(filepath.Join(dir, ".git"))
	cloned := err == nil
	if cloned && a.clonedAs() == cfg.Clone {
		return dir, nil
	}
	a.setProblem("cloning " + cfg.Repo)
	// Cloned aside and moved in whole: a clone cut short is not taken for the project.
	part := dir + ".cloning"
	if err := os.RemoveAll(part); err != nil {
		return "", err
	}
	args := []string{"clone"}
	if cfg.Branch != "" {
		args = append(args, "--branch", cfg.Branch)
	}
	if _, err := a.git(ctx, a.o.Home, append(args, "--", cfg.Repo, part)...); err != nil {
		return "", err
	}
	if cloned {
		// The owner changed what is cloned and confirmed losing this one. It goes only now that the new one is here.
		if err := os.RemoveAll(dir); err != nil {
			return "", err
		}
	} else if entries, err := os.ReadDir(dir); err == nil && len(entries) > 0 {
		return "", errors.New(dir + " holds files but is no clone; it is left as it is")
	}
	_ = os.Remove(dir)
	if err := os.Rename(part, dir); err != nil {
		return "", err
	}
	return dir, os.WriteFile(a.state("cloned"), []byte(strconv.Itoa(cfg.Clone)), 0o600)
}

// clonedAs says which of the owner's settings the clone was made from.
func (a *Agent) clonedAs() int {
	data, _ := os.ReadFile(a.state("cloned"))
	n, _ := strconv.Atoi(string(data))
	return n
}

// watchGit reports the working branch, and its pull request once there is one.
func (a *Agent) watchGit(ctx context.Context) {
	var branch, head string
	var pr int
	var asked time.Time
	said := false
	made := 0
	for {
		select {
		case <-time.After(3 * time.Second):
		case <-ctx.Done():
			return
		}
		dir := filepath.Join(a.o.Home, "repo")
		if _, err := os.Stat(filepath.Join(dir, ".git")); err != nil {
			continue
		}
		if n := a.clonedAs(); n != made {
			made, branch, head, pr, said = n, "", "", 0, false
		}
		b, err := a.git(ctx, dir, "symbolic-ref", "--short", "-q", "HEAD")
		if err != nil {
			b = "detached"
		}
		h, _ := a.git(ctx, dir, "rev-parse", "HEAD")
		number := pr
		switch {
		case b != branch:
			number, asked = 0, time.Time{}
		case h != head:
			asked = time.Time{}
		}
		if time.Since(asked) > time.Minute {
			asked = time.Now()
			if n, ok := a.findPR(ctx, dir, b); ok {
				number = n
			}
		}
		if b != branch || number != pr || !said {
			a.report(proto.Event{Type: "git", Branch: b, PR: number})
			said = true
		}
		branch, head, pr = b, h, number
	}
}

// findPR looks for a pull request whose head is the branch as pushed. Forges publish those as refs, so a deploy key
// is enough to see them. ok is false when the remote did not answer.
func (a *Agent) findPR(ctx context.Context, dir, branch string) (number int, ok bool) {
	def, _ := a.git(ctx, dir, "symbolic-ref", "--short", "-q", "refs/remotes/origin/HEAD")
	if branch == "detached" || "origin/"+branch == def {
		return 0, true
	}
	pushed, err := a.git(ctx, dir, "rev-parse", "-q", "--verify", "refs/remotes/origin/"+branch)
	if err != nil {
		return 0, true
	}
	out, err := a.git(ctx, dir, "ls-remote", "origin", "refs/pull/*/head")
	if err != nil {
		return 0, false
	}
	return pickPR(out, pushed), true
}

func pickPR(lsRemote, commit string) (number int) {
	for _, line := range strings.Split(lsRemote, "\n") {
		sha, ref, found := strings.Cut(line, "\t")
		if !found || sha != commit {
			continue
		}
		n, err := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(ref, "refs/pull/"), "/head"))
		if err == nil && n > number {
			number = n
		}
	}
	return number
}

// unsaved lists what would be lost with the clone.
func (a *Agent) unsaved(cfg *proto.Config) []string {
	dir := filepath.Join(a.o.Home, "repo")
	if cfg == nil || cfg.Repo == "" {
		return []string{}
	}
	if _, err := os.Stat(filepath.Join(dir, ".git")); err != nil {
		return []string{}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	items := []string{}
	add := func(label string, args ...string) {
		out, err := a.git(ctx, dir, args...)
		if err != nil {
			items = append(items, label+": could not be checked")
			return
		}
		lines := strings.Split(out, "\n")
		for i, line := range lines {
			if line == "" {
				continue
			}
			if i == 20 {
				items = append(items, fmt.Sprintf("%s: and %d more", label, len(lines)-i))
				break
			}
			items = append(items, label+": "+line)
		}
	}
	add("uncommitted", "status", "--porcelain")
	add("not pushed", "log", "--branches", "--not", "--remotes", "--oneline")
	add("stashed", "stash", "list")
	return items
}

// logKeys adds one line to ~/.gc/keys.log for each rewrite of the keys: when, how many, how it ended. Never a key, not
// even its end.
func (a *Agent) logKeys(n int, outcome string, err error) {
	line := fmt.Sprintf("%s keys=%d %s", time.Now().UTC().Format(time.RFC3339), n, outcome)
	if err != nil {
		line += " error: " + clip(err.Error(), 200)
	}
	file, openErr := os.OpenFile(a.state("keys.log"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if openErr != nil {
		log.Printf("keys.log: %v", openErr)
		return
	}
	defer file.Close()
	fmt.Fprintln(file, line)
}

// branchesEvery is how often the remote is fetched to see which branches are not merged.
const branchesEvery = 5 * time.Minute

// watchBranches fetches now and then and reports the branches of the remote that are not in its default branch.
func (a *Agent) watchBranches(ctx context.Context) {
	wait := 20 * time.Second
	var last []proto.Branch
	said := false
	for {
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			return
		}
		wait = branchesEvery
		dir := filepath.Join(a.o.Home, "repo")
		if _, err := os.Stat(filepath.Join(dir, ".git")); err != nil {
			said = false
			continue
		}
		fctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		_, err := a.git(fctx, dir, "fetch", "--prune", "--quiet", "origin")
		var out string
		if err == nil {
			out, err = a.unmerged(fctx, dir)
		}
		cancel()
		if err != nil {
			log.Printf("branches: %v", err)
			continue
		}
		list := parseBranches(out)
		if !said || !slices.Equal(list, last) {
			a.report(proto.Event{Type: "branches", Branches: list})
			said, last = true, list
		}
	}
}

// unmerged lists the remote branches that are in none of the trunks: the remote's default branch, origin/main and
// origin/master. The trunks themselves are never listed. Without a default branch nothing is listed.
// A branch counts as merged when its tip is reachable from a trunk, or when git cherry shows every commit of it already
// applied there (squash and rebase merges that kept the patches; a squash of several commits is not seen).
func (a *Agent) unmerged(ctx context.Context, dir string) (string, error) {
	// fetch never moves refs/remotes/origin/HEAD, so a default branch changed on the host is learned here.
	_, _ = a.git(ctx, dir, "remote", "set-head", "origin", "-a")
	def, err := a.git(ctx, dir, "symbolic-ref", "--short", "-q", "refs/remotes/origin/HEAD")
	if err != nil || def == "" {
		return "", nil // no default branch to compare with
	}
	trunks := []string{def}
	for _, name := range []string{"origin/main", "origin/master"} {
		if _, err := a.git(ctx, dir, "rev-parse", "--verify", "--quiet", "refs/remotes/"+name); err == nil && !slices.Contains(trunks, name) {
			trunks = append(trunks, name)
		}
	}
	out, err := a.git(ctx, dir, "for-each-ref", "--sort=-committerdate",
		"--format=%(refname:short)\t%(objectname:short)\t%(subject)\t%(objectname)", "refs/remotes/origin")
	if err != nil {
		return "", err
	}
	kept := []string{}
	for _, line := range strings.Split(out, "\n") {
		parts := strings.Split(line, "\t")
		if len(parts) != 4 || slices.Contains(trunks, parts[0]) {
			continue
		}
		merged := false
		for _, trunk := range trunks {
			if _, err := a.git(ctx, dir, "merge-base", "--is-ancestor", parts[3], trunk); err == nil {
				merged = true
				break
			}
			if cherry, err := a.git(ctx, dir, "cherry", trunk, parts[3]); err == nil && !strings.Contains("\n"+cherry, "\n+") {
				merged = true
				break
			}
		}
		if !merged {
			kept = append(kept, strings.Join(parts[:3], "\t"))
		}
	}
	return strings.Join(kept, "\n"), nil
}

// parseBranches reads for-each-ref lines of name, commit and subject; the remote's own HEAD is no branch.
func parseBranches(out string) []proto.Branch {
	list := []proto.Branch{}
	for _, line := range strings.Split(out, "\n") {
		parts := strings.SplitN(line, "\t", 3)
		if len(parts) != 3 {
			continue
		}
		name := strings.TrimPrefix(parts[0], "origin/")
		if name == "HEAD" || name == "origin" {
			continue
		}
		list = append(list, proto.Branch{Name: name, Commit: parts[1], Subject: clip(parts[2], 90)})
	}
	return list
}
