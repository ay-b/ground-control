package agent

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// maxNames is how many commands of background work are named; the rest is counted.
const maxNames = 5

// nameWidth is the most characters of the name of one command.
const nameWidth = 40

// isShell says whether a process name is a shell.
func isShell(comm string) bool {
	switch comm {
	case "bash", "sh", "zsh", "dash":
		return true
	}
	return false
}

// readableName turns a command line (arguments split by NUL) into a short name: the base name of the program and its arguments.
func readableName(comm, cmdline string) string {
	args := strings.Split(strings.TrimRight(cmdline, "\x00"), "\x00")
	if args[0] == "" {
		return comm
	}
	args[0] = filepath.Base(args[0])
	return clip(strings.Join(args, " "), nameWidth)
}

// capNames keeps the first maxNames names and counts the others as "+N more".
func capNames(names []string) []string {
	if len(names) <= maxNames {
		return names
	}
	return append(slices.Clone(names[:maxNames]), fmt.Sprintf("+%d more", len(names)-maxNames))
}

// backgroundWork counts the processes below Claude: any process a tool of Claude started that still runs, such as the sleep of a
// poll, a CI watcher, a build or a server. What does not count is a standing server Claude starts for its own tools, an MCP server,
// and whatever runs under it: it is there for as long as Claude is. root is the folder of the process table, /proc.
// It returns how many there are and a short name for each: at most maxNames of them, then "+N more". A shell that only wraps
// a command is counted but not named; its child is.
func backgroundWork(root string, claude int) (int, []string) {
	n, names := backgroundList(root, claude)
	return n, capNames(names)
}

// backgroundList is backgroundWork with every name.
func backgroundList(root string, claude int) (int, []string) {
	type proc struct {
		parent int
		comm   string // the name and the command line, to tell a server
		short  string // the name the kernel keeps
		name   string // a readable command
	}
	procs := map[int]proc{}
	entries, err := os.ReadDir(root)
	if err != nil {
		return 0, nil
	}
	children := map[int][]int{}
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		data, err := os.ReadFile(root + "/" + e.Name() + "/stat")
		if err != nil {
			continue
		}
		// "pid (comm) state ppid ...": the name may hold spaces and brackets, so it ends at the last bracket.
		text := string(data)
		open, shut := strings.IndexByte(text, '('), strings.LastIndexByte(text, ')')
		if open < 0 || shut < open {
			continue
		}
		fields := strings.Fields(text[shut+1:])
		if len(fields) < 2 {
			continue
		}
		parent, err := strconv.Atoi(fields[1])
		if err != nil {
			continue
		}
		short := text[open+1 : shut]
		name, readable := short, short
		// The kernel cuts the name at 15 characters, so the command line says more of what a server is.
		if cmd, err := os.ReadFile(root + "/" + e.Name() + "/cmdline"); err == nil {
			name += " " + string(cmd)
			readable = readableName(short, string(cmd))
		}
		procs[pid] = proc{parent, name, short, readable}
		children[parent] = append(children[parent], pid)
	}
	standing := func(pid int) bool { return strings.Contains(strings.ToLower(procs[pid].comm), "mcp") }
	for _, kids := range children {
		slices.Sort(kids)
	}
	n := 0
	var names []string
	var walk func(pid int)
	walk = func(pid int) {
		for _, c := range children[pid] {
			if standing(c) {
				continue // a standing server, and what is under it
			}
			n++
			p := procs[c]
			if isShell(p.short) && slices.ContainsFunc(children[c], func(k int) bool { return !standing(k) }) {
				// The wrapper of the command under it.
			} else if isShell(p.short) && strings.Contains(p.comm, "\x00-c") {
				names = append(names, "shell command")
			} else {
				names = append(names, p.name)
			}
			walk(c)
		}
	}
	walk(claude)
	return n, names
}
