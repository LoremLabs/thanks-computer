// Package workspace is the seam behind `workspace://<name>/<verb>` EXEC
// dispatch: an owned, stateful execution environment — a directory on the
// chassis host in dev (chassis/workspace/local), a Fly Sprite in the fleet
// (overlay) — that a tenant's stack addresses by name and runs commands in.
//
// Where a compute:// nano-op is a pure JSON→JSON transform in a no-fs,
// no-network sandbox, a workspace keeps files between calls, has a full
// runtime, and reaches the public internet. It is lambda-shaped in cost —
// woken on exec, put to sleep when idle, destroyed after idle days — and
// its output is data: a non-zero exit is a successful dispatch whose result
// says "exit 3", not a chassis error.
//
// Vocabulary: a Computer executes work; a Workspace is the owned, stateful
// environment that provides one; a Run is one wake→sleep; a Task spans
// runs. Verbs: create, wake, exec, checkpoint, sleep, destroy, attach,
// connect.
//
// Providers self-register from their package's init() (the compute-engine
// and vector-store idiom); the chassis activates one with
// --workspace-provider plus a blank import. The processor talks to a
// Manager, never to a Provider directly; the Manager owns the identity
// table (Store) when one is wired.
package workspace

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base32"
	"errors"
	"fmt"
	"io"
	"path"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/loremlabs/thanks-computer/chassis/hxid"
	"github.com/loremlabs/thanks-computer/chassis/stackdir"
)

// Spec identifies a workspace: the (tenant, stack, name) triple is its
// identity; Runtime and Network are creation-time hints a provider may
// honor ("" = provider default).
type Spec struct {
	Tenant  string
	Stack   string
	Name    string
	Runtime string
	Network string // "public" (default) | "none"
}

// Handle is a provider-side reference to a created workspace. Ref is the
// provider's own id (a sprite name, a local directory); Name echoes
// Spec.Name for logging.
type Handle struct {
	Provider string
	Ref      string
	Name     string
}

// ExecRequest is one command to run inside a woken workspace. Exactly one
// of Command (run via the workspace's shell) or Args (an argv, no shell)
// is set. Cwd is relative to the workspace root. Env is added to the
// provider's base environment verbatim. Timeout mirrors the ctx deadline
// for providers that need it as a value.
type ExecRequest struct {
	Command string
	Args    []string
	Stdin   []byte
	Cwd     string
	Env     map[string]string
	Timeout time.Duration

	// StdoutTo, when set, receives the command's stdout AS IT IS PRODUCED
	// instead of it being captured into ExecResult.Stdout — the streaming
	// path (`WITH stream = true`). Providers write to it directly, so each
	// write carries the provider's own chunking: a pipe read for the local
	// provider, one WebSocket frame for a fleet provider. The result then
	// reports StdoutBytes and leaves Stdout nil, so a large build log never
	// lands in the envelope, the trace, or a continuation.
	//
	// A write error stops the copy and surfaces as a transport failure. The
	// output cap does not apply (nothing accumulates); stderr is unaffected
	// — still captured and still capped.
	StdoutTo io.Writer

	// TTY allocates a pseudo-terminal for the command (`WITH tty = true`).
	// Many tools behave differently without one — progress rendering,
	// colour, pagers, a login flow that refuses to read a password from a
	// pipe — and this is how an agent gets the ordinary one-shot exec with
	// a terminal attached. A terminal has ONE stream, so stderr is merged
	// into stdout and ExecResult.Stderr comes back empty. Cols/Rows are the
	// initial geometry; 0 means 80×24. Requires a Computer that implements
	// Starter; the Manager reports "unsupported" otherwise.
	TTY  bool
	Cols uint16
	Rows uint16

	// Tree, when set, is the stack version's own directory (chassis/stackdir),
	// asked for with `WITH cwd = "$TXCO_STACK_DIR"`. The Manager has the
	// computer place it before the command starts, sets TXCO_STACK_DIR to
	// its path and starts the command there, with Cwd (clean, relative) below
	// it. Providers never see it set.
	Tree *Tree
}

// Tree is a stack version's directory as one bundle (chassis/stackdir): its
// digest, and how to read the bundle when the computer does not hold it yet.
type Tree struct {
	Digest string
	Open   func(ctx context.Context) ([]byte, error)
}

// TreeHolder is the optional capability behind ExecRequest.Tree, implemented
// by a woken Computer: make the tree present on this computer, read-only, and
// return its path there. Idempotent per digest and safe to call concurrently.
// A provider without it answers CodeStackDirUnavailable.
type TreeHolder interface {
	PlaceTree(ctx context.Context, t Tree) (string, error)
}

// DefaultCols and DefaultRows are the TTY geometry when the request leaves
// it unset.
const (
	DefaultCols uint16 = 80
	DefaultRows uint16 = 24
)

// Geometry returns the requested TTY size with the defaults applied.
func (r ExecRequest) Geometry() (cols, rows uint16) {
	cols, rows = r.Cols, r.Rows
	if cols == 0 {
		cols = DefaultCols
	}
	if rows == 0 {
		rows = DefaultRows
	}
	return cols, rows
}

// ExecResult is what a command produced. Exit is the process exit code
// (-1 when unknown: killed by the timeout, or the process never ran).
// Stdout/Stderr are capped at Limits.MaxOutputBytes; the *_Truncated flags
// say when the cap dropped bytes.
type ExecResult struct {
	Exit            int
	Stdout          []byte
	Stderr          []byte
	StdoutTruncated bool
	StderrTruncated bool
	WallMS          int64

	// IdleMS is how long the workspace's machine is up and idle on this
	// command's account, beside the time the command itself ran. The
	// Manager sets it, for a provider whose machine stays up a while after
	// a command (WarmProvider): see Manager.idleFor. 0 when the machine is
	// not the provider's to keep up (a local directory, an attached
	// machine), or when the command never reached one.
	IdleMS int64

	// Recreated is set when the workspace was gone at the provider and the
	// Manager made a fresh one to run this command in — the files from
	// before are lost, and a rule may want to say so.
	Recreated bool

	// StdoutBytes counts the stdout bytes the command produced. It equals
	// len(Stdout) on the buffered path; on the streaming path
	// (ExecRequest.StdoutTo) Stdout is nil and this is how much reached
	// the client.
	StdoutBytes int64
}

// Limits are per-exec caps the Manager hands every Computer.
type Limits struct {
	// MaxOutputBytes caps captured stdout and stderr, each. 0 = provider
	// default (1 MiB).
	MaxOutputBytes int64
}

// DefaultMaxOutputBytes is the per-stream capture cap when Limits leaves it
// unset.
const DefaultMaxOutputBytes int64 = 1 << 20

// Status is a provider's view of a workspace's lifecycle state.
type Status struct {
	// State is one of created | running | warm | cold | destroyed.
	State    string
	LastUsed time.Time
}

