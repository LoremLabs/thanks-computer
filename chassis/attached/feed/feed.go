// Package feed is how `txco attach` shows what it does, one line a thing:
// the same lines in its terminal (run with --foreground) and in its log
// (`txco attach logs`), coloured when they go to a terminal.
//
//	$ npm test · exit 0 · 2.1s        a command the other chassis ran here
//	$ npm test · not_allowed          …one that did not run, and why
//	job 54e56a9b started              a job started in the background
//	  agent: fix the failing test     a line the job wrote ($TXCO_JOB_PROGRESS)
//	  says: I'll look at sum.js        (the agent's script writes agent:, says:
//	  runs: Bash npm test               and runs: lines; any job may write any)
//	job 54e56a9b ended · exit 0       its end
//	attached: … / detached: …         the link, and the share, starting and ending
//
// A job's lines are its own words: Clean keeps them to one line and drops
// every control character, so nothing a command writes can move the
// cursor, retitle the terminal or paint over what came before.
package feed

import (
	"os"
	"strings"
	"unicode"

	"golang.org/x/term"
)

// Clean is s as one line of at most max characters, with no control
// characters: runs of white space are one space.
func Clean(s string, max int) string {
	var b strings.Builder
	space := false
	for _, r := range s {
		switch {
		case unicode.IsSpace(r):
			space = true
		case unicode.IsControl(r), r == '\u2028', r == '\u2029', r >= '\u202a' && r <= '\u202e', r >= '\u2066' && r <= '\u2069':
			// dropped: nothing a command writes may steer the terminal
		default:
			if space && b.Len() > 0 {
				b.WriteByte(' ')
			}
			space = false
			b.WriteRune(r)
		}
		if b.Len() > 4*max+8 {
			break
		}
	}
	out := []rune(b.String())
	if max > 1 && len(out) > max {
		return string(out[:max-1]) + "…"
	}
	return string(out)
}

// IsTerminal reports whether f is a terminal, where colour is wanted.
func IsTerminal(f *os.File) bool { return f != nil && term.IsTerminal(int(f.Fd())) }

const (
	reset   = "\x1b[0m"
	dim     = "\x1b[2m"
	bold    = "\x1b[1m"
	red     = "\x1b[31m"
	green   = "\x1b[32m"
	yellow  = "\x1b[33m"
	magenta = "\x1b[35m"
	cyan    = "\x1b[36m"
)

// Paint colours one line for a terminal. A line it does not know is left
// as it is.
func Paint(line string) string {
	switch {
	case strings.HasPrefix(line, "$ "):
		cmd, status := line, ""
		if i := strings.Index(line, " · "); i > 0 {
			cmd, status = line[:i], line[i+len(" · "):]
		}
		if status == "" {
			return cyan + cmd + reset
		}
		return cyan + cmd + reset + dim + " · " + reset + outcome(status)
	case strings.HasPrefix(line, "job "):
		head, status := line, ""
		if i := strings.Index(line, " · "); i > 0 {
			head, status = line[:i], line[i+len(" · "):]
		}
		if status == "" {
			return dim + head + reset
		}
		return dim + head + " · " + reset + outcome(status)
	case strings.HasPrefix(line, "  agent:"):
		return "  " + magenta + bold + "agent:" + reset + magenta + strings.TrimPrefix(line, "  agent:") + reset
	case strings.HasPrefix(line, "  says:"):
		return "  " + dim + "says:" + reset + strings.TrimPrefix(line, "  says:")
	case strings.HasPrefix(line, "  runs:"):
		return "  " + yellow + "runs:" + strings.TrimPrefix(line, "  runs:") + reset
	case strings.HasPrefix(line, "attached:"):
		return green + bold + "attached:" + reset + strings.TrimPrefix(line, "attached:")
	case strings.HasPrefix(line, "detached:"):
		return yellow + bold + "detached:" + reset + strings.TrimPrefix(line, "detached:")
	case strings.HasPrefix(line, "no longer serving"), strings.HasPrefix(line, "not serving"):
		return yellow + line + reset
	case strings.HasPrefix(line, "request "), strings.HasPrefix(line, "link down"),
		strings.HasPrefix(line, "job reported"), strings.HasPrefix(line, "job report refused"),
		strings.HasPrefix(line, "nothing"):
		return dim + line + reset
	}
	return line
}

// outcome is green for a command that exited 0, red for anything else.
func outcome(status string) string {
	if status == "exit 0" || strings.HasPrefix(status, "exit 0 ") {
		return green + status + reset
	}
	return red + status + reset
}
