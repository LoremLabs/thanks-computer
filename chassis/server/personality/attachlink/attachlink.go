// Package attachlink is the machine's side of `txco attach`: a personality
// with no listener. It dials each chassis this machine is attached to,
// proves its key, and hands every request that comes down the link to the
// chassis's own `_attach` stack, as an inlet does (chassis/attached).
//
// It runs nothing itself. A request is an envelope into the bus; the stack
// decides what happens, and `_attach`'s built-in rule runs the command
// through the owner workspace provider. What goes back up the link is only
// the envelope's `attach` object, or its `workspace.error`.
//
// It also reports the end of detached jobs. A job started for an async op
// carries that op's continuation; when the job's exit is on disk the result
// goes up the link, on this connection or a later one, until the chassis
// acknowledges it.
//
// A while-running share (home.Credential.WhileRunning) is served only by the
// process that made it, and ends with it: on stop, and when the terminal
// closes, its jobs are stopped, their ends sent while the link is still up,
// and its credential removed. One left by a process that died is cleared at
// the next start.
//
// It says what it does, one line a thing, in the owner's terminal when it
// has one and always in its log (attach.log, `txco attach logs`): each
// command it ran and how it came out, each job it started and how it ended,
// and the lines a job writes to $TXCO_JOB_PROGRESS (chassis/attached/feed).
//
// OFF unless `attachlink` is in --personalities and --attach-home is set.
// `txco attach` sets both; a full chassis may too.
package attachlink

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
	"go.uber.org/zap"

	"github.com/loremlabs/thanks-computer/chassis/attached"
	"github.com/loremlabs/thanks-computer/chassis/attached/feed"
	"github.com/loremlabs/thanks-computer/chassis/attached/home"
	"github.com/loremlabs/thanks-computer/chassis/config"
	"github.com/loremlabs/thanks-computer/chassis/event"
	"github.com/loremlabs/thanks-computer/chassis/hxid"
	"github.com/loremlabs/thanks-computer/chassis/processor"
	"github.com/loremlabs/thanks-computer/chassis/workspace"
	"github.com/loremlabs/thanks-computer/chassis/workspace/detach"
)

const (
	// busWait bounds the handoff of a request to the bus.
	busWait = 10 * time.Second
	// endGrace is how long a request whose deadline has passed is given to
	// report its own end: the command is being killed, and its real result
	// is worth a moment more than a bare "timeout".
	endGrace = 5 * time.Second
	// jobPoll is how often ended jobs are looked for.
	jobPoll = time.Second
	// jobKeep is how long a finished job's directory is kept.
	jobKeep = 24 * time.Hour
	// endWait bounds how long a stopping share waits for its jobs' ends to
	// be acknowledged.
	endWait = 5 * time.Second

	// logKeep: past this size the log starts again, the old one kept as
	// attach.log.1.
	logKeep = 4 << 20
	// lineMax bounds a line of the feed; progressMax how much of a job's
	// progress is read at one scan.
	lineMax     = 300
	progressMax = 64 << 10

	replyFile    = "reply.json"
	completeFile = "complete.json"
	doneFile     = "done.json"
)

// Controller runs one link per credential in the attach folder.
type Controller struct {
	ctx    context.Context
	cancel context.CancelFunc
	pu     *processor.Unit
	home   home.Home
	jobs   *detach.Store

	// Say, when set, prints one line for the owner (the terminal `txco
	// attach` runs in). The log gets every line regardless.
	Say func(string)

	// Idle, when set, is called once the last credential this process was
	// serving has been ended by its chassis: there is nothing left to do.
	Idle func()

	mu     sync.Mutex
	links  map[string]*attached.Link // by credential id
	served int
	own    []home.Credential // while-running shares this process made
	ending bool              // stopping: no new request is taken
	logf   *os.File
	wg     sync.WaitGroup
	scanMu sync.Mutex // one job scan at a time
	// How far each job's progress has been read (scanJobs). At the first
	// scan, what a job had already written is passed over: a restart does
	// not say it all again.
	progress map[string]int64
	scanned  bool
}