// Provider is a workspace backend. Create must be idempotent (creating an
// existing workspace returns its handle). Sleep is a no-op where the
// provider sleeps implicitly.
type Provider interface {
	Name() string
	// Capabilities lists what this provider can do: "exec" always;
	// "network" when Spec.Network is honored; "checkpoint" when the
	// provider also implements Checkpointer.
	Capabilities() []string
	Create(ctx context.Context, spec Spec) (Handle, error)
	Wake(ctx context.Context, h Handle) (Computer, error)
	Sleep(ctx context.Context, h Handle) error
	Destroy(ctx context.Context, h Handle) error
	Status(ctx context.Context, h Handle) (Status, error)
}

// Referrer is implemented by a provider whose reference for a workspace is
// a function of its identity alone, known before anything exists: a machine
// NAMED for the workspace, on an account every tenant's machines share.
//
// Such a provider finds a workspace by that name, so the name is all that
// stands between one tenant's machine and another's. For it the Manager
// takes the reference in the identity table first (Store.Claim), and calls
// Create only while this identity holds it. Create may then use whatever it
// finds under the reference: nothing of another identity's can be there.
//
// Ref must return exactly the Handle.Ref that Create returns for spec.
type Referrer interface {
	Ref(spec Spec) string
}

// Computer is a woken workspace that can run a command.
type Computer interface {
	Exec(ctx context.Context, req ExecRequest, lim Limits) (ExecResult, error)
}

// Starter is the optional capability behind a live session, implemented by
// a woken Computer: a process whose stdin the caller holds while it runs,
// whose output arrives as it is produced, and which can be resized and
// signalled by name. It is what a TTY exec runs through (RunSession) and
// what an interactive attachment binds to. A provider also lists
// "session" (and "tty") in Capabilities, but that string is advertisement
// for the boot log only — the gate is this interface assertion.
//
// Exec stays the one-shot path. Folding it onto Start is attractive and is
// deliberately NOT done: the local process-group kill + WaitDelay and the
// fleet provider's detached-context kill dance are exactly the code that
// breaks quietly.
type Starter interface {
	Start(ctx context.Context, req ExecRequest, lim Limits) (ExecSession, error)
}

// AttachTenant is the system tenant whose stack runs the commands an
// attached machine is sent (`txco attach`). It exists in every chassis,
// because system stacks are built in, but it means something only where
// the workspace provider is the machine owner's: the processor lets it run
// a command through a provider that names it in TenantGate, and through no
// other. On a fleet, whose provider makes machines, `_attach` can run
// nothing.
const AttachTenant = "_attach"

// TenantGate is the optional capability of a Provider that serves only
// some tenants. The processor asks before any verb, with the request's
// PINNED tenant, and refuses the rest as not_allowed. The owner provider on
// an attached machine uses it: only the chassis's own `_attach` stack may run
// a command there.
type TenantGate interface {
	ServesTenant(slug string) bool
}

// Detacher is the optional capability behind `exec WITH detach = true`,
// implemented by a woken Computer: start the command so that it outlives
// this process, and answer at once with the job that holds it
// (chassis/workspace/detach).
//
// ctx bounds only the start. The job's life is req.Timeout, which is
// required: a detached command has no caller left to give up on it, so it
// carries its own deadline and its wrapper enforces it.
type Detacher interface {
	ExecDetached(ctx context.Context, req ExecRequest, lim Limits) (DetachedJob, error)
}

// AsyncTicket names the suspended op an async exec belongs to: the op's
// continuation, and the token that authorizes recording its result. Both
// are the chassis's own; a computer carries them and hands them back.
type AsyncTicket struct {
	OPC   string
	Token string
}

// AsyncDispatcher is the optional capability behind `exec WITH mode =
// "async"`, implemented by a woken Computer whose command runs somewhere
// that can report its end later, by itself (an attached machine). ExecAsync
// hands the command over and returns at once, one of three ways:
//
//   - started: the command is running there as job; its result will arrive
//     for the ticket, whenever it ends;
//   - not started, no error: the computer ran it in place, and res is the
//     whole result;
//   - an error. CodeUnknown means the command MAY have been started: the
//     caller records nothing and waits, since a result may yet arrive.
//
// req.Timeout is the command's life there. ctx bounds only the handoff.
type AsyncDispatcher interface {
	ExecAsync(ctx context.Context, req ExecRequest, lim Limits, t AsyncTicket) (job string, res ExecResult, started bool, err error)
}

// AsyncResult is the end of a command started by AsyncDispatcher, as its
// computer reported it. Either Result holds, or ErrCode says why there is
// none.
type AsyncResult struct {
	Result     ExecResult
	Job        string
	Stopped    bool
	ErrCode    string
	ErrMessage string
}

// DetachedJob names a command left running by Detacher.
type DetachedJob struct {
	ID        string
	StartedAt time.Time
}

// ExecSession is one running process. The ctx handed to Start bounds it the
// way an exec's ctx bounds an exec: when it ends the process is killed.
//
// Stdout is the caller's to drain — output is a stream by definition, so
// Wait's ExecResult carries Exit, WallMS and (for a non-TTY session) the
// captured, capped stderr, and leaves Stdout empty. A TTY session merges
// stderr into Stdout and reports Stderr empty. Stdin is a WriteCloser so a
// non-TTY session can be sent EOF; a PTY has no EOF to send and ignores
// Close.
type ExecSession interface {
	Stdin() io.WriteCloser
	Stdout() io.Reader
	// Resize changes the terminal geometry of a TTY session; an error on a
	// non-TTY session.
	Resize(cols, rows uint16) error
	// Signal delivers a named signal: INT, TERM, HUP, KILL, QUIT, USR1, USR2.
	Signal(sig string) error
	// Wait blocks until the process ends and reports how. Safe to call more
	// than once; every call returns the same answer.
	Wait() (ExecResult, error)
	// Close ends the session whatever the process is doing: kill, a grace
	// period for the exit to land, then the transport is dropped. Idempotent.
	Close() error
}

// ValidSignals is the closed set of signal names a session accepts, the
// intersection of what the providers deliver.
var ValidSignals = []string{"INT", "TERM", "HUP", "KILL", "QUIT", "USR1", "USR2"}

// IsSignal reports whether sig is one of ValidSignals.
func IsSignal(sig string) bool {
	for _, s := range ValidSignals {
		if s == sig {
			return true
		}
	}
	return false
}

// sessionDrainGrace is how long RunSession keeps reading after the process
// has exited before it drops the transport: a grandchild holding the
// terminal (or pipe) open past its parent's exit must not hang the exec.
// The same 2 s os/exec's WaitDelay gets on the one-shot path.
const sessionDrainGrace = 2 * time.Second

