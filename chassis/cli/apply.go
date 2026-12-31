package cli

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/spf13/pflag"
	"golang.org/x/term"

	"github.com/loremlabs/thanks-computer/chassis/cli/banner"
	"github.com/loremlabs/thanks-computer/chassis/cli/bundle"
	"github.com/loremlabs/thanks-computer/chassis/cli/client"
	computeapi "github.com/loremlabs/thanks-computer/chassis/cli/op"
	"github.com/loremlabs/thanks-computer/chassis/cli/oprefs"
	"github.com/loremlabs/thanks-computer/chassis/cli/state"
	"github.com/loremlabs/thanks-computer/chassis/storeseed"
	"github.com/loremlabs/thanks-computer/chassis/txcl"
)

// applyOpts carries the resolved flag values the deploy pipeline needs. It's
// shared by `apply` (whole workspace) and `push` (one stack) so both deploy
// through the identical path — see applyOps.
type applyOpts struct {
	*targetFlags
	dryRun, noValidate, jsonOut bool
	timeout                     time.Duration
	// retries is the number of extra attempts (beyond the first) for each
	// transient per-stack step — gateway 502/504s and `database is locked`
	// 500s under load. 0 disables retry. See retryStep / applyOps.
	retries int
	// skip holds --skip substrings: a stack whose full name contains any of
	// them is left untouched (not drafted/uploaded/activated). Repeatable.
	skip []string
	// changed makes the run trust the digest recorded after the last successful
	// apply from this workspace (.txco/<stack>.state.json) and skip unchanged
	// stacks with ZERO server round-trips (not even the bulk list) — the fastest,
	// offline-friendly mode. It reflects "changed since I last applied from here",
	// not the server's live version, so it can miss out-of-band drift.
	changed bool
	// staticOnly deploys a bound Web ABI build's static half when it has a
	// server entry, which a chassis with no web runner can't run.
	staticOnly bool
	// force re-versions EVERY stack even when unchanged, bypassing all skip
	// short-circuits (the default bulk-list skip, the per-stack GetStack no-op,
	// and --changed). Use to force a redeploy / fleet reload.
	force bool
	// noSource leaves compute sources out: no COMPUTES/ rows and no bundle
	// uploads, so the admin can't show what a compute:// op does. The new
	// version drops any source rows the previous one carried.
	noSource bool
	// sync runs the pipeline up to each stack's build and stops there: the
	// content check records the workspace's baseline, and nothing is
	// uploaded, drafted or activated (`txco sync`). adopt also records the
	// active version for a stack the check finds no baseline for.
	sync, adopt bool
}

// spin animates a braille spinner on a TTY while fn runs, then clears the line.
// On a non-terminal writer (pipe, CI, log) it just runs fn — no control bytes.
func spin(w io.Writer, msg string, fn func() error) error {
	f, ok := w.(*os.File)
	if !ok || !term.IsTerminal(int(f.Fd())) {
		return fn()
	}
	stop := make(chan struct{})
	go func() {
		frames := []rune("⠋⠙⠹⠸⠼⠴⠦⠧⠇⠏")
		tk := time.NewTicker(90 * time.Millisecond)
		defer tk.Stop()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			case <-tk.C:
				fmt.Fprintf(w, "\r\x1b[2K%c %s", frames[i%len(frames)], msg)
			}
		}
	}()
	err := fn()
	close(stop)
	fmt.Fprint(w, "\r\x1b[2K")
	return err
}

// scanProgress paints a throttled "checking N/total" spinner while apply's
// incremental fast-skip loop runs. That loop emits nothing per stack on an
// all-unchanged run — every stack short-circuits with a bare `continue` — so a
// large tree looked hung between the target
// prompt and the final recap. Non-TTY writers (pipe/CI/--json to a file) get
// nothing, matching spin's discipline.
type scanProgress struct {
	w         io.Writer
	tty       bool
	total     int
	done      int
	frame     int
	lastPaint time.Time
}

func newScanProgress(w io.Writer, total int) *scanProgress {
	f, ok := w.(*os.File)
	return &scanProgress{w: w, tty: ok && term.IsTerminal(int(f.Fd())), total: total}
}

// tick advances the counter (call once per stack) and repaints at most every
// ~90ms so the braille frame animates without flooding the terminal.
func (s *scanProgress) tick() {
	if s == nil || !s.tty {
		return
	}
	s.done++
	now := time.Now()
	if now.Sub(s.lastPaint) < 90*time.Millisecond {
		return
	}
	s.lastPaint = now
	frames := []rune("⠋⠙⠹⠸⠼⠴⠦⠧⠇⠏")
	fmt.Fprintf(s.w, "\r\x1b[2K%c checking %d/%d stacks…", frames[s.frame%len(frames)], s.done, s.total)
	s.frame++
}

// clear erases the progress line — call before any real per-stack output and
// once the loop ends so the counter never bleeds into a deploy line or recap.
func (s *scanProgress) clear() {
	if s == nil || !s.tty {
		return
	}
	fmt.Fprint(s.w, "\r\x1b[2K")
}

// retryBackoffBase is the initial inter-attempt delay in retryStep (it doubles
// each retry, capped at 8s). A package var only so tests can shrink it; not
// user-facing.
var retryBackoffBase = time.Second

// retryStep runs fn, retrying transient failures (gateway 5xx, `database is
// locked`, network blips — see client.IsRetryable) up to `retries` extra times
// with exponential backoff (1s, 2s, 4s, capped at 8s). `verify`, when non-nil,
// is consulted BEFORE every attempt: if it reports the work already landed
// server-side, retryStep returns nil without (re-)running fn. That is what
// turns a false 502 — the edge timing out in front of an activate that actually
// committed — into a success, and it avoids re-running an expensive activate
// that already took effect. Retry/why lines go to stderr; ctx cancellation is
// honoured between attempts. Fatal (non-retryable) errors return immediately.
func retryStep(ctx context.Context, stderr io.Writer, label string, retries int, verify func() bool, fn func() error) error {
	backoff := retryBackoffBase
	var err error
	for attempt := 0; attempt <= retries; attempt++ {
		if verify != nil && verify() {
			if attempt > 0 {
				fmt.Fprintf(stderr, "  %s: already applied (verified server-side) — continuing\n", label)
			}
			return nil
		}
		if err = fn(); err == nil {
			return nil
		}
		if !client.IsRetryable(err) || attempt == retries {
			break
		}
		fmt.Fprintf(stderr, "  %s: %v\n  ↻ retrying in %s (%d/%d)\n",
			label, err, backoff.Round(time.Second), attempt+1, retries)
		select {
		case <-time.After(backoff):
		case <-ctx.Done():
			return ctx.Err()
		}
		if backoff < 8*time.Second {
			backoff *= 2
		}
	}
	// Final check: the last attempt may have 502'd at the edge while landing
	// server-side. Don't report a failure the server actually accepted.
	if verify != nil && verify() {
		fmt.Fprintf(stderr, "  %s: applied despite error (verified server-side)\n", label)
		return nil
	}
	return err
}

// deployResult is the per-stack JSON form of a deploy, shared by the --json
// paths of `apply`, `push`, and `draft`. PriorVersion is present only when a
// prior active version was replaced; Activated is false for a `draft` held
// back from activation.
type deployResult struct {
	Stack        string `json:"stack"`
	Version      int64  `json:"version"`
	PriorVersion *int64 `json:"prior_version,omitempty"`
	Files        int    `json:"files"`
	Activated    bool   `json:"activated"`
	// Unchanged is true when the push was a no-op: the local content matched
	// the active version's manifest hash, so no new version was minted.
	Unchanged bool `json:"unchanged,omitempty"`
	// URL is the stack's own address, when the chassis mints one. The same
	// line a person sees under the ✓.
	URL string `json:"url,omitempty"`
	// Refused is true when the stack was not deployed because the chassis's
	// active version is not the one this deploy started from; Reason says
	// which check said so. Failed is any other stack that did not deploy.
	// Both mean a non-zero exit. A caller that retries (CI) needs to tell
	// them apart: a refusal asks "am I still the newest?", a failure does not.
	Refused bool   `json:"refused,omitempty"`
	Failed  bool   `json:"failed,omitempty"`
	Reason  string `json:"reason,omitempty"`
}

