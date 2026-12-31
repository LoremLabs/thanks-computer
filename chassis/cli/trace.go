package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/pflag"

	"github.com/loremlabs/thanks-computer/chassis/cli/auth"
	"github.com/loremlabs/thanks-computer/chassis/cli/banner"
	"github.com/loremlabs/thanks-computer/chassis/cli/client"
)

// runTrace fetches one execution trace from a running chassis admin
// endpoint and prints a terminal-friendly summary.
//
//	txco trace [--target NAME] [--addr URL] [--user USER] [--pass PASS]
//	           [--json] [--verbose|-v] [--step <scope>[-name]] <rid>
//
// Default render is a request header + a one-row-per-step table where
// each row leads with `<scope-padded>-<name>` (matching the on-disk
// folder naming under trace_dir/requests/<rid>/steps/). When two
// consecutive same-scope rows actually overlap in wall-clock time, a
// `# parallel ×N` comment line marks the group.
func runTrace(args []string, stdout, stderr io.Writer) int {
	fs := pflag.NewFlagSet("trace", pflag.ContinueOnError)
	fs.SetOutput(stderr)
	target := fs.String("target", "", "target name from txco.yaml (default: the config target, or dev)")
	addr := fs.String("addr", "", "chassis admin endpoint (overrides the target's chassis URL)")
	user := fs.String("user", "", "basic auth user (overrides the target's user)")
	pass := fs.String("pass", "", "basic auth password (overrides the target's pass)")
	profile := fs.String("profile", "", fmt.Sprintf("signing profile (TXCO_PROFILE, then %s/active, then \"local\")", auth.HomePathPretty()))
	tenant := fs.String("tenant", "", "tenant slug to read traces from (TXCO_TENANT, then the profile's default tenant)")
	asJSON := fs.Bool("json", false, "print the aggregate JSON response as-is")
	verbose := fs.BoolP("verbose", "v", false, "include in/out payloads (requires --trace-mode=full)")
	step := fs.String("step", "", "drill into a single step (e.g. \"100\" or \"100-hello\")")
	plain := fs.Bool("plain", false, "force plain text output even on a TTY (skips the curses UI)")
	grep := fs.String("grep", "", "list mode only: only traces that contain this text, case-insensitive (an archive backend searches what a trace's summary holds: its src, stack, route, status, tags and steps)")
	limit := fs.Int("limit", 0, "list mode only: how many traces to list (default 50; the chassis lists at most 500)")
	since := fs.String("since", "", "list mode only: traces that started since then: 15m, 3d, 2026-12-07 16:00 (local), an RFC 3339 time, or a request id")
	before := fs.String("before", "", "list mode only: traces that started before then (same forms as --since); a request id lists the ones before it")
	watch := fs.Int("watch", 0, "list mode only: auto-reload every N seconds (TUI only; uses ETags for cheap polling)")
	follow := fs.BoolP("follow", "f", false, "print each request as it finishes, a line each, until Ctrl-C; starts with the last 10 (--limit N, or --since); with --json, a JSON object a line; --tenant keeps to one tenant")
	noResolve := fs.Bool("no-resolve", false, "with --follow: show each client's address, not its hostname (reverse DNS, asked from this computer)")
	fs.Usage = func() {
		banner.PrintLogo(stderr)
		fmt.Fprint(stderr, `
Usage: txco trace [flags] [<rid>]

With <rid>: fetch and render the execution trace for that request id.
Without <rid>: launch the interactive trace browser (TTY required) —
arrow keys navigate recent traces, Enter inspects one, Esc returns.
With -f: print each request as it finishes, like tail -f.

Flags:
`)
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 1 {
		fs.Usage()
		return 2
	}

	if *noResolve && !*follow {
		fmt.Fprintln(stderr, "trace: --no-resolve goes with --follow")
		return 2
	}
	if *follow {
		if fs.NArg() > 0 {
			fmt.Fprintln(stderr, "trace: --follow prints every request; it takes no <rid>")
			return 2
		}
		for _, name := range []string{"before", "watch", "step", "verbose"} {
			if fs.Changed(name) {
				fmt.Fprintf(stderr, "trace: --%s doesn't apply with --follow\n", name)
				return 2
			}
		}
	}

	// Workspace dir for txco.yaml lookup — walk up to the OPS/ root so trace
	// resolves the workspace target from a subdirectory too.
	dir, err := workspaceDir("")
	if err != nil {
		fmt.Fprintf(stderr, "trace: resolve dir: %v\n", err)
		return 1
	}

	t := resolveTarget(dir, *target, *addr, *user, *pass, *profile)
	// Scope trace reads to a tenant the caller actually belongs to — the
	// same resolution every other tenant-scoped command uses (--tenant,
	// then TXCO_TENANT, then the active profile's default_tenant). Without
	// this the client falls back to the seeded "default" tenant, where a
	// non-super-admin has no membership → 403 capability_denied even though
	// they can read traces in their own tenant.
	t.Tenant = resolveTenant(*tenant, effectiveProfile(*target, *profile))
	c := client.New(t)
	// Trace reads are tenant-scoped by default (the caller's membership caps
	// apply, like every other CLI command). A super-admin should see every
	// tenant, so auto-detect via whoami and switch to the chassis-wide view —
	// no flag. A whoami failure (unsigned/basic-auth target, older chassis)
	// leaves the safe tenant-scoped default.
	allTenants := false
	// Following one tenant's traffic is asked for by naming it.
	if !*follow || *tenant == "" {
		if who, werr := c.Whoami(context.Background()); werr == nil && who.SuperAdmin {
			allTenants = true
			c.SetTraceAllTenants(true)
		}
	}

	// No-rid mode: list the recent traces and let the user pick one.
	if fs.NArg() == 0 {
		q := client.TraceListQuery{Limit: *limit, Grep: *grep}
		now := time.Now()
		for _, w := range []struct {
			flag, val string
			to        *time.Time
		}{{"since", *since, &q.Since}, {"before", *before, &q.Until}} {
			t, err := parseTraceTime(w.val, now)
			if err != nil {
				fmt.Fprintf(stderr, "trace: --%s: %v\n", w.flag, err)
				return 2
			}
			*w.to = t
		}
		if !q.Since.IsZero() && !q.Until.IsZero() && !q.Since.Before(q.Until) {
			fmt.Fprintln(stderr, "trace: --since must be before --before")
			return 2
		}
		if *follow {
			f := &traceFollower{c: c, stdout: stdout, stderr: stderr, asJSON: *asJSON,
				showTenant: allTenants, grep: *grep, resolve: !*noResolve, since: q.Since, backlog: followBacklog}
			switch {
			case fs.Changed("limit"):
				f.backlog = max(*limit, 0)
			case !q.Since.IsZero():
				f.backlog = -1
			}
			ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			return f.run(ctx)
		}
		return runTraceListMode(c, stdout, stderr, *plain, *asJSON, q, *watch)
	}
	if *since != "" || *before != "" {
		fmt.Fprintln(stderr, "trace: --since and --before list traces; they don't apply to one <rid>")
		return 2
	}
	rid := fs.Arg(0)

	// Shortcut: `txco trace last` resolves to the most recent trace's
	// RID via the same /traces/requests.json endpoint the list view
	// uses. Saves copy-pasting RIDs from log lines for the common
	// "what did that last request do?" question.
	if rid == "last" {
		list, lerr := c.ListTraces(context.Background(), client.TraceListQuery{Limit: 1})
		if lerr != nil {
			fmt.Fprintf(stderr, "trace last: list recent: %v\n", lerr)
			return 1
		}
		if list == nil || len(list.Traces) == 0 {
			fmt.Fprintln(stderr, "trace last: no traces recorded yet")
			return 1
		}
		rid = list.Traces[0].RID
		fmt.Fprintf(stderr, "trace last → %s\n", rid)
	}

	// Pick TUI when stdout is a terminal and the user hasn't asked for
	// plain output via --json, --step, --verbose, or --plain. The TUI
	// always shows payloads, so it implies include=full on the fetch.
	useTUI := !*plain && !*asJSON && !*verbose && *step == "" && banner.IsTTY(stdout)

	resp, raw, err := c.GetTrace(context.Background(), rid, *verbose || *asJSON || useTUI)
	if err != nil {
		var nf *client.TraceNotFoundError
		if errors.As(err, &nf) {
			fmt.Fprintf(stderr, "trace: %v\n", nf)
			fmt.Fprintf(stderr, "       (is the chassis running with --trace-mode=full or summary?)\n")
			return 1
		}
		fmt.Fprintf(stderr, "trace: %v\n", err)
		return 1
	}

	if *asJSON {
		var buf bytes.Buffer
		if err := json.Indent(&buf, raw, "", "  "); err != nil {
			_, _ = stdout.Write(raw)
		} else {
			_, _ = stdout.Write(buf.Bytes())
			_, _ = stdout.Write([]byte{'\n'})
		}
		return 0
	}

	if *step != "" {
		return printStep(stdout, stderr, resp, *step, *verbose)
	}

	if useTUI {
		if err := runTraceTUI(resp, rid); err != nil {
			fmt.Fprintf(stderr, "trace: %v\n", err)
			return 1
		}
		return 0
	}

	printSummary(stdout, resp)
	printSteps(stdout, resp.Steps)

	if *verbose {
		if resp.TraceMode != "full" {
			fmt.Fprintf(stderr, "trace: --verbose requested but chassis trace_mode=%q (no payload data on disk)\n",
				traceModeOrUnset(resp.TraceMode))
		} else {
			printPayloads(stdout, resp)
		}
	}
	return 0
}

func printSummary(w io.Writer, r *client.TraceResponse) {
	fmt.Fprintf(w, "trace %s\n", r.RID)
	if r.Src != "" {
		fmt.Fprintf(w, "  src      %s\n", r.Src)
	}
	if r.Tenant != "" {
		fmt.Fprintf(w, "  tenant   %s\n", r.Tenant)
	}
	if s := routeOrStack(r.Route, r.Stack); s != "" {
		fmt.Fprintf(w, "  stack    %s\n", s)
	}
	if r.StartedAt != "" {
		fmt.Fprintf(w, "  started  %s\n", r.StartedAt)
	}
	dur := "--"
	if r.DurationMs != nil {
		dur = fmt.Sprintf("%dms", *r.DurationMs)
	}
	fmt.Fprintf(w, "  status   %-12s duration %s\n", r.Status, dur)
	// The request-level "why" for a non-ok status — the pipeline error
	// (e.g. "canceled while running test-stack/50 mcp+https://…"). Sits
	// right under status so an `error` trace answers "what / why" inline.
	if r.Error != "" {
		fmt.Fprintf(w, "  reason   %s\n", r.Error)
	}
	if r.PayloadBytes > 0 {
		trunc := ""
		if r.PayloadTruncated {
			trunc = " (truncated)"
		}
		fmt.Fprintf(w, "  payload  %s%s\n", humanBytes(r.PayloadBytes), trunc)
	}
	if r.BytesIn > 0 || r.BytesOut > 0 {
		fmt.Fprintf(w, "  bytes    %s → %s\n", humanBytes(r.BytesIn), humanBytes(r.BytesOut))
	}
	if r.Fuel > 0 {
		fmt.Fprintf(w, "  fuel     %d\n", r.Fuel)
	}
	if len(r.Tags) > 0 {
		fmt.Fprintf(w, "  tags     %s\n", formatTags(r.Tags))
	}
	if c := r.Continuation; c != nil {
		if c.OriginRID != "" && c.OriginRID != r.RID {
			fmt.Fprintf(w, "  origin   %s\n", c.OriginRID)
		}
		for _, rr := range c.Resumes {
			if rr.RID != r.RID {
				fmt.Fprintf(w, "  resume   %s (%s)\n", rr.RID, rr.Stage)
			}
		}
	}
	fmt.Fprintln(w)
}

func formatTags(tags map[string]string) string {
	keys := make([]string, 0, len(tags))
	for k := range tags {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+"="+tags[k])
	}
	return strings.Join(parts, " ")
}

