package processor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"

	"github.com/loremlabs/thanks-computer/chassis/config"
	"github.com/loremlabs/thanks-computer/chassis/event"
	"github.com/loremlabs/thanks-computer/chassis/grantwire"
	"github.com/loremlabs/thanks-computer/chassis/jsonx"
	"github.com/loremlabs/thanks-computer/chassis/operation"
	"github.com/loremlabs/thanks-computer/chassis/sandbox"
	"github.com/loremlabs/thanks-computer/chassis/secrets"
	"github.com/loremlabs/thanks-computer/chassis/usage"
	"github.com/loremlabs/thanks-computer/chassis/workspace"
)

// workspaceDefaultInto is where an exec's result lands when the rule sets
// no `WITH into`. `_`-prefixed so it never reaches a web body on its own.
const workspaceDefaultInto = "_workspace"

// ExecWorkspace runs a `workspace://<name>/<verb>` op against the configured
// workspace provider. The output is handed back to Exec's shared tail, so
// it flows the identical post-EXEC processing (EMIT overlay, per-scope
// merge, _txc.goto/halt) as every other transport.
//
// Error policy — exit codes are data. A command that exits 3 is a
// successful dispatch whose result says `exit: 3`. A transport or provider
// failure (timeout, capacity, the workspace would not wake) is ALSO
// returned as a merged payload — `<into>: {}` plus a top-level
// `workspace.error {code, message}` — so a rule can gate on it
// (`WHEN .workspace.error.code == "timeout"`). Only authoring errors
// return a Go error and drop the op: a malformed ref, a bad name, no
// provider configured, an untenanted request, or a malformed `secrets`
// block.
//
// Secrets: `WITH secrets.env.<NAME>.secret = "STORED"` (plus the optional
// `.format`) materializes a stored secret into the command's environment —
// the only place a workspace op accepts one. The processor splice has
// already put the cleartext in op.Secrets; here it is copied into
// ExecRequest.Env, and every materialized value is scrubbed from stdout,
// stderr and error text before anything is built into the payload (and so
// before the trace step sees it). See scrubSecrets for the caveat.
func (pu *Unit) ExecWorkspace(ctx context.Context, op operation.Operation) (event.Payload, error) {
	empty := event.Payload{Raw: `{}`, Type: event.JSON}

	name, verb, ok := workspace.ParseRef(op.Resonator.Exec)
	if !ok {
		return empty, fmt.Errorf("malformed workspace ref %q; want workspace://<name>/<verb> with verb in %v",
			op.Resonator.Exec, workspace.Verbs)
	}
	if pu.Workspaces == nil {
		return empty, errors.New("workspace:// op fired but no workspace provider configured (--workspace-provider)")
	}
	tenant := tenantScope(ctx)
	if tenant == "" {
		return empty, errors.New("workspace: no tenant in request scope")
	}
	// `WITH workspace = <expr>` replaces the ref's name entirely; the ref's
	// name is a static default. WITH values are resolved before dispatch,
	// so a path-valued expression arrives here as its value.
	if v := gjson.Get(op.Meta, "workspace"); v.Exists() {
		name = v.String()
	}
	if err := workspace.ValidateName(name); err != nil {
		return empty, err
	}
	// A malformed `secrets` block (a leaf with no `secret`, a bad format
	// template) is an authoring error like a bad name.
	refs, err := secrets.ParseRefs(op.Meta)
	if err != nil {
		return empty, err
	}

	into := boundedInto(gjson.Get(op.Meta, "into").String())
	if into == "" {
		into = workspaceDefaultInto
	}
	// The workspace belongs to the APP stack, so a web request, a WebSocket
	// session (`<stack>/_websocket`) and a mail delivery (`<stack>/_mail`)
	// all reach the same machine — the rule txco://kv already follows for
	// its namespace.
	spec := workspace.Spec{Tenant: tenant, Stack: workspace.AppStack(op.Stack), Name: name, Network: "public"}
	opID := fmt.Sprintf("%s/%d/%s", op.Stack, op.Scope, op.Name)
	rid, _ := ctx.Value(config.CtxKeyRid).(string)
	prov := pu.Workspaces.Provider().Name()
	// grantScrub is what a run grant put in the command's environment that
	// must never appear in its output: set by the exec case, read by scrub.
	var grantScrub [][]byte
	scrub := func(s string) string {
		return string(scrubValues(scrubSecrets([]byte(s), op.Secrets), grantScrub))
	}

	// A provider may serve only some tenants (workspace.TenantGate): on an
	// attached machine, only the chassis's own `_attach` stack runs commands.
	// The tenant asked about is the request's PINNED one, never a field of
	// the envelope.
	gate, gated := pu.Workspaces.Provider().(workspace.TenantGate)
	if gated && !gate.ServesTenant(tenant) {
		return workspaceFailure(into, prov, "", "not_allowed",
			"this chassis's workspace provider does not run commands for this stack", 0), nil
	}
	// The other way round: the `_attach` stack runs what an attached machine
	// is sent, and it is built into every chassis. It may use a provider
	// only where that provider says it serves it — the machine owner's. On
	// a chassis whose provider makes machines for tenants, it runs nothing.
	if tenant == workspace.AttachTenant && !gated {
		return workspaceFailure(into, prov, "", "not_allowed",
			"the _attach stack runs commands only on an attached machine", 0), nil
	}

	// `WITH grant` hands a run grant to ONE command, and `WITH sandbox` says
	// which of the grant's sandboxes to open for it. Only exec runs one: an
	// attached terminal or a connected service outlives the run it was
	// opened in, and would hold the grant's token with it.
	grant := gjson.Get(op.Meta, "grant")
	sandboxes := gjson.Get(op.Meta, "sandbox")
	if grant.Exists() && verb != "exec" {
		return workspaceFailure(into, prov, "", "bad_request",
			fmt.Sprintf("WITH grant is for exec: %s hands a run grant to no command", verb), 0), nil
	}
	if sandboxes.Exists() && !grant.Exists() {
		return workspaceFailure(into, prov, "", "bad_request",
			"WITH sandbox needs WITH grant: a sandbox is opened with a run grant", 0), nil
	}

	// Only the env channel exists for a workspace: a secret in a header or
	// body has no meaning here, and a silently ignored ref would be a
	// command running without the token it expected.
	for _, r := range refs {
		if !strings.HasPrefix(r.Path, "env.") || strings.TrimPrefix(r.Path, "env.") == "" {
			return workspaceFailure(into, prov, "", "bad_request",
				fmt.Sprintf("secrets.%s: workspace ops accept only secrets.env.<NAME>", r.Path), 0), nil
		}
	}

	switch verb {
	case "exec":
		req, err := workspaceRequest(op)
		if err != nil {
			return workspaceFailure(into, prov, "", "bad_request", err.Error(), 0), nil
		}
		// `WITH stream = true`: forward stdout to the client as the command
		// produces it (chassis/processor/stream.go) instead of returning it
		// in the envelope. For a build or a test suite that is the whole
		// point — output arrives live, and megabytes of log never ride the
		// envelope, the trace step or a continuation.
		//
		// The four refusals are each a case where streaming would be a lie:
		// a LOOP would reopen one response per pass; a promoted (async /
		// continuable) request has no client left; a secret could be split
		// across two chunks where the value scrubber cannot see it; and a
		// run with no live HTTP client has nowhere to stream to.
		streamed := gjson.Get(op.Meta, "stream").Bool()
		if streamed {
			sink := streamSinkFrom(ctx)
			switch {
			case op.Resonator.Loop != nil:
				return workspaceFailure(into, prov, "", "bad_request",
					"WITH stream cannot be combined with LOOP: each pass would reopen the same response", 0), nil
			case gjson.Get(op.Meta, "mode").Exists():
				return workspaceFailure(into, prov, "", "bad_request",
					"WITH stream cannot be combined with mode: a promoted request has no client left to stream to", 0), nil
			case len(refs) > 0:
				return workspaceFailure(into, prov, "", "bad_request",
					"WITH stream cannot be combined with secrets: a value split across two chunks could not be redacted", 0), nil
			case grant.Exists():
				return workspaceFailure(into, prov, "", "bad_request",
					"WITH stream cannot be combined with grant: a token split across two chunks could not be redacted", 0), nil
			case sink == nil:
				return workspaceFailure(into, prov, "", "bad_request",
					"WITH stream needs a live HTTP request (this run has no response stream)", 0), nil
			}
			req.StdoutTo = &workspaceStreamWriter{ctx: ctx, sink: sink, head: workspaceStreamHead(op.Input)}
		}
		if err := applyWorkspaceSecrets(refs, op.Secrets, &req); err != nil {
			return workspaceFailure(into, prov, "", "bad_request", err.Error(), 0), nil
		}
		if req.Tree != nil {
			t, code, msg := pu.stackTree(ctx, tenant, op.Stack)
			if code != "" {
				return workspaceFailure(into, prov, "", code, msg, 0), nil
			}
			req.Tree = t
		}
		if grant.Exists() {
			env, vals, code, msg := pu.handGrant(ctx, tenant, op.Stack, spec, grant, sandboxes)
			if code != "" {
				return workspaceFailure(into, prov, "", code, msg, 0), nil
			}
			if req.Env == nil {
				req.Env = map[string]string{}
			}
			// Last, so what the sandboxes set and the chassis's own
			// variables win over WITH env and secrets.env.
			for k, v := range env {
				req.Env[k] = v
			}
			grantScrub = vals
		}
		// `WITH mode = "async"`, dispatched from a suspended barrier
		// (workspace_async.go): the command is handed to its machine and
		// this op ends at once. Its result arrives later, for the op's
		// continuation, on whichever node then holds the machine's link.
		if ad := workspaceAsyncFrom(ctx); ad != nil {
			switch {
			case streamed || req.TTY:
				return workspaceFailure(into, prov, "", "bad_request",
					`mode = "async" cannot be combined with stream or tty: nothing stays to read the output`, 0), nil
			case len(refs) > 0 || grant.Exists():
				// The result arrives on another request, perhaps another
				// node, where these values are not there to redact from it.
				return workspaceFailure(into, prov, "", "bad_request",
					`mode = "async" cannot be combined with secrets or grant: their values could not be redacted from a result that arrives later`, 0), nil
			case gjson.Get(op.Meta, "detach").Bool():
				return workspaceFailure(into, prov, "", "bad_request",
					`mode = "async" already leaves the command running; drop WITH detach`, 0), nil
			}
			req.Timeout = ad.life
			// Written BEFORE the handoff, so it is there before any result
			// can arrive: where the result belongs, and who may deliver it.
			if err := ad.record(workspaceDispatch{
				Into: into, Tenant: tenant,
				WorkspaceID:  workspace.ID(spec.Tenant, spec.Stack, spec.Name),
				DispatchedAt: time.Now().UTC(),
			}); err != nil {
				return workspaceFailure(into, prov, "", "provider", "could not record the dispatch: "+err.Error(), 0), nil
			}
			start := time.Now()
			job, res, started, h, runID, err := pu.Workspaces.ExecAsync(ctx, spec, req, workspace.AsyncTicket{OPC: ad.opc, Token: ad.token})
			if h.Provider != "" {
				prov = h.Provider
			}
			wall := time.Since(start).Milliseconds()
			switch {
			case err != nil && workspaceErrorCode(err) == workspace.CodeUnknown:
				// It may have started. Nothing is recorded: the machine's own
				// report settles it, or the run's expiry does.
				ad.pending = true
				return event.Payload{Raw: `{}`, Type: event.JSON}, nil
			case err != nil:
				return workspaceFailure(into, prov, h.Ref, workspaceErrorCode(err), err.Error(), wall), nil
			case started:
				ad.started, ad.job = true, job
				return event.Payload{Raw: `{}`, Type: event.JSON}, nil
			default:
				// The machine's own stack ran it in place: this is the result.
				pu.workspaceAccount(ctx, rid, tenant, opID, wall, 0, nil, len(req.Stdin), len(res.Stdout)+len(res.Stderr))
				return workspaceSuccess(into, prov, h.Ref, runID, res, wall, false), nil
			}
		}

		// `WITH detach = true`: start the command and leave it running; the
		// answer is its job, at once. Nothing waits for it here, so WITH
		// timeout is not how long this op may take — it is the job's own
		// life, which its wrapper enforces (chassis/workspace/detach).
		if dv := gjson.Get(op.Meta, "detach"); dv.Exists() && dv.Type != gjson.Null {
			if !dv.IsBool() {
				return workspaceFailure(into, prov, "", "bad_request", "WITH detach must be a boolean", 0), nil
			}
			if dv.Bool() {
				if streamed || req.TTY {
					return workspaceFailure(into, prov, "", "bad_request",
						"WITH detach cannot be combined with stream or tty: nothing stays to read the output", 0), nil
				}
				req.Timeout, _ = pu.opMetaTimeout(op)
				start := time.Now()
				job, h, runID, err := pu.Workspaces.ExecDetached(ctx, spec, req)
				if h.Provider != "" {
					prov = h.Provider
				}
				wall := time.Since(start).Milliseconds()
				pu.workspaceAccount(ctx, rid, tenant, opID, wall, 0, err, len(req.Stdin), 0)
				if err != nil {
					return workspaceFailure(into, prov, h.Ref, workspaceErrorCode(err), scrub(err.Error()), wall), nil
				}
				return workspaceDetached(into, prov, h.Ref, runID, job, wall), nil
			}
		}
		if d, ok := ctx.Deadline(); ok {
			req.Timeout = time.Until(d)
		}
		start := time.Now()
		res, h, runID, err := pu.Workspaces.Exec(ctx, spec, req)
		if h.Provider != "" {
			// What ran it: the configured provider, or — for a name a machine
			// holds — "attached".
			prov = h.Provider
		}
		wall := res.WallMS
		if wall == 0 {
			wall = time.Since(start).Milliseconds()
		}
		pu.workspaceAccount(ctx, rid, tenant, opID, wall, res.IdleMS, err, len(req.Stdin), len(res.Stdout)+len(res.Stderr))
		res.Stdout = scrubValues(scrubSecrets(res.Stdout, op.Secrets), grantScrub)
		res.Stderr = scrubValues(scrubSecrets(res.Stderr, op.Secrets), grantScrub)
		if err != nil {
			return workspaceFailure(into, prov, h.Ref, workspaceErrorCode(err), scrub(err.Error()), wall), nil
		}
		payload := workspaceSuccess(into, prov, h.Ref, runID, res, wall, streamed)
		// `WITH checkpoint = true`: snapshot after a successful (exit 0)
		// exec — "after cloning", "after install" are the author's to
		// name. A failed checkpoint does not fail the exec: the result
		// stands and `<into>.checkpoint_error` says why.
		if gjson.Get(op.Meta, "checkpoint").Bool() && res.Exit == 0 {
			ref, _, cerr := pu.Workspaces.Checkpoint(ctx, spec, gjson.Get(op.Meta, "comment").String())
			if cerr != nil {
				payload.Raw, _ = sjson.Set(payload.Raw, into+".checkpoint_error.code", workspaceErrorCode(cerr))
				payload.Raw, _ = sjson.Set(payload.Raw, into+".checkpoint_error.message", scrub(cerr.Error()))
			} else {
				payload.Raw, _ = sjson.Set(payload.Raw, into+".checkpoint_ref", ref)
			}
		}
		return payload, nil

	case "create":
		start := time.Now()
		h, err := pu.Workspaces.Create(ctx, spec)
		wall := time.Since(start).Milliseconds()
		if err != nil {
			return workspaceFailure(into, prov, "", workspaceErrorCode(err), scrub(err.Error()), wall), nil
		}
		p := workspaceVerbDone(into, prov, "created", wall)
		p.Raw, _ = sjson.Set(p.Raw, "_txc.workspace.computer", h.Ref)
		return p, nil

	case "wake":
		start := time.Now()
		h, runID, err := pu.Workspaces.Wake(ctx, spec)
		wall := time.Since(start).Milliseconds()
		if err != nil {
			return workspaceFailure(into, prov, h.Ref, workspaceErrorCode(err), scrub(err.Error()), wall), nil
		}
		p := workspaceVerbDone(into, prov, "running", wall)
		p.Raw, _ = sjson.Set(p.Raw, "_txc.workspace.computer", h.Ref)
		p.Raw, _ = sjson.Set(p.Raw, "_txc.workspace.run", runID)
		return p, nil

	case "checkpoint":
		start := time.Now()
		ref, h, err := pu.Workspaces.Checkpoint(ctx, spec, gjson.Get(op.Meta, "comment").String())
		wall := time.Since(start).Milliseconds()
		pu.workspaceAccount(ctx, rid, tenant, opID, wall, 0, err, 0, 0)
		if err != nil {
			return workspaceFailure(into, prov, h.Ref, workspaceErrorCode(err), scrub(err.Error()), wall), nil
		}
		p := workspaceVerbDone(into, prov, "checkpointed", wall)
		p.Raw, _ = sjson.Set(p.Raw, into+".checkpoint_ref", ref)
		p.Raw, _ = sjson.Set(p.Raw, "_txc.workspace.computer", h.Ref)
		return p, nil

	case "destroy":
		start := time.Now()
		err := pu.Workspaces.Destroy(ctx, spec)
		wall := time.Since(start).Milliseconds()
		pu.workspaceAccount(ctx, rid, tenant, opID, wall, 0, err, 0, 0)
		if err != nil {
			return workspaceFailure(into, prov, "", workspaceErrorCode(err), scrub(err.Error()), wall), nil
		}
		return workspaceVerbDone(into, prov, "destroyed", wall), nil

	case "sleep":
		start := time.Now()
		err := pu.Workspaces.Sleep(ctx, spec)
		wall := time.Since(start).Milliseconds()
		if err != nil {
			return workspaceFailure(into, prov, "", workspaceErrorCode(err), scrub(err.Error()), wall), nil
		}
		return workspaceVerbDone(into, prov, "sleeping", wall), nil

	case "attach":
		return pu.execWorkspaceAttach(ctx, op, spec, name, into, prov, refs, tenant, opID, rid)

	case "connect":
		return pu.execWorkspaceConnect(ctx, op, spec, name, into, prov, refs, tenant, opID, rid)

	default:
		// Unreachable while ParseRef closes the verb vocabulary; kept so a
		// verb added to workspace.Verbs without a case here fails in-band
		// rather than silently.
		return workspaceFailure(into, prov, "", "unsupported_verb",
			fmt.Sprintf("verb %q is not supported in this version", verb), 0), nil
	}
}