// RunSession drives a session the way a one-shot exec would: feed
// req.Stdin, drain Stdout into a capped buffer (or req.StdoutTo when
// streaming), wait for the exit, and shape the ExecResult exactly as
// Computer.Exec does. This is how `exec WITH tty = true` runs — the same
// result, with a terminal behind it.
func RunSession(sess ExecSession, req ExecRequest, lim Limits) (ExecResult, error) {
	start := time.Now()
	stdout := NewCappedWriter(lim.MaxOutputBytes)
	if req.StdoutTo != nil {
		stdout = NewStreamWriter(req.StdoutTo)
	}
	if len(req.Stdin) > 0 {
		go func() {
			_, _ = sess.Stdin().Write(req.Stdin)
			if !req.TTY {
				_ = sess.Stdin().Close()
			}
		}()
	} else if !req.TTY {
		_ = sess.Stdin().Close()
	}
	copied := make(chan error, 1)
	go func() {
		_, err := io.Copy(stdout, sess.Stdout())
		copied <- err
	}()
	res, err := sess.Wait()
	var copyErr error
	drained := false
	select {
	case copyErr = <-copied:
		drained = true
	case <-time.After(sessionDrainGrace):
		// Something still holds the output open; Close drops it and the
		// copy returns.
	}
	_ = sess.Close()
	if !drained {
		select {
		case copyErr = <-copied:
		case <-time.After(sessionDrainGrace):
		}
	}
	res.Stdout = stdout.Bytes()
	res.StdoutTruncated = stdout.Truncated()
	res.StdoutBytes = stdout.Count()
	if res.WallMS == 0 {
		res.WallMS = time.Since(start).Milliseconds()
	}
	if err == nil && copyErr != nil && req.StdoutTo != nil {
		// A streaming write failed: the client is gone. Same transport
		// failure the one-shot streaming path reports.
		res.Exit = -1
		return res, &Error{Code: "provider", Message: "stream: " + copyErr.Error()}
	}
	return res, err
}

// GrantReacher is the optional capability behind `exec WITH grant`: a
// provider whose commands run on the chassis's own machine, and so can reach
// the socket and the files a run grant is exercised through. A provider
// lists "grant" in Capabilities, but as with Starter the gate is this
// interface.
//
// A provider whose commands run elsewhere does not implement it, and the op
// refuses: a grant handed to a command that cannot use it is a token left
// in an environment for nothing.
type GrantReacher interface {
	ReachesGrants() bool
}

// Checkpointer is the optional capability behind the checkpoint verb. A
// provider advertises it by listing "checkpoint" in Capabilities and
// implementing this interface; the returned id is provider-scoped.
type Checkpointer interface {
	Checkpoint(ctx context.Context, h Handle, comment string) (string, error)
}

// WarmProvider is implemented by providers whose computer stays warm for a
// while after an exec before it sleeps (a fleet machine that idles before
// it parks). The Manager reuses the previous run id while the gap since
// the last exec is within the threshold — one run spans the warm window.
// Not implemented (or 0) means one run per exec.
type WarmProvider interface {
	WarmThreshold() time.Duration
}

// RunReporter is implemented by a Computer that can tell whether waking it
// started a new run (the provider reported the environment was not
// running). The Manager mints a new run id when it says so, even inside
// the warm window.
type RunReporter interface {
	NewRun() bool
}

// Config carries backend-selecting options resolved from chassis config. A
// backend reads only the fields it needs (same posture as compute.
// EngineConfig and vector.Config).
type Config struct {
	// LocalRoot is the local provider's root directory
	// (--workspace-local-root): <root>/<tenant>/<stack>/<name>.
	LocalRoot string
	// MaxOutputBytes is the per-stream capture cap (--workspace-max-output-bytes).
	MaxOutputBytes int64
	// AttachHome is the folder `txco attach` keeps (--attach-home): where
	// the owner provider finds the workspaces this machine holds.
	AttachHome string
}

// Constructor builds a Provider from resolved config.
type Constructor func(Config) (Provider, error)

// providers maps provider name → constructor. Providers self-register via
// init(); the chassis activates one with a blank import.
var providers = map[string]Constructor{}

// Register adds a provider constructor. Called from a provider package's
// init().
func Register(name string, c Constructor) { providers[name] = c }

// Open constructs the named provider. Unknown name is a startup error
// listing what is available (so a misconfigured --workspace-provider fails
// loudly).
func Open(name string, cfg Config) (Provider, error) {
	c, ok := providers[name]
	if !ok {
		avail := make([]string, 0, len(providers))
		for k := range providers {
			avail = append(avail, k)
		}
		sort.Strings(avail)
		return nil, fmt.Errorf("workspace: unknown provider %q (available: %v)", name, avail)
	}
	return c(cfg)
}

// ErrNotAllowed is returned when the configured provider is refused on this
// chassis (the local provider without --workspace-allow-local).
var ErrNotAllowed = errors.New("workspace: provider not enabled on this chassis")

// CodeNotFound is the Error code a provider returns when the workspace it
// was asked for does not exist on its side — reaped by another node,
// deleted by an operator, or lost with the machine. It is the ONE failure
// the Manager is allowed to heal by recreating (see Exec): every other
// error might be transient, and recreating on a transient error would
// silently replace a pony's files with an empty environment.
const CodeNotFound = "not_found"

// CodeConflict is the Error code for a workspace whose provider reference
// is held by another workspace. It is not expected to happen: a reference
// is derived from the whole identity (ProviderName). It is what the chassis
// answers instead of running one workspace's command in another's machine.
const CodeConflict = "conflict"

// CodeStackDirUnavailable is the Error code for an exec that asked for its
// stack tree and cannot have it: the provider cannot place one, the stack
// version carries none, or its bundle could not be read.
const CodeStackDirUnavailable = "stack_dir_unavailable"

// ProviderAttached is the provider recorded on the row of a workspace held
// by a machine that dialed in (chassis/attached). No Provider has this name:
// the Manager never creates, wakes or destroys such a name through its
// provider. The ROW is what says a name is attached; whether a machine is
// connected right now is a separate, ephemeral fact (see Attached).
const ProviderAttached = "attached"

// CodeAway is the Error code for an attached workspace whose machine is not
// connected: the command was NOT delivered. Nothing ran.
const CodeAway = "away"

// CodeUnknown is the Error code for a command that may have reached an
// attached machine and was not seen to end. It may have run, in whole or in
// part. The chassis never runs it again on its own.
const CodeUnknown = "unknown"

// Attached answers for the names machines hold. The Manager consults it for
// a row whose provider is ProviderAttached, and for nothing else.
type Attached interface {
	// Wake returns the computer the machine holding spec offers, or a
	// CodeAway error when none is connected. credential is the row's
	// provider_ref: the credential enrolled for the name.
	Wake(ctx context.Context, spec Spec, credential string) (Computer, error)
	// Release ends the name's attachment: the workspace is being destroyed.
	Release(ctx context.Context, spec Spec, credential string) error
}

// IsNotFound reports whether err says the workspace is gone.
func IsNotFound(err error) bool {
	var we *Error
	return errors.As(err, &we) && we.Code == CodeNotFound
}

// ErrTimeout is returned by a Computer when the op's context ended before
// the command did. The processor reports it in-band as
// workspace.error.code = "timeout".
var ErrTimeout = errors.New("workspace: exec timed out")