// NewController constructs (but does not start) the personality. Its links
// outlive the chassis's context, which is cancelled before Stop: a stopping
// share still reports its jobs' ends. Stop ends them.
func NewController(ctx context.Context, pu *processor.Unit) *Controller {
	cctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	return &Controller{ctx: cctx, cancel: cancel, pu: pu, links: map[string]*attached.Link{}}
}

func on(personalities, name string) bool {
	for _, p := range strings.Split(personalities, ",") {
		if strings.TrimSpace(p) == name {
			return true
		}
	}
	return false
}

// Start dials every live credential and begins watching for ended jobs.
func (c *Controller) Start() {
	if !on(c.pu.Conf.Personalities, "attachlink") {
		return
	}
	if c.pu.Conf.AttachHome == "" {
		c.pu.Logger.Info("attachlink personality enabled but no --attach-home; not started")
		return
	}
	c.home = home.Home{Dir: c.pu.Conf.AttachHome}
	if c.Say == nil && strings.TrimSpace(c.pu.Conf.Personalities) == "attachlink" {
		// `txco attach`: the terminal is the owner's, and these lines are
		// for them, in colour when it is a terminal.
		tty := feed.IsTerminal(os.Stdout)
		c.Say = func(line string) {
			if tty {
				line = feed.Paint(line)
			}
			fmt.Fprintln(os.Stdout, line)
		}
	}
	jobs, err := detach.New(c.home.JobsDir(), nil)
	if err != nil {
		c.pu.Logger.Fatal("attachlink: jobs folder", zap.Error(err))
	}
	c.jobs = jobs
	if st, err := os.Stat(c.home.LogPath()); err == nil && st.Size() > logKeep {
		_ = os.Rename(c.home.LogPath(), c.home.LogPath()+".1")
	}
	if f, err := os.OpenFile(c.home.LogPath(), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600); err == nil {
		c.logf = f
	}
	creds, err := c.home.Load()
	if err != nil {
		c.pu.Logger.Fatal("attachlink: read credentials", zap.Error(err))
	}
	served, cleared := 0, 0
	for _, cred := range creds {
		switch st, err := os.Stat(cred.Root); {
		case cred.Ended != "":
			c.say("not serving %s: the chassis ended this attachment (%s)", describe(cred), cred.Ended)
		case cred.WhileRunning && c.home.Holds(cred.ID):
			c.mu.Lock()
			c.own = append(c.own, cred)
			c.mu.Unlock()
			if err != nil || !st.IsDir() {
				c.say("not serving %s: its folder is gone", describe(cred))
				continue
			}
			served++
			c.mu.Lock()
			c.served++
			c.mu.Unlock()
			c.wg.Add(1)
			go c.serve(cred)
		case cred.WhileRunning:
			// Another txco attach serves it, or none does: left by one that
			// died. Its lock says which.
			if c.home.Hold(cred.ID) != nil {
				continue
			}
			c.dropJobs(cred.ID, "share ended")
			_ = c.home.Remove(cred.ID)
			cleared++
			c.say("detached: %s (its txco attach had stopped)", describe(cred))
		case err != nil || !st.IsDir():
			// A folder that is gone is not served, and nothing is run
			// somewhere else instead. The name reads away.
			c.say("not serving %s: its folder is gone", describe(cred))
		default:
			served++
			c.mu.Lock()
			c.served++
			c.mu.Unlock()
			c.wg.Add(1)
			go c.serve(cred)
		}
	}
	if c.Idle == nil && strings.TrimSpace(c.pu.Conf.Personalities) == "attachlink" {
		// `txco attach` exists only to serve: with nothing left, it ends,
		// the way the chassis ends on a signal.
		c.Idle = func() {
			if p, err := os.FindProcess(os.Getpid()); err == nil {
				_ = p.Signal(syscall.SIGTERM)
			}
		}
	}
	if served == 0 {
		c.say("nothing to serve: no attached workspace in %s", c.home.Dir)
		if cleared > 0 && c.Idle != nil {
			c.Idle()
		}
	}
	if len(c.own) > 0 && c.Say != nil {
		// The terminal is the share: closing it stops sharing, as Ctrl-C does.
		hup := make(chan os.Signal, 1)
		signal.Notify(hup, syscall.SIGHUP)
		go func() {
			defer signal.Stop(hup)
			select {
			case <-hup:
				if p, err := os.FindProcess(os.Getpid()); err == nil {
					_ = p.Signal(syscall.SIGTERM)
				}
			case <-c.ctx.Done():
			}
		}()
	}
	c.wg.Add(1)
	go c.watchJobs()
}

