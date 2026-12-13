package processor

import (
	"context"
	"database/sql"
	"sync"
	"time"

	"go.uber.org/zap"
)

// A request sees one set of rules from its first stage to its last (see
// Run). It used to do that by keeping the *sql.DB of the mirror that was
// live when it began. A reload closes a superseded mirror 30 seconds after
// the swap (dbcache.supersededDBCloseGrace), which was sized for a query of
// 250 ms. A request that was still going then failed at its next stage with
// "sql: database is closed". The mirror is one database for every tenant on
// the node, so any tenant's activation did it to every long request.
//
// An opstackPin is what a request holds now. It registers with the dbcache
// (dbcache.Hold). When its mirror is about to be closed, the pin moves to a
// private copy of its own tenant's rules, read from that mirror while it is
// still open: the same frozen opstack a suspended run resumes against
// (opstack_snapshot.go). So the request keeps the rules it began with, and
// what stays in memory is one tenant's rules for as long as the request
// lasts, not a whole mirror.

// pinMoveTimeout bounds the copy a retiring mirror's holder makes. A var so
// a test of the failure path need not wait for it.
var pinMoveTimeout = 30 * time.Second

// opstackPin is one request's hold on its rules.
type opstackPin struct {
	pu *Unit

	mu sync.Mutex
	// db is what the request's lookups read: the mirror it began on, then a
	// private copy once that mirror retired. nil means the live mirror: the
	// pin has been released, or the copy could not be made.
	db       *sql.DB
	frozen   *frozenOpstack // the private copy, when db is one
	tenant   string
	released bool
	unhold   func()
}

// pinOpstack takes the live mirror for one request. Call release when the
// request's outermost Run returns.
func (pu *Unit) pinOpstack() *opstackPin {
	p := &opstackPin{pu: pu}
	// Under the pin's lock: Hold registers p before this returns, and
	// MirrorRetiring must not see a pin that has no handle yet.
	p.mu.Lock()
	p.db, p.unhold = pu.Dbc.Hold(p)
	p.mu.Unlock()
	return p
}

// handle is the database this request's lookups read, or nil for the live
// mirror.
func (p *opstackPin) handle() *sql.DB {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.released {
		return nil
	}
	return p.db
}

// setTenant records the tenant the request is boxed into: the copy made
// when its mirror retires holds that tenant's rules and no other's.
func (p *opstackPin) setTenant(tenant string) {
	p.mu.Lock()
	p.tenant = tenant
	p.mu.Unlock()
}

// MirrorRetiring is dbcache.Holder: old, the mirror this request began on,
// is about to be closed and is still open. Move to a private copy of this
// tenant's rules. A request with no tenant (it is still in boot, which is
// milliseconds long), or one whose copy cannot be made, moves to the live
// mirror instead: newer rules, where the alternative is a closed database.
func (p *opstackPin) MirrorRetiring(old *sql.DB) {
	p.mu.Lock()
	if p.released || p.db != old {
		p.mu.Unlock()
		return
	}
	tenant := p.tenant
	p.mu.Unlock()

	// Outside the pin's lock: the request goes on reading old, which stays
	// open until this returns, while the copy is made.
	f := p.pu.freezeOpstack(old, tenant)

	p.mu.Lock()
	if p.released {
		// The request ended while the copy was being made.
		p.mu.Unlock()
		if f != nil {
			f.release()
		}
		return
	}
	if f == nil {
		p.db = nil
	} else {
		p.db, p.frozen = f.db, f
	}
	p.mu.Unlock()
}

// release ends the hold. Safe to call more than once.
func (p *opstackPin) release() {
	p.mu.Lock()
	if p.released {
		p.mu.Unlock()
		return
	}
	p.released = true
	f, unhold := p.frozen, p.unhold
	p.frozen, p.db = nil, nil
	p.mu.Unlock()
	if unhold != nil {
		unhold()
	}
	if f != nil {
		f.release()
	}
}

// frozenKey names one private copy: a tenant's rules as one mirror
// generation held them. Every request of that tenant that was on that
// generation shares the copy.
type frozenKey struct {
	mirror *sql.DB
	tenant string
}

// frozenOpstack is a private copy of one tenant's rules, counted by the
// requests reading it and closed when the last one ends.
type frozenOpstack struct {
	pu   *Unit
	key  frozenKey
	db   *sql.DB
	refs int // guarded by pu.frozenMu
}

func (f *frozenOpstack) release() {
	f.pu.frozenMu.Lock()
	f.refs--
	last := f.refs == 0
	if last && f.pu.frozen[f.key] == f {
		delete(f.pu.frozen, f.key)
	}
	f.pu.frozenMu.Unlock()
	if last {
		_ = f.db.Close()
	}
}

// freezeOpstack answers the private copy of tenant's rules as mirror holds
// them, making it if no request has asked yet. nil when there is nothing to
// copy or the copy fails; the caller then reads the live mirror.
func (pu *Unit) freezeOpstack(mirror *sql.DB, tenant string) *frozenOpstack {
	if mirror == nil || tenant == "" {
		return nil
	}
	key := frozenKey{mirror: mirror, tenant: tenant}

	// Held across the build: the holders of one generation are told one
	// after another, and the second request of a tenant must find the copy
	// the first one made, not make its own.
	pu.frozenMu.Lock()
	defer pu.frozenMu.Unlock()
	if f := pu.frozen[key]; f != nil {
		f.refs++
		return f
	}

	ctx, cancel := context.WithTimeout(context.Background(), pinMoveTimeout)
	defer cancel()
	started := time.Now()
	data, _, n, err := snapshotOpstackFrom(ctx, pu.Logger, mirror, tenant)
	if err != nil {
		pu.warn("opstack pin: rules not copied from a retiring mirror; the request moves to the live rules",
			zap.String("tenant", tenant), zap.Error(err))
		return nil
	}
	if n == 0 {
		return nil
	}
	db, err := buildSnapshotDB(data)
	if err != nil {
		pu.warn("opstack pin: private copy not built; the request moves to the live rules",
			zap.String("tenant", tenant), zap.Error(err))
		return nil
	}
	f := &frozenOpstack{pu: pu, key: key, db: db, refs: 1}
	if pu.frozen == nil {
		pu.frozen = make(map[frozenKey]*frozenOpstack)
	}
	pu.frozen[key] = f
	if pu.Logger != nil {
		pu.Logger.Info("opstack pin: a tenant's rules copied from a retiring mirror",
			zap.String("tenant", tenant), zap.Int("ops", n), zap.Int("bytes", len(data)),
			zap.Duration("took", time.Since(started)))
	}
	return f
}

func (pu *Unit) warn(msg string, fields ...zap.Field) {
	if pu.Logger != nil {
		pu.Logger.Warn(msg, fields...)
	}
}
