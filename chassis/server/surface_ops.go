package server

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
	"go.uber.org/zap"

	"github.com/loremlabs/thanks-computer/chassis/attach"
	"github.com/loremlabs/thanks-computer/chassis/event"
	"github.com/loremlabs/thanks-computer/chassis/hxid"
	"github.com/loremlabs/thanks-computer/chassis/operation"
	"github.com/loremlabs/thanks-computer/chassis/processor"
	websocketp "github.com/loremlabs/thanks-computer/chassis/server/personality/websocket"
	"github.com/loremlabs/thanks-computer/chassis/surface"
	"github.com/loremlabs/thanks-computer/chassis/usage"
	"github.com/loremlabs/thanks-computer/chassis/workspace"
)

// Shared screens (txco://surface/{redeem,attach}): how a WebSocket session
// becomes one end of a share (chassis/surface). Two steps, because the
// two things a stack can see never meet in one run: the upgrade request
// has the headers, where the ticket travels, and only a message run can
// bind something to the session.
//
//   - redeem, in the upgrade's run, spends the ticket (a header, so it is
//     redacted from the run's trace, and a WITH value, which no trace
//     records) and keeps what it granted for that session id. A stack
//     accepts the upgrade only if this succeeded.
//   - attach, in the session's first message run, binds the session to
//     its end of the share. It takes no arguments: what was granted is
//     the chassis's to remember, not the client's or the stack's to say.
//
// From then on the session's frames move through the hub with no run.
// Both fail closed: with no hub on the node, or nothing installed in it
// that grants shares, every call is refused.

// surfaceMeterEvery is how often a bound session's bytes are put on a
// usage event.
const surfaceMeterEvery = time.Minute

type surfaceDeps struct {
	hub   *surface.Hub
	reg   *attach.Registry
	usage usage.Sink
	node  string
	log   *zap.Logger
	every time.Duration // surfaceMeterEvery, or less in tests
}

func surfaceErr(into, code, msg string) event.Payload {
	raw, _ := sjson.Set(`{}`, into+".error.code", code)
	raw, _ = sjson.Set(raw, into+".error.message", msg)
	return event.Payload{Raw: raw, Type: event.JSON}
}

// surfacePrelude is what both ops need first: the tenant, and something
// here that grants shares.
func surfacePrelude(ctx context.Context, d surfaceDeps) (tenant, into string, grants surface.Grants, errPayload event.Payload, ok bool) {
	into = intoPath([]byte(operation.MetaFromContext(ctx)), "_surface")
	if tenant = processor.TenantScope(ctx); tenant == "" {
		return "", into, nil, surfaceErr(into, "txco_surface_no_tenant", "no tenant in request scope"), false
	}
	if d.hub == nil || d.reg == nil {
		return "", into, nil, surfaceErr(into, "txco_surface_disabled", "screens can't be shared through this node"), false
	}
	if grants = d.hub.Grants(); grants == nil {
		return "", into, nil, surfaceErr(into, "txco_surface_disabled",
			"nothing on this node grants shares (the irc personality does, where it runs)"), false
	}
	return tenant, into, grants, event.Payload{}, true
}