// Stop ends every link. Detached jobs are not this process's to end: they
// run on, and their ends are reported after the next start. A while-running
// share's are: it ends first (endOwn).
func (c *Controller) Stop() {
	c.endOwn()
	c.cancel()
	c.wg.Wait()
	if c.logf != nil {
		_ = c.logf.Close()
	}
}

func describe(cred home.Credential) string {
	what := cred.Label
	if what == "" {
		what = cred.Name
	}
	return fmt.Sprintf("%s in %s", what, home.Pretty(cred.Root))
}

func (c *Controller) say(format string, args ...any) {
	line := fmt.Sprintf(format, args...)
	c.log(line)
	if c.Say != nil {
		c.Say(line)
	} else {
		c.pu.Logger.Info("attach: " + line)
	}
}

func (c *Controller) log(line string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.logf != nil {
		fmt.Fprintf(c.logf, "%s %s\n", time.Now().UTC().Format(time.RFC3339), line)
	}
}

// serve keeps one credential's link up until the chassis says it is over.
func (c *Controller) serve(cred home.Credential) {
	defer c.wg.Done()
	machine, _ := os.Hostname()
	if cred.Machine != "" {
		machine = cred.Machine
	}
	link := &attached.Link{
		Credential: cred.ID, Key: cred.Key(),
		Machine: machine, Root: home.Pretty(cred.Root), OS: runtime.GOOS, Version: c.pu.Conf.Build.Version,
		Handler: &handler{c: c, cred: cred},
	}
	link.OnWelcome = func(attached.Welcome) { c.say("attached: %s", describe(cred)) }
	c.mu.Lock()
	c.links[cred.ID] = link
	c.mu.Unlock()

	for attempt := 0; ; attempt++ {
		started := time.Now()
		conn, host, err := attached.Dial(c.ctx, nil, cred.Address)
		if err == nil {
			link.Host = host
			err = link.Run(c.ctx, conn)
		}
		if c.ctx.Err() != nil {
			return
		}
		if attached.Final(err) {
			var ref *attached.Refused
			errors.As(err, &ref)
			// Replaced or revoked: this credential is finished. It is not
			// dialed again, so two machines with one key never trade a
			// name back and forth.
			if cred.WhileRunning {
				// Nothing is kept to look at later: the share is over.
				c.dropJobs(cred.ID, "credential "+ref.Reason)
				_ = c.home.Remove(cred.ID)
				c.forget(cred.ID)
			} else {
				_ = c.home.End(cred.ID, ref.Reason)
				if ref.Reason == attached.ReasonRevoked {
					c.dropJobs(cred.ID, "credential revoked")
				}
			}
			c.say("no longer serving %s: %s", describe(cred), ref.Reason)
			c.mu.Lock()
			c.served--
			left := c.served
			delete(c.links, cred.ID)
			c.mu.Unlock()
			if left == 0 && c.Idle != nil {
				c.say("nothing left to serve")
				c.Idle()
			}
			return
		}
		if time.Since(started) > time.Minute {
			attempt = 0
		}
		wait := time.Second << min(attempt, 6) // 1s … 64s
		wait += time.Duration(rand.Int64N(int64(wait)))
		c.log(fmt.Sprintf("link down credential=%s err=%v retry=%s", cred.ID, err, wait.Round(time.Millisecond)))
		select {
		case <-time.After(wait):
		case <-c.ctx.Done():
			return
		}
	}
}