// workspaceRequest reads the exec directives off the WITH clause: the base
// fields (`command`/`args`, `stdin`, `cwd`, `env`) plus the terminal
// options (`tty`, and `cols`/`rows`, which require it). The attach path
// forces a TTY on and so builds from workspaceBaseRequest directly.
func workspaceRequest(op operation.Operation) (workspace.ExecRequest, error) {
	req, err := workspaceBaseRequest(op)
	if err != nil {
		return req, err
	}
	// `tty = true` runs the command with a pseudo-terminal (stderr merges
	// into stdout); `cols`/`rows` set its geometry and mean nothing without it.
	if v := gjson.Get(op.Meta, "tty"); v.Exists() && v.Type != gjson.Null {
		if !v.IsBool() {
			return req, errors.New("WITH tty must be a boolean")
		}
		req.TTY = v.Bool()
	}
	if err := parseWorkspaceGeometry(op, &req); err != nil {
		return req, err
	}
	return req, nil
}

// workspaceBaseRequest parses the transport-neutral exec fields:
// `command` (a shell line) or `args` (an argv array), `stdin`, `cwd`
// (workspaceCwd; a cwd in the stack tree marks req.Tree), `env` (an object of
// strings).
func workspaceBaseRequest(op operation.Operation) (workspace.ExecRequest, error) {
	var req workspace.ExecRequest
	if v := gjson.Get(op.Meta, "command"); v.Exists() {
		if v.Type != gjson.String {
			return req, errors.New("WITH command must be a string")
		}
		req.Command = v.String()
	}
	if v := gjson.Get(op.Meta, "args"); v.Exists() {
		if !v.IsArray() {
			return req, errors.New("WITH args must be an array of strings")
		}
		for _, a := range v.Array() {
			req.Args = append(req.Args, a.String())
		}
	}
	if req.Command == "" && len(req.Args) == 0 {
		return req, errors.New("WITH command or args is required")
	}
	if req.Command != "" && len(req.Args) > 0 {
		return req, errors.New("WITH command and args are mutually exclusive")
	}
	if v := gjson.Get(op.Meta, "stdin"); v.Exists() {
		if v.Type == gjson.String {
			req.Stdin = []byte(v.String())
		} else {
			req.Stdin = []byte(v.Raw) // a JSON value is fed as its JSON text
		}
	}
	if v := gjson.Get(op.Meta, "cwd"); v.Exists() {
		cwd, inTree, err := workspaceCwd(v.String())
		if err != nil {
			return req, err
		}
		req.Cwd = cwd
		if inTree {
			// A mark: the processor fills it from the run's snapshot
			// (stackTree) before dispatch.
			req.Tree = &workspace.Tree{}
		}
	}
	if v := gjson.Get(op.Meta, "env"); v.Exists() {
		if !v.IsObject() {
			return req, errors.New("WITH env must be an object")
		}
		req.Env = map[string]string{}
		v.ForEach(func(k, val gjson.Result) bool {
			req.Env[k.String()] = val.String()
			return true
		})
	}
	return req, nil
}