// stepsInOrder is the steps as they ran, the order the admin page shows. A
// reader answers them in its own order, and a call's steps belong between its
// caller's. Steps with no timestamp keep their place among themselves.
func stepsInOrder(steps []client.TraceStep) []client.TraceStep {
	at := func(s client.TraceStep) time.Time {
		t, _ := time.Parse(time.RFC3339Nano, s.StartedAt)
		return t
	}
	out := append([]client.TraceStep(nil), steps...)
	sort.SliceStable(out, func(i, j int) bool { return at(out[i]).Before(at(out[j])) })
	return out
}

// operationCell is the operation column: a model call says which model and
// how many tokens, which is what a person scanning for one is looking for.
func operationCell(s client.TraceStep) string {
	if s.Model == nil {
		return s.Operation
	}
	return strings.Join(strings.Fields(s.Operation+" "+s.Model.Model+" "+modelTokens(s.Model)), " ")
}

func modelTokens(m *client.TraceModel) string {
	if m.ErrorCode != "" {
		return m.ErrorCode
	}
	if m.Kind == "embed" {
		return strconv.FormatInt(m.TokensIn, 10)
	}
	return fmt.Sprintf("%d→%d", m.TokensIn, m.TokensOut)
}

func printSteps(w io.Writer, steps []client.TraceStep) {
	steps = stepsInOrder(steps)
	fmt.Fprintf(w, "steps (%d):\n", len(steps))
	if len(steps) == 0 {
		fmt.Fprintln(w, "  -")
		return
	}
	// Columns: stack, step, operation, … . `step` is `<scope>-<name>`, which
	// already carries the op name, so a separate name column would be
	// redundant — that slot shows `stack` instead, making cross-stack jumps
	// (e.g. _sys/boot → a tenant stack after txco://route's goto) visible.
	fmt.Fprintf(w, "  %-16s %-18s %-40s %-8s %6s   %s\n",
		"stack", "step", "operation", "status", "dur", "in→out")
	for _, s := range steps {
		fmt.Fprintf(w, "  %-16s %-18s %-40s %-8s %5dms  %s→%s\n",
			truncate(s.Stack, 16),
			stepLabel(s),
			truncate(operationCell(s), 40),
			truncate(s.Status, 8),
			s.DurationMs,
			humanBytes(s.InputBytes),
			humanBytes(s.OutputBytes),
		)
		if s.Error != "" {
			fmt.Fprintf(w, "      error: %s\n", s.Error)
		}
	}
}