// handler turns what comes down one credential's link into runs of the
// `_attach` stack.
type handler struct {
	c    *Controller
	cred home.Credential
}

func fail(code, msg string) attached.Reply {
	b, _ := json.Marshal(attached.ExecReply{Exit: -1, Error: &attached.WireError{Code: code, Message: msg}})
	return attached.Reply{OK: true, Payload: b}
}

// Request runs one request through `_attach` and returns its answer.
func (h *handler) Request(ctx context.Context, hdr attached.Header) attached.Reply {
	h.c.mu.Lock()
	ending := h.c.ending
	h.c.mu.Unlock()
	if ending {
		// Nothing ran: the chassis may safely be told so.
		return attached.Reply{Error: &attached.WireError{Code: "unavailable", Message: "this machine is stopping"}}
	}
	start := time.Now()
	var p attached.ExecPayload
	if err := json.Unmarshal(hdr.Payload, &p); err != nil {
		return attached.Reply{Error: &attached.WireError{Code: "bad_request", Message: "the request's payload is not an exec"}}
	}
	rep := h.run(ctx, hdr, p)
	h.c.log(fmt.Sprintf("request credential=%s id=%s detach=%v stdin=%d reply=%d ms=%d",
		h.cred.ID, hdr.ID, p.Detach, len(p.Stdin), len(rep.Payload), time.Since(start).Milliseconds()))
	h.c.say("%s", ranLine(p, rep, time.Since(start)))
	return rep
}

// ranLine is the feed's line for one request: the command and how it came
// out, or the job it started. A request may name itself for the feed
// (TXCO_FEED_LABEL in its environment: a wrapper's, the command it wraps).
// Otherwise a command that opens with a comment is a whole script, and is
// not shown: a job's own progress says what it is.
func ranLine(p attached.ExecPayload, rep attached.Reply, took time.Duration) string {
	cmd := p.Command
	if cmd == "" {
		cmd = strings.Join(p.Args, " ")
	}
	first, _, _ := strings.Cut(strings.TrimSpace(cmd), "\n")
	cmd = feed.Clean(first, 160)
	if label := feed.Clean(p.Env["TXCO_FEED_LABEL"], 160); label != "" {
		cmd = label
	} else if strings.HasPrefix(cmd, "#") && !p.Detach {
		cmd = "(a script)"
	}
	if rep.Error != nil {
		return fmt.Sprintf("$ %s · %s", cmd, rep.Error.Code)
	}
	var er attached.ExecReply
	_ = json.Unmarshal(rep.Payload, &er)
	switch {
	case er.Error != nil:
		return fmt.Sprintf("$ %s · %s", cmd, er.Error.Code)
	case er.Job != "" && (cmd == "" || strings.HasPrefix(cmd, "#")):
		return fmt.Sprintf("job %s started", shortJob(er.Job))
	case er.Job != "":
		return fmt.Sprintf("job %s started: %s", shortJob(er.Job), cmd)
	}
	return fmt.Sprintf("$ %s · exit %d · %.1fs", cmd, er.Exit, took.Seconds())
}

func shortJob(id string) string {
	id = strings.TrimPrefix(id, "job_")
	if len(id) > 8 {
		id = id[:8]
	}
	return id
}

