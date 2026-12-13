package processor

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/tidwall/gjson"
	"go.uber.org/zap"

	"github.com/loremlabs/thanks-computer/chassis/config"
	"github.com/loremlabs/thanks-computer/chassis/dbcache"
	"github.com/loremlabs/thanks-computer/chassis/event"
)

// holdHandler is an op that waits to be let go and then answers its input.
type holdHandler struct {
	started chan struct{}
	release chan struct{}
}

func (h holdHandler) Route(_ context.Context, _ string, in, _ []byte) (event.Payload, error) {
	h.started <- struct{}{}
	<-h.release
	return event.Payload{Raw: string(in), Type: event.JSON}, nil
}

// newReloadingUnit is a test Unit whose rules come through a real dbcache:
// a source database on disk, a mirror loaded from it, and Reload to swap in
// the next. The superseded mirror closes 50 ms after a swap, plus 100 ms
// when a request held it. Answers the Unit and the source to write rules to.
func newReloadingUnit(t *testing.T) (*Unit, *sql.DB) {
	t.Helper()
	t.Cleanup(dbcache.SupersededCloseTiming(50*time.Millisecond, 100*time.Millisecond))

	pu, _ := newTestUnit(t)
	pu.Conf.OpTimeout = "30s"
	src, err := sql.Open("sqlite3", filepath.Join(t.TempDir(), "runtime.db"))
	if err != nil {
		t.Fatalf("open source: %v", err)
	}
	t.Cleanup(func() { src.Close() })
	if _, err := src.Exec(`CREATE TABLE ops (stack TEXT, scope INTEGER, name TEXT NOT NULL DEFAULT '', txcl TEXT, mock_req TEXT, mock_res TEXT, tenant_id TEXT, UNIQUE(stack, scope, txcl, tenant_id));
		CREATE TABLE tenants (tenant_id TEXT PRIMARY KEY, slug TEXT NOT NULL UNIQUE, name TEXT, created_at TEXT, revoked_at TEXT);
		INSERT INTO tenants (tenant_id, slug, name, created_at) VALUES ('tnt_acme', 'acme', 'acme', ''), ('tnt_other', 'other', 'other', '');`); err != nil {
		t.Fatalf("source schema: %v", err)
	}
	ctx, stop := context.WithCancel(context.Background())
	t.Cleanup(stop)
	dbc, err := dbcache.New(config.Config{}, zap.NewNop(), ctx, src)
	if err != nil {
		t.Fatalf("dbcache.New: %v", err)
	}
	pu.Dbc = dbc
	return pu, src
}

func seedPinOp(t *testing.T, src *sql.DB, tenantID, stack string, scope int, name, rule string) {
	t.Helper()
	if _, err := src.Exec(
		`INSERT INTO ops (tenant_id, stack, scope, name, txcl, mock_req, mock_res) VALUES (?, ?, ?, ?, ?, '', '')`,
		tenantID, stack, scope, name, rule); err != nil {
		t.Fatalf("seed op %s/%d: %v", stack, scope, err)
	}
}

func reload(t *testing.T, pu *Unit) {
	t.Helper()
	if err := pu.Dbc.Reload(); err != nil {
		t.Fatalf("reload: %v", err)
	}
}