// stepWhere is the stack and scope of a step, with the version of the stack its
// rule came from when that is known: the rule that ran, not the one active now.
func stepWhere(s *client.TraceStep) string {
	where := fmt.Sprintf("%s/%d", s.Stack, s.Scope)
	if s.StackVersion > 0 {
		where += fmt.Sprintf(" (v%d)", s.StackVersion)
	}
	return where
}

// stepLabel returns "<scope-padded>-<name>", matching the on-disk
// folder name written by chassis/trace/file.go. Four-digit pad on the
// scope so the column stays aligned across `0000-`..`9999-`. Two rows
// with the same prefix ran in parallel — that visual cue is the only
// signal of concurrency the renderer provides.
func stepLabel(s client.TraceStep) string {
	return fmt.Sprintf("%04d-%s", s.Scope, s.Name)
}

func printPayloads(w io.Writer, r *client.TraceResponse) {
	fmt.Fprintln(w)
	if r.In != nil {
		fmt.Fprintln(w, "in:")
		writePrettyJSON(w, r.In)
	}
	if r.Out != nil {
		fmt.Fprintln(w, "out:")
		writePrettyJSON(w, r.Out)
	}
}

// printStep drills into a single step identified by --step. The
// selector is one of:
//   - "<scope>"           — picks the first step at that scope
//   - "<scope>-<name>"    — picks the step at that scope with that name
//   - "<name>"            — picks the first step with that name
//
// "100-hello" is the canonical form (matches the on-disk folder name).
func printStep(stdout, stderr io.Writer, r *client.TraceResponse, sel string, verbose bool) int {
	step := findStep(r.Steps, sel)
	if step == nil {
		fmt.Fprintf(stderr, "trace: step %q not found (have %d step(s))\n", sel, len(r.Steps))
		return 1
	}

	fmt.Fprintf(stdout, "trace %s  step %s\n", r.RID, stepLabel(*step))
	fmt.Fprintf(stdout, "  name        %s\n", step.Name)
	if step.Operation != "" {
		fmt.Fprintf(stdout, "  operation   %s\n", step.Operation)
	}
	if step.Transport != "" {
		fmt.Fprintf(stdout, "  transport   %s\n", step.Transport)
	}
	if step.Stack != "" {
		fmt.Fprintf(stdout, "  stack/scope %s\n", stepWhere(step))
	}
	if step.StartedAt != "" {
		fmt.Fprintf(stdout, "  started     %s\n", step.StartedAt)
	}
	fmt.Fprintf(stdout, "  status      %-12s duration %dms\n", step.Status, step.DurationMs)
	fmt.Fprintf(stdout, "  in→out      %s → %s\n", humanBytes(step.InputBytes), humanBytes(step.OutputBytes))
	if step.Error != "" {
		fmt.Fprintf(stdout, "  error       %s\n", step.Error)
	}
	if step.Passes > 0 {
		fmt.Fprintf(stdout, "  passes      %d (stopped: %s)\n", step.Passes, step.StopReason)
	}
	if m := step.Model; m != nil {
		fmt.Fprintf(stdout, "  model       %s %s (%s), tokens %s, %dms", m.Kind, m.Model, m.Provider, modelTokens(m), m.LatencyMS)
		if m.Retries > 0 {
			fmt.Fprintf(stdout, ", %d retries", m.Retries)
		}
		fmt.Fprintln(stdout)
	}

	if verbose {
		if r.TraceMode != "full" {
			fmt.Fprintf(stderr, "trace: --verbose requested but chassis trace_mode=%q (no payload data on disk)\n",
				traceModeOrUnset(r.TraceMode))
			return 0
		}
		if err := r.LoadStepBody(context.Background(), step); err != nil {
			fmt.Fprintf(stderr, "trace: %v\n", err)
			return 0
		}
		if step.In != nil {
			fmt.Fprintln(stdout, "\nin:")
			writePrettyJSON(stdout, step.In)
		}
		if step.Out != nil {
			fmt.Fprintln(stdout, "\nout:")
			writePrettyJSON(stdout, step.Out)
		}
	}
	return 0
}

