package scheduled

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"
	"github.com/tidwall/gjson"
	"go.uber.org/zap"

	"github.com/loremlabs/thanks-computer/chassis/admission"
	"github.com/loremlabs/thanks-computer/chassis/config"
	"github.com/loremlabs/thanks-computer/chassis/event"
	"github.com/loremlabs/thanks-computer/chassis/processor"
	sched "github.com/loremlabs/thanks-computer/chassis/scheduled"
)

// These tests change process-wide state (the drain flag, fireDispatchTimeout),
// so none of them runs in parallel.

// rig is one chassis's scheduled inlet over a real SQLite store: the
// controller, the bus it dispatches onto, and a second handle on the same
// file to read (and age) rows behind the store's back.
type rig struct {
	t     *testing.T
	c     *Controller
	store *sched.Store
	bus   chan *event.Envelope
	db    *sql.DB
}

// newRig builds a controller named "node-a". busCap is the bus's buffer: 0
// makes a dispatch wait for the test to take it.
func newRig(t *testing.T, conf config.Config, busCap int, wake <-chan struct{}) *rig {
	t.Helper()
	path := filepath.Join(t.TempDir(), "scheduled.db")
	store, err := sched.Open("sqlite", sched.Config{DBPath: path})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	db, err := sql.Open("sqlite3", "file:"+path+"?_busy_timeout=5000")
	if err != nil {
		t.Fatalf("open side handle: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	if conf.Personalities == "" {
		conf.Personalities = "scheduled"
	}
	conf.Fqdn = "node-a"
	bus := make(chan *event.Envelope, busCap)
	pu := &processor.Unit{Conf: conf, Logger: zap.NewNop(), Bus: bus}
	return &rig{t: t, c: NewController(context.Background(), pu, store, wake), store: store, bus: bus, db: db}
}

// due enqueues an event that was due a minute ago and returns its id.
func (r *rig) due(key, payload string) string {
	r.t.Helper()
	return r.at(key, payload, time.Now().Add(-time.Minute))
}

func (r *rig) at(key, payload string, when time.Time) string {
	r.t.Helper()
	id, err := r.store.Enqueue(context.Background(), "acme", key, when, json.RawMessage(payload))
	if err != nil {
		r.t.Fatalf("enqueue %s: %v", key, err)
	}
	return id
}

func (r *rig) status(id string) string {
	r.t.Helper()
	var s string
	if err := r.db.QueryRow(`SELECT status FROM scheduled_events WHERE id = ?`, id).Scan(&s); err != nil {
		if err == sql.ErrNoRows {
			return "gone"
		}
		r.t.Fatalf("status of %s: %v", id, err)
	}
	return s
}

// waitStatus waits for a row to reach a status the controller moves it to
// from another goroutine.
func (r *rig) waitStatus(id, want string) {
	r.t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		got := r.status(id)
		if got == want {
			return
		}
		if time.Now().After(deadline) {
			r.t.Fatalf("event %s is %q, want %q", id, got, want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// take returns the next envelope dispatched onto the bus.
func (r *rig) take() *event.Envelope {
	r.t.Helper()
	select {
	case env := <-r.bus:
		return env
	case <-time.After(3 * time.Second):
		r.t.Fatal("nothing was dispatched onto the bus within 3s")
		return nil
	}
}

// quiet asserts that nothing is dispatched for a short while.
func (r *rig) quiet(why string) {
	r.t.Helper()
	select {
	case env := <-r.bus:
		r.t.Fatalf("%s, but this was dispatched: %s", why, env.Payload.Raw)
	case <-time.After(100 * time.Millisecond):
	}
}

// pass runs one poll pass in the background and returns a wait for its end.
func (r *rig) pass(ctx context.Context, maxInflight int) (wait func()) {
	r.t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.c.poll(ctx, maxInflight)
	}()
	return func() {
		r.t.Helper()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			r.t.Fatal("the poll pass did not end within 3s")
		}
	}
}

func answer(env *event.Envelope, raw string) {
	env.ResCh <- event.Payload{Raw: raw, Type: event.JSON}
}

// stops asserts that Stop returns instead of hanging on its goroutine.
func (r *rig) stops() {
	r.t.Helper()
	done := make(chan struct{})
	go func() {
		r.c.Stop()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		r.t.Fatal("Stop() hung")
	}
}

// shortDispatchTimeout makes a dispatch give up after d for this test.
func shortDispatchTimeout(t *testing.T, d time.Duration) {
	t.Helper()
	was := fireDispatchTimeout
	fireDispatchTimeout = d
	t.Cleanup(func() { fireDispatchTimeout = was })
}

// TestFiresDueEvent: a due event is claimed, dispatched as a `scheduled`
// envelope that names its tenant and carries the stored payload, and marked
// done once the pipeline answers. One not yet due is left alone.
func TestFiresDueEvent(t *testing.T) {
	r := newRig(t, config.Config{}, 0, nil)
	id := r.due("welcome:alice", `{"to":"alice@example.com","step":2}`)
	later := r.at("welcome:bob", `{}`, time.Now().Add(time.Hour))

	wait := r.pass(context.Background(), 4)
	env := r.take()

	if env.Src != "scheduled" {
		t.Errorf("envelope.Src = %q, want \"scheduled\"", env.Src)
	}
	raw := env.Payload.Raw
	for path, want := range map[string]string{
		"_txc.src":                       "scheduled",
		"_txc.scheduled.tenant":          "acme",
		"_txc.scheduled.idempotency_key": "welcome:alice",
		"_txc.scheduled.event_id":        id,
		"_txc.scheduled.node":            "node-a",
		"_txc.scheduled.payload.to":      "alice@example.com",
		"_txc.scheduled.payload.step":    "2",
	} {
		if got := gjson.Get(raw, path).String(); got != want {
			t.Errorf("%s = %q, want %q\n%s", path, got, want, raw)
		}
	}
	rid := gjson.Get(raw, "_txc.rid").String()
	if rid == "" {
		t.Errorf("no _txc.rid: %s", raw)
	}
	if got, _ := env.Ctx.Value(config.CtxKeyRid).(string); got != rid {
		t.Errorf("the envelope's context carries rid %q, its payload %q", got, rid)
	}
	for _, path := range []string{"_ts", "_txc.scheduled.fired_at"} {
		if _, err := time.Parse(time.RFC3339, gjson.Get(raw, path).String()); err != nil {
			t.Errorf("%s is not an RFC3339 time: %s", path, raw)
		}
	}
	// Claimed, and not yet done, for as long as the pipeline runs.
	if got := r.status(id); got != "claimed" {
		t.Errorf("while its pipeline runs the event is %q, want claimed", got)
	}

	answer(env, `{}`)
	wait()
	if got := r.status(id); got != "done" {
		t.Errorf("after the answer the event is %q, want done", got)
	}
	if got := r.status(later); got != "pending" {
		t.Errorf("the event due in an hour is %q, want pending", got)
	}

	// Done is final: another pass fires nothing.
	r.pass(context.Background(), 4)()
	r.quiet("a done event must not fire again")
}

// TestDeniedByAdmissionIsStillDone: a tenant that admission turns away (a
// suspended one, say) has its event spent, not retried every pass.
func TestDeniedByAdmissionIsStillDone(t *testing.T) {
	r := newRig(t, config.Config{}, 0, nil)
	id := r.due("k", `{}`)

	wait := r.pass(context.Background(), 4)
	answer(r.take(), admission.DrainResponse(`{}`))
	wait()
	if got := r.status(id); got != "done" {
		t.Errorf("a denied event is %q, want done", got)
	}
}

// TestResponseTimeoutMarksFailed: an event that was dispatched but whose
// answer never came has probably run, so it fails for good — at most once —
// and no later pass fires it again.
func TestResponseTimeoutMarksFailed(t *testing.T) {
	shortDispatchTimeout(t, 50*time.Millisecond)
	r := newRig(t, config.Config{}, 1, nil) // the bus takes it; nobody answers
	id := r.due("k", `{}`)

	r.pass(context.Background(), 4)()
	if got := r.status(id); got != "failed" {
		t.Fatalf("after a response timeout the event is %q, want failed", got)
	}
	<-r.bus // the one dispatch

	// Not even once its claim is old enough to count as stale.
	r.age(id)
	r.pass(context.Background(), 4)()
	r.quiet("a failed event must not fire again")
	if got := r.status(id); got != "failed" {
		t.Errorf("a later pass left the failed event %q", got)
	}
}

// age backdates a row's claim past any stale-after.
func (r *rig) age(id string) {
	r.t.Helper()
	old := time.Now().Add(-24 * time.Hour).UTC().Format(time.RFC3339)
	if _, err := r.db.Exec(`UPDATE scheduled_events SET claimed_at = ? WHERE id = ?`, old, id); err != nil {
		r.t.Fatalf("age %s: %v", id, err)
	}
}

// TestNeverReachedBusStaysClaimed: an event claimed as the node stops never
// ran, so it is neither done nor failed. It stays claimed, and once that
// claim is stale a pass takes it back and fires it.
func TestNeverReachedBusStaysClaimed(t *testing.T) {
	r := newRig(t, config.Config{ScheduledStaleAfter: 600}, 0, nil)
	id := r.due("k", `{}`)

	ctx, stop := context.WithCancel(context.Background())
	wait := r.pass(ctx, 4)
	r.waitStatus(id, "claimed") // claimed, and now waiting on a bus nobody reads
	stop()
	wait()
	if got := r.status(id); got != "claimed" {
		t.Fatalf("an event that never reached the bus is %q, want claimed", got)
	}

	// A claim younger than stale-after is some node's work in progress.
	r.pass(context.Background(), 4)()
	r.quiet("a fresh claim must not be taken back")

	r.age(id)
	wait = r.pass(context.Background(), 4)
	env := r.take()
	if got := gjson.Get(env.Payload.Raw, "_txc.scheduled.event_id").String(); got != id {
		t.Errorf("the reclaimed pass fired %q, want %q", got, id)
	}
	answer(env, `{}`)
	wait()
	if got := r.status(id); got != "done" {
		t.Errorf("the reclaimed event is %q, want done", got)
	}
	var attempts int
	if err := r.db.QueryRow(`SELECT attempts FROM scheduled_events WHERE id = ?`, id).Scan(&attempts); err != nil || attempts != 2 {
		t.Errorf("attempts = %d (err %v), want 2: one claim that never ran, one that did", attempts, err)
	}
}

// TestDrainingClaimsNothing: a node that is leaving takes no new work, and
// takes it again once the drain is called off.
func TestDrainingClaimsNothing(t *testing.T) {
	r := newRig(t, config.Config{}, 0, nil)
	id := r.due("k", `{}`)

	admission.SetDraining(true)
	t.Cleanup(func() { admission.SetDraining(false) })
	r.pass(context.Background(), 4)()
	r.quiet("a draining node must not fire")
	if got := r.status(id); got != "pending" {
		t.Fatalf("while draining the event is %q, want pending (for another node)", got)
	}

	admission.SetDraining(false)
	wait := r.pass(context.Background(), 4)
	answer(r.take(), `{}`)
	wait()
	if got := r.status(id); got != "done" {
		t.Errorf("after the drain the event is %q, want done", got)
	}
}

// TestMaxInflightBoundsFanOut: a pass with many events due runs no more of
// them at once than max-inflight, and still gets through them all.
func TestMaxInflightBoundsFanOut(t *testing.T) {
	r := newRig(t, config.Config{}, 0, nil)
	ids := []string{r.due("a", `{}`), r.due("b", `{}`), r.due("c", `{}`), r.due("d", `{}`), r.due("e", `{}`)}

	wait := r.pass(context.Background(), 2)
	first, second := r.take(), r.take()
	r.quiet("two pipelines are running and max-inflight is 2")

	answer(first, `{}`)
	third := r.take() // the freed slot
	r.quiet("two pipelines are running again")
	answer(second, `{}`)
	answer(third, `{}`)
	answer(r.take(), `{}`)
	answer(r.take(), `{}`)
	wait()
	for _, id := range ids {
		if got := r.status(id); got != "done" {
			t.Errorf("event %s is %q, want done", id, got)
		}
	}
}

// TestStartFiresWhatIsDueAtBoot: the loop does a pass as it starts, without
// waiting out its first period, and Stop ends it.
func TestStartFiresWhatIsDueAtBoot(t *testing.T) {
	r := newRig(t, config.Config{ScheduledPeriod: 3600}, 0, nil)
	id := r.due("k", `{}`)

	r.c.Start()
	answer(r.take(), `{}`)
	r.waitStatus(id, "done")
	r.stops()
}

// TestPollsEveryPeriod: an event that comes due while the loop runs is fired
// by the next period's pass.
func TestPollsEveryPeriod(t *testing.T) {
	r := newRig(t, config.Config{ScheduledPeriod: 1}, 0, nil)
	r.startPastBoot()
	defer r.stops()

	id := r.due("k", `{}`)
	r.quiet("no period has passed yet")
	env := r.take()
	if got := gjson.Get(env.Payload.Raw, "_txc.scheduled.event_id").String(); got != id {
		t.Errorf("the period's pass fired %q, want %q", got, id)
	}
	answer(env, `{}`)
	r.waitStatus(id, "done")
}

// startPastBoot starts the loop and waits out the pass it does at once, so
// that whatever fires next was fired by the ticker or the wake channel. An
// event due before the start is that pass's to claim; once it has been, the
// pass has made its claim and can take nothing enqueued later.
func (r *rig) startPastBoot() {
	r.t.Helper()
	boot := r.due("boot", `{}`)
	r.c.Start()
	answer(r.take(), `{}`)
	r.waitStatus(boot, "done")
}

// TestWakeFiresWithoutWaitingForThePeriod: txco://schedule nudges the wake
// channel for an event put with `promptly`; the loop then does a pass at
// once.
func TestWakeFiresWithoutWaitingForThePeriod(t *testing.T) {
	wake := make(chan struct{}, 1)
	r := newRig(t, config.Config{ScheduledPeriod: 3600}, 0, wake)
	r.startPastBoot()
	defer r.stops()

	id := r.due("promptly", `{}`)
	r.quiet("the next period is an hour away")
	wake <- struct{}{}
	env := r.take()
	if got := gjson.Get(env.Payload.Raw, "_txc.scheduled.event_id").String(); got != id {
		t.Errorf("the wake fired %q, want %q", got, id)
	}
	answer(env, `{}`)
	r.waitStatus(id, "done")
}

// TestStopDuringDispatch: Stop while an event waits on the bus returns, and
// leaves that event claimed for a later reclaim (it never ran).
func TestStopDuringDispatch(t *testing.T) {
	r := newRig(t, config.Config{ScheduledPeriod: 3600}, 0, nil)
	id := r.due("k", `{}`)

	r.c.Start()
	r.waitStatus(id, "claimed")
	r.stops()
	if got := r.status(id); got != "claimed" {
		t.Errorf("after Stop the undelivered event is %q, want claimed", got)
	}
}

// TestInertWithoutPersonalityOrStore: a chassis without the scheduled
// personality, or with no store opened, has a controller that does nothing.
func TestInertWithoutPersonalityOrStore(t *testing.T) {
	r := newRig(t, config.Config{Personalities: "web,cron"}, 0, nil)
	id := r.due("k", `{}`)
	r.c.Start()
	r.quiet("the scheduled personality is off")
	r.stops()
	if got := r.status(id); got != "pending" {
		t.Errorf("with the personality off the event is %q, want pending", got)
	}

	pu := &processor.Unit{Conf: config.Config{Personalities: "scheduled"}, Logger: zap.NewNop(), Bus: make(chan *event.Envelope)}
	c := NewController(context.Background(), pu, nil, nil)
	c.Start()
	c.Stop()
}

// TestPurge: the retention sweep deletes done and failed rows older than
// --scheduled-retention, and nothing else.
func TestPurge(t *testing.T) {
	r := newRig(t, config.Config{ScheduledRetention: 3600}, 0, nil)
	oldDone, oldFailed, freshDone, pending := r.due("a", `{}`), r.due("b", `{}`), r.due("c", `{}`), r.due("d", `{}`)
	set := func(id, status string, ago time.Duration) {
		t.Helper()
		at := time.Now().Add(-ago).UTC().Format(time.RFC3339)
		if _, err := r.db.Exec(`UPDATE scheduled_events SET status = ?, fired_at = ?, created_at = ? WHERE id = ?`, status, at, at, id); err != nil {
			t.Fatal(err)
		}
	}
	set(oldDone, "done", 2*time.Hour)
	set(oldFailed, "failed", 2*time.Hour)
	set(freshDone, "done", time.Minute)
	set(pending, "pending", 2*time.Hour)

	r.c.purge(context.Background())
	for id, want := range map[string]string{oldDone: "gone", oldFailed: "gone", freshDone: "done", pending: "pending"} {
		if got := r.status(id); got != want {
			t.Errorf("after the purge event %s is %q, want %q", id, got, want)
		}
	}
}

func TestPayloadOrEmpty(t *testing.T) {
	if got := payloadOrEmpty(nil); got != "{}" {
		t.Errorf("payloadOrEmpty(nil) = %q, want {}", got)
	}
	if got := payloadOrEmpty([]byte(`{"a":1}`)); got != `{"a":1}` {
		t.Errorf("payloadOrEmpty = %q", got)
	}
}

func TestResolveNodeID(t *testing.T) {
	if got := resolveNodeID("chassis-7.example"); got != "chassis-7.example" {
		t.Errorf("with an fqdn: %q", got)
	}
	want, err := os.Hostname()
	if err != nil || want == "" {
		want = "local"
	}
	if got := resolveNodeID(""); got != want {
		t.Errorf("without an fqdn: %q, want %q", got, want)
	}
}

// TestAnsweredEventIsDoneEvenAsTheNodeStops: an event whose pipeline has
// answered has run, so it is recorded done even if the node is stopping by
// the time the record is written. Left claimed, the stale sweep would hand
// it to another pass and it would run a second time.
func TestAnsweredEventIsDoneEvenAsTheNodeStops(t *testing.T) {
	r := newRig(t, config.Config{}, 0, nil)
	id := r.due("k", `{}`)

	ctx, stop := context.WithCancel(context.Background())
	wait := r.pass(ctx, 4)
	env := r.take()

	// Hold the store's write lock, so the record of the answer has to wait:
	// that is the moment the node is told to stop.
	lock, err := r.db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if _, err := lock.ExecContext(context.Background(), `BEGIN IMMEDIATE`); err != nil {
		t.Fatalf("take the write lock: %v", err)
	}

	answer(env, `{}`)
	for deadline := time.Now().Add(3 * time.Second); len(env.ResCh) > 0; {
		if time.Now().After(deadline) {
			t.Fatal("the answer was never taken")
		}
		time.Sleep(time.Millisecond)
	}
	stop() // the answer is in hand, its record is not yet written
	time.Sleep(50 * time.Millisecond)
	if _, err := lock.ExecContext(context.Background(), `ROLLBACK`); err != nil {
		t.Fatalf("release the write lock: %v", err)
	}

	wait()
	if got := r.status(id); got != "done" {
		t.Errorf("an event that ran while the node stopped is %q, want done", got)
	}
}