func (h *handler) run(ctx context.Context, hdr attached.Header, p attached.ExecPayload) attached.Reply {
	rid := hxid.NewTimeSort().String()
	// The other chassis's request is DATA under _txc.attach.req. Every field
	// a rule reads is present, so a rule never meets a missing value.
	env := p.Env
	if env == nil {
		env = map[string]string{}
	}
	args := p.Args
	if args == nil {
		args = []string{}
	}
	req, _ := json.Marshal(map[string]any{
		"shell": p.Command != "", "command": p.Command, "args": args,
		"stdin": string(p.Stdin), "cwd": p.Cwd, "env": env,
		"timeout_ms": opTimeout(ctx, p), "detach": p.Detach,
	})
	payload := `{}`
	payload, _ = sjson.Set(payload, "_txc.src", "attach")
	payload, _ = sjson.Set(payload, "_txc.rid", rid)
	payload, _ = sjson.Set(payload, "_txc.attach.credential", h.cred.ID)
	payload, _ = sjson.Set(payload, "_txc.attach.id", hdr.ID)
	payload, _ = sjson.Set(payload, "_txc.attach.root", h.cred.Root)
	payload, _ = sjson.SetRaw(payload, "_txc.attach.req", string(req))
	payload, _ = sjson.Set(payload, "_ts", time.Now().UTC().Format(time.RFC3339))

	// The request's context is the run's: its deadline is the command's, and
	// a cancel from the chassis ends the command.
	runCtx := context.WithValue(ctx, config.CtxKeyRid, rid)
	resCh := make(chan event.Payload, 1)
	wait := time.NewTimer(busWait)
	defer wait.Stop()
	select {
	case h.c.pu.Bus <- event.PackageJSON(runCtx, payload, resCh, "attach"):
	case <-wait.C:
		// Nothing ran: the chassis may safely be told so.
		return attached.Reply{Error: &attached.WireError{Code: "unavailable", Message: "this machine is too busy to take the request"}}
	case <-ctx.Done():
		return fail("timeout", "the request ended before it could start")
	}
	var res event.Payload
	select {
	case res = <-resCh:
	case <-ctx.Done():
		select {
		case res = <-resCh:
		case <-time.After(endGrace):
			return fail("timeout", "the command did not end within its time")
		}
	}

	if e := gjson.Get(res.Raw, "workspace.error"); e.Exists() {
		code := e.Get("code").String()
		// The message as the stack saw it carries the error's own prefix;
		// the other chassis adds it again when it rebuilds the error.
		return fail(code, strings.TrimPrefix(e.Get("message").String(), "workspace: "+code+": "))
	}
	out := gjson.Get(res.Raw, "attach")
	if !out.IsObject() || (!out.Get("exit").Exists() && !out.Get("job").Exists()) {
		if ctx.Err() != nil {
			return fail("timeout", "the command did not end within its time")
		}
		// No rule ran the request: the stack's own answer, most often an
		// owner's policy declining it.
		return fail("not_allowed", "this machine's _attach stack ran nothing for the request")
	}
	er := attached.ExecReply{
		Exit:            int(out.Get("exit").Int()),
		Stdout:          out.Get("stdout").String(),
		Stderr:          out.Get("stderr").String(),
		StdoutTruncated: out.Get("stdout_truncated").Bool(),
		StderrTruncated: out.Get("stderr_truncated").Bool(),
		WallMS:          gjson.Get(res.Raw, "_txc.workspace.duration_ms").Int(),
		Job:             out.Get("job").String(),
	}
	if er.Job != "" && hdr.OPC != "" {
		// The job was started for an async op. Where its end must go is
		// written down BEFORE the chassis hears it started: a job's end is
		// reported only once this file exists.
		if err := h.c.writeReply(er.Job, pending{Credential: h.cred.ID, Request: hdr.ID, OPC: hdr.OPC, Token: hdr.Token}); err != nil {
			_ = h.c.jobs.Stop(er.Job)
			return fail("provider", "could not record where the job's end should go: "+err.Error())
		}
	}
	b, _ := json.Marshal(er)
	return attached.Reply{OK: true, Payload: b}
}