// surfaceRedeem spends a ticket in the run of a WebSocket upgrade request
// and keeps what it granted for the session the upgrade would open.
func surfaceRedeem(ctx context.Context, d surfaceDeps, in []byte) (event.Payload, error) {
	tenant, into, grants, ep, ok := surfacePrelude(ctx, d)
	if !ok {
		return ep, nil
	}
	sid := gjson.GetBytes(in, "_txc.websocket.session.id").String()
	if processor.SourceScope(ctx) != "http" || !gjson.GetBytes(in, "_txc.websocket.upgrade").Bool() || sid == "" {
		return surfaceErr(into, "txco_surface_not_upgrade",
			"redeem only applies inside the run of a WebSocket upgrade request (@websocket.upgrade == true)"), nil
	}
	// The ticket, or an Authorization header's value: `Bearer <ticket>`.
	ticket := gjson.GetBytes([]byte(operation.MetaFromContext(ctx)), "ticket")
	token := ""
	switch f := strings.Fields(ticket.String()); {
	case len(f) == 2 && strings.EqualFold(f[0], "bearer"):
		token = f[1]
	case len(f) == 1 && !strings.EqualFold(f[0], "bearer"):
		token = f[0]
	}
	if ticket.Type != gjson.String || token == "" {
		return surfaceErr(into, "txco_surface_bad_argument", "`ticket` must be the ticket, or an Authorization header's `Bearer <ticket>`"), nil
	}
	g, err := grants.Redeem(ctx, tenant, token)
	if err != nil {
		// One answer whatever was wrong with it; the log has no token.
		d.log.Info("surface: ticket refused", zap.String("tenant", tenant), zap.String("sid", sid), zap.Error(err))
		return surfaceErr(into, "txco_surface_refused", "that ticket grants nothing"), nil
	}
	if err := d.hub.Hold(tenant, sid, g); err != nil {
		return surfaceErr(into, "txco_surface_busy", err.Error()), nil
	}
	raw, _ := sjson.Set(`{}`, into+".granted", true)
	raw, _ = sjson.Set(raw, into+".verb", g.Verb)
	raw, _ = sjson.Set(raw, into+".room", g.Room)
	raw, _ = sjson.Set(raw, into+".account", g.Account)
	if g.Of != "" {
		raw, _ = sjson.Set(raw, into+".of", g.Of)
	}
	return event.Payload{Raw: raw, Type: event.JSON}, nil
}

// surfaceAttach binds the session to the end of a share its upgrade was
// granted. It runs in a message run of that session, as the personality
// only looks for a new binding after one.
func surfaceAttach(ctx context.Context, d surfaceDeps, in []byte) (event.Payload, error) {
	tenant, into, grants, ep, ok := surfacePrelude(ctx, d)
	if !ok {
		return ep, nil
	}
	sid := gjson.GetBytes(in, "_txc.websocket.session.id").String()
	if processor.SourceScope(ctx) != websocketp.Source || sid == "" {
		return surfaceErr(into, "txco_surface_not_session_run", "attach only applies inside a websocket session's run"), nil
	}
	if _, bound := d.reg.Lookup(tenant, sid); bound {
		return surfaceErr(into, "txco_surface_already_attached", "this session already has an attachment"), nil
	}
	g, ok := d.hub.Take(tenant, sid)
	if !ok {
		return surfaceErr(into, "txco_surface_no_grant", "this session's upgrade redeemed no ticket, or too long ago"), nil
	}

	var conn attach.Conn
	var end func(reason string)
	var err error
	switch g.Verb {
	case surface.VerbShare:
		var pub *surface.Pub
		if pub, err = d.hub.Share(ctx, g); err == nil {
			conn, end = pub, pub.End
		}
	case surface.VerbWatch:
		var sub *surface.Sub
		if sub, err = d.hub.Watch(ctx, g); err == nil {
			conn, end = sub, sub.End
		}
	default:
		err = surface.ErrNoGrant
	}
	switch {
	case err == nil:
	case errors.Is(err, surface.ErrNotSharing):
		return surfaceErr(into, "txco_surface_not_sharing", "they aren't sharing a screen there"), nil
	case errors.Is(err, surface.ErrFull):
		return surfaceErr(into, "txco_surface_full", "that screen has as many watchers as it may"), nil
	case errors.Is(err, surface.ErrTooMany):
		return surfaceErr(into, "txco_surface_too_many", "this account is sharing as many screens as it may"), nil
	case errors.Is(err, surface.ErrAllowance):
		return surfaceErr(into, "txco_surface_allowance", "this account has shared as much as it may today"), nil
	default:
		d.log.Warn("surface: attach failed", zap.String("tenant", tenant), zap.String("sid", sid), zap.Error(err))
		return surfaceErr(into, "txco_surface_error", "the share could not be started; try again"), nil
	}

	// The app's stack, not the `_websocket` inlet the message ran in: what
	// a share costs is the app's, as a workspace attachment's is.
	stack := gjson.GetBytes(in, "_txc.stack").String()
	if stack == "" {
		stack = gjson.GetBytes(in, "_txc.route.stack").String()
	}
	stack = workspace.AppStack(stack)
	att := attach.New(ctx, attach.Params{
		ID: "srf_" + hxid.NewTimeSort().String(), Tenant: tenant, AppStack: stack, Kind: attach.KindSurface,
		SessionID: sid, NodeID: d.node, StartedAt: time.Now().UTC(),
	})
	att.Conn = conn
	// From here the grant is watched: the moment its account is no longer
	// in the room, the end says why and the binding closes. The watch is
	// set before the bind and looked at after, so a removal at any point
	// either stops the bind or closes what was bound.
	stop, err := grants.Watch(ctx, g, func(reason string) {
		end(reason)
		att.Close(reason)
	})
	if err != nil {
		att.Close("error")
		d.log.Warn("surface: watching a grant", zap.String("tenant", tenant), zap.String("sid", sid), zap.Error(err))
		return surfaceErr(into, "txco_surface_error", "the share could not be started; try again"), nil
	}
	context.AfterFunc(att.Context(), stop)
	if err := d.reg.Bind(att); err != nil {
		att.Close("not bound")
		if errors.Is(err, attach.ErrAlreadyBound) {
			return surfaceErr(into, "txco_surface_already_attached", "this session already has an attachment"), nil
		}
		return surfaceErr(into, "txco_surface_refused", "that ticket grants nothing"), nil
	}
	if att.Closed() {
		d.reg.UnbindIf(att)
		return surfaceErr(into, "txco_surface_refused", "that ticket grants nothing"), nil
	}
	go d.meter(att, stack+"/surface/"+g.Verb)

	raw, _ := sjson.Set(`{}`, into+".attached", true)
	raw, _ = sjson.Set(raw, into+".verb", g.Verb)
	raw, _ = sjson.Set(raw, into+".room", g.Room)
	raw, _ = sjson.Set(raw, into+".account", g.Account)
	if g.Of != "" {
		raw, _ = sjson.Set(raw, into+".of", g.Of)
	}
	return event.Payload{Raw: raw, Type: event.JSON}, nil
}