// Error is a coded provider failure. The processor surfaces Code verbatim
// as workspace.error.code, so providers can say "capacity", "bad_request",
// "provider" and the rule author can gate on it.
type Error struct {
	Code    string
	Message string
}

func (e *Error) Error() string { return "workspace: " + e.Code + ": " + e.Message }

// Verbs is the closed vocabulary after the last "/" of a workspace ref.
// "attach" binds a live interactive session (a PTY) and "connect" a
// workspace-local service (see Services) to the WebSocket run that fires
// them; both are valid only inside such a run.
var Verbs = []string{"create", "wake", "exec", "checkpoint", "sleep", "destroy", "attach", "connect"}

// IsVerb reports whether s is one of Verbs.
func IsVerb(s string) bool {
	for _, v := range Verbs {
		if s == v {
			return true
		}
	}
	return false
}

// ParseRef parses a `workspace://<name>/<verb>` EXEC value. The verb is the
// segment after the LAST "/", so a name may itself contain "/"
// (`workspace://pony/paris/exec` → name "pony/paris", verb "exec"). ok is
// false for any other shape: missing scheme, empty name, empty verb, or a
// verb outside Verbs. Name validity is ValidateName's job — the name may
// still be replaced by `WITH workspace = …` before it is checked.
func ParseRef(s string) (name, verb string, ok bool) {
	const scheme = "workspace://"
	if !strings.HasPrefix(s, scheme) {
		return "", "", false
	}
	rest := strings.TrimPrefix(s, scheme)
	i := strings.LastIndex(rest, "/")
	if i <= 0 || i == len(rest)-1 {
		return "", "", false
	}
	name, verb = rest[:i], rest[i+1:]
	if !IsVerb(verb) {
		return "", "", false
	}
	return name, verb, true
}

// segmentRE is one name segment: a DNS-label-shaped token so a name can be
// embedded in a provider's own identifier (a sprite name, a directory).
var segmentRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

// MaxNameSegments bounds how deep a "/"-separated name may nest.
const MaxNameSegments = 4

// ValidateName checks a workspace name: 1–4 "/"-separated segments, each
// matching ^[a-z0-9][a-z0-9-]{0,62}$, none containing "--", none equal to a
// verb (so `workspace://exec/exec` cannot be read two ways).
func ValidateName(name string) error {
	if name == "" {
		return errors.New("workspace: empty name")
	}
	segs := strings.Split(name, "/")
	if len(segs) > MaxNameSegments {
		return fmt.Errorf("workspace: name %q has %d segments; max %d", name, len(segs), MaxNameSegments)
	}
	for _, s := range segs {
		switch {
		case !segmentRE.MatchString(s):
			return fmt.Errorf("workspace: name segment %q must match %s", s, segmentRE.String())
		case strings.Contains(s, "--"):
			return fmt.Errorf("workspace: name segment %q must not contain \"--\"", s)
		case IsVerb(s):
			return fmt.Errorf("workspace: name segment %q collides with a verb", s)
		}
	}
	return nil
}

// AppStack maps a routed stack name to the stack that OWNS the workspace.
// A stack is one app across inlets: a web request runs as `<stack>`, a mail
// delivery as `<stack>/_mail`, a WebSocket session as `<stack>/_websocket`.
// Those `_`-nested inlet sub-stacks share the app's workspace rather than
// each getting one of their own — the same rule `txco://kv` follows for its
// namespace (chassis/server/kv.go appStackNamespace), and for the same two
// reasons: an app's machine should be the same machine whichever inlet the
// request came in on, and a `/` cannot be spelled in a provider-side
// identifier anyway.
func AppStack(stack string) string {
	for i := 0; i < len(stack); i++ {
		if stack[i] == '/' && i+1 < len(stack) && stack[i+1] == '_' {
			return stack[:i]
		}
	}
	return stack
}

// sanitizeSegment reduces one identity component to what a provider-side
// name may contain: lowercase letters, digits and single hyphens. Every
// other byte (a `/` from a nested stack, a `_` from an inlet sub-stack, a
// dot from a hostname-shaped slug) becomes a hyphen. It is lossy on
// purpose, and many different identities sanitize to the same text: what
// ProviderName builds from it is there for a person to read. Uniqueness
// rests on the hash beside it, and on nothing else.
func sanitizeSegment(s string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(s) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			dash = false
			continue
		}
		if !dash && b.Len() > 0 {
			b.WriteByte('-')
			dash = true
		}
	}
	return strings.Trim(b.String(), "-")
}

// The shape of a provider-side name: a readable prefix of at most
// providerNamePrefixMax characters, a hyphen, and providerNameHashLen
// characters of hash. 49 characters at most, the length providers are known
// to accept.
const (
	providerNamePrefixMax = 22
	providerNameHashLen   = 26 // 128 bits in base32
	providerNameHashBytes = 16
)

// providerNameEncoding is lowercase base32 with no padding: every character
// is a letter or a digit, so the hash never holds a hyphen.
var providerNameEncoding = base32.NewEncoding("abcdefghijklmnopqrstuvwxyz234567").WithPadding(base32.NoPadding)

// ProviderName derives a provider-side identifier for (tenant, stack,
// name): a readable prefix `<tenant>-<stack>-<name with / → ->` cut at 22
// characters, then "-" and 128 bits of sha256(tenant\x00stack\x00name) in
// base32.
//
// The name is what says which machine a provider hands back, and on a
// shared provider account every tenant's machines sit side by side, so the
// name has to be one nobody else can arrive at. The prefix cannot do that:
// a tenant chooses its own slug and its stack's spelling, and many
// spellings sanitize to the same text. The hash does. Its input is
// unambiguous, because none of the three parts may hold a NUL, and a second
// identity with the same 128 bits is not something anyone can search for.
// (The first form of this name carried 32 bits, which a laptop searches in
// minutes.)
//
// A workspace made under the first form keeps its machine: its record holds
// the name it was given, and a name is derived only when a machine is made.
// No name of this form can equal one of that form, since this one ends in a
// hyphen and 26 characters with no hyphen among them, and that one had a
// hyphen 9 characters from its end.
func ProviderName(tenant, stack, name string) string {
	sum := sha256.Sum256([]byte(tenant + "\x00" + stack + "\x00" + name))
	prefix := sanitizeSegment(tenant) + "-" + sanitizeSegment(stack) + "-" + sanitizeSegment(name)
	if len(prefix) > providerNamePrefixMax {
		prefix = prefix[:providerNamePrefixMax]
	}
	prefix = strings.Trim(prefix, "-")
	hash := providerNameEncoding.EncodeToString(sum[:providerNameHashBytes])
	if prefix == "" {
		// Nothing readable survived (every part was punctuation). A name
		// must start with a letter or a digit, and the hash does.
		return hash
	}
	return prefix + "-" + hash
}