// findStep resolves --step <sel> against the step list. Accepts plain
// scope ("100"), scope-name ("100-hello"), or bare name ("hello").
// Returns the first match in step order so an ambiguous selector picks
// deterministically.
func findStep(steps []client.TraceStep, sel string) *client.TraceStep {
	// Try "<scope>-<name>".
	if dash := strings.IndexByte(sel, '-'); dash > 0 {
		if scope, err := strconv.Atoi(sel[:dash]); err == nil {
			name := sel[dash+1:]
			for i := range steps {
				if steps[i].Scope == scope && steps[i].Name == name {
					return &steps[i]
				}
			}
		}
	}
	// Try plain "<scope>".
	if scope, err := strconv.Atoi(sel); err == nil {
		for i := range steps {
			if steps[i].Scope == scope {
				return &steps[i]
			}
		}
	}
	// Fall back to plain "<name>".
	for i := range steps {
		if steps[i].Name == sel {
			return &steps[i]
		}
	}
	return nil
}

// humanBytes turns a byte count into a short label: "1.2k", "3.4M".
// Single decimal for k/M, plain int for byte-scale.
func humanBytes(n int64) string {
	switch {
	case n < 1024:
		return fmt.Sprintf("%d", n)
	case n < 1024*1024:
		return fmt.Sprintf("%.1fk", float64(n)/1024)
	default:
		return fmt.Sprintf("%.1fM", float64(n)/(1024*1024))
	}
}