// parseWorkspaceGeometry reads `cols`/`rows` into req. They require a TTY, so
// req.TTY must be decided first — the exec path reads it from `tty`, the
// attach path forces it on because an attachment is always a terminal.
func parseWorkspaceGeometry(op operation.Operation, req *workspace.ExecRequest) error {
	for _, key := range []string{"cols", "rows"} {
		v := gjson.Get(op.Meta, key)
		if !v.Exists() || v.Type == gjson.Null {
			continue
		}
		if !req.TTY {
			return fmt.Errorf("WITH %s needs tty = true", key)
		}
		if v.Type != gjson.Number || v.Int() < 1 || v.Int() > 65535 {
			return fmt.Errorf("WITH %s must be a number between 1 and 65535", key)
		}
		if key == "cols" {
			req.Cols = uint16(v.Int())
		} else {
			req.Rows = uint16(v.Int())
		}
	}
	return nil
}

// GrantHandoff hands a run grant to one command. The grant gateway
// implements it (chassis/server/grantgw); it is an interface here so the
// processor does not import the server.
type GrantHandoff interface {
	// ForExec opens each named sandbox of run grant grantID and returns the
	// variables the command starts with — what the sandboxes set and, where
	// the command can reach this chassis, what it needs to open more itself
	// — with the values that must never appear in its output. tenant and
	// stack are the dispatching rule's own; workspaceID is the workspace the
	// command is about to run in.
	ForExec(ctx context.Context, tenant, stack, workspaceID, grantID string, sandboxes []string) (env map[string]string, scrub [][]byte, err error)
	// ForCall signs a token for run grant grantID, for a stack called in
	// process under it (`call://<stack> WITH grant`): the callee's run
	// holds it in its context, as a node's web head would have put it
	// there, and never in an envelope. tenant and stack are the calling
	// rule's own; the grant must be live and minted by that stack. No
	// sandbox is opened: a callee gets no secret, only the standing to ask.
	ForCall(ctx context.Context, tenant, stack, grantID string) (token string, err error)
	// Decide decides one capability call made in process under a run grant
	// — the hard checks, the proposal, the tenant's `_grant` stack, the
	// verdict and the budget charge, exactly as at the capability inlet —
	// and names the run that asked, for the declaring stack's envelope.
	Decide(ctx context.Context, token, name string, input json.RawMessage) CapDecision
}

