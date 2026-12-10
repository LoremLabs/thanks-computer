package admin

import (
	"context"
	"database/sql"
	"errors"
)

// ErrGateCannotPublish is SetGate's refusal on a node that consumes the control
// feed (--feed-source) and has no producer (--feed-sink): a gate set here
// would never reach the rest of the fleet.
var ErrGateCannotPublish = errors.New("admin: this node follows the control feed but cannot publish to it, so a gate set here would not reach the fleet")

// followsFeed reports whether this node takes its control state from a fleet
// feed, as opposed to a single node that is its own source of truth.
func (c *Controller) followsFeed() bool {
	s := c.pu.Conf.FeedSource
	return s != "" && s != "nop"
}

// SetGate engages or releases the programmatic admission gate for a tenant,
// identified by slug — the identity background services see in usage data (the
// envelope `_txc.tenant`). It owns the `suspended` column exclusively (operator
// disable owns `enabled`) and routes through applyRuntimeRow so the full-row
// write + fleet emit + dbcache reload is reused, never a partial row. Unknown
// or revoked slugs are a no-op (the caller logs). This makes *Controller
// satisfy bgservice.Gate, which is injected into background services at boot.
//
// A node that follows the control feed but cannot publish to it refuses, with
// ErrGateCannotPublish. On such a node the write would land in the shared row
// and reach no other node: the web tier would go on serving a gated tenant, or
// refusing a released one, until an unrelated event made it reload. Seen on
// the hosted fleet 2026-12-10, where a source-only DNS node won a credit tick
// and a 402 took twelve minutes to reach the web tier. The caller treats the
// error as "not done" and retries, so a node that can publish makes the change.
func (c *Controller) SetGate(ctx context.Context, slug string, suspended bool, denyStatus int, denyReason string) error {
	if c.followsFeed() && !c.fleetEnabled() {
		return ErrGateCannotPublish
	}
	var tenantID string
	err := c.pu.RuntimeDB.QueryRowContext(ctx,
		c.rb(`SELECT tenant_id FROM tenants WHERE slug = ? AND revoked_at IS NULL`), slug).Scan(&tenantID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil // unknown/revoked tenant: nothing to gate
	}
	if err != nil {
		return err
	}

	// The mutation runs on the CURRENT row under applyRuntimeRow's lock —
	// without it, a gate release racing an operator /suspend could write a
	// stale full row and silently un-suspend the tenant.
	_, err = c.applyRuntimeRow(ctx, tenantID, func(rr *runtimeRow) {
		if suspended {
			rr.Suspended, rr.DenyStatus, rr.DenyReason = 1, denyStatus, denyReason
		} else {
			rr.Suspended = 0
			rr.clearDenyIfOpen()
		}
	})
	return err
}