// meter puts a bound session's bytes on a usage event, each interval and
// when it ends. A share has no run to be counted in after the one that
// bound it, so this is its whole billing record: what it moved, at the
// rate a TCP stream's bytes and a blob's pay, with fractions carried.
func (d surfaceDeps) meter(att *attach.Attachment, opID string) {
	if d.usage == nil {
		return
	}
	every := d.every
	if every <= 0 {
		every = surfaceMeterEvery
	}
	t := time.NewTicker(every)
	defer t.Stop()
	const mib = int64(1) << 20
	var prevIn, prevOut, carry int64
	last := time.Now()
	slice := func() {
		in, out := att.BytesIn.Load(), att.BytesOut.Load()
		now := time.Now()
		if in == prevIn && out == prevOut {
			last = now
			return // a share nobody is watching moves nothing and costs nothing
		}
		carry += (in - prevIn + out - prevOut) * processor.FuelCostBlobPerMiB
		fuel := carry / mib
		carry -= fuel * mib
		d.usage.WriteEvent(usage.UsageEvent{
			RID: att.ID, Tenant: att.Tenant, Src: "surface", Stack: opID,
			DurationMS: now.Sub(last).Milliseconds(), Status: "ok",
			BytesIn: int(in - prevIn), BytesOut: int(out - prevOut),
			Fuel: fuel, Billable: true, Allowance: processor.AllowanceScope(att.Context()),
		})
		prevIn, prevOut, last = in, out, now
	}
	for {
		select {
		case <-att.Context().Done():
			slice()
			return
		case <-t.C:
			slice()
		}
	}
}