// waitClosed waits for a superseded mirror to be closed.
func waitClosed(t *testing.T, db *sql.DB) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for db.Ping() == nil {
		if time.Now().After(deadline) {
			t.Fatal("the superseded mirror was never closed")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func frozenCopies(pu *Unit) int {
	pu.frozenMu.Lock()
	defer pu.frozenMu.Unlock()
	return len(pu.frozen)
}

// TestRunOutlivesItsSupersededMirror is the run of 2026-12-13: a request
// in the middle of a long op when a stack is activated, and still in it
// when the mirror it began on is closed. Its next stage must resolve, and
// against the rules the request began with. Until the pin (opstack_pin.go)
// the request kept the mirror's own handle and failed here with
// "sql: database is closed".
func TestRunOutlivesItsSupersededMirror(t *testing.T) {
	pu, src := newReloadingUnit(t)
	h := holdHandler{started: make(chan struct{}, 4), release: make(chan struct{})}
	pu.Handle([]byte("txco://hold-stub"), h)

	seedPinOp(t, src, "tnt_acme", "long", 0, "hold", `EXEC "txco://hold-stub"`)
	seedPinOp(t, src, "tnt_acme", "long", 100, "say", `EMIT .saw = "old"`)
	reload(t, pu)
	began := pu.Dbc.Snapshot()

	resCh := make(chan event.Payload, 1)
	runErr := make(chan error, 1)
	go func() {
		runErr <- pu.Run(context.Background(), `{"_txc":{"tenant":"acme"}}`, "long/0", resCh)
	}()
	<-h.started
	if n := pu.Dbc.Holders(began); n != 1 {
		t.Fatalf("holders of the mirror a request began on = %d, want 1", n)
	}

	// Someone activates a stack: the rules change and the mirror is swapped.
	if _, err := src.Exec(`UPDATE ops SET txcl = 'EMIT .saw = "new"' WHERE stack = 'long' AND scope = 100`); err != nil {
		t.Fatalf("change the rule: %v", err)
	}
	reload(t, pu)
	waitClosed(t, began)
	if n := frozenCopies(pu); n != 1 {
		t.Fatalf("private copies while the request runs = %d, want 1", n)
	}

	close(h.release)
	if err := <-runErr; err != nil {
		t.Fatalf("the run failed after its mirror was closed: %v", err)
	}
	res := <-resCh
	if res.Type == event.ErrorStr {
		t.Fatalf("the run answered an error: %s", res.Raw)
	}
	if got := gjson.Get(res.Raw, "saw").String(); got != "old" {
		t.Fatalf("saw = %q, want the rule the request began with; body=%s", got, res.Raw)
	}
	if n := frozenCopies(pu); n != 0 {
		t.Fatalf("private copies after the request ended = %d, want 0", n)
	}
	if n := pu.Dbc.Holders(pu.Dbc.Snapshot()); n != 0 {
		t.Fatalf("holders after the request ended = %d, want 0", n)
	}

	// A request that begins now is served the new rule. The op's channel is
	// closed, so it passes straight through.
	after := runOne(t, pu, `{"_txc":{"tenant":"acme"}}`, "long/0")
	if got := gjson.Get(after.Raw, "saw").String(); got != "new" {
		t.Fatalf("a later request saw %q, want the new rule; body=%s", got, after.Raw)
	}
}

// TestRequestsOfOneTenantShareOneCopy: two requests of a tenant that were
// on one mirror when it retired read one private copy, kept until the last
// of them ends. A request of another tenant gets its own, holding only its
// own tenant's rules.
func TestRequestsOfOneTenantShareOneCopy(t *testing.T) {
	pu, src := newReloadingUnit(t)
	seedPinOp(t, src, "tnt_acme", "site", 0, "a", `EMIT .who = "acme"`)
	seedPinOp(t, src, "tnt_other", "site", 0, "o", `EMIT .who = "other"`)
	reload(t, pu)
	began := pu.Dbc.Snapshot()

	a1, a2, o := pu.pinOpstack(), pu.pinOpstack(), pu.pinOpstack()
	a1.setTenant("acme")
	a2.setTenant("acme")
	o.setTenant("other")
	if a1.handle() != began || o.handle() != began {
		t.Fatal("a new pin does not read the live mirror")
	}

	reload(t, pu)
	waitClosed(t, began)

	if a1.handle() == nil || a1.handle() == began || a1.handle() != a2.handle() {
		t.Fatalf("two requests of one tenant: copy=%v shared=%v", a1.handle() != nil && a1.handle() != began, a1.handle() == a2.handle())
	}
	if o.handle() == nil || o.handle() == a1.handle() {
		t.Fatal("another tenant's request reads the first tenant's copy")
	}
	if n := frozenCopies(pu); n != 2 {
		t.Fatalf("private copies = %d, want 2", n)
	}
	var n int
	if err := o.handle().QueryRow(`SELECT count(*) FROM ops`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("another tenant's copy holds %d rules (err %v), want its own 1", n, err)
	}

	ctx := context.WithValue(WithTenant(context.Background(), "acme"), ctxKeyOpstackSnap, a1)
	ops, err := pu.OpsForStage(ctx, "site/0")
	if err != nil || len(ops) != 1 {
		t.Fatalf("lookup through a moved pin: %d ops, err %v", len(ops), err)
	}

	shared := a1.handle()
	a1.release()
	if err := shared.Ping(); err != nil {
		t.Fatalf("the shared copy closed while a request still reads it: %v", err)
	}
	if a1.handle() != nil {
		t.Fatal("a released pin still names a database")
	}
	a2.release()
	a2.release()
	if shared.Ping() == nil {
		t.Fatal("the shared copy is still open after its last request ended")
	}
	o.release()
	if n := frozenCopies(pu); n != 0 {
		t.Fatalf("private copies after every request ended = %d, want 0", n)
	}
}

// TestPinWithNothingToCopyReadsTheLiveMirror: a request with no tenant, one
// whose tenant has no rules, and one that ended before its mirror retired
// are never left naming a closed database.
func TestPinWithNothingToCopyReadsTheLiveMirror(t *testing.T) {
	pu, src := newReloadingUnit(t)
	seedPinOp(t, src, "tnt_acme", "site", 0, "a", `EMIT .who = "acme"`)
	reload(t, pu)
	began := pu.Dbc.Snapshot()

	untenanted, empty, ended := pu.pinOpstack(), pu.pinOpstack(), pu.pinOpstack()
	empty.setTenant("other")
	ended.setTenant("acme")
	ended.release()

	reload(t, pu)
	waitClosed(t, began)
	live := pu.Dbc.Snapshot()

	for name, p := range map[string]*opstackPin{"no tenant": untenanted, "no rules": empty, "ended": ended} {
		if p.handle() != nil {
			t.Errorf("%s: the pin names a database of its own", name)
		}
		ctx := context.WithValue(context.Background(), ctxKeyOpstackSnap, p)
		if got := pu.opstackDB(ctx); got != live {
			t.Errorf("%s: lookups do not read the live mirror", name)
		}
	}
	if n := frozenCopies(pu); n != 0 {
		t.Fatalf("private copies = %d, want 0", n)
	}
	untenanted.release()
	empty.release()
}