// CapDecision is the grant gateway's answer to Decide: whether the call may
// run, and, when the token named a live grant, whose run it is.
type CapDecision struct {
	Allowed     bool
	Held        bool // a rule held it for a person: txco_cap_held
	Unavailable bool // the chassis could not decide: txco_cap_unavailable
	Identified  bool // the token named a live grant (the hard checks passed)
	Reason      string
	Tenant      string // the grant's tenant, by slug
	Run, Grant  string
	Generation  int64
	Principal   struct{ ID, Kind string }
	Stack       string // the stack that minted the grant
	Workspace   string
	Trace       string
	// Decision is the id of this call's decision at the gateway (the
	// `_grant` run's request id): stamped on the answering run as
	// `@cap.decision`, so the request a stack recorded while deciding and
	// the result it records while answering can be joined exactly.
	Decision string
}

// handGrant resolves `WITH grant` and `WITH sandbox` for an exec: the
// variables to add to the command's environment and the values to keep out
// of its output, or an in-band error code and message.
//
// The sandboxes are opened HERE, so the push form works wherever the
// command runs: the values travel in the exec, as secrets.env values do,
// and so does the token (TXCO_RUN_GRANT) — on this machine it opens more
// sandboxes over the socket (`txco sandbox`); on another it is what a node
// presents to its parent's capability inlet (`cap://`). Only the socket
// and the binary stay behind on a provider whose commands run elsewhere:
// nothing there could use them.
func (pu *Unit) handGrant(ctx context.Context, tenant, stack string, spec workspace.Spec, grant, sandboxes gjson.Result) (map[string]string, [][]byte, string, string) {
	if grant.Type != gjson.String || grant.String() == "" {
		return nil, nil, "bad_request", "WITH grant must be a run grant's id, from txco://delegate/mint"
	}
	names, err := sandboxNames(sandboxes)
	if err != nil {
		return nil, nil, "bad_request", err.Error()
	}
	if pu.Grants == nil {
		return nil, nil, "grant_unavailable",
			"this node hands out no run grants: it opened no identity store (see the chassis log)"
	}
	env, vals, err := pu.Grants.ForExec(ctx, tenant, stack, workspace.ID(tenant, spec.Stack, spec.Name), grant.String(), names)
	if err != nil {
		return nil, nil, "grant_refused", err.Error()
	}
	if reach, ok := pu.Workspaces.Provider().(workspace.GrantReacher); !ok || !reach.ReachesGrants() {
		// The command cannot reach the socket: it keeps the run's name and
		// the token, and not the socket or the binary.
		delete(env, grantwire.EnvSocket)
		delete(env, grantwire.EnvBin)
	}
	return env, vals, "", ""
}