// SortedEnv renders an environment map as sorted KEY=VALUE pairs, the shape
// os/exec and the fleet SDKs take. Sorted so two execs with the same env
// produce the same argv (stable traces, stable tests).
func SortedEnv(env map[string]string) []string {
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, k+"="+env[k])
	}
	return out
}

// TTYEnv returns env with TERM set for a terminal session when the request
// did not set one — a curses program with no TERM renders nothing useful.
// The input map is not modified.
func TTYEnv(env map[string]string) map[string]string {
	if _, ok := env["TERM"]; ok {
		return env
	}
	out := make(map[string]string, len(env)+1)
	for k, v := range env {
		out[k] = v
	}
	out["TERM"] = "xterm-256color"
	return out
}

// CappedWriter is the output sink every provider hands its command. In its
// default (buffered) form it keeps the first max bytes and flags the rest as
// dropped; writes never fail, so a child process never sees EPIPE from the
// cap — it just loses the tail of its output. In its streaming form
// (NewStreamWriter) it retains nothing and forwards every write to the
// caller's writer, where a write error IS propagated: the client is gone,
// so the command should stop.
//
// Count() is the produced-byte total either way, so a provider reports the
// same figure whether the bytes were kept or streamed.
type CappedWriter struct {
	buf       bytes.Buffer
	max       int64
	truncated bool
	n         int64
	out       io.Writer // non-nil: streaming form, nothing is retained
}

// NewCappedWriter returns a writer that keeps at most max bytes (≤ 0 means
// DefaultMaxOutputBytes).
func NewCappedWriter(max int64) *CappedWriter {
	if max <= 0 {
		max = DefaultMaxOutputBytes
	}
	return &CappedWriter{max: max}
}

// NewStreamWriter returns a writer that forwards every write to out and
// retains nothing — the `WITH stream = true` path, where the bytes are
// already on their way to the client and must not also accumulate here.
func NewStreamWriter(out io.Writer) *CappedWriter {
	return &CappedWriter{out: out}
}

func (c *CappedWriter) Write(p []byte) (int, error) {
	c.n += int64(len(p))
	if c.out != nil {
		return c.out.Write(p)
	}
	room := c.max - int64(c.buf.Len())
	switch {
	case room <= 0:
		c.truncated = true
	case int64(len(p)) > room:
		c.buf.Write(p[:room])
		c.truncated = true
	default:
		c.buf.Write(p)
	}
	return len(p), nil
}

// Bytes returns what was kept — nil for a stream writer, which keeps
// nothing.
func (c *CappedWriter) Bytes() []byte {
	if c.out != nil {
		return nil
	}
	return c.buf.Bytes()
}

// Truncated reports whether any byte was dropped (never true while
// streaming: nothing is capped).
func (c *CappedWriter) Truncated() bool { return c.truncated }

// Count is how many bytes the command wrote, kept or not.
func (c *CappedWriter) Count() int64 { return c.n }

// entry is what the Manager remembers per identity between execs: the
// provider handle and the run bookkeeping the run-id policy needs.
type entry struct {
	h        Handle
	runID    string
	lastUsed time.Time
}

// Manager is what the processor drives: it owns the provider, the identity
// table (when a Store is wired), and turns "run this in workspace X" into
// lookup → create-if-needed → wake → exec, minting run ids along the way.
// Without a Store the identity lives in a per-process cache (dev);
// with one it survives restarts and is shared across nodes.
type Manager struct {
	prov  Provider
	lim   Limits
	store *Store
	now   func() time.Time

	mu       sync.Mutex
	cache    map[string]entry
	services *Services // the connect verb's name table; DefaultServices until SetServices
	attached Attached  // the names machines hold; nil = none can be reached
}

// SetAttached wires the answer for attached names. Call it before the
// Manager serves requests.
func (m *Manager) SetAttached(a Attached) { m.attached = a }

// isAttached reports whether e is a name a machine holds.
func isAttached(e entry) bool { return e.h.Provider == ProviderAttached }

// wake turns an entry into a computer: the machine's, for an attached name,
// and the provider's otherwise.
func (m *Manager) wake(ctx context.Context, spec Spec, e entry) (Computer, error) {
	if !isAttached(e) {
		return m.prov.Wake(ctx, e.h)
	}
	if m.attached == nil {
		return nil, &Error{Code: CodeAway, Message: "this chassis does not serve attached workspaces"}
	}
	return m.attached.Wake(ctx, spec, e.h.Ref)
}

// NewManager builds a Manager over a Provider with per-exec limits. store
// may be nil (no durable identity — the per-process cache only).
func NewManager(p Provider, lim Limits, store *Store) *Manager {
	if lim.MaxOutputBytes <= 0 {
		lim.MaxOutputBytes = DefaultMaxOutputBytes
	}
	return &Manager{prov: p, lim: lim, store: store, now: func() time.Time { return time.Now().UTC() }, cache: map[string]entry{}}
}

// Provider exposes the backend (for capability checks and logging).
func (m *Manager) Provider() Provider { return m.prov }

// Store exposes the identity table, if any (admin listings).
func (m *Manager) Store() *Store { return m.store }

func identityKey(spec Spec) string {
	return spec.Tenant + "\x00" + spec.Stack + "\x00" + spec.Name
}

// lookup returns the entry for spec: the cache, then the identity table,
// then Create (+ record). A stored row for a different provider, or in the
// destroyed or creating state, is treated as absent — the workspace is
// made on this provider and the row rewritten in place. For a provider
// that names what it makes the row is written first: see claimAndCreate.
func (m *Manager) lookup(ctx context.Context, spec Spec) (entry, error) {
	key := identityKey(spec)
	m.mu.Lock()
	e, ok := m.cache[key]
	m.mu.Unlock()
	if ok {
		return e, nil
	}
	if m.store != nil {
		row, err := m.store.Get(ctx, spec.Tenant, spec.Stack, spec.Name)
		if err != nil {
			return entry{}, &Error{Code: "provider", Message: err.Error()}
		}
		if row != nil && row.Status != StatusDestroyed && row.Provider == ProviderAttached {
			// A machine holds this name. It is NEVER handed to the provider,
			// connected or not, and never cached: the row is read each time,
			// so a destroy or a new enrollment on another node is seen at
			// the next call.
			return entry{h: Handle{Provider: row.Provider, Ref: row.ProviderRef, Name: row.Name}, runID: row.RunID, lastUsed: row.LastUsedAt}, nil
		}
		if row != nil && row.Status != StatusDestroyed && row.Status != StatusCreating && row.Provider == m.prov.Name() {
			e = entry{h: Handle{Provider: row.Provider, Ref: row.ProviderRef, Name: row.Name}, runID: row.RunID, lastUsed: row.LastUsedAt}
			m.remember(key, e)
			return e, nil
		}
	}
	rp, names := m.prov.(Referrer)
	if names && m.store != nil {
		return m.claimAndCreate(ctx, spec, rp.Ref(spec))
	}
	h, err := m.prov.Create(ctx, spec)
	if err != nil {
		return entry{}, err
	}
	e = entry{h: h}
	if m.store != nil {
		now := m.now()
		applied, err := m.store.UpsertUnlessAttached(ctx, Row{
			Tenant: spec.Tenant, Stack: spec.Stack, Name: spec.Name,
			Provider: h.Provider, ProviderRef: h.Ref, Runtime: spec.Runtime, Network: spec.Network,
			Status: StatusCreated, CreatedAt: now, LastUsedAt: now,
		})
		if err != nil {
			// The reference may be another workspace's (the live-reference
			// index refused the row). What Create returned is then not
			// ours: it is left as it is, and never destroyed from here.
			if taken, terr := m.store.RefTaken(ctx, h.Provider, h.Ref, ID(spec.Tenant, spec.Stack, spec.Name)); terr == nil && taken {
				return entry{}, conflictError()
			}
			return entry{}, &Error{Code: "provider", Message: err.Error()}
		}
		if !applied {
			// A machine was enrolled for this name while we were making it.
			// The row is the machine's; what we made is not wanted.
			_ = m.prov.Destroy(ctx, h)
			return m.attachedEntry(ctx, spec)
		}
	}
	m.remember(key, e)
	return e, nil
}

