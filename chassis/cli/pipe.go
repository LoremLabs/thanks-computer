package cli

// `txco pipe [<dir>]` — a workspace's _room stack as a program, one line in
// and one line out. It boots a chassis of its own, with only the admin head
// (where the room inlet is) on a free port, loads the workspace's _room
// stack and no other, and then does what `thanks` does from a pipe
// (roomPipe): each line of stdin is a room message, an `@src == "room"`
// event for `_room`, and each reply is a line of stdout. When stdin ends, so
// does the chassis. Started on a workspace whose _room it has already
// loaded, it is answering in a fifth of a second.
//
// It is for a program that talks in lines and wants rules to answer it — a
// chat bot (`pause bot -- txco pipe ./mybot`), a filter in a shell pipeline —
// with no `txco dev` in another terminal, no profile, and no hosted tenant.
// The same stack runs unchanged on a tenant: `txco push` it there, and use
// `thanks` in place of `txco pipe`. Both send a program's lines to the room
// "pipe" (pipeRoom) unless --room names another.
//
// stdout carries replies and nothing else. What the chassis says goes to
// <dir>/.txco/pipe/chassis.log; its state (KV, notebooks) is kept in
// <dir>/.txco/pipe/ between runs, or, with --keep-data=false, in a scratch
// directory removed at the end.

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/spf13/pflag"

	"github.com/loremlabs/thanks-computer/chassis/cli/auth"
	"github.com/loremlabs/thanks-computer/chassis/cli/banner"
	"github.com/loremlabs/thanks-computer/chassis/cli/client"
	devpkg "github.com/loremlabs/thanks-computer/chassis/cli/dev"
	"github.com/loremlabs/thanks-computer/chassis/webabi"
)

func runPipe(args []string, stdout, stderr io.Writer) int {
	fs := pflag.NewFlagSet("pipe", pflag.ContinueOnError)
	fs.SetOutput(stderr)
	room := fs.String("room", pipeRoom, "the room each line is a message to: @room.name in the rules")
	keep := fs.Bool("keep-data", true, "keep the chassis's state in <dir>/.txco/pipe/ between runs; false: a scratch directory, removed at the end")
	fs.Usage = func() {
		banner.PrintLogo(stderr)
		fmt.Fprint(stderr, `
Usage: txco pipe [<dir>] [flags]

A workspace's _room stack as a program: each line of stdin is a message to
a room — an @src == "room" event for OPS/_room/ — and each reply, the .text
a rule emits, is a line of stdout. A message nothing answers writes
nothing. It boots a chassis of its own, its admin head alone on a free
port, with the _room stack and no other, and stops it when stdin ends.

  echo hello | txco pipe examples/room-hello
  pause bot -- txco pipe ./mybot         # rules answer a chat bot

stdout carries only replies; the chassis's log is <dir>/.txco/pipe/chassis.log.
Lines go to the room "pipe" unless --room names another. The same stack
runs on a tenant with `+"`thanks`"+` reading the pipe in place of txco pipe.

Flags:
`)
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		if err == pflag.ErrHelp {
			return 0
		}
		return 2
	}
	if fs.NArg() > 1 {
		fs.Usage()
		return 2
	}
	dir, err := resolveDir(fs.Arg(0))
	if err != nil {
		fmt.Fprintf(stderr, "pipe: %v\n", err)
		return 1
	}
	all, err := readWorkspace(dir)
	if err != nil {
		fmt.Fprintf(stderr, "pipe: %v\n", err)
		return 1
	}
	ws := onlyStack(all, pipeStack)
	if len(ws.Ops) == 0 {
		fmt.Fprintf(stderr, "pipe: %s has no OPS/%s/: nothing answers a room message\n", dir, pipeStack)
		return 1
	}

	state := filepath.Join(dir, ".txco", "pipe")
	if *keep {
		if err := os.MkdirAll(state, 0o755); err != nil {
			fmt.Fprintf(stderr, "pipe: %v\n", err)
			return 1
		}
	} else {
		if state, err = os.MkdirTemp("", "txco-pipe-"); err != nil {
			fmt.Fprintf(stderr, "pipe: %v\n", err)
			return 1
		}
		defer os.RemoveAll(state)
	}
	logPath := filepath.Join(state, "chassis.log")
	logf, err := os.Create(logPath)
	if err != nil {
		fmt.Fprintf(stderr, "pipe: %v\n", err)
		return 1
	}
	defer logf.Close()

	// The chassis is this process's alone, on loopback: its admin API is
	// open, as txco demo's is, whatever the shell exports from other work.
	_ = os.Setenv("TXCO_AUTH_MODE", "both")
	_ = os.Setenv("TXCO_ADMIN_USER", "")
	_ = os.Setenv("TXCO_ADMIN_PASS", "")
	adminAddr, err := freeAddr()
	webAddr := ""
	if err == nil {
		webAddr, err = freeAddr()
	}
	code := 0
	if err == nil {
		code, err = pipeChassis(dir, state, adminAddr, webAddr, ws, logf, func(adminURL string) int {
			c := client.New(client.Target{Addr: adminURL, Tenant: auth.DefaultTenantSlug})
			return roomPipe(c, *room, os.Stdin, stdout, stderr)
		}, logPath)
	}
	if err != nil {
		fmt.Fprintf(stderr, "pipe: %v (the chassis's log: %s)\n", err, logPath)
		return 1
	}
	return code
}