// opTimeout is the exec op's own timeout on this machine. A held command is
// given a little less than the request has left, so that it is the OP that
// runs out of time: the command is killed, the run ends in the ordinary way
// and says "timeout", all before the request's own deadline cuts the run off
// mid-air. A detached job's timeout is its whole life, and is passed as is.
func opTimeout(ctx context.Context, p attached.ExecPayload) int64 {
	if p.Detach {
		return p.TimeoutMS
	}
	left := p.TimeoutMS
	if d, ok := ctx.Deadline(); ok {
		if until := time.Until(d).Milliseconds(); left <= 0 || until < left {
			left = until
		}
	}
	margin := left / 5
	if margin > 1000 {
		margin = 1000
	}
	if left -= margin; left < 1 {
		left = 1
	}
	return left
}

// Stop asks a detached job to end.
func (h *handler) Stop(_ context.Context, job string) error {
	// Only a job started under this credential.
	if p, ok := h.c.readReply(job); ok && p.Credential != h.cred.ID {
		return &workspace.Error{Code: workspace.CodeNotFound, Message: "no such job"}
	}
	return h.c.jobs.Stop(job)
}

// pending says where a detached job's end goes: the continuation of the
// async op that started it. Mode 0600: the token is that op's capability.
type pending struct {
	Credential string `json:"credential"`
	Request    string `json:"request"`
	OPC        string `json:"opc"`
	Token      string `json:"token"`
}

func (c *Controller) writeReply(job string, p pending) error {
	dir, err := c.jobs.Dir(job)
	if err != nil {
		return err
	}
	raw, _ := json.Marshal(p)
	return writeFile(dir, replyFile, raw)
}

func (c *Controller) readReply(job string) (pending, bool) {
	dir, err := c.jobs.Dir(job)
	if err != nil {
		return pending{}, false
	}
	var p pending
	raw, err := os.ReadFile(filepath.Join(dir, replyFile))
	if err != nil || json.Unmarshal(raw, &p) != nil || p.OPC == "" {
		return pending{}, false
	}
	return p, true
}

// createTemp opens the file writeFile writes before it renames it into
// place. A variable so a test can hand it a file that cannot be written.
var createTemp = os.CreateTemp

// writeFile puts data at dir/name, whole or not at all: a write that fails
// leaves whatever was there.
func writeFile(dir, name string, data []byte) error {
	tmp, err := createTemp(dir, "."+name+".*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	err = tmp.Chmod(0o600)
	if err == nil {
		_, err = tmp.Write(data)
	}
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmpName, filepath.Join(dir, name))
	}
	if err != nil {
		_ = os.Remove(tmpName)
	}
	return err
}

// watchJobs reports ended jobs and removes old ones, for as long as the
// personality runs. It starts with a scan, which is the whole of what a
// restart has to do: every state a job can be in is on disk.
//
//	a complete not yet acknowledged       send it
//	a reply and an exit, no complete      write the complete, then send it
//	a reply, no exit, wrapper alive       wait
//	a reply, no exit, wrapper gone        send "unknown": the machine cannot
//	                                      tell whether the command finished
//	no reply                              nothing to report
func (c *Controller) watchJobs() {
	defer c.wg.Done()
	tick := time.NewTicker(jobPoll)
	defer tick.Stop()
	for {
		c.scanJobs()
		select {
		case <-tick.C:
		case <-c.ctx.Done():
			return
		}
	}
}

func (c *Controller) scanJobs() {
	c.scanMu.Lock()
	defer c.scanMu.Unlock()
	ids, err := c.jobs.List()
	if err != nil {
		return
	}
	c.feedProgress(ids)
	for _, id := range ids {
		dir, _ := c.jobs.Dir(id)
		if st, err := os.Stat(filepath.Join(dir, doneFile)); err == nil {
			if time.Since(st.ModTime()) > jobKeep {
				_ = c.jobs.Remove(id)
			}
			continue
		}
		p, ok := c.readReply(id)
		if !ok {
			// Nobody is waiting for this job's end. Keep it a day past its
			// end, for anyone who wants to read its output.
			if state, ex, _ := c.jobs.Status(id); state == detach.Ended && time.Since(ex.EndedAt) > jobKeep {
				_ = c.jobs.Remove(id)
			} else if state == detach.Lost {
				if st, err := os.Stat(dir); err == nil && time.Since(st.ModTime()) > jobKeep {
					_ = c.jobs.Remove(id)
				}
			}
			continue
		}
		complete, err := os.ReadFile(filepath.Join(dir, completeFile))
		if err != nil {
			if complete = c.resultOf(id); complete == nil {
				continue // still running
			}
			if err := writeFile(dir, completeFile, complete); err != nil {
				continue
			}
			c.say("%s", endLine(id, complete))
		}
		c.report(id, dir, p, complete)
	}
}