// claimAndCreate is lookup's path for a provider that names what it makes
// (Referrer): the identity takes the reference in the table, and only then
// is the provider asked to make, or find, what it names.
//
// The order is the point. A provider that finds a machine by name would
// otherwise hand one workspace whatever another had made under the same
// name, and the table would learn of it afterwards. Taken first, the
// reference is this identity's alone while its row lives, so what Create
// finds under it was made for this identity, by this call or an earlier
// one that did not finish.
//
// The row is in the creating state until Create returns. A creating row is
// never run against: if this call stops half way (the node dies, the
// provider fails after making the machine and before setting its network
// policy), the next lookup sees creating, claims again and runs Create
// again.
func (m *Manager) claimAndCreate(ctx context.Context, spec Spec, ref string) (entry, error) {
	id := ID(spec.Tenant, spec.Stack, spec.Name)
	prov := m.prov.Name()
	now := m.now()
	got, err := m.store.Claim(ctx, Row{
		Tenant: spec.Tenant, Stack: spec.Stack, Name: spec.Name,
		Provider: prov, ProviderRef: ref, Runtime: spec.Runtime, Network: spec.Network,
		CreatedAt: now, LastUsedAt: now,
	})
	if err != nil {
		return entry{}, &Error{Code: "provider", Message: err.Error()}
	}
	switch got {
	case ClaimTaken:
		return entry{}, conflictError()
	case ClaimAttached:
		// A machine holds the name: nothing is made for it.
		return m.attachedEntry(ctx, spec)
	}
	h, err := m.prov.Create(ctx, spec)
	if err != nil {
		// Whatever was made stays where it is, under a reference only this
		// identity can claim; the row stops saying a workspace is there.
		_ = m.store.Release(ctx, id, prov, ref, m.now())
		return entry{}, err
	}
	if h.Ref != ref || h.Provider != prov {
		// The provider did not make what it said it would, so the claim
		// does not cover what it returned. Nothing is run there.
		_ = m.store.Release(ctx, id, prov, ref, m.now())
		return entry{}, &Error{Code: "provider", Message: "workspace provider " + prov + " returned a reference other than the one it named"}
	}
	// Best effort. If it fails the workspace is made and its row still says
	// creating: this call goes on, and a lookup on another node runs Create
	// again, which finds the machine and changes nothing.
	_ = m.store.Confirm(ctx, id, prov, ref)
	e := entry{h: h}
	m.remember(identityKey(spec), e)
	return e, nil
}

// attachedEntry reads the row of a name a machine was enrolled for while a
// lookup was under way.
func (m *Manager) attachedEntry(ctx context.Context, spec Spec) (entry, error) {
	row, err := m.store.Get(ctx, spec.Tenant, spec.Stack, spec.Name)
	if err != nil || row == nil {
		return entry{}, &Error{Code: "provider", Message: "workspace row changed underneath its creation"}
	}
	return entry{h: Handle{Provider: row.Provider, Ref: row.ProviderRef, Name: row.Name}, runID: row.RunID, lastUsed: row.LastUsedAt}, nil
}

func conflictError() *Error {
	return &Error{Code: CodeConflict, Message: "this workspace's machine reference is held by another workspace"}
}

func (m *Manager) remember(key string, e entry) {
	if isAttached(e) {
		return // never cached: see lookup
	}
	m.mu.Lock()
	m.cache[key] = e
	m.mu.Unlock()
}

func (m *Manager) forget(spec Spec) {
	m.mu.Lock()
	delete(m.cache, identityKey(spec))
	m.mu.Unlock()
}

// runIDFor applies the run-id policy: reuse the last run id while the
// provider's warm window has not elapsed and the woken computer does not
// report a fresh start; otherwise mint a new one. Providers without a warm
// window (local) get one run per exec.
func (m *Manager) runIDFor(e entry, comp Computer) string {
	var threshold time.Duration
	if wp, ok := m.prov.(WarmProvider); ok {
		threshold = wp.WarmThreshold()
	}
	if e.runID != "" && threshold > 0 && m.now().Sub(e.lastUsed) <= threshold {
		if rr, ok := comp.(RunReporter); !ok || !rr.NewRun() {
			return e.runID
		}
	}
	return hxid.New().String()
}

// idleFor is the idle machine time a command is answerable for, given the
// entry as it was before the command and the run id the command was given.
//
// A provider with a warm window keeps a machine up for that long after a
// command, whatever the command did, so a command's own wall clock is not
// all the machine time it causes. The time a run's machine is up is its
// commands, the gaps between them, and one warm window after the last. That
// is what is counted here, each part once:
//
//   - a command that STARTS a run answers for one warm window: the one the
//     run will end with;
//   - a command inside a run answers for the gap since the run's last
//     command, which is never longer than the window (a longer gap is a new
//     run).
//
// So a burst of quick commands is one window and its small gaps, and a
// command sent every few seconds to keep a machine up answers for all of
// the time it kept it up.
func (m *Manager) idleFor(e entry, runID string, at time.Time) time.Duration {
	if isAttached(e) {
		return 0
	}
	wp, ok := m.prov.(WarmProvider)
	if !ok {
		return 0
	}
	window := wp.WarmThreshold()
	if window <= 0 {
		return 0
	}
	if runID != e.runID {
		return window
	}
	gap := at.Sub(e.lastUsed)
	if gap < 0 {
		return 0
	}
	if gap > window {
		return window
	}
	return gap
}