// truncate cuts s to max runes, appending "…" when truncation occurs.
// Operating on runes (not bytes) so multi-byte chars don't get split.
func truncate(s string, max int) string {
	if max <= 0 {
		return ""
	}
	rs := []rune(s)
	if len(rs) <= max {
		return s
	}
	if max == 1 {
		return "…"
	}
	return string(rs[:max-1]) + "…"
}

func writePrettyJSON(w io.Writer, v any) {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		fmt.Fprintln(w, "  <unencodable>")
		return
	}
	_, _ = w.Write(b)
	if !strings.HasSuffix(string(b), "\n") {
		_, _ = w.Write([]byte{'\n'})
	}
}

func traceModeOrUnset(s string) string {
	if s == "" {
		return "off"
	}
	return s
}

// runTraceListMode is the no-rid path: fetch a list of recent traces
// and either launch the interactive browser (TTY) or print a plain
// table (piped / --plain). q says which traces: its grep is forwarded to
// the server's substring filter, its limit (0: the server's default)
// bounds the list, and its window keeps those that started in it.
// watchSec, when > 0, enables periodic auto-reload in the TUI (ignored in
// plain/JSON modes).
func runTraceListMode(c *client.Client, stdout, stderr io.Writer, plain, asJSON bool, q client.TraceListQuery, watchSec int) int {
	grep := q.Grep
	list, err := c.ListTraces(context.Background(), q)
	if err != nil {
		fmt.Fprintf(stderr, "trace: %v\n", err)
		return 1
	}

	if asJSON {
		// Re-marshal indented for piping into jq etc.
		b, err := json.MarshalIndent(list, "", "  ")
		if err != nil {
			fmt.Fprintf(stderr, "trace: %v\n", err)
			return 1
		}
		_, _ = stdout.Write(b)
		_, _ = stdout.Write([]byte{'\n'})
		return 0
	}

	if !plain && banner.IsTTY(stdout) {
		watchInterval := time.Duration(watchSec) * time.Second
		if err := runTraceListTUI(c, list, q, watchInterval); err != nil {
			fmt.Fprintf(stderr, "trace: %v\n", err)
			return 1
		}
		return 0
	}
	if watchSec > 0 {
		fmt.Fprintln(stderr, "trace: --watch is only supported in the interactive TUI (drop --plain or run on a TTY)")
	}

	// Plain text fallback.
	window := describeWindow(q.Since, q.Until)
	if window != "" {
		window = ", " + window
	}
	if len(list.Traces) == 0 {
		if grep != "" {
			fmt.Fprintf(stdout, "no traces matching %q%s\n", grep, window)
		} else {
			fmt.Fprintf(stdout, "no traces found%s\n", window)
		}
		return 0
	}
	if grep != "" {
		fmt.Fprintf(stdout, "traces matching %q%s (%d of %d):\n", grep, window, len(list.Traces), list.Total)
	} else {
		fmt.Fprintf(stdout, "traces%s (%d of %d):\n", window, len(list.Traces), list.Total)
	}
	fmt.Fprintf(stdout, "  %-25s %-15s %-15s %-25s %-30s %6s   %-9s %s\n",
		"rid", "tenant", "src", "stack", "started", "dur", "status", "about")
	for _, t := range list.Traces {
		dur := "--"
		if t.DurationMs != nil {
			dur = fmt.Sprintf("%dms", *t.DurationMs)
		}
		fmt.Fprintf(stdout, "  %-25s %-15s %-15s %-25s %-30s %5s    %-9s %s\n",
			t.RID,
			truncate(t.Tenant, 15),
			truncate(t.Src, 15),
			truncate(routeOrStack(t.Route, t.Stack), 25),
			t.StartedAt,
			dur,
			t.Status,
			truncate(traceAbout(t.Tags), traceAboutMax),
		)
	}
	return 0
}

// traceAboutMax is how much of a row's about column the list shows.
const traceAboutMax = 80

// traceAbout is a list row's last column: what the request was (its `about`
// tag, the chassis's or the stack's own words), then the trace's other tags.
func traceAbout(tags map[string]string) string {
	rest := make(map[string]string, len(tags))
	for k, v := range tags {
		if k != "about" {
			rest[k] = v
		}
	}
	return strings.TrimSpace(tags["about"] + " " + formatTags(rest))
}

// routeOrStack returns the more informative stack identifier for
// display: the destination of the first stage.jump (`route`) when
// recorded, otherwise the entry trampoline (`stack`). Every request
// starts at the same trampoline (typically "boot/%/0"), so showing
// just that conveys nothing — `route` tells you where the request
// actually went.
func routeOrStack(route, stack string) string {
	if route != "" {
		return route
	}
	return stack
}