// sandboxNames reads `WITH sandbox`: one name, or a list of them.
func sandboxNames(v gjson.Result) ([]string, error) {
	var names []string
	switch {
	case !v.Exists() || v.Type == gjson.Null:
		return nil, nil
	case v.Type == gjson.String:
		names = []string{v.String()}
	case v.IsArray():
		for _, e := range v.Array() {
			if e.Type != gjson.String {
				return nil, errors.New("WITH sandbox must be a sandbox name or an array of them")
			}
			names = append(names, e.String())
		}
	default:
		return nil, errors.New("WITH sandbox must be a sandbox name or an array of them")
	}
	if len(names) == 0 {
		return nil, errors.New("WITH sandbox names no sandbox")
	}
	for _, n := range names {
		if !sandbox.ValidName(n) {
			return nil, fmt.Errorf("WITH sandbox: %q is not a sandbox name (a name matching [a-z][a-z0-9_-]*, at most 64 chars)", n)
		}
	}
	return names, nil
}

// applyWorkspaceSecrets copies each `secrets.env.<NAME>` ref's materialized
// cleartext into req.Env[NAME], honoring `format`. A ref whose secret is
// absent from the bag is an optional secret the store could not supply
// (the splice already failed the op for a required one): it is skipped, so
// the command sees the variable unset and decides what absence means.
func applyWorkspaceSecrets(refs []secrets.Ref, bag secrets.SecretBag, req *workspace.ExecRequest) error {
	for _, r := range refs {
		name := strings.TrimPrefix(r.Path, "env.")
		cleartext, ok := bag.Get(r.Secret)
		if !ok {
			if r.Optional {
				continue
			}
			return fmt.Errorf("secret %q not materialized into op.Secrets (processor splice bug?)", r.Secret)
		}
		value := string(cleartext)
		if r.Format != "" {
			v, err := secrets.Substitute(r.Format, cleartext)
			if err != nil {
				return fmt.Errorf("secret %q format: %w", r.Secret, err)
			}
			value = v
		}
		if req.Env == nil {
			req.Env = map[string]string{}
		}
		req.Env[name] = value
	}
	return nil
}