// Exec runs req in the workspace spec names: lookup/create, wake, exec,
// record. It returns the provider handle and the run id alongside the
// result so the processor can stamp provenance. A non-nil error is a
// transport or provider failure — never a non-zero exit, which is data in
// ExecResult.
func (m *Manager) Exec(ctx context.Context, spec Spec, req ExecRequest) (ExecResult, Handle, string, error) {
	res, h, runID, err := m.execOnce(ctx, spec, req)
	if err != nil && IsNotFound(err) && h.Provider != ProviderAttached {
		// The workspace is gone at the provider but the identity row still
		// points at it — an operator deleted it, another node reaped it, or
		// the machine was lost. Without this the row would wedge every
		// later exec on a dead reference. Drop the identity and run the
		// command in a fresh workspace: the same outcome the reaper
		// documents ("destroyed → the next exec starts fresh"), reached in
		// one request instead of failing until someone intervenes.
		//
		// Only ever ONE retry, and only for not_found: a wake that failed
		// for any other reason may be transient, and recreating there would
		// quietly throw away the workspace's files.
		m.dropIdentity(ctx, spec)
		res, h, runID, err = m.execOnce(ctx, spec, req)
		if err == nil {
			res.Recreated = true
		}
	}
	return res, h, runID, err
}

// dropIdentity forgets a workspace whose provider-side environment is gone,
// so the next lookup provisions a new one.
func (m *Manager) dropIdentity(ctx context.Context, spec Spec) {
	m.forget(spec)
	if m.store != nil {
		// Only this provider's own row: a stale handle in this node's cache
		// must not mark destroyed a row that has since become another
		// provider's — an attached machine's, above all.
		_ = m.store.MarkDestroyedFor(ctx, ID(spec.Tenant, spec.Stack, spec.Name), m.prov.Name(), m.now())
	}
}

func (m *Manager) execOnce(ctx context.Context, spec Spec, req ExecRequest) (ExecResult, Handle, string, error) {
	e, err := m.lookup(ctx, spec)
	if err != nil {
		return ExecResult{Exit: -1}, Handle{}, "", err
	}
	comp, err := m.wake(ctx, spec, e)
	if err != nil {
		// A handle that will not wake (destroyed out from under us) is
		// dropped so the next exec recreates rather than retrying a corpse.
		m.forget(spec)
		return ExecResult{Exit: -1}, e.h, "", err
	}
	runID := m.runIDFor(e, comp)
	idle := m.idleFor(e, runID, m.now())
	req, err = m.placeTree(ctx, comp, req)
	if err != nil {
		m.remember(identityKey(spec), e)
		return ExecResult{Exit: -1}, e.h, "", err
	}
	var res ExecResult
	if req.TTY {
		// A terminal is a session, not a call: start one and drive it to
		// completion the way an exec would (RunSession), so the result
		// shape is identical and the one-shot Exec path stays untouched.
		st, ok := comp.(Starter)
		if !ok {
			m.remember(identityKey(spec), e)
			return ExecResult{Exit: -1}, e.h, "", &Error{Code: "unsupported", Message: "provider " + m.prov.Name() + " has no session capability (tty)"}
		}
		sess, serr := st.Start(ctx, req, m.lim)
		if serr != nil {
			res, err = ExecResult{Exit: -1}, serr
		} else {
			res, err = RunSession(sess, req, m.lim)
		}
	} else {
		res, err = comp.Exec(ctx, req, m.lim)
	}
	// The command was handed to the machine, so the machine is up on its
	// account whether or not the command then succeeded.
	res.IdleMS = idle.Milliseconds()
	now := m.now()
	e.runID, e.lastUsed = runID, now
	m.remember(identityKey(spec), e)
	if m.store != nil {
		// Best-effort bookkeeping: the exec already happened; a failed
		// touch costs one stale last_used_at, not the result.
		_ = m.store.Touch(ctx, ID(spec.Tenant, spec.Stack, spec.Name), now, runID, StatusRunning)
	}
	return res, e.h, runID, err
}

// placeTree resolves req.Tree on comp: the computer places the tree, the
// command starts in it (or below it, by Cwd), and TXCO_STACK_DIR names it —
// set last, so the chassis's own variable wins over WITH env. A computer
// without TreeHolder answers CodeStackDirUnavailable.
func (m *Manager) placeTree(ctx context.Context, comp Computer, req ExecRequest) (ExecRequest, error) {
	if req.Tree == nil {
		return req, nil
	}
	th, ok := comp.(TreeHolder)
	if !ok {
		return req, &Error{Code: CodeStackDirUnavailable, Message: "provider " + m.prov.Name() + " cannot place a stack tree"}
	}
	dir, err := th.PlaceTree(ctx, *req.Tree)
	if err != nil {
		var we *Error
		if errors.As(err, &we) {
			return req, err
		}
		return req, &Error{Code: CodeStackDirUnavailable, Message: err.Error()}
	}
	env := make(map[string]string, len(req.Env)+1)
	for k, v := range req.Env {
		env[k] = v
	}
	env[stackdir.Env] = dir
	req.Env = env
	req.Cwd = path.Join(dir, req.Cwd)
	req.Tree = nil
	return req, nil
}

// Start opens a live session in the workspace spec names — lookup/create,
// wake, Start, record — and hands it back with the provider handle and the
// run id, for a caller that will hold the process open (an interactive
// attachment). The ctx bounds the SESSION, not this call: the process is
// killed when it ends, so pass one that lives as long as the binding
// should. Same one-shot not_found heal as Exec. Providers without Starter
// report "unsupported".
func (m *Manager) Start(ctx context.Context, spec Spec, req ExecRequest) (ExecSession, Handle, string, error) {
	sess, h, runID, err := m.startOnce(ctx, spec, req)
	if err != nil && IsNotFound(err) {
		m.dropIdentity(ctx, spec)
		sess, h, runID, err = m.startOnce(ctx, spec, req)
	}
	return sess, h, runID, err
}

func (m *Manager) startOnce(ctx context.Context, spec Spec, req ExecRequest) (ExecSession, Handle, string, error) {
	e, err := m.lookup(ctx, spec)
	if err != nil {
		return nil, Handle{}, "", err
	}
	comp, err := m.wake(ctx, spec, e)
	if err != nil {
		m.forget(spec)
		return nil, e.h, "", err
	}
	st, ok := comp.(Starter)
	if !ok {
		return nil, e.h, "", &Error{Code: "unsupported", Message: "provider " + m.prov.Name() + " has no session capability"}
	}
	runID := m.runIDFor(e, comp)
	req, err = m.placeTree(ctx, comp, req)
	if err != nil {
		m.remember(identityKey(spec), e)
		return nil, e.h, "", err
	}
	sess, err := st.Start(ctx, req, m.lim)
	now := m.now()
	e.runID, e.lastUsed = runID, now
	m.remember(identityKey(spec), e)
	if m.store != nil {
		_ = m.store.Touch(ctx, ID(spec.Tenant, spec.Stack, spec.Name), now, runID, StatusRunning)
	}
	if err != nil {
		return nil, e.h, runID, err
	}
	return sess, e.h, runID, nil
}

// Create makes sure the workspace exists (idempotent) and returns its
// handle without waking it.
func (m *Manager) Create(ctx context.Context, spec Spec) (Handle, error) {
	e, err := m.lookup(ctx, spec)
	return e.h, err
}