// pipeStack is the stack txco pipe loads: the one room messages go to.
// The workspace's other stacks stay out of its chassis.
const pipeStack = "_room"

// onlyStack is ws with stack alone.
func onlyStack(ws *localWorkspace, stack string) *localWorkspace {
	out := &localWorkspace{Dir: ws.Dir, Diags: ws.Diags, Bindings: map[string]stackBinding{}, ABI: map[string]*webabi.Dir{}, Broken: map[string]error{}}
	for _, op := range ws.Ops {
		if op.Stack == stack {
			out.Ops = append(out.Ops, op)
		}
	}
	if b, ok := ws.Bindings[stack]; ok {
		out.Bindings[stack] = b
	}
	if d, ok := ws.ABI[stack]; ok {
		out.ABI[stack] = d
	}
	if err, ok := ws.Broken[stack]; ok {
		out.Broken[stack] = err
	}
	return out
}

// The chassis's reload after an activation: it begins a second after the
// activation at the earliest (dbcache's reload quiet), and is logged when
// done. txco pipe waits for that line in the chassis's log, or for
// reloadWaitMax if the line never comes.
const (
	reloadQuiet   = time.Second
	reloadWaitMax = 3 * time.Second
	reloadDone    = "reload cachedb complete"
)

// reloads is how many reloads the chassis has logged so far.
func reloads(logPath string) int {
	b, _ := os.ReadFile(logPath)
	return bytes.Count(b, []byte(reloadDone))
}

// waitReload waits for a reload past the before-th, begun after now.
func waitReload(ctx context.Context, logPath string, before int) {
	start := time.Now()
	t := time.NewTicker(50 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-t.C:
			waited := now.Sub(start)
			if waited >= reloadWaitMax || (waited >= reloadQuiet && reloads(logPath) > before) {
				return
			}
		}
	}
}

// pipeChassis boots the chassis, applies ws, runs run against it, and stops
// it: when run returns, with run's exit status, or on SIGINT or SIGTERM.
// What the chassis says goes to log.
func pipeChassis(dir, state, adminAddr, webAddr string, ws *localWorkspace, log io.Writer, run func(adminURL string) int, logPath string) (int, error) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var started []*devpkg.Process
	var once sync.Once
	teardown := func() {
		once.Do(func() {
			for i := len(started) - 1; i >= 0; i-- {
				started[i].Stop(5 * time.Second)
			}
		})
	}
	defer teardown()
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(sig)
	go func() {
		select {
		case <-sig:
			// stdin may be mid-read; nothing else will end it.
			teardown()
			os.Exit(130)
		case <-ctx.Done():
		}
	}()

	var proc *devpkg.Process
	adminURL, _, err := startChassis(ctx, chassisOpts{
		Workspace: dir, StateDir: state, AdminAddr: adminAddr, WebAddr: webAddr,
		// The room inlet is the admin head's; nothing else need listen.
		Personalities: []string{"admin"},
		HealthEvery:   50 * time.Millisecond,
		Stdout:        log, Stderr: log, Started: &started, Out: &proc,
	})
	if err != nil {
		return 0, err
	}
	resolved := resolveFullTarget(dir, "")
	resolved.Chassis, resolved.ChassisExplicit = adminURL, true
	resolved.User, resolved.Pass = "", ""
	activated, err := applyStacks(ctx, ws, resolved, false, false, log, log)
	if err != nil {
		return 0, fmt.Errorf("applying %s: %w", dir, err)
	}
	if activated > 0 {
		// The chassis serves a version it has just activated only once
		// its in-memory copy of the runtime reloads, which it does after a
		// second's quiet (dbcache.ReloadDebounced, from the activate
		// handler in server/admin/stacks.go); a message sent before then
		// runs the stack as it was, and nothing answers. Lines wait in
		// stdin meanwhile.
		waitReload(ctx, logPath, reloads(logPath))
	}
	return run(adminURL), nil
}