// workspaceErrorCode maps a transport/provider error to the in-band code.
func workspaceErrorCode(err error) string {
	var we *workspace.Error
	switch {
	case errors.As(err, &we):
		return we.Code
	case errors.Is(err, workspace.ErrTimeout), errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, workspace.ErrNotAllowed):
		return "not_allowed"
	default:
		return "provider"
	}
}

// workspaceStamp writes the chassis-authored provenance under
// `_txc.workspace.*`. The sandbox never produces envelope JSON (its
// output is a string under `into`), so these fields are trusted by
// construction; the output sanitizer lets them through for transport
// "workspace" only (see sanitizeAuthorOutputFor).
func workspaceStamp(raw, provider, computer, run string, wallMS int64) string {
	raw, _ = sjson.Set(raw, "_txc.workspace.provider", provider)
	if computer != "" {
		raw, _ = sjson.Set(raw, "_txc.workspace.computer", computer)
	}
	if run != "" {
		raw, _ = sjson.Set(raw, "_txc.workspace.run", run)
	}
	raw, _ = sjson.Set(raw, "_txc.workspace.duration_ms", wallMS)
	return raw
}

func workspaceSuccess(into, provider, computer, run string, res workspace.ExecResult, wallMS int64, streamed bool) event.Payload {
	b := jsonx.NewObject()
	b.Set("exit", res.Exit)
	if res.Recreated {
		// The workspace was gone at the provider (deleted out of band) and
		// this command ran in a fresh one — say so, because the files from
		// before are not there.
		b.Set("recreated", true)
	}
	if streamed {
		// The bytes went to the client, not into the envelope. Report how
		// many so a rule can still gate on "did it produce anything", and
		// say plainly that `stdout` is absent by design.
		b.Set("stdout_streamed", true)
		b.Set("stdout_bytes", res.StdoutBytes)
	} else {
		b.Set("stdout", string(res.Stdout))
		b.Set("stdout_truncated", res.StdoutTruncated)
	}
	b.Set("stderr", string(res.Stderr))
	b.Set("stderr_truncated", res.StderrTruncated)
	raw, err := sjson.SetRaw("{}", into, b.String())
	if err != nil {
		raw = "{}"
	}
	raw = workspaceStamp(raw, provider, computer, run, wallMS)
	raw, _ = sjson.Set(raw, "_txc.workspace.exit", res.Exit)
	return event.Payload{Raw: raw, Type: event.JSON}
}