// resultOf builds an ended job's result in an exec's shape, or nil while
// the job is still running.
func (c *Controller) resultOf(id string) []byte {
	state, _, err := c.jobs.Status(id)
	if err != nil {
		return nil
	}
	var er attached.ExecReply
	switch state {
	case detach.Running:
		return nil
	case detach.Lost:
		er = attached.ExecReply{Exit: -1, Job: id, Error: &attached.WireError{Code: workspace.CodeUnknown,
			Message: "the machine restarted or the job's wrapper was killed before the command's end was recorded; it may or may not have finished"}}
	default:
		res, ex, err := c.jobs.Result(id, int64(c.pu.Conf.WorkspaceMaxOutputBytes))
		if err != nil {
			return nil
		}
		er = attached.ExecReply{Exit: res.Exit, Job: id, Stopped: ex.Stopped, WallMS: res.WallMS,
			Stdout: string(res.Stdout), StdoutTruncated: res.StdoutTruncated,
			Stderr: string(res.Stderr), StderrTruncated: res.StderrTruncated}
		if ex.TimedOut {
			er.Error = &attached.WireError{Code: "timeout", Message: "the command ran out of time"}
		}
	}
	b, _ := json.Marshal(er)
	return b
}

// endLine is the feed's line for a job's end.
func endLine(id string, complete []byte) string {
	var er attached.ExecReply
	_ = json.Unmarshal(complete, &er)
	how := fmt.Sprintf("exit %d", er.Exit)
	switch {
	case er.Error != nil && er.Error.Code == "timeout":
		how = "ran out of time"
	case er.Error != nil:
		how = er.Error.Code
	case er.Stopped:
		how = "stopped"
	}
	return fmt.Sprintf("job %s ended · %s", shortJob(id), how)
}

// feedProgress says each new line the jobs wrote to their progress files
// ($TXCO_JOB_PROGRESS), indented under them. A line not yet ended with a
// newline waits for the next scan. Called with scanMu held.
func (c *Controller) feedProgress(ids []string) {
	if c.progress == nil {
		c.progress = map[string]int64{}
	}
	listed := map[string]bool{}
	for _, id := range ids {
		listed[id] = true
		dir, err := c.jobs.Dir(id)
		if err != nil {
			continue
		}
		path := filepath.Join(dir, detach.ProgressFile)
		st, err := os.Stat(path)
		if err != nil {
			continue
		}
		off, seen := c.progress[id]
		if !seen && !c.scanned {
			off = st.Size()
		}
		if st.Size() < off {
			off = 0 // started again
		}
		if st.Size() == off {
			c.progress[id] = off
			continue
		}
		f, err := os.Open(path)
		if err != nil {
			continue
		}
		buf := make([]byte, min(st.Size()-off, progressMax))
		n, _ := f.ReadAt(buf, off)
		_ = f.Close()
		buf = buf[:n]
		end := strings.LastIndexByte(string(buf), '\n')
		if end < 0 {
			if int64(n) < progressMax {
				c.progress[id] = off
				continue
			}
			end = n - 1 // one line longer than a whole read: said, cut
		}
		for _, line := range strings.Split(string(buf[:end]), "\n") {
			if line = feed.Clean(line, lineMax); line != "" {
				c.say("  %s", line)
			}
		}
		c.progress[id] = off + int64(end) + 1
	}
	for id := range c.progress {
		if !listed[id] {
			delete(c.progress, id)
		}
	}
	c.scanned = true
}

