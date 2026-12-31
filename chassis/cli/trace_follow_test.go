package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/loremlabs/thanks-computer/chassis/cli/client"
)

func fastFollow(t *testing.T) {
	w, p, r := followWait, followPollEvery, followRetryMin
	followWait, followPollEvery, followRetryMin = 20*time.Millisecond, time.Millisecond, time.Millisecond
	t.Cleanup(func() { followWait, followPollEvery, followRetryMin = w, p, r })
}

// follow runs a follower against answers, one per request; after the last it
// stops the follower. It returns what was printed and the cursors asked with.
func follow(t *testing.T, f *traceFollower, answers []func(http.ResponseWriter)) (out, errs string, cursors []string, code int) {
	t.Helper()
	fastFollow(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	n := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cursors = append(cursors, r.URL.Query().Get("cursor"))
		if n >= len(answers) {
			cancel()
			return
		}
		n++
		answers[n-1](w)
	}))
	var o, e bytes.Buffer
	f.c = client.New(client.Target{Addr: srv.URL, Tenant: "acme"})
	f.stdout, f.stderr = &o, &e
	code = f.run(ctx)
	srv.Close() // waits for the handler, which writes cursors
	return o.String(), e.String(), cursors, code
}

func streamed(cursor string, rids ...string) func(http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		evs := []string{}
		for _, r := range rids {
			evs = append(evs, fmt.Sprintf(`{"rid":%q,"status":"ok","started_at":"2026-12-30T10:00:00Z",
				"tags":{"about":"GET /%s?a=1\u0026b=2"},"steps":[{"in":"body-%s"}]}`, r, r, r))
		}
		fmt.Fprintf(w, `{"events":[%s],"next_cursor":%q}`, strings.Join(evs, ","), cursor)
	}
}

func quiet(w http.ResponseWriter)  { w.WriteHeader(http.StatusAccepted) }
func broken(w http.ResponseWriter) { w.WriteHeader(http.StatusBadGateway) }

func ridsOf(out string) string {
	var rids []string
	for _, l := range strings.Split(strings.TrimSpace(out), "\n") {
		if f := strings.Fields(l); len(f) > 1 {
			rids = append(rids, f[1])
		}
	}
	return strings.Join(rids, " ")
}

func TestTraceFollowBacklogThenLive(t *testing.T) {
	out, errs, cursors, code := follow(t, &traceFollower{backlog: 2}, []func(http.ResponseWriter){
		streamed("3", "r1", "r2", "r3"), quiet, streamed("5", "r4"), streamed("9"), streamed("10", "r5"),
	})
	if code != 0 || errs != "" {
		t.Fatalf("exit %d, stderr %q", code, errs)
	}
	if got := ridsOf(out); got != "r2 r3 r4 r5" {
		t.Errorf("printed %q", got)
	}
	// A batch of other tenants' traces has no events and still moves on.
	if got := strings.Join(cursors, ","); got != ",3,3,5,9,10" {
		t.Errorf("cursors %q", got)
	}
}

// A restarted chassis counts its cursors from the start again: after an
// outage the follower drops its cursor, and shows nothing twice.
func TestTraceFollowStartsOverAfterOutage(t *testing.T) {
	out, errs, cursors, _ := follow(t, &traceFollower{backlog: 10}, []func(http.ResponseWriter){
		streamed("900", "r1"), quiet, broken, broken, streamed("2", "r1", "r2"),
	})
	if got := ridsOf(out); got != "r1 r2" {
		t.Errorf("printed %q", got)
	}
	if got := strings.Join(cursors, ","); got != ",900,900,,,2" {
		t.Errorf("cursors %q", got)
	}
	if strings.Count(errs, "trying again") != 1 || strings.Count(errs, "connected again") != 1 {
		t.Errorf("stderr %q", errs)
	}
}

func TestTraceFollowJSONAndGrep(t *testing.T) {
	for _, grep := range []string{"BODY-r2", "/r2?a=1&b"} {
		out, _, _, _ := follow(t, &traceFollower{asJSON: true, grep: grep}, []func(http.ResponseWriter){
			quiet, streamed("3", "r1", "r2", "r3"),
		})
		var ev struct {
			RID   string
			Steps []any
		}
		if strings.Count(out, "\n") != 1 || json.Unmarshal([]byte(out), &ev) != nil || ev.RID != "r2" || len(ev.Steps) != 1 {
			t.Errorf("grep %q printed %q", grep, out)
		}
	}
}