// workspaceDetached is the answer to `exec WITH detach = true`: the job the
// command was left running in. Its exit is not here; it is on the machine,
// in the job's directory, when the job ends.
func workspaceDetached(into, provider, computer, run string, job workspace.DetachedJob, wallMS int64) event.Payload {
	b := jsonx.NewObject()
	b.Set("detached", true)
	b.Set("job", job.ID)
	b.Set("started_at", job.StartedAt.UTC().Format(time.RFC3339))
	raw, err := sjson.SetRaw("{}", into, b.String())
	if err != nil {
		raw = "{}"
	}
	return event.Payload{Raw: workspaceStamp(raw, provider, computer, run, wallMS), Type: event.JSON}
}

func workspaceVerbDone(into, provider, state string, wallMS int64) event.Payload {
	raw, err := sjson.Set("{}", into+".state", state)
	if err != nil {
		raw = "{}"
	}
	return event.Payload{Raw: workspaceStamp(raw, provider, "", "", wallMS), Type: event.JSON}
}

// workspaceFailure is the in-band shape for a transport/provider failure:
// `<into>: {}` so downstream paths resolve, plus top-level
// `workspace.error {code, message}` (not under _txc, so a rule can gate on
// it the way it gates on chat.error).
func workspaceFailure(into, provider, computer, code, message string, wallMS int64) event.Payload {
	raw, err := sjson.SetRaw("{}", into, "{}")
	if err != nil {
		raw = "{}"
	}
	raw, _ = sjson.Set(raw, "workspace.error.code", code)
	raw, _ = sjson.Set(raw, "workspace.error.message", message)
	return event.Payload{Raw: workspaceStamp(raw, provider, computer, "", wallMS), Type: event.JSON}
}