// Reasons a deploy is refused (deployResult.Reason).
const (
	// refusedNotFastForward: the workspace's own check, before anything was
	// sent — the chassis moved since this tree last synced.
	refusedNotFastForward = "not_fast_forward"
	// refusedStackMoved: the chassis's check at activation (409 stack_moved) —
	// another deploy landed while this one ran. The draft is left behind.
	refusedStackMoved = "stack_moved"
)

// runApply walks <dir>/OPS/, validates each resonator's txcl client-side, and
// POSTs the bundle to the chassis admin endpoint of the selected target.
//
//	txco apply [--target NAME] [--addr URL] [...] [<dir>]
//
// When the workspace's txco.yaml declares targets and operations, the
// selected target's operations map is used to resolve `"op://NAME"`
// references in each resonator's txcl. When the target's `mock` policy is
// "deny", `mock_res` is stripped from the bundle before pushing
// (`mock_req` is preserved — it's documentation, not executable).
func runApply(args []string, stdout, stderr io.Writer) int {
	fs := pflag.NewFlagSet("apply", pflag.ContinueOnError)
	fs.SetOutput(stderr)
	opts := applyOpts{targetFlags: bindTargetFlags(fs)}
	fs.BoolVar(&opts.dryRun, "dry-run", false, "validate the bundle locally; do not POST")
	fs.BoolVar(&opts.noValidate, "no-validate", false, "skip server-side validation before activate (push+activate even if the chassis flags errors)")
	fs.BoolVar(&opts.jsonOut, "json", false, "emit machine-readable JSON (array of per-stack deploy results)")
	fs.DurationVar(&opts.timeout, "timeout", 5*time.Minute, "per-request timeout for chassis calls; raise for large FILE uploads (e.g. 10m)")
	fs.IntVar(&opts.retries, "retries", 10, "retry each transient per-stack failure this many times with backoff before recording it and moving on; a failed run is resumable (re-run skips applied stacks)")
	fs.StringArrayVar(&opts.skip, "skip", nil, "skip any stack whose name contains this substring (repeatable); e.g. --skip publications")
	fs.BoolVar(&opts.changed, "changed", false, "zero-network fast mode: trust the local .txco/<stack>.state.json digest and skip stacks unchanged since the last apply from this workspace (no bulk list, no per-stack probe). Reflects local record, not server drift; a stack never applied here counts as changed.")
	fs.BoolVar(&opts.force, "force", false, "re-version every stack even if unchanged (bypass all skip short-circuits); forces a redeploy / fleet reload")
	fs.BoolVar(&opts.noSource, "no-source", false, "don't store compute sources (each op://NAME .js/.ts) for the admin to show; the new version carries none")
	fs.BoolVar(&opts.staticOnly, "static-only", false, "deploy a bound Web ABI build's static half even though it has a server entry (no chassis runs server/ yet)")
	verbose := fs.Bool("verbose", false, "trace every HTTP request/response (method, URL, status, error body) to stderr. Equivalent to TXCO_VERBOSE=1, which works for ANY txco command.")
	fs.Usage = func() {
		banner.PrintLogo(stderr)
		fmt.Fprint(stderr, `
Usage: txco apply [flags] [<dir>] [<target>]

Walk <dir>/OPS/ for *.txcl operation files, resolve any "op://NAME" references
using the selected target's operations map, validate each, and push the bundle to
that target's chassis admin endpoint. Deploys (creates + activates a version for)
every stack in the tree — use `+"`txco push <stack>`"+` for one stack.

Deploys CODE only — operations and FILES/. A stack's VECTORS/+KV/ store-seed
packs are carried forward untouched; deploy them with `+"`txco data apply`"+` (data
is opt-in, so a checkout without the data packs still deploys fine).

Incremental by default: a single bulk stack list lets apply skip stacks whose
code already matches the server, so an iterative redeploy only touches what
changed — no per-stack probe. `+"`--force`"+` re-versions every stack anyway;
`+"`--changed`"+` goes fully offline (trusts the local .txco record, zero network).

<dir> defaults to "."; a bare <target> (e.g. "staging", or a profile name)
selects the chassis. A path-like arg or an existing directory is the <dir>.

Flags:
`)
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *verbose {
		_ = os.Setenv("TXCO_VERBOSE", "1")
	}

	// Positionals are a workspace dir and/or a target name: a path-like or
	// existing-directory arg is the dir; a bare non-directory token is the
	// target (so `txco apply staging` works). An explicit --target wins.
	dirArg, targetArg := splitDirTarget(fs.Args())
	if targetArg != "" && opts.Target == "" {
		opts.Target = targetArg
	}
	// workspaceDir resolves <dir> (or cwd) then walks up to the OPS/ root so
	// `txco apply` works from anywhere in the tree.
	dir, err := workspaceDir(dirArg)
	if err != nil {
		fmt.Fprintf(stderr, "apply: resolve dir: %v\n", err)
		return 1
	}

	ws, err := readWorkspace(dir)
	if err != nil {
		fmt.Fprintf(stderr, "apply: %v\n", err)
		return 1
	}
	if len(ws.StackNames()) == 0 {
		fmt.Fprintf(stderr, "apply: no resonators found — expected an OPS/ tree, or txco.yaml stacks: bindings, at or above %s.\n"+
			"  Run `txco apply` from your workspace root (the dir containing OPS/), or pass it: `txco apply <dir>`.\n", dir)
		return 1
	}
	return applyOps("apply", ws, opts, "", stdout, stderr)
}

// runPush deploys a SINGLE named stack — the inverse of `txco pull <stack>`.
// It runs the exact same pipeline as `apply` (resolve op:// refs, build
// colocated computes, validate, activate) but scoped to one stack, so
// `txco push api` deploys byte-identically to what `txco apply` would do for
// the api stack. `txco draft <stack>` stages without activating.
//
//	txco push <stack> [<dir>] [<target>]
func runPush(args []string, stdout, stderr io.Writer) int {
	fs := pflag.NewFlagSet("push", pflag.ContinueOnError)
	fs.SetOutput(stderr)
	opts := applyOpts{targetFlags: bindTargetFlags(fs)}
	fs.BoolVar(&opts.dryRun, "dry-run", false, "validate locally; do not push")
	fs.BoolVar(&opts.noValidate, "no-validate", false, "skip server-side validation before activate")
	fs.BoolVar(&opts.jsonOut, "json", false, "emit machine-readable JSON (the deploy result object)")
	fs.DurationVar(&opts.timeout, "timeout", 5*time.Minute, "per-request timeout for chassis calls; raise for large FILE uploads (e.g. 10m)")
	fs.IntVar(&opts.retries, "retries", 3, "retry a transient failure (gateway 5xx, `database is locked`) this many times with backoff before giving up")
	fs.BoolVar(&opts.noSource, "no-source", false, "don't store compute sources (each op://NAME .js/.ts) for the admin to show; the new version carries none")
	fs.BoolVar(&opts.staticOnly, "static-only", false, "deploy a bound Web ABI build's static half even though it has a server entry (no chassis runs server/ yet)")
	fs.BoolVar(&opts.force, "force", false, "deploy even if the chassis moved since this workspace last synced (overwrites their change), or if nothing changed")
	verbose := fs.Bool("verbose", false, "trace every HTTP request/response to stderr (TXCO_VERBOSE=1)")
	fs.Usage = func() {
		banner.PrintLogo(stderr)
		fmt.Fprint(stderr, `
Usage: txco push <stack> [<dir>] [<target>]

Deploy a single stack — the inverse of `+"`txco pull <stack>`"+`. Builds
OPS/<stack>/ (resolving op:// refs + colocated computes), validates, and
activates it on the target chassis in one step.

Use `+"`txco apply`"+` to deploy the whole workspace, or `+"`txco draft <stack>`"+`
to stage a version for review without activating.

Flags:
`)
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *verbose {
		_ = os.Setenv("TXCO_VERBOSE", "1")
	}
	if fs.NArg() < 1 {
		fmt.Fprint(stderr, "push: missing <stack> argument\n\nUsage: txco push <stack> [<dir>] [<target>]\n")
		return 2
	}
	stack := fs.Arg(0)

	// After the required <stack>, remaining positionals are a workspace dir
	// and/or a target name (`txco push api staging`). An explicit --target wins.
	dirArg, targetArg := splitDirTarget(fs.Args()[1:])
	if targetArg != "" && opts.Target == "" {
		opts.Target = targetArg
	}
	dir, err := workspaceDir(dirArg)
	if err != nil {
		fmt.Fprintf(stderr, "push: resolve dir: %v\n", err)
		return 1
	}

	ws, err := readWorkspace(dir)
	if err != nil {
		fmt.Fprintf(stderr, "push: %v\n", err)
		return 1
	}
	if len(ws.StackNames()) == 0 {
		fmt.Fprintf(stderr, "push: no resonators found — expected an OPS/ tree, or txco.yaml stacks: bindings, at or above %s.\n", dir)
		return 1
	}
	return applyOps("push", ws, opts, stack, stdout, stderr)
}

// applyOps is the shared deploy pipeline behind `apply` and `push`. cmd names
// the calling verb (for error prefixes). When onlyStack is non-empty, ops are
// filtered to that one stack first (the `push` path); "" deploys all stacks
// (the `apply` path). The flow: resolve op:// refs (+ build colocated
// computes), client-side parse, loop-lint, apply the target's mock policy,
// then per stack create a draft, upload, validate, and activate. A stack
// bound to a Web ABI build in txco.yaml deploys with the build laid over it.
func applyOps(cmd string, ws *localWorkspace, opts applyOpts, onlyStack string, stdout, stderr io.Writer) int {
	dir, ops := ws.Dir, ws.Ops
	// Every stack in the tree, before `push` or --skip narrows the set: a
	// nested stack's directory is never part of the stack around it.
	allStacks := stackNames(ops)
	for n := range ws.Bindings {
		allStacks[n] = true
	}
	// The stacks this run deploys: every stack, or just onlyStack, minus --skip.
	selected := map[string]bool{}
	for _, n := range ws.StackNames() {
		if onlyStack == "" || n == onlyStack {
			selected[n] = true
		}
	}
	if onlyStack != "" && !selected[onlyStack] {
		fmt.Fprintf(stderr, "%s: stack %q not found under %s/OPS/ or in txco.yaml stacks:", cmd, onlyStack, dir)
		if avail := ws.StackNames(); len(avail) > 0 {
			fmt.Fprintf(stderr, " (available: %s)", strings.Join(avail, ", "))
		}
		fmt.Fprintln(stderr)
		return 1
	}

	// --skip: drop every stack whose name contains a given substring BEFORE any
	// work touches it — so skipped stacks aren't parsed, linted, op-ref-resolved,
	// compute-built, listed in --dry-run, or deployed. Substring match, so
	// `--skip publications` drops the whole publications/ tree.
	if len(opts.skip) > 0 {
		var skipped []string
		for n := range selected {
			if skipMatch(n, opts.skip) != "" {
				skipped = append(skipped, n)
				delete(selected, n)
			}
		}
		if n := len(skipped); n > 0 {
			if n <= 10 {
				sort.Strings(skipped)
				fmt.Fprintf(stderr, "%s: skipping %d stack%s (--skip %s): %s\n",
					cmd, n, pluralS(n), strings.Join(opts.skip, ","), strings.Join(skipped, ", "))
			} else {
				fmt.Fprintf(stderr, "%s: skipping %d stacks matching --skip %s\n",
					cmd, n, strings.Join(opts.skip, ","))
			}
		}
		if len(selected) == 0 {
			fmt.Fprintf(stderr, "%s: nothing to deploy — every stack matched --skip.\n", cmd)
			return 0
		}
	}
	filtered := make([]bundle.Op, 0, len(ops))
	for _, op := range ops {
		if selected[op.Stack] {
			filtered = append(filtered, op)
		}
	}
	ops = filtered

	// The OPS/ walk's findings, judged after selection: a no-step leaf
	// (silently undeployed) or a flatten collision (would fail server-side at
	// activate) is fatal in a stack this run deploys. A leaf with no
	// derivable stack is fatal for a whole-tree apply; anything else warns.
	fatal := false
	for _, d := range ws.Diags {
		fmt.Fprintf(stderr, "%s: %s\n", cmd, d.Msg)
		if selected[d.Stack] || (d.Stack == "" && cmd == "apply") {
			fatal = true
		}
	}
	// A bound stack whose build can't be installed is fatal when this run
	// deploys it: deploying it without its web half would break it.
	for _, n := range sortedMapKeys(ws.Broken) {
		if selected[n] {
			fmt.Fprintf(stderr, "%s: %s: %v\n", cmd, n, ws.Broken[n])
			fatal = true
		} else if onlyStack == "" {
			fmt.Fprintf(stderr, "%s: %s (skipped): %v\n", cmd, n, ws.Broken[n])
		}
	}
	// No chassis runs a Web ABI build's server/ yet.
	for _, n := range sortedMapKeys(ws.ABI) {
		if !selected[n] || !ws.ABI[n].HasServer {
			continue
		}
		if opts.staticOnly {
			fmt.Fprintf(stderr, "%s: %s: deploying the static half only (--static-only); its server entry %s is not deployed\n",
				cmd, n, ws.ABI[n].Manifest.Server.Entry)
		} else {
			fmt.Fprintf(stderr, "%s: %s: this build has a server entry (%s); this chassis has no web runner — pass --static-only to deploy its static half\n",
				cmd, n, ws.ABI[n].Manifest.Server.Entry)
			fatal = true
		}
	}
	for _, w := range abiWarnings(ws, selected) {
		fmt.Fprintf(stderr, "%s: %s\n", cmd, w)
	}
	if fatal {
		return 1
	}

	// Resolve the selected target so we know which operations map to use
	// and whether mock_res should be stripped.
	resolved := resolveFullTarget(dir, opts.Target)
	urlMap := buildOpRefMap(resolved)

	// Substitute op://NAME per resonator: a colocated <resonatordir>/NAME.js compute wins
	// (built + uploaded), else the txco.yaml operations URL. Computes build
	// into .txco/compute and are uploaded after the client is constructed
	// (skipped on --dry-run).
	subOps, builtComputes, cerr := resolveOpRefsColocated(ops, urlMap, dir, stderr)
	if cerr != nil {
		fmt.Fprintf(stderr, "%s: %v\n", cmd, cerr)
		return 1
	}
	ops = subOps
	if len(builtComputes) > 0 {
		_, _ = ensureGitignored(dir, ".txco/")
	}

	// Client-side parse — fail fast before contacting the server.
	for _, op := range ops {
		if _, err := txcl.Resonator(op.Txcl); err != nil {
			fmt.Fprintf(stderr, "%s: parse error at %s (%s/%d/%s): %v\n",
				cmd, op.SourcePath, op.Stack, op.Scope, op.Name, err)
			return 1
		}
	}

	// Outlet check — every EXEC "outlet://..." against its stack's OUTLETS/
	// declarations. Errors, not warnings: an undeclared outlet, exec on a
	// read outlet, a non-literal or multi-statement sql, or the wrong verb
	// is knowable from source and would fail activation anyway (the server
	// runs the same check). See chassis/outlet.CheckOp.
	if oerrs := checkOutletOps(ops, dir); len(oerrs) > 0 {
		for _, m := range oerrs {
			fmt.Fprintf(stderr, "%s: outlet error at %s\n", cmd, m)
		}
		return 1
	}
	// Sandbox check — every SANDBOXES/ declaration of every stack parses.
	// Errors too: a broken declaration fails activation.
	if serrs := checkSandboxDecls(ops, dir); len(serrs) > 0 {
		for _, m := range serrs {
			fmt.Fprintf(stderr, "%s: sandbox error at %s\n", cmd, m)
		}
		return 1
	}
	// Capability check — every CAPS/ declaration of every stack parses and
	// its entry names a scope of the stack. Errors too.
	if cerrs := checkCapDecls(ops, dir); len(cerrs) > 0 {
		for _, m := range cerrs {
			fmt.Fprintf(stderr, "%s: capability error at %s\n", cmd, m)
		}
		return 1
	}
	// Call-entry check — every CALLS/ declaration of every stack parses and
	// its entry names a scope of the stack. Errors too.
	if cerrs := checkCallDecls(ops, dir); len(cerrs) > 0 {
		for _, m := range cerrs {
			fmt.Fprintf(stderr, "%s: call entry error at %s\n", cmd, m)
		}
		return 1
	}
	// Provider and connection check — every PROVIDERS/ and CONNECTIONS/
	// declaration of every stack parses, and a connection's origins are
	// among its provider's api destinations when both are in this tree.
	if cerrs := checkConnectionDecls(ops, dir); len(cerrs) > 0 {
		for _, m := range cerrs {
			fmt.Fprintf(stderr, "%s: connection error at %s\n", cmd, m)
		}
		return 1
	}

	// Apply-time lint for unconditional loop shapes (self-loops and
	// 2-stack ping-pongs). Warnings only — design-time complement to the
	// runtime budget guards in chassis/processor/budget.go. See
	// chassis/cli/loop_lint.go for the detection logic.
	for _, w := range lintStackLoops(ops) {
		fmt.Fprintf(stderr, "%s: %s\n", cmd, w)
	}

	// Apply-time lint for cross-stack `@goto` literals, which move the stage
	// without re-pinning `_txc.stack` — so stack-scoped defaults (kv namespace,
	// read-file and dataset roots) keep resolving against the ORIGIN stack.
	// Warnings only, same as above.
	for _, w := range lintCrossStackGoto(ops) {
		fmt.Fprintf(stderr, "%s: %s\n", cmd, w)
	}

	// Apply-time lint for `call://` targets: a callee outside this apply,
	// and a callee in it with a rule the call engine refuses. Warnings only.
	for _, w := range lintCalls(ops) {
		fmt.Fprintf(stderr, "%s: %s\n", cmd, w)
	}
	for _, w := range lintCallEntries(ops, dir) {
		fmt.Fprintf(stderr, "%s: %s\n", cmd, w)
	}

	// Apply-time lint for LOOP clauses: the shapes the chassis would
	// drop at dispatch or that never iterate. Warnings only, same as
	// above (the parser already refused the shapes that are errors).
	for _, w := range lintLoopClause(ops) {
		fmt.Fprintf(stderr, "%s: %s\n", cmd, w)
	}
	// A WHEN comparison that holds when its path is missing (`== false`,
	// `== 0`): the same kind of warning (when_lint.go).
	for _, w := range lintWhenZeroEquality(ops) {
		fmt.Fprintf(stderr, "%s: %s\n", cmd, w)
	}

	// Mock policy: when the target denies mocks, drop mock_res only.
	// mock_req is documentation/test-fixture metadata, never consulted by
	// the chassis runtime, so it's harmless to preserve.
	if resolved.Mock == "deny" {
		for i := range ops {
			ops[i].MockRes = ""
		}
	}

	if opts.dryRun {
		if opts.jsonOut {
			type resonator struct {
				Stack string `json:"stack"`
				Scope int    `json:"scope"`
				Name  string `json:"name"`
			}
			rs := make([]resonator, 0, len(ops))
			for _, op := range ops {
				rs = append(rs, resonator{op.Stack, op.Scope, op.Name})
			}
			if err := writeJSON(stdout, map[string]any{
				"dry_run": true, "target": resolved.Name, "resonators": rs,
			}); err != nil {
				fmt.Fprintf(stderr, "%s: encode json: %v\n", cmd, err)
				return 1
			}
			return 0
		}
		fmt.Fprintf(stdout, "validated %d resonator(s) for target %q (chassis: %s, mock: %s):\n",
			len(ops), resolved.Name, resolved.Chassis, mockOrDefault(resolved.Mock))
		for _, op := range ops {
			fmt.Fprintf(stdout, "  %s/%d/%s\n", op.Stack, op.Scope, op.Name)
		}
		fmt.Fprintln(stdout, "(dry-run; nothing pushed)")
		return 0
	}

	clientTarget := resolveTarget(dir, opts.Target, opts.Addr, opts.User, opts.Pass, opts.Profile)
	clientTarget.Tenant = resolveTenant(opts.Tenant, effectiveProfile(opts.Target, opts.Profile))

	// Show the target and (for a non-local chassis) confirm before any write —
	// dry-run already returned above, so this only gates real pushes. A sync
	// writes nothing on the chassis.
	if !opts.sync {
		if err := confirmMutation(resolveTargetLabel(dir, opts.Target, opts.Addr, opts.Profile), clientTarget.Addr, clientTarget.Tenant, opts.Yes, opts.jsonOut, stderr); err != nil {
			fmt.Fprintf(stderr, "%s: %v\n", cmd, err)
			return 1
		}
	}

	c := client.NewWithTimeout(clientTarget, opts.timeout)
	ctx := context.Background()

	// A Web ABI build's markers (public "_" roots, immutable prefixes) only
	// work on a chassis that reads them; an older one would store them as
	// private files and 404 every "_" asset. Confirm before writing.
	if !opts.sync {
		if err := checkMarkerSupport(ctx, ws, selected, clientTarget.Addr); err != nil {
			fmt.Fprintf(stderr, "%s: %v\n", cmd, err)
			return 1
		}
	}

	// In --json mode stdout must carry only the result object, so route
	// progress chatter (compute uploads) to stderr.
	progress := stdout
	if opts.jsonOut {
		progress = stderr
	}

	// Upload built compute artifacts before activating any resonator that
	// references them — activation verifies their presence and rolls back if
	// missing.
	if !opts.sync {
		if err := uploadComputes(ctx, c, builtComputes, progress, stderr); err != nil {
			fmt.Fprintf(stderr, "%s: %v\n", cmd, err)
			return 1
		}
	}
	// Each stack also records its computes' source (COMPUTES/<digest>.json,
	// bytes in the file store) so the admin can show it — when the chassis
	// is new enough to accept those rows.
	keepSource := !opts.noSource && chassisKeepsComputeSource(ctx, c, builtComputes, stderr, cmd)

	// Group ops by stack, then for each stack: create a draft (cloning
	// the active version), upload the file set, validate, and activate.
	// `apply`/`push` are push+activate sugar over the versioned control plane.
	stacks := groupOpsByStack(ops)
	for n := range selected {
		if _, ok := stacks[n]; !ok {
			stacks[n] = nil // a bound build with no ops of its own (a static site)
		}
	}
	results := make([]deployResult, 0, len(stacks))
	var synced []syncRow
	green, red, dim, reset := statusColors(stdout)
	// failures collects stacks that exhausted their retries so one bad stack
	// no longer aborts the whole run: we record it, keep going, and report the
	// set at the end. apply is idempotent (unchanged stacks short-circuit), so
	// simply re-running resumes where this run left off.
	var failures []string
	// refused collects stacks the fast-forward guard (or the chassis, at
	// activate) turned away: not failures to retry, but a move to look at.
	var refused []string
	key := stateKeyFor(c)

	// Default fast-skip: one bulk GET /stacks up front instead of a GetStack probe
	// per stack. We match each stack's local code digest against the SERVER's active
	// manifest, so an unchanged stack is skipped without any per-stack round-trip —
	// server-authoritative (always converges if the server drifted), unlike --changed
	// which trusts the local record. The listed hash is the all-files manifest, which
	// equals the code hash for every stack WITHOUT store-seed packs (the common case);
	// a pack-bearing stack won't match and simply falls through to the accurate
	// per-stack GetStack no-op below. Skipped entirely under --changed (local-trust)
	// and --force (re-version all), and for single-stack `push` (one probe is cheap).
	// Best-effort: a list failure just falls back to per-stack checks.
	serverByName := map[string]client.StackRecord{}
	if onlyStack == "" && !opts.changed && !opts.force && !opts.sync {
		var recs []client.StackRecord
		var lerr error
		_ = spin(progress, "listing stacks…", func() error {
			recs, lerr = c.ListStacks(ctx)
			return nil
		})
		if lerr == nil {
			for _, r := range recs {
				serverByName[r.Name] = r
			}
		} else {
			fmt.Fprintf(stderr, "%s: bulk stack list failed (%v); falling back to per-stack checks\n", cmd, lerr)
		}
	}

	// Live scan progress for whole-tree applies: the fast-skip loop below is
	// silent on an all-unchanged run, so a big tree looked hung. tick() paints a
	// throttled counter; clear() wipes it before deploy output and at the end.
	// Nil for single-stack `push` (one iteration, no scanning to narrate).
	var scan *scanProgress
	if onlyStack == "" {
		scan = newScanProgress(progress, len(stacks))
	}

	for _, stack := range sortedKeys(stacks) {
		scan.tick()
		build, berr := buildStackFiles(dir, stack, stacks[stack], ws.withABI(stack, collectOpts{
			Derived: true, KeepSource: keepSource, Built: builtComputes, AllStacks: allStacks,
		}))
		if berr != nil {
			fmt.Fprintf(stderr, "%s: %s: %v\n", cmd, stack, berr)
			return 1
		}
		files := build.Files
		localHash := build.Hash()

		if opts.sync {
			synced = append(synced, syncStack(ctx, c, ws, key, stack, build, stacks[stack], opts.adopt))
			continue
		}

		// Fast-skip an unchanged stack with no per-stack round-trip. --force skips
		// nothing (re-version all). --changed trusts the local last-applied digest
		// (zero network). Default matches against the SERVER hash from the one bulk
		// list above. A miss (or a mode with no baseline) falls through to the
		// accurate per-stack GetStack no-op below.
		if !opts.force {
			var skipVersion int64
			skip := false
			if opts.changed {
				if saved, _ := state.Load(dir, stack, stateKeyFor(c)); saved != nil && saved.ManifestHash == localHash {
					skip, skipVersion = true, saved.VersionNumber
				}
			} else if rec, ok := serverByName[stack]; ok && rec.ActiveVersion != nil && rec.ManifestHash == localHash {
				skip, skipVersion = true, *rec.ActiveVersion
			}
			if skip {
				// The tree is the active version: that is a baseline, whatever
				// this workspace recorded (a fresh checkout, a stale one).
				if !opts.changed {
					recordInSync(ws, key, stack, skipVersion, localHash)
				}
				// Unchanged stacks are recorded (for --json and the end-of-run recap)
				// but NOT printed per-stack — an in-sync stack is noise; only what
				// actually deployed (or failed) is worth a line.
				results = append(results, deployResult{
					Stack: stack, Version: skipVersion,
					Files: len(files), Activated: false, Unchanged: true,
				})
				continue
			}
		}

		// TEMP timing (set TXCO_TIMING=1): per-phase client-side durations, to
		// localize slowness vs the server reload. Remove with the server timers.
		timeIt := os.Getenv("TXCO_TIMING") != ""
		phase := func(label string, start time.Time) {
			if timeIt {
				fmt.Fprintf(stderr, "[txco timing] %s %s: %s\n", stack, label, time.Since(start).Round(time.Millisecond))
			}
		}

		// No-op short-circuit: if the local CODE is byte-identical to the stack's
		// ACTIVE version, a push would mint a new version that changes nothing.
		// Skip create→upload→activate entirely so no version number is consumed.
		// `apply` is code-only (data is opt-in via `txco data apply`), so we
		// compare against the server's CODE-only manifest — the all-files
		// ManifestHash would never match a pack-bearing stack's code-only local
		// set, defeating the short-circuit. Authoritative + best-effort: any
		// lookup error, no active version, or an older server that omits
		// CodeManifestHash falls through to a normal push. Safe by construction:
		// the hashes only match on identical code, so this never skips a real
		// change (and a changed-but-undeployed local pack is correctly ignored —
		// it deploys via `txco data apply`).
		// Runs as the accurate backstop in DEFAULT mode only — it uses the CODE-only
		// manifest, so it also skips an unchanged pack-bearing stack the bulk list's
		// all-files hash couldn't. --changed (zero network) and --force (re-version)
		// both bypass it.
		// One authoritative look at the stack: feeds the no-op short-circuit
		// below AND the fast-forward guard. Best-effort (a lookup error
		// falls through to a normal push, as before).
		var rec *client.StackRecord
		if !opts.changed || !opts.force {
			if r, rerr := c.GetStack(ctx, stack); rerr == nil {
				rec = r
			}
		}
		if !opts.force && !opts.changed {
			if rec != nil && rec.ActiveVersion != nil && rec.CodeManifestHash != "" &&
				rec.CodeManifestHash == localHash {
				recordInSync(ws, key, stack, *rec.ActiveVersion, localHash)
				results = append(results, deployResult{
					Stack: stack, Version: *rec.ActiveVersion,
					Files: len(files), Activated: false, Unchanged: true,
				})
				continue
			}
		}
		// Fast-forward guard (see fastforward.go): refuse to supersede a
		// version this workspace never saw, unless --force. When the numbers
		// disagree, or there is no baseline to compare, the content decides.
		var expectedActive *int64
		if !opts.force {
			saved, _ := state.Load(dir, stack, key)
			m := remoteMoved(saved, rec)
			if m != nil || (saved == nil && rec != nil && rec.ActiveVersion != nil) {
				refusal := ""
				ff, ferr := fastForward(ctx, c, dir, stack, saved, rec, build)
				switch {
				case ferr != nil || ff.Kind == ffNoBase:
					// No usable baseline: a recorded one that moved still refuses;
					// none at all deploys, as it always has (a fresh checkout, CI).
					if m != nil {
						refusal = refusedMovedMessage(cmd, stack, m)
					}
				case ff.Kind == ffInSync:
					// A chassis that reports no code manifest: the check found the
					// tree is the active version, so there is nothing to deploy.
					recordInSync(ws, key, stack, ff.Active, localHash)
					results = append(results, deployResult{
						Stack: stack, Version: ff.Active,
						Files: len(files), Activated: false, Unchanged: true,
					})
					continue
				case ff.Kind == ffForward:
					scan.clear()
					fmt.Fprintf(progress, "%s: %s: baseline v%d → v%d — this tree already has the chassis's changes since v%d; deploying %d local edit%s\n",
						cmd, stack, ff.Base, ff.Active, ff.Base, len(ff.Edits), pluralS(len(ff.Edits)))
				case ff.Kind == ffConflict:
					refusal = refusedConflictMessage(cmd, stack, ff, stacks[stack])
				case ff.Kind == ffBehind:
					// The tree IS that older version: record it, so the guard
					// keeps refusing until the newer changes are brought in.
					recordInSync(ws, key, stack, ff.Base, localHash)
					refusal = refusedBehindMessage(cmd, stack, ff, stacks[stack])
				}
				if refusal != "" {
					scan.clear()
					fmt.Fprint(stderr, refusal)
					refused = append(refused, stack)
					results = append(results, deployResult{Stack: stack, Files: len(files), Refused: true, Reason: refusedNotFastForward})
					continue
				}
			}
			if rec != nil {
				expectedActive = expectedActiveFor(rec)
			}
		}

		// This stack is actually deploying: wipe the scan counter so its
		// per-stack output (blob probes, upload/validate/activate spinners, the
		// ✓ line) starts on a clean line. The next iteration repaints below it.
		scan.clear()

		// Make every byte the draft will reference resident in the chassis CAS
		// first (dataset artifacts, compute sources, the stack tree): HEAD per
		// hash, streamed PUT for misses, the same before-the-reference
		// discipline as uploadComputes above. Runs after the unchanged-skip so
		// an in-sync stack costs zero blob probes.
		if err := build.ensureResident(ctx, c, progress, stderr); err != nil {
			fmt.Fprintf(stderr, "%s: %s: %v\n", cmd, stack, err)
			failures = append(failures, stack)
			results = append(results, deployResult{Stack: stack, Files: len(files), Failed: true})
			continue
		}

		tPhase := time.Now()
		var versionNumber int64
		err := retryStep(ctx, stderr, fmt.Sprintf("%s create-draft", stack), opts.retries, nil, func() error {
			var e error
			versionNumber, e = c.CreateDraft(ctx, stack, "active")
			return e
		})
		phase("create-draft", tPhase)
		if err != nil {
			// Name the EFFECTIVE endpoint actually dialed — i.e.
			// clientTarget.Addr after --addr/env/profile override, not
			// the raw txco.yaml target (resolved.Chassis), which is
			// pre-override and misleads when --addr is passed. A 401
			// unknown_key usually means the key isn't enrolled on this
			// endpoint (compare `txco auth whoami`).
			fmt.Fprintf(stderr, "%s: %s: create draft: %v\n  (endpoint %s; txco.yaml target %q)\n",
				cmd, stack, err, clientTarget.Addr, resolved.Name)
			failures = append(failures, stack)
			results = append(results, deployResult{Stack: stack, Files: len(files), Failed: true})
			continue
		}
		tPhase = time.Now()
		err = retryStep(ctx, stderr, fmt.Sprintf("%s upload v%d", stack, versionNumber), opts.retries, nil, func() error {
			return spin(progress, fmt.Sprintf("uploading %d files → %s v%d", len(files), stack, versionNumber), func() error {
				// "code": replace rules + FILES, carry the stack's store-seed packs
				// forward untouched. Data is opt-in via `txco data apply`.
				_, e := c.PutDraftFilesScoped(ctx, stack, versionNumber, files, "code")
				return e
			})
		})
		phase("upload", tPhase)
		if err != nil {
			fmt.Fprintf(stderr, "%s: %s: upload files for v%d: %v\n", cmd, stack, versionNumber, err)
			failures = append(failures, stack)
			results = append(results, deployResult{Stack: stack, Files: len(files), Failed: true})
			continue
		}
		// Pre-activate validation: run the same checks the chassis
		// would run on activate, but surface them before we flip the
		// pointer. On failure we leave the draft on the chassis so the
		// user can either fix locally and re-deploy or activate it
		// manually via the admin UI after investigating.
		if !opts.noValidate {
			var vresp *client.ValidateResponse
			err = retryStep(ctx, stderr, fmt.Sprintf("%s validate v%d", stack, versionNumber), opts.retries, nil, func() error {
				return spin(progress, fmt.Sprintf("validating %s v%d", stack, versionNumber), func() error {
					var e error
					vresp, e = c.ValidateVersion(ctx, stack, versionNumber)
					return e
				})
			})
			if err != nil {
				fmt.Fprintf(stderr, "%s: %s: validate v%d: %v\n", cmd, stack, versionNumber, err)
				failures = append(failures, stack)
				results = append(results, deployResult{Stack: stack, Files: len(files), Failed: true})
				continue
			}
			if vresp != nil && !vresp.OK {
				// A validation failure is FATAL, not transient — re-running won't
				// help. Stop the whole apply so the user fixes it (the
				// retry/continue path is only for transient gateway/lock errors).
				fmt.Fprintf(stderr, "%s: %s v%d: validation failed (%d error%s); not activating.\n",
					cmd, stack, versionNumber, len(vresp.Errors), pluralS(len(vresp.Errors)))
				for _, e := range vresp.Errors {
					fmt.Fprintf(stderr, "  %s: %s\n", e.Path, e.Err)
				}
				fmt.Fprintf(stderr, "%s: draft v%d left on chassis; fix locally and re-run, or `--no-validate` to push anyway.\n", cmd, versionNumber)
				return 1
			}
		}
		tPhase = time.Now()
		var act *client.ActivateResponse
		// activate is the slow step that 502s at the edge for large stacks even
		// though it lands server-side. `activated` (a cheap GetStack read)
		// short-circuits both the retry AND the expensive re-activation when the
		// target version is already active — turning a false 502 into a success.
		// Stack versions are immutable, so a just-minted versionNumber can only
		// already be active if a prior run/attempt activated it: race-free.
		activated := func() bool {
			rec, e := c.GetStack(ctx, stack)
			return e == nil && rec != nil && rec.ActiveVersion != nil && *rec.ActiveVersion == versionNumber
		}
		err = retryStep(ctx, stderr, fmt.Sprintf("%s activate v%d", stack, versionNumber), opts.retries, activated, func() error {
			return spin(progress, fmt.Sprintf("activating %s v%d", stack, versionNumber), func() error {
				var e error
				act, e = c.ActivateWith(ctx, stack, versionNumber, client.ActivateOpts{ExpectedActive: expectedActive})
				return e
			})
		})
		phase("activate", tPhase) // time even on the 502 — this is the one we care about
		if err != nil {
			if isStackMovedErr(err) {
				// The race the guard can't see: someone activated between its
				// look and this activate.
				fmt.Fprintf(stderr, "%s: %s: refused — the chassis's active version changed while this ran; draft v%d is left on the chassis. Re-run to check again.\n",
					cmd, stack, versionNumber)
				refused = append(refused, stack)
				results = append(results, deployResult{Stack: stack, Version: versionNumber, Files: len(files), Refused: true, Reason: refusedStackMoved})
				continue
			}
			fmt.Fprintf(stderr, "%s: %s: activate v%d: %v\n", cmd, stack, versionNumber, err)
			failures = append(failures, stack)
			results = append(results, deployResult{Stack: stack, Files: len(files), Failed: true})
			continue
		}
		if act == nil {
			// retryStep's verify confirmed the version is active without us ever
			// seeing the ActivateResponse — the activate 502'd at the edge but
			// committed server-side. Synthesize the minimal result so the
			// bookkeeping below (local state, results, output) runs unchanged.
			// Prior version + structured URL are unknown here; `txco status`
			// reconciles them on the next run.
			act = &client.ActivateResponse{VersionNumber: versionNumber}
			fmt.Fprintf(stderr, "%s: %s v%d: activate response lost (gateway timeout) but version is active server-side — recorded.\n",
				cmd, stack, versionNumber)
		}
		// Record local state so `txco status` shows this stack in sync. Push
		// deployed the LOCAL files as v<act.VersionNumber>, so the workspace now
		// mirrors that version's content exactly — the same invariant a fresh
		// `pull` establishes. ManifestHash is computed on the same basis status
		// recomputes (localManifestHash), so the stack reads "(clean)" right
		// after. Best-effort: the deploy already succeeded, so a state-write
		// failure only warns — it must not fail the push.
		if serr := state.Save(dir, stack, key, state.State{
			VersionNumber:       act.VersionNumber,
			ParentVersionNumber: act.VersionNumber,
			ManifestHash:        localHash,
			TreeHash:            localTreeHash(ws, stack),
		}); serr != nil {
			fmt.Fprintf(stderr, "%s: %s: warning: could not record local state: %v\n", cmd, stack, serr)
		}
		results = append(results, deployResult{
			Stack: stack, Version: act.VersionNumber,
			PriorVersion: act.PriorVersionNumber, Files: len(files), Activated: true,
			URL: act.StructuredURL,
		})
		if opts.jsonOut {
			continue
		}
		if act.PriorVersionNumber != nil {
			fmt.Fprintf(stdout, "%s✓%s %s v%d activated (was v%d, %d files)\n",
				green, reset, stack, act.VersionNumber, *act.PriorVersionNumber, len(files))
		} else {
			fmt.Fprintf(stdout, "%s✓%s %s v%d activated (%d files)\n",
				green, reset, stack, act.VersionNumber, len(files))
		}
		if act.StructuredURL != "" {
			fmt.Fprintf(stdout, "  → %s\n", act.StructuredURL)
		}
	}
	scan.clear() // wipe any residual counter before the recap

	if opts.sync {
		return reportSync(cmd, synced, opts.jsonOut, stdout, stderr)
	}

	if opts.jsonOut {
		// `push` deploys exactly one stack → emit a single object; `apply`
		// emits the array (one entry per stack).
		var payload any = results
		if onlyStack != "" && len(results) == 1 {
			payload = results[0]
		}
		if err := writeJSON(stdout, payload); err != nil {
			fmt.Fprintf(stderr, "%s: encode json: %v\n", cmd, err)
			return 1
		}
	}
	// One-line recap so the hidden (unchanged) stacks are still accounted for at a
	// glance: what deployed, how many were already in sync, and any failures.
	// apply-all only — a single-stack `push` already prints its one ✓ line.
	if !opts.jsonOut && onlyStack == "" {
		var nAct, nUnch int
		for _, r := range results {
			switch {
			case r.Activated:
				nAct++
			case r.Unchanged:
				nUnch++
			}
		}
		recap := fmt.Sprintf("%s✓ %d deployed%s · %s%d unchanged%s", green, nAct, reset, dim, nUnch, reset)
		if len(refused) > 0 {
			recap += fmt.Sprintf(" · %s✗ %d refused%s", red, len(refused), reset)
		}
		if len(failures) > 0 {
			recap += fmt.Sprintf(" · %s✗ %d failed%s", red, len(failures), reset)
		}
		fmt.Fprintf(stdout, "%s: %s\n", cmd, recap)
	}

	// Stacks that exhausted their retries don't abort the run, but they do make
	// it a non-zero exit and a re-runnable resume point. The "applied stacks are
	// skipped" promise holds because apply short-circuits unchanged stacks.
	if len(refused) > 0 {
		fmt.Fprintf(stderr, "\n%s✗%s %s: %d of %d stack%s refused (the chassis moved): %s\n",
			red, reset, cmd, len(refused), len(stacks), pluralS(len(stacks)), strings.Join(refused, ", "))
	}
	if len(failures) > 0 {
		fmt.Fprintf(stderr, "\n%s✗%s %s: %d of %d stack%s failed after retries: %s\n",
			red, reset, cmd, len(failures), len(stacks), pluralS(len(stacks)), strings.Join(failures, ", "))
		fmt.Fprintf(stderr, "%s: re-run to resume — already-applied stacks are skipped as unchanged.\n", cmd)
	}
	if len(refused) > 0 || len(failures) > 0 {
		return 1
	}
	return 0
}

// statusColors returns ANSI codes for the deploy recap (green ✓ / red ✗ / dim),
// honoring an interactive terminal and NO_COLOR. Empty strings on a pipe/log/CI
// writer so machine-consumed output stays clean.
func statusColors(w io.Writer) (green, red, dim, reset string) {
	f, ok := w.(*os.File)
	if ok && term.IsTerminal(int(f.Fd())) && os.Getenv("NO_COLOR") == "" {
		return "\x1b[32m", "\x1b[31m", "\x1b[2m", "\x1b[0m"
	}
	return "", "", "", ""
}

// groupOpsByStack collects parsed bundle entries per top-level stack
// name. Nested stacks (e.g. "website/canary") stay distinct from
// their parents — each is its own versioning unit.
func groupOpsByStack(ops []bundle.Op) map[string][]bundle.Op {
	out := map[string][]bundle.Op{}
	for _, op := range ops {
		out[op.Stack] = append(out[op.Stack], op)
	}
	return out
}

func sortedKeys(m map[string][]bundle.Op) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// skipMatch reports the first --skip substring contained in the full stack
// name, or "" if none match. Substring (not glob) by design, so `--skip
// publications` drops every `publications/<book>` without per-book patterns.
func skipMatch(stack string, patterns []string) string {
	for _, p := range patterns {
		if p != "" && strings.Contains(stack, p) {
			return p
		}
	}
	return ""
}

// opsToFiles converts parsed bundle entries (one per resonator) into
// stack_files entries the server stores. Layout mirrors the local on-disk
// shape:
//
//	<scope>/<name>.txcl              — resonator body
//	<scope>/mock-request.json        — shared mock_req for the scope
//	<scope>/mock-response.json       — shared mock_res for the scope
//
// The mock files attach to all resonators at that scope, so we emit one copy
// per scope rather than per name; the first non-empty value wins (the
// bundle walker already enforces consistency).
func opsToFiles(ops []bundle.Op) []client.StackFile {
	var out []client.StackFile
	seenMockReq := map[int]bool{}
	seenMockRes := map[int]bool{}
	for _, op := range ops {
		out = append(out, client.StackFile{
			Path:    strconv.Itoa(op.Scope) + "/" + op.Name + ".txcl",
			Content: op.Txcl,
		})
		if op.MockReq != "" && !seenMockReq[op.Scope] {
			out = append(out, client.StackFile{
				Path:    strconv.Itoa(op.Scope) + "/mock-request.json",
				Content: op.MockReq,
			})
			seenMockReq[op.Scope] = true
		}
		if op.MockRes != "" && !seenMockRes[op.Scope] {
			out = append(out, client.StackFile{
				Path:    strconv.Itoa(op.Scope) + "/mock-response.json",
				Content: op.MockRes,
			})
			seenMockRes[op.Scope] = true
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

// collectFileAssets walks <stackDir>/FILES/** and returns one StackFile per
// asset, path-prefixed "FILES/<rel>". These are the tenant's static assets
// (served by txco://static / content-addressed on activation) — part of the
// CODE deploy, alongside the rule bundle (opsToFiles). It deliberately does NOT
// collect the store-seed packs (VECTORS/, KV/): data is opt-in and moves through
// `txco data apply` (collectStorePacks), not the code path. Dotfiles/dotdirs and
// irregular files (symlinks) are skipped. An absent FILES/ dir yields nil.
//
// Binary (non-UTF-8) assets are base64-encoded over the wire (Content +
// Encoding:"base64"); the server decodes to raw bytes before hashing/storing, so
// the JSON transport stays valid UTF-8 and the content-addressed bytes are exact.
// (SQLite stores the raw bytes fine; for Postgres HA the stack_files content column
// should become BYTEA — not yet live.)
func collectFileAssets(stackDir string) ([]client.StackFile, error) {
	return collectTreeAssets(stackDir, "FILES")
}

// collectSourcePacks walks <stackDir>/SOURCES/** and returns the declarative
// source-inlet packs as StackFiles ("SOURCES/<pack>.jsonl"). Each line declares
// one remote source (a watched IMAP mailbox today); the credential is a secret
// NAME, never a value, so the packs are plain UTF-8 JSONL and collectTreeAssets
// handles them like FILES. These are CODE, not data (see the call site): the
// server maps the "SOURCES/" prefix to the srcseed materializer. An absent
// SOURCES/ dir yields nil, no error.
func collectSourcePacks(stackDir string) ([]client.StackFile, error) {
	return collectTreeAssets(stackDir, storeseed.DirSources)
}

// collectStorePacks walks <stackDir>/{VECTORS,KV,CALENDARS,CONTACTS,BLOBS}/** and returns the
// declarative store-seed packs as StackFiles ("VECTORS/<rel>", "KV/<rel>",
// "CALENDARS/<user>/<rel>", "CONTACTS/<user>/<rel>", "BLOBS/<rel>") plus the BLOBS/ bytes that must be streamed to the CAS
// (ensureBlobsResident) BEFORE the draft references them — the NDJSON packs
// ride the draft body inline; blob files are fingerprint-only rows. This is
// the DATA half of a stack, deployed only by `txco data apply` — `txco apply`
// (code) never collects these, so a code-only checkout that lacks the packs
// deploys fine and the live data is carried forward untouched. See
// chassis/storeseed.
func collectStorePacks(stackDir string) ([]client.StackFile, []casUpload, error) {
	var out []client.StackFile
	for _, top := range []string{storeseed.DirVectors, storeseed.DirKV, storeseed.DirCalendars, storeseed.DirContacts} {
		assets, err := collectTreeAssets(stackDir, top)
		if err != nil {
			return nil, nil, err
		}
		out = append(out, assets...)
	}
	blobRows, uploads, err := collectBlobFiles(stackDir)
	if err != nil {
		return nil, nil, err
	}
	out = append(out, blobRows...)
	return out, uploads, nil
}

// collectTreeAssets walks <stackDir>/<topDir>/** and returns one StackFile per
// regular file, path-prefixed "<topDir>/<rel>". The per-tree worker for
// collectFileAssets; an absent topDir yields nil, no error.
func collectTreeAssets(stackDir, topDir string) ([]client.StackFile, error) {
	return collectTreeAssetsAs(filepath.Join(stackDir, topDir), topDir)
}

// collectTreeAssetsAs walks treeDir/** and returns one StackFile per regular
// file, path-prefixed "<destTop>/<rel>" — so a Web ABI build's public/ can
// install as a stack's FILES/. An absent treeDir yields nil, no error.
func collectTreeAssetsAs(treeDir, destTop string) ([]client.StackFile, error) {
	info, err := os.Stat(treeDir)
	if err != nil || !info.IsDir() {
		return nil, nil // no such tree → nothing to collect
	}
	var out []client.StackFile
	walkErr := filepath.WalkDir(treeDir, func(p string, d os.DirEntry, werr error) error {
		if werr != nil {
			return werr
		}
		if d.IsDir() {
			if p != treeDir && strings.HasPrefix(filepath.Base(p), ".") {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() || strings.HasPrefix(filepath.Base(p), ".") {
			return nil
		}
		rel, rerr := filepath.Rel(treeDir, p)
		if rerr != nil {
			return rerr
		}
		content, rerr := os.ReadFile(p)
		if rerr != nil {
			return rerr
		}
		ch := sha256.Sum256(content)
		sf := client.StackFile{
			Path:        destTop + "/" + filepath.ToSlash(rel),
			Content:     string(content),
			ContentHash: hex.EncodeToString(ch[:]), // over the RAW bytes
		}
		// Binary (non-UTF-8) assets — images, fonts — would be corrupted by JSON's
		// invalid-UTF-8 → U+FFFD rewrite, so base64-encode them for the wire; the
		// server decodes back to raw bytes before hashing/storing.
		if !utf8.Valid(content) {
			sf.Content = base64.StdEncoding.EncodeToString(content)
			sf.Encoding = "base64"
		}
		out = append(out, sf)
		return nil
	})
	if walkErr != nil {
		return nil, walkErr
	}
	return out, nil
}

// localManifestHash mirrors the chassis-side hash at
// chassis/server/admin/stacks.go:computeManifestHash: sha256 over the
// sorted (path NUL content_hash NUL) pairs, where content_hash is
// sha256(content). Stable for a given file set regardless of input
// order. Lets the CLI ask "do we even need to push?" without uploading
// — when local matches the chassis's active manifest, the dev loop
// can skip create-draft/push/activate entirely.
func localManifestHash(files []client.StackFile) string {
	type pair struct{ path, hash string }
	pairs := make([]pair, 0, len(files))
	for _, f := range files {
		// Hash the RAW bytes so it matches the server (which hashes raw, after
		// base64-decoding binary). collectFileAssets set ContentHash over raw; prefer
		// it. Ops carry no hash, but their Content is UTF-8 text (== raw) → recompute.
		pairs = append(pairs, pair{f.Path, fileHash(f)})
	}
	sort.Slice(pairs, func(i, j int) bool { return pairs[i].path < pairs[j].path })
	h := sha256.New()
	for _, p := range pairs {
		h.Write([]byte(p.path))
		h.Write([]byte{0})
		h.Write([]byte(p.hash))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// buildOpRefMap converts the resolved target's operationConfig map into the
// shape the oprefs package consumes.
func buildOpRefMap(t ResolvedTarget) map[string]oprefs.Operation {
	out := make(map[string]oprefs.Operation, len(t.Operations))
	for name, op := range t.Operations {
		out[name] = oprefs.Operation{URL: op.URL}
	}
	return out
}

// resolveOpRefsColocated substitutes each resonator's op://NAME references. A
// colocated sibling <resonatordir>/NAME.js (or NAME.ts) — a local compute —
// takes precedence: it's built (cached under workspaceRoot/.txco/compute) and the
// ref becomes compute://sha256/<digest>; otherwise the global urlMap (txco.yaml
// operations URLs, for remote workers) is used. Resolution is PER-RESONATOR — two
// scopes may each have a different NAME.js — so the colocated entries never leak
// across resonators. Returns the substituted ops + the built computes (deduped by
// digest) to upload.
func resolveOpRefsColocated(ops []bundle.Op, urlMap map[string]oprefs.Operation, workspaceRoot string, stderr io.Writer) ([]bundle.Op, []computeapi.Built, error) {
	out := make([]bundle.Op, len(ops))
	var built []computeapi.Built
	seen := map[string]bool{}
	for i, op := range ops {
		out[i] = op
		if bad := oprefs.MalformedExecRefs(op.Txcl); len(bad) > 0 {
			return nil, nil, fmt.Errorf("%s (%s/%d/%s): %s: %s", op.SourcePath, op.Stack, op.Scope, op.Name,
				strings.Join(bad, ", "), oprefs.MalformedHint)
		}
		if !oprefs.HasRefs(op.Txcl) {
			continue
		}
		// op.SourcePath is relative to the workspace root (Walk uses
		// os.DirFS(root)), so join it back to find siblings on disk — unless
		// it's absolute (a Web ABI build outside the workspace).
		resonatorDir := filepath.Dir(op.SourcePath)
		if !filepath.IsAbs(resonatorDir) {
			resonatorDir = filepath.Join(workspaceRoot, resonatorDir)
		}
		perResonator := urlMap // shared until a colocated ref forces a copy
		copied := false
		for _, name := range oprefs.References(op.Txcl) {
			// A prebuilt <name>.wasm sibling (shipped in the package) wins: no
			// toolchain needed, and the digest is identical for every consumer.
			if wp := filepath.Join(resonatorDir, name+".wasm"); fileExists(wp) {
				wb, rerr := os.ReadFile(wp)
				if rerr != nil {
					return nil, nil, fmt.Errorf("op://%s: read %s: %w", name, wp, rerr)
				}
				b := computeapi.BuiltFromWasm(wb)
				if !copied {
					perResonator = cloneOpRefMap(urlMap)
					copied = true
				}
				perResonator[name] = oprefs.Operation{URL: b.Ref}
				if !seen[b.Digest] {
					seen[b.Digest] = true
					built = append(built, b)
				}
				continue
			}
			// Colocated source sibling, preferring .js then .ts — built at apply.
			src := ""
			for _, ext := range []string{".js", ".ts"} {
				p := filepath.Join(resonatorDir, name+ext)
				if _, e := os.Stat(p); e == nil {
					src = p
					break
				}
			}
			if src == "" {
				continue // not colocated → fall through to the URL map
			}
			b, berr := computeapi.BuildFile(src, workspaceRoot)
			if berr != nil {
				return nil, nil, fmt.Errorf("op://%s: %v", name, berr)
			}
			if !copied {
				perResonator = cloneOpRefMap(urlMap)
				copied = true
			}
			perResonator[name] = oprefs.Operation{URL: b.Ref}
			if !seen[b.Digest] {
				seen[b.Digest] = true
				built = append(built, b)
			}
		}
		sub, err := oprefs.ResolveOpRefs(op.Txcl, perResonator)
		if err != nil {
			return nil, nil, fmt.Errorf("%s (%s/%d/%s): %v", op.SourcePath, op.Stack, op.Scope, op.Name, err)
		}
		out[i].Txcl = sub
	}
	return out, built, nil
}

// fileExists reports whether path names an existing file (or dir).
func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func cloneOpRefMap(m map[string]oprefs.Operation) map[string]oprefs.Operation {
	out := make(map[string]oprefs.Operation, len(m)+1)
	for k, v := range m {
		out[k] = v
	}
	return out
}

// uploadComputes HEADs then PUTs each built artifact to the chassis so it is
// present before any referencing resonator is activated (activation verifies
// presence). Idempotent: unchanged modules are skipped. Shared by `apply` and
// `dev`.
func uploadComputes(ctx context.Context, c *client.Client, built []computeapi.Built, stdout, stderr io.Writer) error {
	for _, b := range built {
		if present, herr := c.HeadCompute(ctx, b.Alg, b.Digest); herr == nil && present {
			continue
		}
		if err := c.PutCompute(ctx, b.Alg, b.Digest, b.Engine, b.Wasm); err != nil {
			return fmt.Errorf("upload compute %s: %w", b.Ref, err)
		}
		fmt.Fprintf(stdout, "uploaded %s (%d bytes)\n", b.Ref, len(b.Wasm))
	}
	return nil
}

func mockOrDefault(s string) string {
	if s == "" {
		return "allow"
	}
	return s
}

func pluralS(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}
