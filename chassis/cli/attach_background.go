package cli

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/loremlabs/thanks-computer/chassis/attached/feed"
	"github.com/loremlabs/thanks-computer/chassis/attached/home"
)

// IN THE BACKGROUND (the default for `txco attach <site>`). Once the browser
// has confirmed and the credential is kept, this process hands the share to
// a child of its own and returns the terminal:
//
//   - the child is this binary again, `txco attach`, in a session of its own
//     (closing the terminal does not reach it), its output to nowhere but the
//     attach log;
//   - it is handed the credential's lock (fd 3): the lock is held on that
//     open file, so it is never free between the two processes, and the child
//     adopts it (home.Adopt) and writes its own pid there;
//   - this process waits until the child has adopted the lock and its link
//     says `attached:`, shows that line, and ends. A child that dies first
//     takes the share with it: the credential is removed here.
//
// It then stops as a foreground one does: `txco detach` (a TERM), the Stop
// sharing button, or a share made in its place. With --foreground (-f) the
// share is served in this process, as before, and Ctrl-C or closing the
// terminal stops it.
const (
	attachChildEnv = "TXCO_ATTACH_CHILD"
	childWait      = 45 * time.Second
	attachErrFile  = "attach.err"
)

// attachBackground hands the share whose credential is id to a child, and
// returns once it is attached.
func attachBackground(h home.Home, id string, stdout, stderr io.Writer) int {
	lock := h.HeldFile(id)
	if lock == nil {
		fmt.Fprintln(stderr, "txco attach: the share's lock is not held here")
		return 1
	}
	exe, err := os.Executable()
	if err != nil {
		fmt.Fprintln(stderr, "txco attach:", err)
		return 1
	}
	var from int64
	if st, err := os.Stat(h.LogPath()); err == nil {
		from = st.Size()
	}
	errf, err := os.OpenFile(h.Dir+string(os.PathSeparator)+attachErrFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		fmt.Fprintln(stderr, "txco attach:", err)
		return 1
	}
	defer errf.Close()
	cmd := exec.Command(exe, "attach")
	cmd.Dir = h.Dir
	cmd.Env = append(os.Environ(), attachChildEnv+"="+id)
	cmd.ExtraFiles = []*os.File{lock}
	cmd.Stderr = errf
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		_ = h.Remove(id)
		fmt.Fprintln(stderr, "txco attach: could not start in the background:", err)
		return 1
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()

	tty := feed.IsTerminal(os.Stdout)
	show := func(line string) {
		if tty {
			line = feed.Paint(line)
		}
		fmt.Fprintln(stdout, line)
	}
	child := cmd.Process.Pid
	deadline := time.Now().Add(childWait)
	attachedLine := false
	want := "attached: "
	if c, ok := h.Get(id); ok {
		want += describeCred(c)
	}
	for {
		var lines []string
		lines, from = logLinesFrom(h.LogPath(), from)
		for _, l := range lines {
			_, text := splitLogLine(l)
			if strings.HasPrefix(text, "request ") || strings.HasPrefix(text, "link down") {
				continue
			}
			show(text)
			if text == want {
				attachedLine = true
			}
		}
		// The child has the lock (its pid is in it) and its link is up. This
		// process holds the same lock still, so only the pid tells them apart.
		if attachedLine && h.LockPID(id) == child {
			break
		}
		select {
		case err := <-exited:
			_ = h.Remove(id)
			fmt.Fprintf(stderr, "txco attach: the background txco attach stopped (%v); not attached. See %s.\n", err, home.Pretty(h.Dir+string(os.PathSeparator)+attachErrFile))
			return 1
		case <-time.After(200 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			fmt.Fprintf(stdout, "Still connecting, in the background (pid %d). `txco attach logs -f` shows when it is attached.\n", child)
			return 0
		}
	}
	fmt.Fprintf(stdout, "Sharing in the background (pid %d). `txco attach logs -f` shows what runs here; `txco detach` stops sharing.\n", child)
	return 0
}

// adoptChild is the child's side: take the lock handed down as fd 3.
func adoptChild(h home.Home, id string) error {
	_ = os.Unsetenv(attachChildEnv)
	f := os.NewFile(3, "lock")
	if f == nil {
		return errors.New("no lock was handed down")
	}
	return h.Adopt(id, f)
}

// logLinesFrom reads the whole lines written to path since offset from,
// and the offset after them. A file shorter than from was started again.
func logLinesFrom(path string, from int64) ([]string, int64) {
	f, err := os.Open(path)
	if err != nil {
		return nil, from
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, from
	}
	if st.Size() < from {
		from = 0
	}
	if st.Size() == from {
		return nil, from
	}
	buf := make([]byte, st.Size()-from)
	n, _ := f.ReadAt(buf, from)
	buf = buf[:n]
	end := strings.LastIndexByte(string(buf), '\n')
	if end < 0 {
		return nil, from
	}
	return strings.Split(string(buf[:end]), "\n"), from + int64(end) + 1
}

// splitLogLine is a log line's time and its words.
func splitLogLine(l string) (time.Time, string) {
	ts, text, ok := strings.Cut(l, " ")
	if !ok {
		return time.Time{}, l
	}
	t, err := time.Parse(time.RFC3339, ts)
	if err != nil {
		return time.Time{}, l
	}
	return t, text
}

// runAttachLogs is `txco attach logs [-f] [-n N]`: the attach log's last
// lines, each at its local time, coloured on a terminal; with -f, the lines
// that follow, until Ctrl-C.
func runAttachLogs(h home.Home, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("attach logs", flag.ContinueOnError)
	fs.SetOutput(stderr)
	follow := fs.Bool("f", false, "keep showing lines as they come, until Ctrl-C")
	fs.BoolVar(follow, "follow", false, "the same as -f")
	n := fs.Int("n", 40, "how many of the last lines to show first")
	verbose := fs.Bool("v", false, "every line, the link's own record of each request too")
	fs.Usage = func() {
		fmt.Fprintln(stderr, "usage: txco attach logs [-f] [-n N] [-v]")
		fmt.Fprintln(stderr, "\nWhat txco attach did on this computer: what it ran, what its jobs said, and the shares starting and ending.")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		fs.Usage()
		return 2
	}
	tty := false
	if f, ok := stdout.(*os.File); ok {
		tty = feed.IsTerminal(f)
	}
	show := func(l string) {
		t, text := splitLogLine(l)
		if !*verbose && strings.HasPrefix(text, "request ") {
			return
		}
		if tty {
			text = feed.Paint(text)
		}
		if t.IsZero() {
			fmt.Fprintln(stdout, text)
			return
		}
		fmt.Fprintf(stdout, "%s %s\n", t.Local().Format("Jan 02 15:04:05"), text)
	}
	lines, off := lastLines(h.LogPath(), *n)
	if lines == nil && !*follow {
		fmt.Fprintln(stdout, "Nothing yet: txco attach has not run on this computer.")
		return 0
	}
	for _, l := range lines {
		show(l)
	}
	if !*follow {
		return 0
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	for {
		select {
		case <-ctx.Done():
			return 0
		case <-time.After(400 * time.Millisecond):
		}
		var more []string
		if st, err := os.Stat(h.LogPath()); err == nil && st.Size() < off {
			off = 0 // a new log: the old one is attach.log.1
		}
		more, off = logLinesFrom(h.LogPath(), off)
		for _, l := range more {
			show(l)
		}
	}
}

// lastLines is the last n whole lines of path, and the offset after them.
func lastLines(path string, n int) ([]string, int64) {
	f, err := os.Open(path)
	if err != nil {
		return nil, 0
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, 0
	}
	from := st.Size() - 256<<10
	if from < 0 {
		from = 0
	}
	if _, err := f.Seek(from, io.SeekStart); err != nil {
		return nil, 0
	}
	var lines []string
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	first := from > 0
	for sc.Scan() {
		if first {
			first = false // the line the read began inside of
			continue
		}
		lines = append(lines, sc.Text())
	}
	if n >= 0 && len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	if lines == nil {
		lines = []string{}
	}
	return lines, st.Size()
}

// runDetach is `txco detach [<name>] [--all]`: stop sharing, on this
// computer, a share a `txco attach` serves in the background (or in another
// terminal). It asks that process to stop (a TERM, as Ctrl-C would), which
// stops the share's jobs, tells the chassis how they ended, and deletes the
// credential; then waits for it to be gone.
func runDetach(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("detach", flag.ContinueOnError)
	fs.SetOutput(stderr)
	all := fs.Bool("all", false, "stop every share running on this computer")
	fs.Usage = func() {
		fmt.Fprintln(stderr, "usage: txco detach [<name>] [--all]")
		fmt.Fprintln(stderr, "\nStop sharing this computer: the share txco attach is serving, or the one whose name has <name> in it.")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 1 {
		fs.Usage()
		return 2
	}
	name := strings.ToLower(strings.TrimSpace(fs.Arg(0)))
	h, err := attachHome()
	if err != nil {
		fmt.Fprintln(stderr, "txco detach:", err)
		return 1
	}
	creds, err := h.Load()
	if err != nil {
		fmt.Fprintln(stderr, "txco detach:", err)
		return 1
	}
	type target struct {
		cred home.Credential
		pid  int
	}
	var running []target
	for _, c := range creds {
		if !c.WhileRunning || c.Ended != "" {
			continue
		}
		if name != "" && !strings.Contains(strings.ToLower(c.Label+" "+c.Name), name) {
			continue
		}
		if pid, held := h.Holder(c.ID); held {
			running = append(running, target{c, pid})
		}
	}
	switch {
	case len(running) == 0 && name != "":
		fmt.Fprintf(stderr, "txco detach: nothing shared from this computer matches %q (txco attach list)\n", fs.Arg(0))
		return 1
	case len(running) == 0:
		fmt.Fprintln(stdout, "Nothing is shared from this computer.")
		return 0
	case len(running) > 1 && name == "" && !*all:
		fmt.Fprintln(stderr, "txco detach: more than one is shared from this computer; name one, or pass --all:")
		for _, t := range running {
			fmt.Fprintf(stderr, "  %s\n", describeCred(t.cred))
		}
		return 2
	}
	status := 0
	for _, t := range running {
		if t.pid <= 0 || t.pid == os.Getpid() || !isTxco(t.pid) {
			fmt.Fprintf(stderr, "txco detach: %s is shared by a txco attach this command cannot find (an older txco?): stop it in its terminal with Ctrl-C\n", describeCred(t.cred))
			status = 1
			continue
		}
		if err := syscall.Kill(t.pid, syscall.SIGTERM); err != nil {
			fmt.Fprintf(stderr, "txco detach: %s: %v\n", describeCred(t.cred), err)
			status = 1
			continue
		}
		gone := false
		for until := time.Now().Add(20 * time.Second); time.Now().Before(until); {
			if _, held := h.Holder(t.cred.ID); !held {
				gone = true
				break
			}
			time.Sleep(200 * time.Millisecond)
		}
		if !gone {
			fmt.Fprintf(stderr, "txco detach: %s is still stopping (pid %d)\n", describeCred(t.cred), t.pid)
			status = 1
			continue
		}
		fmt.Fprintf(stdout, "detached: %s\n", describeCred(t.cred))
	}
	return status
}

func describeCred(c home.Credential) string {
	what := c.Label
	if what == "" {
		what = c.Name
	}
	return fmt.Sprintf("%s in %s", what, home.Pretty(c.Root))
}

// isTxco reports whether pid is a txco process: a pid written in a lock is
// believed only while the lock is held, and is checked again here before a
// signal is sent to it.
var isTxco = func(pid int) bool {
	if syscall.Kill(pid, 0) != nil {
		return false
	}
	out, err := exec.Command("ps", "-o", "comm=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return false
	}
	comm := strings.TrimSpace(string(out))
	base := comm[strings.LastIndexByte(comm, '/')+1:]
	return strings.HasPrefix(base, "txco") || strings.HasPrefix(base, "thanks")
}