// report sends a job's end up its credential's link. Acknowledged: the
// chassis has recorded it durably, and this machine's copy can go. Refused
// with a code: the chassis will never take it (the op is gone, the
// credential revoked), so it is dropped. Anything else: kept, and sent
// again at the next scan.
func (c *Controller) report(id, dir string, p pending, complete []byte) {
	c.mu.Lock()
	link := c.links[p.Credential]
	ending := c.ending
	c.mu.Unlock()
	if link == nil {
		return
	}
	limit := 30 * time.Second
	if ending {
		limit = endWait // stopping: a moment, not half a minute
	}
	ctx, cancel := context.WithTimeout(c.ctx, limit)
	defer cancel()
	err := link.Complete(ctx, attached.Header{OPC: p.OPC, Token: p.Token, Job: id, Payload: complete})
	var we *workspace.Error
	switch {
	case err == nil:
		c.finish(dir, "acknowledged")
		c.log(fmt.Sprintf("job reported job=%s bytes=%d", id, len(complete)))
	case errors.As(err, &we) && we.Code != "provider":
		c.finish(dir, "refused: "+we.Code)
		c.log(fmt.Sprintf("job report refused job=%s code=%s", id, we.Code))
	}
}

// finish marks a job as dealt with and forgets its continuation's token.
func (c *Controller) finish(dir, how string) {
	raw, _ := json.Marshal(map[string]string{"outcome": how, "at": time.Now().UTC().Format(time.RFC3339)})
	if writeFile(dir, doneFile, raw) == nil {
		_ = os.Remove(filepath.Join(dir, replyFile))
		_ = os.Remove(filepath.Join(dir, completeFile))
	}
}

// dropJobs ends a credential's detached jobs whose ends could no longer be
// received, and says why.
func (c *Controller) dropJobs(credential, why string) {
	c.scanMu.Lock()
	defer c.scanMu.Unlock()
	for _, id := range c.jobsOf(credential) {
		_ = c.jobs.Stop(id)
		if dir, err := c.jobs.Dir(id); err == nil {
			c.finish(dir, why)
		}
	}
}

// jobsOf is a credential's jobs whose ends are still owed.
func (c *Controller) jobsOf(credential string) []string {
	ids, _ := c.jobs.List()
	var out []string
	for _, id := range ids {
		if p, ok := c.readReply(id); ok && p.Credential == credential {
			out = append(out, id)
		}
	}
	return out
}

// endOwn ends the while-running shares this process made, while their links
// are still up: no new request is taken, their jobs are stopped and their
// ends sent (endWait at most), and each credential is removed. Nothing is
// left on disk to serve again.
func (c *Controller) endOwn() {
	c.mu.Lock()
	c.ending = true
	own := append([]home.Credential(nil), c.own...)
	c.mu.Unlock()
	if len(own) == 0 || c.jobs == nil {
		return
	}
	owed := func() int {
		n := 0
		for _, cred := range own {
			n += len(c.jobsOf(cred.ID))
		}
		return n
	}
	for _, cred := range own {
		for _, id := range c.jobsOf(cred.ID) {
			_ = c.jobs.Stop(id)
		}
	}
	for until := time.Now().Add(endWait); owed() > 0 && time.Now().Before(until); {
		c.scanJobs()
		select {
		case <-time.After(200 * time.Millisecond):
		case <-c.ctx.Done():
			until = time.Now()
		}
	}
	for _, cred := range own {
		c.dropJobs(cred.ID, "share ended")
		_ = c.home.Remove(cred.ID)
		c.say("detached: %s", describe(cred))
	}
}

// forget drops a share the chassis ended from those this process made.
func (c *Controller) forget(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for i, cred := range c.own {
		if cred.ID == id {
			c.own = append(c.own[:i], c.own[i+1:]...)
			return
		}
	}
}