func TestTraceFollowStops(t *testing.T) {
	refuse := func(status int, body string) func(http.ResponseWriter) {
		return func(w http.ResponseWriter) { w.WriteHeader(status); fmt.Fprint(w, body) }
	}
	for name, answers := range map[string][]func(http.ResponseWriter){
		"no such tenant":    {refuse(404, `{"error":"tenant_not_found"}`)},
		"down at the start": {broken},
		"access withdrawn":  {quiet, refuse(403, `{"error":"capability_denied"}`)},
	} {
		if _, errs, _, code := follow(t, &traceFollower{}, answers); code != 1 || errs == "" {
			t.Errorf("%s: exit %d, stderr %q", name, code, errs)
		}
	}
}

// The file store has no stream: list instead, finished traces only, in the
// order they ran.
func TestTraceFollowPolls(t *testing.T) {
	list := func(s string) func(http.ResponseWriter) {
		return func(w http.ResponseWriter) { fmt.Fprintf(w, `{"traces":[%s]}`, s) }
	}
	const r1, r2 = `{"rid":"r1","status":"ok","finished_at":"2026-12-30T10:00:00Z"}`, `{"rid":"r2","status":"ok","finished_at":"2026-12-30T10:00:01Z"}`
	out, _, _, code := follow(t, &traceFollower{backlog: 10}, []func(http.ResponseWriter){
		func(w http.ResponseWriter) { http.Error(w, "404 page not found", 404) }, list(`{"rid":"r3","status":"in-flight"},` + r2 + `,` + r1),
		list(`{"rid":"r3","status":"error","finished_at":"2026-12-30T10:00:02Z"},` + r2 + `,` + r1),
	})
	if got := ridsOf(out); code != 0 || got != "r1 r2 r3" {
		t.Errorf("exit %d, printed %q", code, got)
	}
}

func TestTraceFollowLineIsOneLine(t *testing.T) {
	ev := client.TraceStreamEvent{Error: "a\nb"}
	ev.RID, ev.Tenant = "r1", "acme"
	ev.Tags = map[string]string{"about": "GET /\x1b[2J"}
	got := (&traceFollower{showTenant: true}).line(ev)
	if strings.ContainsAny(got, "\n\x1b") || !strings.Contains(got, "acme") || !strings.HasSuffix(got, "a b") {
		t.Errorf("line %q", got)
	}
}

func TestTraceFollowClient(t *testing.T) {
	from := func(rid, ip string) client.TraceStreamEvent {
		ev := client.TraceStreamEvent{Raw: []byte(`{"in":{"_txc":{"client":{"ip":"` + ip + `"}}}}`)}
		ev.RID = rid
		return ev
	}
	evs := []client.TraceStreamEvent{from("r1", "203.0.113.7"), from("r2", "203.0.113.7"),
		from("r3", "198.51.100.1"), from("r4", "172.19.13.138"), from("r5", "")}
	var mu sync.Mutex
	asked := map[string]int{}
	lookup := func(_ context.Context, ip string) ([]string, error) {
		mu.Lock()
		defer mu.Unlock()
		asked[ip]++
		if ip == "203.0.113.7" {
			return []string{"crawl-203-0-113-7.a-rather-long-name.example.com."}, nil
		}
		return nil, errors.New("no such host")
	}
	for _, c := range []struct {
		resolve bool
		want    []string
	}{
		{false, []string{"203.0.113.7", "203.0.113.7", "198.51.100.1", "172.19.13.138", "-"}},
		{true, []string{"rather-long-name.example.com", "rather-long-name.example.com", "198.51.100.1", "172.19.13.138", "-"}},
	} {
		var out bytes.Buffer
		f := &traceFollower{stdout: &out, resolve: c.resolve, lookup: lookup}
		f.print(evs)
		f.print(evs[:1])
		lines := strings.Split(out.String(), "\n")
		for i, want := range c.want {
			if !strings.HasSuffix(lines[i], want) {
				t.Errorf("resolve %v: line %q lacks client %q", c.resolve, lines[i], want)
			}
		}
	}
	if len(asked) != 2 || asked["203.0.113.7"] != 1 {
		t.Errorf("asked %v: want each public address once", asked)
	}
}