// workspaceAccount emits the usage event (src="workspace") and charges
// wall-clock fuel, mirroring ExecCompute. Charged regardless of err so a
// slow failure still bills its time.
//
// idleMS is machine time beside the command's own: what the provider keeps
// the machine up for on this command's account (workspace.ExecResult.IdleMS,
// 0 for every op but a command on a provider with a warm window). It is
// charged at the same rate as the command's time, in the same sum, and is
// not in the usage event's duration, which stays the command's own.
func (pu *Unit) workspaceAccount(ctx context.Context, rid, tenant, opID string, wallMS, idleMS int64, err error, bytesIn, bytesOut int) {
	if pu.Usage != nil {
		status := "ok"
		if err != nil {
			status = "error"
		}
		pu.Usage.WriteEvent(usage.UsageEvent{
			RID:        rid,
			Tenant:     tenant,
			Src:        "workspace",
			Stack:      opID,
			DurationMS: wallMS,
			Status:     status,
			BytesIn:    bytesIn,
			BytesOut:   bytesOut,
			Allowance:  AllowanceScope(ctx),
		})
	}
	if idleMS < 0 {
		idleMS = 0
	}
	_ = addFuel(ctx, workspaceFuel(max(wallMS, 0)+idleMS), opID)
}

// workspaceFuel is the wall-clock charge for one accounted workspace op:
// 1 fuel per started 100 ms period (10 per second), never less than 1 —
// 0 ms → 1, 100 ms → 1, 101 ms → 2, 1 s → 10, 5 minutes → 3 000.
func workspaceFuel(wallMS int64) int64 {
	if wallMS <= 0 {
		return fuelCostWorkspacePerPeriod
	}
	periods := (wallMS + workspaceFuelPeriodMS - 1) / workspaceFuelPeriodMS
	if periods < 1 {
		periods = 1
	}
	return periods * fuelCostWorkspacePerPeriod
}

// workspaceStreamWriter forwards one command's stdout to the request's
// response stream. The provider writes to it as bytes arrive (a pipe read
// locally, a WebSocket frame on the fleet), so each write becomes a body
// chunk the response writer flushes. head is the status + headers snapshot the sink
// emits once, before the first chunk.
//
// A send failure — the client went away, so the response writer stopped receiving —
// is returned to the provider, which stops copying; the op's context is
// already cancelled in that case, so the command is killed by the normal
// path.
type workspaceStreamWriter struct {
	ctx  context.Context
	sink *streamSink
	head string
	err  error
}

func (w *workspaceStreamWriter) Write(p []byte) (int, error) {
	if w.err != nil {
		return 0, w.err
	}
	if err := w.sink.Write(w.ctx, w.head, p); err != nil {
		w.err = err
		return 0, err
	}
	return len(p), nil
}

// workspaceStreamHead builds the StreamHead envelope for a streamed exec:
// the response status and headers the pipeline has shaped so far (a rule may
// `SET @web.res.status` / headers before the EXEC), defaulting to 200 with a
// plain-text content type — a command's stdout is bytes, not JSON. Any body
// already staged is dropped from the head: the body of a streamed response
// is the chunks.
func workspaceStreamHead(input string) string {
	head := "{}"
	if res := gjson.Get(input, "_txc.web.res"); res.Exists() && res.IsObject() {
		if merged, err := sjson.SetRaw(head, "_txc.web.res", res.Raw); err == nil {
			head = merged
		}
	}
	head, _ = sjson.Delete(head, "_txc.web.res.body")
	if !gjson.Get(head, "_txc.web.res.status").Exists() {
		head, _ = sjson.Set(head, "_txc.web.res.status", 200)
	}
	if !gjson.Get(head, "_txc.web.res.headers.content-type").Exists() {
		head, _ = sjson.Set(head, "_txc.web.res.headers.content-type.0", "text/plain; charset=utf-8")
	}
	return head
}