// Wake warms the workspace ahead of a task's first exec and returns the
// run id that exec will run under.
func (m *Manager) Wake(ctx context.Context, spec Spec) (Handle, string, error) {
	e, err := m.lookup(ctx, spec)
	if err != nil {
		return Handle{}, "", err
	}
	comp, err := m.wake(ctx, spec, e)
	if err != nil && IsNotFound(err) && !isAttached(e) {
		// Gone at the provider: drop the stale identity and provision a
		// fresh workspace (see Exec).
		m.dropIdentity(ctx, spec)
		if e, err = m.lookup(ctx, spec); err == nil {
			comp, err = m.prov.Wake(ctx, e.h)
		}
	}
	if err != nil {
		m.forget(spec)
		return e.h, "", err
	}
	runID := m.runIDFor(e, comp)
	now := m.now()
	e.runID, e.lastUsed = runID, now
	m.remember(identityKey(spec), e)
	if m.store != nil {
		_ = m.store.Touch(ctx, ID(spec.Tenant, spec.Stack, spec.Name), now, runID, StatusRunning)
	}
	return e.h, runID, nil
}

// Sleep asks the provider to park the workspace. A no-op on providers that
// sleep implicitly.
func (m *Manager) Sleep(ctx context.Context, spec Spec) error {
	e, err := m.lookup(ctx, spec)
	if err != nil {
		return err
	}
	if isAttached(e) {
		return &Error{Code: "unsupported", Message: "an attached workspace is not put to sleep: its machine is its owner's"}
	}
	return m.prov.Sleep(ctx, e.h)
}

// Checkpoint snapshots the workspace through the provider's Checkpointer
// and records the returned reference; the handle comes back too so the
// caller can stamp which computer was snapshotted. Providers without the
// capability report unsupported.
func (m *Manager) Checkpoint(ctx context.Context, spec Spec, comment string) (string, Handle, error) {
	cp, ok := m.prov.(Checkpointer)
	if !ok {
		return "", Handle{}, &Error{Code: "unsupported", Message: "provider " + m.prov.Name() + " has no checkpoint capability"}
	}
	e, err := m.lookup(ctx, spec)
	if err != nil {
		return "", Handle{}, err
	}
	if isAttached(e) {
		return "", e.h, &Error{Code: "unsupported", Message: "an attached workspace has no checkpoint capability"}
	}
	ref, err := cp.Checkpoint(ctx, e.h, comment)
	if err != nil {
		return "", e.h, err
	}
	if m.store != nil {
		_ = m.store.SetCheckpoint(ctx, ID(spec.Tenant, spec.Stack, spec.Name), ref)
	}
	return ref, e.h, nil
}

// Destroy removes the workspace, marks its row, and forgets its handle;
// the next exec starts fresh.
func (m *Manager) Destroy(ctx context.Context, spec Spec) error {
	e, err := m.lookup(ctx, spec)
	if err != nil {
		return err
	}
	m.forget(spec)
	if isAttached(e) {
		// The machine is its owner's: nothing is destroyed there. The
		// attachment ends, and the name goes back to the provider.
		var rerr error
		if m.attached != nil {
			rerr = m.attached.Release(ctx, spec, e.h.Ref)
		}
		if m.store != nil {
			_ = m.store.MarkDestroyed(ctx, ID(spec.Tenant, spec.Stack, spec.Name), m.now())
		}
		return rerr
	}
	derr := m.prov.Destroy(ctx, e.h)
	if m.store != nil {
		_ = m.store.MarkDestroyed(ctx, ID(spec.Tenant, spec.Stack, spec.Name), m.now())
	}
	return derr
}

// ExecAsync hands req to the workspace spec names for an async op: lookup,
// wake, hand over, record. See AsyncDispatcher for the three answers. A
// computer without the capability reports "unsupported".
func (m *Manager) ExecAsync(ctx context.Context, spec Spec, req ExecRequest, t AsyncTicket) (job string, res ExecResult, started bool, h Handle, runID string, err error) {
	e, err := m.lookup(ctx, spec)
	if err != nil {
		return "", ExecResult{Exit: -1}, false, Handle{}, "", err
	}
	comp, err := m.wake(ctx, spec, e)
	if err != nil {
		m.forget(spec)
		return "", ExecResult{Exit: -1}, false, e.h, "", err
	}
	ad, ok := comp.(AsyncDispatcher)
	if !ok {
		m.remember(identityKey(spec), e)
		return "", ExecResult{Exit: -1}, false, e.h, "", &Error{Code: "unsupported",
			Message: `mode = "async" needs a workspace whose machine reports a command's end itself (an attached machine); use mode = "continuable" here`}
	}
	runID = m.runIDFor(e, comp)
	job, res, started, err = ad.ExecAsync(ctx, req, m.lim, t)
	now := m.now()
	e.runID, e.lastUsed = runID, now
	m.remember(identityKey(spec), e)
	if m.store != nil {
		_ = m.store.Touch(ctx, ID(spec.Tenant, spec.Stack, spec.Name), now, runID, StatusRunning)
	}
	return job, res, started, e.h, runID, err
}

// ExecDetached starts req in the workspace spec names and leaves it running
// there: lookup, wake, start, record. The answer is the job, at once. The
// job's life is req.Timeout; ctx bounds only the start. A computer without
// the capability reports "unsupported".
func (m *Manager) ExecDetached(ctx context.Context, spec Spec, req ExecRequest) (DetachedJob, Handle, string, error) {
	e, err := m.lookup(ctx, spec)
	if err != nil {
		return DetachedJob{}, Handle{}, "", err
	}
	comp, err := m.wake(ctx, spec, e)
	if err != nil {
		m.forget(spec)
		return DetachedJob{}, e.h, "", err
	}
	d, ok := comp.(Detacher)
	if !ok {
		m.remember(identityKey(spec), e)
		return DetachedJob{}, e.h, "", &Error{Code: "unsupported", Message: "this workspace cannot run a detached command"}
	}
	runID := m.runIDFor(e, comp)
	job, err := d.ExecDetached(ctx, req, m.lim)
	now := m.now()
	e.runID, e.lastUsed = runID, now
	m.remember(identityKey(spec), e)
	if m.store != nil {
		_ = m.store.Touch(ctx, ID(spec.Tenant, spec.Stack, spec.Name), now, runID, StatusRunning)
	}
	return job, e.h, runID, err
}

// Status reports the provider's view of the workspace.
func (m *Manager) Status(ctx context.Context, spec Spec) (Status, error) {
	e, err := m.lookup(ctx, spec)
	if err != nil {
		return Status{}, err
	}
	if isAttached(e) {
		// The provider knows nothing of it. Connected or away is the
		// attachment's own question (txco://attach/status).
		return Status{State: ProviderAttached, LastUsed: e.lastUsed}, nil
	}
	return m.prov.Status(ctx, e.h)
}
