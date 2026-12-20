package helpers

import (
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

// psCliCommandForPID follows shell wrappers only as far as the foreground program.
var psCliCommandForPID = func(panePID string) string {
	if panePID == "" {
		return ""
	}
	// Include the pane itself even when it is not the session leader.
	out, err := exec.Command("ps", "-ww", "-p", panePID, "-s", panePID, "-o", "pid=,ppid=,pgid=,tpgid=,args=").Output()
	if err != nil {
		return ""
	}
	type process struct {
		pid, ppid, pgid, tpgid, args string
	}
	var processes []process
	var current process
	for line := range strings.SplitSeq(string(out), "\n") {
		// Consume the four numeric fields without normalizing spaces in args.
		var p process
		for _, field := range []*string{&p.pid, &p.ppid, &p.pgid, &p.tpgid} {
			*field, line, _ = strings.Cut(strings.TrimLeft(line, " \t"), " ")
		}
		p.args = strings.TrimLeft(line, " \t")
		if p.args == "" {
			continue
		}
		processes = append(processes, p)
		if p.pid == panePID {
			current = p
		}
	}
	foreground := current.tpgid
	for range processes {
		name, _, _ := strings.Cut(current.args, " ")
		switch strings.TrimPrefix(filepath.Base(name), "-") {
		case "sh", "bash", "dash", "ash", "ksh", "mksh", "zsh", "fish":
			if current.pid == panePID {
				group, err := strconv.Atoi(foreground)
				if err != nil || group <= 0 || foreground == current.pgid {
					return ""
				}
			}
		default:
			return current.args
		}
		var child process
		for _, p := range processes {
			if p.ppid == current.pid && p.pgid == foreground {
				if child.pid != "" {
					return ""
				}
				child = p
			}
		}
		if child.pid == "" {
			return ""
		}
		current = child
	}
	return ""
}
